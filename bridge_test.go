// SPDX-License-Identifier: LicenseRef-MITNC-1.0

package waagent

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"
)

type recLLM struct {
	mu    sync.Mutex
	turns []*Turn
	reply func(*Turn) *Reply
	caps  Capabilities
}

func (l *recLLM) Reply(_ context.Context, t *Turn) (*Reply, error) {
	l.mu.Lock()
	l.turns = append(l.turns, t)
	l.mu.Unlock()
	if l.reply != nil {
		return l.reply(t), nil
	}
	return TextReply("echo: " + t.Text()), nil
}

func (l *recLLM) Capabilities() Capabilities { return l.caps }

func (l *recLLM) Turns() []*Turn {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]*Turn(nil), l.turns...)
}

func startBridge(
	t *testing.T,
	f *fakeAPI,
	llm LLM,
	mod func(*Options),
) *Bridge {
	t.Helper()
	opts := Options{
		LLM:           llm,
		Logger:        slog.New(slog.NewTextHandler(io.Discard, nil)),
		PollTimeout:   1,
		BatchWindow:   150 * time.Millisecond,
		ClientOptions: f.clientOpts(),
	}
	if mod != nil {
		mod(&opts)
	}
	b, err := New(opts, ChatConfig{Name: "main", APIKey: f.key})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- b.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("bridge did not stop")
		}
	})
	time.Sleep(50 * time.Millisecond) // first poll resolves the head
	return b
}

func textOf(m map[string]any) string {
	if t, ok := m["text"].(map[string]any); ok {
		return t["body"].(string)
	}
	return ""
}

func quotedOf(m map[string]any) string {
	if c, ok := m["context"].(map[string]any); ok {
		return c["message_id"].(string)
	}
	return ""
}

func TestTextRoundTrip(t *testing.T) {
	f := newFakeAPI(t)
	llm := &recLLM{
		reply: func(*Turn) *Reply {
			return TextReply(
				"## 标题\n**hi** there, see [docs](https://x.y)")
		},
	}
	startBridge(t, f, llm, nil)

	in := textMsg(f.creator, "hello")
	f.push(in)
	eventually(t, "reply", func() bool { return len(f.sentCopy()) == 1 })

	out := f.sentCopy()[0]
	if out["to"] != f.creator || out["messaging_product"] != "whatsapp" {
		t.Fatalf("bad envelope: %v", out)
	}
	if got, want := textOf(
		out,
	), "*标题*\n*hi* there, see docs (https://x.y)"; got != want {
		t.Fatalf("formatted text = %q, want %q", got, want)
	}
	if quotedOf(out) != in["id"] {
		t.Fatalf("reply should quote the inbound message")
	}
	turn := llm.Turns()[0]
	if turn.UserID != f.creator || turn.UserName != "Pusen" ||
		turn.SessionName != "会话 1" {
		t.Fatalf("turn metadata: %+v", turn)
	}
	f.mu.Lock()
	r := f.receipts[0]
	f.mu.Unlock()
	if r["status"] != "read" || r["typing_indicator"] == nil {
		t.Fatalf("expected read receipt with typing indicator, got %v", r)
	}
}

func TestNonCreatorIsDropped(t *testing.T) {
	f := newFakeAPI(t)
	llm := &recLLM{}
	startBridge(t, f, llm, nil)

	f.push(textMsg("user:999", "let me in"))
	f.push(textMsg(f.creator, "hi"))
	eventually(
		t,
		"creator reply",
		func() bool { return len(f.sentCopy()) == 1 },
	)
	if n := len(llm.Turns()); n != 1 || llm.Turns()[0].Text() != "hi" {
		t.Fatalf(
			"only the creator's message should reach the LLM, got %d turns",
			n,
		)
	}
}

