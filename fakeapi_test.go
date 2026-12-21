// SPDX-License-Identifier: LicenseRef-MITNC-1.0

package waagent

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeAPI imitates /agent/v1 closely enough for end-to-end tests:
// offset-based long polling, creator-only receipts and sends, media.
type fakeAPI struct {
	t       *testing.T
	srv     *httptest.Server
	key     string
	creator string

	mu        sync.Mutex
	inbox     []map[string]any // offset n = inbox[n-1]
	sent      []map[string]any
	receipts  []map[string]any
	media     map[string]fakeMedia
	downloads int
	nextID    int

	// hooks
	sendStatus []int // pop one status per POST /messages before succeeding
}

type fakeMedia struct {
	data []byte
	mime string
}

func newFakeAPI(t *testing.T) *fakeAPI {
	f := &fakeAPI{
		t:       t,
		key:     "test-key",
		creator: "user:15550001111",
		media:   map[string]fakeMedia{},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/updates", f.updates)
	mux.HandleFunc("/messages", f.messages)
	mux.HandleFunc("/statuses", f.statuses)
	mux.HandleFunc("/media", f.upload)
	mux.HandleFunc("/media/", f.mediaInfo)
	mux.HandleFunc("/download/", f.download)
	f.srv = httptest.NewServer(f.auth(mux))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeAPI) auth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+f.key {
			writeErr(w, 401, 190, "bad auth")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func writeErr(w http.ResponseWriter, status, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{
		"message":    msg,
		"type":       "OAuthException",
		"code":       code,
		"fbtrace_id": "trace",
	}})
}

func (f *fakeAPI) push(msgs ...map[string]any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.inbox = append(f.inbox, msgs...)
}

func (f *fakeAPI) id(prefix string) string {
	f.nextID++
	return fmt.Sprintf("%s.%d", prefix, f.nextID)
}

func (f *fakeAPI) updates(w http.ResponseWriter, r *http.Request) {
	timeout, _ := strconv.Atoi(r.URL.Query().Get("timeout"))
	f.mu.Lock()
	start := len(f.inbox) + 1 // head
	if s := r.URL.Query().Get("offset"); s != "" {
		start, _ = strconv.Atoi(s)
		if start < 1 {
			start = 1
		}
	}
	f.mu.Unlock()
	deadline := time.Now().Add(time.Duration(timeout) * time.Second)
	for {
		f.mu.Lock()
		if len(f.inbox) >= start {
			page := f.inbox[start-1:]
			next := len(f.inbox) + 1
			f.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"object": "whatsapp_agent_platform",
				"entry": []any{map[string]any{"changes": []any{map[string]any{
					"field": "messages",
					"value": map[string]any{
						"messages": page,
						"contacts": []any{
							map[string]any{
								"profile": map[string]any{"name": "Pusen"},
							},
						},
					},
				}}}},
				"next_offset": next,
			})
			return
		}
		f.mu.Unlock()
		if time.Now().After(deadline) {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		select {
		case <-r.Context().Done():
			return
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func (f *fakeAPI) messages(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.sendStatus) > 0 {
		st := f.sendStatus[0]
		f.sendStatus = f.sendStatus[1:]
		w.Header().Set("Retry-After", "0.01")
		code := map[int]int{
			503: CodeNotAccepted,
			429: CodeRateLimited,
			500: CodeInternal,
		}[st]
		writeErr(w, st, code, "injected")
		return
	}
	if body["to"] != f.creator {
		writeErr(w, 403, CodeNotCreator, "not the creator")
		return
	}
	if body["type"] == "text" {
		txt := body["text"].(map[string]any)["body"].(string)
		if len([]rune(txt)) > MaxTextRunes {
			writeErr(w, 400, CodeBadField, "too long")
			return
		}
	}
	id := f.id("wamid.out")
	body["_id"] = id
	f.sent = append(f.sent, body)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"messaging_product": "whatsapp",
		"messages":          []any{map[string]any{"id": id}},
	})
}

func (f *fakeAPI) statuses(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.receipts = append(f.receipts, body)
	mid, _ := body["message_id"].(string)
	for _, m := range f.inbox {
		if m["id"] == mid && m["from"] != f.creator {
			writeErr(w, 403, CodeNotCreator, "not the creator")
			return
		}
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"success": true})
}

func (f *fakeAPI) upload(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseMultipartForm(32 << 20); err != nil {
		writeErr(w, 400, CodeInvalidParam, err.Error())
		return
	}
	file, hdr, err := r.FormFile("file")
	if err != nil || r.FormValue("messaging_product") != "whatsapp" {
		writeErr(w, 400, CodeBadField, "missing fields")
		return
	}
	data, _ := io.ReadAll(file)
	f.mu.Lock()
	id := f.id("media")
	f.media[id] = fakeMedia{data: data, mime: hdr.Header.Get("Content-Type")}
	f.mu.Unlock()
	_ = json.NewEncoder(w).Encode(map[string]any{"id": id})
}

func (f *fakeAPI) addMedia(data []byte, mime string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	id := f.id("in-media")
	f.media[id] = fakeMedia{data: data, mime: mime}
	return id
}

func (f *fakeAPI) mediaInfo(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, "/media/")
	f.mu.Lock()
	m, ok := f.media[id]
	if ok && r.Method == http.MethodDelete {
		delete(f.media, id)
	}
	f.mu.Unlock()
	if !ok {
		writeErr(w, 404, CodeInvalidParam, "unknown media")
		return
	}
	if r.Method == http.MethodDelete {
		_ = json.NewEncoder(w).Encode(map[string]any{"success": true})
		return
	}
	sum := sha256.Sum256(m.data)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"id":        id,
		"url":       f.srv.URL + "/download/" + id,
		"mime_type": m.mime,
		"sha256": hex.EncodeToString(
			sum[:],
		),
		"file_size": strconv.Itoa(len(m.data)),
	})
}

func (f *fakeAPI) download(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, "/download/")
	f.mu.Lock()
	m, ok := f.media[id]
	f.downloads++
	f.mu.Unlock()
	if !ok {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", m.mime)
	_, _ = w.Write(m.data)
}

func (f *fakeAPI) sentCopy() []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]map[string]any(nil), f.sent...)
}

func (f *fakeAPI) clientOpts() []ClientOption {
	return []ClientOption{WithBaseURL(f.srv.URL), WithRateLimits(RateLimits{})}
}

// ---------------------------------------------------------------- builders

var msgSeq int

func textMsg(from, body string) map[string]any {
	msgSeq++
	return map[string]any{
		"id":        fmt.Sprintf("wamid.in.%d", msgSeq),
		"from":      from,
		"timestamp": strconv.FormatInt(time.Now().Unix(), 10),
		"type":      "text",
		"text":      map[string]any{"body": body},
	}
}

func quoteMsg(from, body, quoted string) map[string]any {
	m := textMsg(from, body)
	m["context"] = map[string]any{"id": quoted}
	return m
}

func mediaMsg(from, typ, mediaID, mime, caption string) map[string]any {
	msgSeq++
	return map[string]any{
		"id":        fmt.Sprintf("wamid.in.%d", msgSeq),
		"from":      from,
		"timestamp": time.Now().Unix(),
		"type":      typ,
		typ: map[string]any{
			"id":        mediaID,
			"mime_type": mime,
			"caption":   caption,
		},
	}
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}
