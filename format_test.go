// SPDX-License-Identifier: LGPL-3.0-or-later

package waagent

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
)

func TestMarkdownToWhatsApp(t *testing.T) {
	cases := map[string]string{
		"**bold** and *it* and ~~gone~~":      "*bold* and _it_ and ~gone~",
		"# Title\n\nbody":                     "*Title*\n\nbody",
		"## A\n\n## B":                        "*A*\n\n*B*",
		"* one\n* two":                        "- one\n- two",
		"[site](https://a.b) ![p](https://c)": "site (https://a.b) p (https://c)",
		"[https://a.b](https://a.b)":          "https://a.b",
		"keep `**this**` as is":               "keep `**this**` as is",
		"```go\nx := **y**\n```":              "```x := **y**```",
		"a\n\n---\n\nb":                       "a\n\nb",
		"2 * 3 * 4":                           "2 * 3 * 4",
		"__bold__ text":                       "*bold* text",
	}
	for in, want := range cases {
		if got := MarkdownToWhatsApp(in); got != want {
			t.Errorf("MarkdownToWhatsApp(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestSplitText(t *testing.T) {
	para := strings.Repeat("字", 300)
	s := strings.Join([]string{para, para, para, para}, "\n\n")
	chunks := SplitText(s, 700)
	for _, c := range chunks {
		if n := len([]rune(c)); n > 700 {
			t.Fatalf("chunk too long: %d", n)
		}
	}
	if strings.Join(chunks, "\n\n") != s {
		t.Fatalf("paragraph split should be lossless")
	}

	code := "intro\n```\n" + strings.Repeat("line of code\n", 80) + "```\noutro"
	chunks = SplitText(code, 300)
	for i, c := range chunks {
		if strings.Count(c, "```")%2 != 0 {
			t.Fatalf("chunk %d leaves a code fence open: %q", i, c)
		}
	}
	if got := SplitText("short", 10); len(got) != 1 || got[0] != "short" {
		t.Fatalf("short text must stay whole: %v", got)
	}
}

func TestFileStorePersists(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "state.json")
	s, err := NewFileStore(path)
	if err != nil {
		t.Fatal(err)
	}
	msgs := []InboundMessage{{ID: "a"}, {ID: "b"}}
	fresh, _ := s.CommitPoll(ctx, "chat", 3, msgs)
	if len(fresh) != 2 {
		t.Fatal("both are new")
	}
	if fresh, _ = s.CommitPoll(ctx, "chat", 3, msgs); len(fresh) != 0 {
		t.Fatal("a re-delivered page must be deduplicated")
	}
	_ = s.Ack(ctx, "chat", "a")
	_ = s.SaveSession(ctx, "chat", Session{ID: "s1", Name: "x", Seq: 1})
	_ = s.SetActiveSession(ctx, "chat", "s1")
	_ = s.BindMessage(ctx, "chat", MessageBinding{MessageID: "w1", SessionID: "s1", Snippet: "hi"})
	_ = s.SetCreator(ctx, "chat", "user:1")

	s2, err := NewFileStore(path)
	if err != nil {
		t.Fatal(err)
	}
	off, pending, _ := s2.LoadInbox(ctx, "chat")
	if off == nil || *off != 3 || len(pending) != 1 || pending[0].ID != "b" {
		t.Fatalf("inbox not restored: %v %v", off, pending)
	}
	if fresh, _ = s2.CommitPoll(ctx, "chat", 4, []InboundMessage{{ID: "a"}}); len(fresh) != 0 {
		t.Fatal("acknowledged ids must stay deduplicated after reload")
	}
	sessions, active, _ := s2.Sessions(ctx, "chat")
	b, ok, _ := s2.LookupMessage(ctx, "chat", "w1")
	creator, _ := s2.Creator(ctx, "chat")
	if len(sessions) != 1 || active != "s1" || !ok || b.SessionID != "s1" || creator != "user:1" {
		t.Fatal("sessions, bindings or creator not restored")
	}
}