func TestBatchingImageAndText(t *testing.T) {
	f := newFakeAPI(t)
	llm := &recLLM{caps: Capabilities{Image: true}}
	startBridge(t, f, llm, nil)

	img := []byte("\x89PNG\r\n\x1a\nfake-image-bytes")
	mid := f.addMedia(img, "image/png")
	f.push(
		mediaMsg(f.creator, "image", mid, "image/png", "看这个"),
		textMsg(f.creator, "这是什么？"),
	)
	eventually(t, "reply", func() bool { return len(f.sentCopy()) == 1 })

	turns := llm.Turns()
	if len(turns) != 1 || len(turns[0].Parts) != 2 {
		t.Fatalf("expected one turn with two parts, got %d turns", len(turns))
	}
	p := turns[0].Parts[0]
	if p.Kind != PartImage || !bytes.Equal(p.Data, img) || p.Text != "看这个" ||
		p.MIMEType != "image/png" {
		t.Fatalf(
			"image part wrong: kind=%s caption=%q mime=%s",
			p.Kind,
			p.Text,
			p.MIMEType,
		)
	}
}

func TestTextOnlyModelGetsNoteWithoutDownload(t *testing.T) {
	f := newFakeAPI(t)
	llm := &recLLM{} // no capabilities
	startBridge(t, f, llm, nil)

	mid := f.addMedia([]byte("OggS..."), "audio/ogg")
	m := mediaMsg(f.creator, "audio", mid, "audio/ogg; codecs=opus", "")
	m["audio"].(map[string]any)["voice"] = true
	f.push(m)
	eventually(t, "reply", func() bool { return len(f.sentCopy()) == 1 })

	got := llm.Turns()[0].Parts[0]
	if got.Kind != PartText || !strings.Contains(got.Text, "一条语音") {
		t.Fatalf("expected a voice note placeholder, got %+v", got)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.downloads != 0 {
		t.Fatalf("media the model cannot use should not be downloaded")
	}
}

func TestSessionsCommandsAndQuoteRouting(t *testing.T) {
	f := newFakeAPI(t)
	llm := &recLLM{}
	startBridge(t, f, llm, nil)
	waitSent := func(n int) map[string]any {
		eventually(t, "message", func() bool { return len(f.sentCopy()) >= n })
		return f.sentCopy()[n-1]
	}

	f.push(textMsg(f.creator, "first topic"))
	r1 := waitSent(1) // from session #1

	f.push(textMsg(f.creator, "/new 工作"))
	if got := textOf(waitSent(2)); got != "已开启新会话 #2 工作" {
		t.Fatalf("/new reply = %q", got)
	}

	f.push(textMsg(f.creator, "second topic"))
	r3 := waitSent(3)
	if !strings.HasPrefix(textOf(r3), "〔#2 工作〕\n") {
		t.Fatalf("with two sessions replies are labelled, got %q", textOf(r3))
	}

	// Quoting the first reply routes back to session #1 without switching.
	f.push(quoteMsg(f.creator, "back to the first", r1["_id"].(string)))
	r4 := waitSent(4)
	if !strings.HasPrefix(textOf(r4), "〔#1 会话 1〕\n") {
		t.Fatalf("quoted reply should go to session #1, got %q", textOf(r4))
	}
	turns := llm.Turns()
	if turns[0].SessionID != turns[2].SessionID ||
		turns[0].SessionID == turns[1].SessionID {
		t.Fatalf(
			"session routing wrong: %s %s %s",
			turns[0].SessionID,
			turns[1].SessionID,
			turns[2].SessionID,
		)
	}
	if turns[2].QuotedText == "" {
		t.Fatalf("quoted snippet should be passed to the LLM")
	}

	f.push(textMsg(f.creator, "/list"))
	list := textOf(waitSent(5))
	if !strings.Contains(list, "▶ #2 工作") ||
		!strings.Contains(list, "#1 会话 1") {
		t.Fatalf("/list = %q", list)
	}

	f.push(textMsg(f.creator, "/switch 1"))
	if got := textOf(waitSent(6)); got != "已切换到 #1 会话 1" {
		t.Fatalf("/switch reply = %q", got)
	}
	f.push(textMsg(f.creator, "/clear"))
	waitSent(7)
	f.push(textMsg(f.creator, "after clear"))
	waitSent(8)
	turns = llm.Turns()
	if last := turns[len(turns)-1]; last.SessionID == turns[0].SessionID ||
		last.SessionName != "会话 1" {
		t.Fatalf(
			"/clear without a resetter should rotate the id and keep the name",
		)
	}
	f.push(textMsg(f.creator, "/unknown thing"))
	waitSent(9)
	if got := llm.Turns()[len(llm.Turns())-1].Text(); got != "/unknown thing" {
		t.Fatalf("unknown commands go to the LLM, got %q", got)
	}
}

func TestLongReplyAndMediaReply(t *testing.T) {
	f := newFakeAPI(t)
	long := strings.Repeat("这是一句很长的话。", 1000) // 9000 runes
	png := append([]byte("\x89PNG\r\n\x1a\n"), bytes.Repeat([]byte{1}, 100)...)
	llm := &recLLM{reply: func(*Turn) *Reply {
		return &Reply{
			Parts: []Part{
				TextPart(long),
				{Kind: PartImage, Data: png, Text: "图表"},
			},
		}
	}}
	startBridge(t, f, llm, nil)

	f.push(textMsg(f.creator, "go"))
	eventually(t, "all parts", func() bool { return len(f.sentCopy()) == 4 })
	sent := f.sentCopy()
	var total int
	for i, m := range sent[:3] {
		n := len([]rune(textOf(m)))
		if n > SplitTextRunes {
			t.Fatalf("chunk %d has %d runes", i, n)
		}
		if (i == 0) != (quotedOf(m) != "") {
			t.Fatalf("only the first chunk should quote")
		}
		total += n
	}
	if total < 8900 {
		t.Fatalf("text lost while splitting: %d runes", total)
	}
	img := sent[3]
	if img["type"] != "image" ||
		img["image"].(map[string]any)["caption"] != "图表" {
		t.Fatalf("bad image message: %v", img)
	}
}

func TestProactiveSend(t *testing.T) {
	f := newFakeAPI(t)
	b := startBridge(t, f, &recLLM{}, nil)
	if err := b.Send(
		context.Background(),
		"main",
		TextReply("x"),
	); err != ErrCreatorUnknown {
		t.Fatalf("expected ErrCreatorUnknown, got %v", err)
	}
	f.push(textMsg(f.creator, "hi"))
	eventually(t, "reply", func() bool { return len(f.sentCopy()) == 1 })
	if err := b.Send(
		context.Background(),
		"main",
		TextReply("构建完成"),
	); err != nil {
		t.Fatal(err)
	}
	if got := textOf(f.sentCopy()[1]); got != "构建完成" {
		t.Fatalf("proactive text = %q", got)
	}
}

func TestPendingSurvivesRestart(t *testing.T) {
	store := NewMemoryStore()
	f := newFakeAPI(t)
	fp := KeyFingerprint(f.key)
	// A message that was polled but never processed before a crash.
	m := InboundMessage{
		ID:   "wamid.pending",
		From: f.creator,
		Type: TypeText,
		Text: &TextContent{Body: "still there?"},
	}
	f.push(
		map[string]any{
			"id":   m.ID,
			"from": m.From,
			"type": "text",
			"text": map[string]any{"body": "still there?"},
		},
	)
	if _, err := store.CommitPoll(
		context.Background(),
		fp,
		2,
		[]InboundMessage{m},
	); err != nil {
		t.Fatal(err)
	}
	llm := &recLLM{}
	startBridge(t, f, llm, func(o *Options) { o.Store = store })
	eventually(
		t,
		"replayed reply",
		func() bool { return len(f.sentCopy()) == 1 },
	)
	// The ack follows delivery, so it can land after the reply is seen.
	eventually(t, "ack after the reply", func() bool {
		_, pending, _ := store.LoadInbox(context.Background(), fp)
		return len(pending) == 0
	})
}
