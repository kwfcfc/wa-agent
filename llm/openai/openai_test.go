// SPDX-License-Identifier: LicenseRef-MITNC-1.0

package openai

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/kwfcfc/wa-agent"
)

func TestAdapterHistoryAndMultimodal(t *testing.T) {
	var bodies []map[string]any
	srv := httptest.NewServer(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/chat/completions" ||
				r.Header.Get("Authorization") != "Bearer sk" {
				http.Error(w, "bad", 400)
				return
			}
			var b map[string]any
			_ = json.NewDecoder(r.Body).Decode(&b)
			bodies = append(bodies, b)
			_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{
				map[string]any{
					"message": map[string]any{
						"role":    "assistant",
						"content": "ok",
					},
				},
			}})
		}),
	)
	defer srv.Close()

	a := New(
		Config{
			BaseURL:      srv.URL,
			APIKey:       "sk",
			Model:        "m",
			SystemPrompt: "sys",
			Vision:       true,
		},
	)
	ctx := context.Background()
	turn := func(sess string, parts ...waagent.Part) {
		if _, err := a.Reply(
			ctx,
			&waagent.Turn{ChatID: "c", SessionID: sess, Parts: parts},
		); err != nil {
			t.Fatal(err)
		}
	}
	turn("s1", waagent.TextPart("hello"))
	turn(
		"s1",
		waagent.Part{
			Kind:     waagent.PartImage,
			Data:     []byte{1, 2},
			MIMEType: "image/png",
			Text:     "what?",
		},
	)
	turn(
		"s2",
		waagent.Part{
			Kind:     waagent.PartDocument,
			Data:     []byte("a,b\n1,2"),
			MIMEType: "text/csv",
			Filename: "t.csv",
		},
	)

	msgs := bodies[1]["messages"].([]any)
	if len(msgs) != 4 { // system, user, assistant, user
		t.Fatalf("history not sent: %d messages", len(msgs))
	}
	content := msgs[3].(map[string]any)["content"].([]any)
	if content[0].(map[string]any)["type"] != "image_url" {
		t.Fatalf("image should be sent as image_url: %v", content)
	}
	if n := len(bodies[2]["messages"].([]any)); n != 2 {
		t.Fatalf("sessions must not share history, got %d messages", n)
	}
	doc := bodies[2]["messages"].([]any)[1].(map[string]any)["content"].(string)
	if !strings.Contains(doc, "a,b\n1,2") {
		t.Fatalf("text documents should be inlined: %q", doc)
	}
	stored := a.history["c/s1"][2].Content.(string)
	if strings.Contains(stored, "base64") ||
		!strings.Contains(stored, "[图片]") {
		t.Fatalf("history should not keep image bytes: %q", stored)
	}
	_ = a.ResetSession(ctx, "c", "s1")
	turn("s1", waagent.TextPart("again"))
	if n := len(bodies[3]["messages"].([]any)); n != 2 {
		t.Fatalf("reset should drop history, got %d", n)
	}
}

func TestAdapterEndMarker(t *testing.T) {
	srv := httptest.NewServer(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{
				map[string]any{
					"message": map[string]any{"content": "好的，再见！[[END]]"},
				},
			}})
		}),
	)
	defer srv.Close()
	a := New(Config{BaseURL: srv.URL, Model: "m", EndMarker: "[[END]]"})
	r, err := a.Reply(
		context.Background(),
		&waagent.Turn{
			ChatID:    "c",
			SessionID: "s",
			Parts:     []waagent.Part{waagent.TextPart("bye")},
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	if !r.EndSession || r.Parts[0].Text != "好的，再见！" {
		t.Fatalf("marker should end the session and be stripped: %+v", r)
	}
}
