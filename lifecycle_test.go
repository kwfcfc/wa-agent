// SPDX-License-Identifier: LicenseRef-MITNC-1.0

package waagent

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"
)

// endLLM records lifecycle callbacks and can block until cancelled.
type endLLM struct {
	recLLM
	mu      sync.Mutex
	ends    []string // "reason:sessionID"
	block   chan struct{}
	entered chan struct{}
}

func (l *endLLM) EndSession(
	_ context.Context,
	_, sessionID string,
	reason EndReason,
) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.ends = append(l.ends, string(reason)+":"+sessionID)
	return nil
}

func (l *endLLM) Ends() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.ends...)
}

func (l *endLLM) Reply(ctx context.Context, t *Turn) (*Reply, error) {
	if l.block != nil && strings.Contains(t.Text(), "slow") {
		l.entered <- struct{}{}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-l.block:
		}
	}
	return l.recLLM.Reply(ctx, t)
}

func TestStopCancelsRunningReply(t *testing.T) {
	f := newFakeAPI(t)
	llm := &endLLM{block: make(chan struct{}), entered: make(chan struct{}, 1)}
	startBridge(t, f, llm, nil)

	f.push(textMsg(f.creator, "hi")) // makes the creator known
	eventually(t, "first reply", func() bool { return len(f.sentCopy()) == 1 })

	f.push(textMsg(f.creator, "slow question"))
	select {
	case <-llm.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("LLM never started")
	}
	f.push(textMsg(f.creator, "/stop"))
	eventually(t, "stop reply", func() bool { return len(f.sentCopy()) == 2 })
	if got := textOf(f.sentCopy()[1]); got != "已停止当前回复。" {
		t.Fatalf("expected only the stop confirmation, got %q", got)
	}
	time.Sleep(200 * time.Millisecond)
	if n := len(f.sentCopy()); n != 2 {
		t.Fatalf("the cancelled turn must not send anything "+
			"(no error text), sent %d", n)
	}

	f.push(textMsg(f.creator, "/stop"))
	eventually(
		t,
		"idle stop reply",
		func() bool { return len(f.sentCopy()) == 3 },
	)
	if got := textOf(f.sentCopy()[2]); got != "当前没有正在生成的回复。" {
		t.Fatalf("got %q", got)
	}
}

func TestClearEndsContextAndRotatesID(t *testing.T) {
	f := newFakeAPI(t)
	llm := &endLLM{}
	startBridge(t, f, llm, nil)

	f.push(textMsg(f.creator, "one"))
	eventually(t, "reply", func() bool { return len(f.sentCopy()) == 1 })
	f.push(textMsg(f.creator, "two"))
	eventually(t, "reply", func() bool { return len(f.sentCopy()) == 2 })
	f.push(textMsg(f.creator, "/clear"))
	eventually(t, "clear", func() bool { return len(f.sentCopy()) == 3 })
	f.push(quoteMsg(f.creator, "three", f.sentCopy()[0]["_id"].(string)))
	eventually(t, "reply", func() bool { return len(f.sentCopy()) == 4 })

	turns := llm.Turns()
	if !turns[0].FirstTurn || turns[1].FirstTurn {
		t.Fatal("FirstTurn should mark only the start of a context")
	}
	old := turns[0].SessionID
	if ends := llm.Ends(); len(ends) != 1 || ends[0] != "clear:"+old {
		t.Fatalf(
			"EndSession should get the old id with reason clear, got %v",
			ends,
		)
	}
	if turns[2].SessionID == old || !turns[2].FirstTurn ||
		turns[2].SessionName != "会话 1" {
		t.Fatalf(
			"after /clear: new id, same slot, FirstTurn; got %+v",
			turns[2],
		)
	}
	if turns[2].QuotedText != "" {
		t.Fatal("quoting a pre-clear message must not pull old context back in")
	}
}

func TestModelEndsSession(t *testing.T) {
	f := newFakeAPI(t)
	llm := &endLLM{}
	llm.reply = func(t *Turn) *Reply {
		r := TextReply("再见！")
		r.EndSession = strings.Contains(t.Text(), "bye")
		return r
	}
	startBridge(t, f, llm, nil)

	f.push(textMsg(f.creator, "bye"))
	eventually(t, "goodbye", func() bool { return len(f.sentCopy()) == 1 })
	f.push(textMsg(f.creator, "hello again"))
	eventually(t, "reply", func() bool { return len(f.sentCopy()) == 2 })

	turns := llm.Turns()
	if turns[0].SessionID == turns[1].SessionID || !turns[1].FirstTurn {
		t.Fatal("EndSession should start a fresh context for the next message")
	}
	if ends := llm.Ends(); len(ends) != 1 ||
		ends[0] != "model:"+turns[0].SessionID {
		t.Fatalf("expected model end, got %v", ends)
	}
}

func TestIdleTimeoutStartsFreshContext(t *testing.T) {
	f := newFakeAPI(t)
	llm := &endLLM{}
	startBridge(
		t,
		f,
		llm,
		func(o *Options) { o.IdleTimeout = 300 * time.Millisecond },
	)

	f.push(textMsg(f.creator, "a"))
	eventually(t, "reply", func() bool { return len(f.sentCopy()) == 1 })
	f.push(textMsg(f.creator, "b")) // within the timeout
	eventually(t, "reply", func() bool { return len(f.sentCopy()) == 2 })
	time.Sleep(450 * time.Millisecond)
	f.push(textMsg(f.creator, "c"))
	eventually(t, "reply", func() bool { return len(f.sentCopy()) == 3 })

	turns := llm.Turns()
	if turns[0].SessionID != turns[1].SessionID {
		t.Fatal("no reset inside the idle window")
	}
	if turns[2].SessionID == turns[1].SessionID || !turns[2].FirstTurn {
		t.Fatal("idle timeout should start a fresh context")
	}
	if got := textOf(f.sentCopy()[2]); !strings.HasPrefix(got, "（已经") {
		t.Fatalf(
			"the first reply after an idle reset should say so, got %q",
			got,
		)
	}
	if ends := llm.Ends(); len(ends) != 1 ||
		!strings.HasPrefix(ends[0], "idle:") {
		t.Fatalf("expected idle end, got %v", ends)
	}
}
