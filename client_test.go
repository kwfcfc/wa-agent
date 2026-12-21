// SPDX-License-Identifier: LicenseRef-MITNC-1.0

package waagent

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func newTestClient(t *testing.T, f *fakeAPI) *Client {
	t.Helper()
	c, err := NewClient(f.key, f.clientOpts()...)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestSendRetriesNotAccepted(t *testing.T) {
	f := newFakeAPI(t)
	f.sendStatus = []int{503, 429}
	c := newTestClient(t, f)
	id, err := c.SendText(context.Background(), f.creator, "hi", "")
	if err != nil || id == "" {
		t.Fatalf("expected success after retries, got %q %v", id, err)
	}
	if len(f.sentCopy()) != 1 {
		t.Fatalf("exactly one message should be delivered")
	}
}

func TestSendDoesNotRetryAmbiguous(t *testing.T) {
	f := newFakeAPI(t)
	f.sendStatus = []int{500}
	c := newTestClient(t, f)
	_, err := c.SendText(context.Background(), f.creator, "hi", "")
	if !IsAmbiguous(err) {
		t.Fatalf("500 on send must be ambiguous, got %v", err)
	}
	if len(f.sentCopy()) != 0 || len(f.sendStatus) != 0 {
		t.Fatalf("ambiguous sends must not be retried")
	}
}

func TestSendValidation(t *testing.T) {
	f := newFakeAPI(t)
	c := newTestClient(t, f)
	ctx := context.Background()
	if _, err := c.SendText(ctx, "agent:1", "x", ""); err == nil {
		t.Fatal("agent ids are not valid recipients")
	}
	if _, err := c.SendText(
		ctx,
		f.creator,
		strings.Repeat("a", MaxTextRunes+1),
		"",
	); err == nil {
		t.Fatal("over-long text must be rejected locally")
	}
	if _, err := c.SendMedia(
		ctx,
		f.creator,
		TypeAudio,
		"m1",
		"cap",
		"",
		"",
	); err == nil {
		t.Fatal("audio has no caption")
	}
	// bare id is normalised to user:<id>
	if _, err := c.SendText(
		ctx,
		strings.TrimPrefix(f.creator, "user:"),
		"ok",
		"",
	); err != nil {
		t.Fatal(err)
	}
	if _, err := c.SendText(ctx, "user:42", "x", ""); !IsNotCreator(err) {
		t.Fatalf("expected not-creator error, got %v", err)
	}
}

func TestErrorClassification(t *testing.T) {
	cases := []struct {
		status, code int
		check        func(error) bool
		name         string
	}{
		{409, CodePollReplaced, IsPollConflict, "poll conflict"},
		{400, CodeInvalidParam, IsAuth, "invalid token on /updates"},
		{401, CodeAuthHeader, IsAuth, "missing header"},
		{429, CodeRateLimited, IsRateLimited, "rate limit"},
	}
	for _, tc := range cases {
		srv := httptest.NewServer(
			http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				writeErr(w, tc.status, tc.code, "x")
			}),
		)
		c, _ := NewClient(
			"k",
			WithBaseURL(srv.URL),
			WithRateLimits(RateLimits{}),
		)
		_, err := c.GetUpdates(context.Background(), nil, 10, 0)
		if !tc.check(err) {
			t.Errorf("%s: classification failed for %v", tc.name, err)
		}
		srv.Close()
	}
}

func TestUpdatesParsingAndMediaRoundTrip(t *testing.T) {
	f := newFakeAPI(t)
	c := newTestClient(t, f)
	ctx := context.Background()
	f.push(textMsg(f.creator, "a"), quoteMsg(f.creator, "b", "wamid.x"))
	zero := int64(0)
	u, err := c.GetUpdates(ctx, &zero, 50, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(u.Messages) != 2 || *u.NextOffset != 3 ||
		u.Messages[1].QuotedID() != "wamid.x" {
		t.Fatalf("unexpected page: %+v", u)
	}
	if u.Messages[0].Timestamp.IsZero() || len(u.Messages[0].Raw) == 0 {
		t.Fatalf("timestamp and raw payload should be kept")
	}
	empty, err := c.GetUpdates(ctx, u.NextOffset, 50, 0)
	if err != nil || empty.NextOffset != nil {
		t.Fatalf("expected an empty (204) page, got %+v %v", empty, err)
	}

	id, err := c.UploadMedia(
		ctx,
		strings.NewReader("hello file"),
		"a.txt",
		"text/plain",
	)
	if err != nil {
		t.Fatal(err)
	}
	data, info, err := c.DownloadMedia(ctx, id, 0)
	if err != nil || string(data) != "hello file" || info.FileSize != 10 {
		t.Fatalf("download: %q %+v %v", data, info, err)
	}
	if _, _, err := c.DownloadMedia(ctx, id, 4); err != ErrMediaTooLarge {
		t.Fatalf("size cap not enforced: %v", err)
	}
	if err := c.DeleteMedia(ctx, id); err != nil {
		t.Fatal(err)
	}
}

func TestDownloadRefusesUntrustedHost(t *testing.T) {
	srv := httptest.NewServer(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"url":       "https://evil.example.com/x",
				"file_size": 1,
			})
		}),
	)
	defer srv.Close()
	c, _ := NewClient("k", WithBaseURL(srv.URL))
	if _, _, err := c.DownloadMedia(
		context.Background(),
		"m",
		0,
	); err == nil ||
		!strings.Contains(err.Error(), "untrusted") {
		t.Fatalf("expected untrusted-host refusal, got %v", err)
	}
}

func TestRateWindow(t *testing.T) {
	now := time.Unix(0, 0)
	w := newRateWindow(2)
	w.now = func() time.Time { return now }
	if !w.TryAcquire() || !w.TryAcquire() || w.TryAcquire() {
		t.Fatal("window should allow exactly two")
	}
	now = now.Add(59 * time.Second)
	if w.TryAcquire() {
		t.Fatal("still inside the window")
	}
	now = now.Add(2 * time.Second)
	if !w.TryAcquire() {
		t.Fatal("slot should free after 60s")
	}
	w.Penalize(10 * time.Second)
	if w.Remaining() != 0 {
		t.Fatal("penalize fills the window")
	}
	now = now.Add(11 * time.Second)
	if w.Remaining() != 2 {
		t.Fatal("penalty should expire")
	}
}
