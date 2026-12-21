// SPDX-License-Identifier: LicenseRef-MITNC-1.0

package waagent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptrace"
	"net/textproto"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// Client is a thin, concurrency-safe wrapper around the six /agent/v1
// endpoints for one agent (one API key = one WhatsApp chat).
type Client struct {
	baseURL     string
	apiKey      string
	http        *http.Client
	sendRetries int
	mediaHosts  []string

	msgLimit, statusLimit, pollLimit *rateWindow
}

// ClientOption configures a Client.
type ClientOption func(*Client)

// WithBaseURL points the client at another API root (tests, proxies).
// The base URL's host is also trusted for media downloads.
func WithBaseURL(u string) ClientOption {
	return func(c *Client) { c.baseURL = strings.TrimRight(u, "/") }
}

// WithHTTPClient replaces the HTTP client. Its Timeout must be zero or
// longer than the poll timeout, because GET /updates is a long poll.
func WithHTTPClient(h *http.Client) ClientOption {
	return func(c *Client) { c.http = h }
}

// WithRateLimits overrides the local per-minute budgets.
func WithRateLimits(l RateLimits) ClientOption {
	return func(c *Client) {
		c.msgLimit = newRateWindow(l.Messages)
		c.statusLimit = newRateWindow(l.Statuses)
		c.pollLimit = newRateWindow(l.Updates)
	}
}

// WithSendRetries sets how often a definitely-not-sent message (429/503)
// is retried. Ambiguous failures are never retried.
func WithSendRetries(n int) ClientOption {
	return func(c *Client) { c.sendRetries = n }
}

// WithMediaHosts adds hosts that may receive the API key when downloading
// media. Media URLs on any other host are refused.
func WithMediaHosts(hosts ...string) ClientOption {
	return func(c *Client) { c.mediaHosts = append(c.mediaHosts, hosts...) }
}

// NewClient creates a client for one agent API key.
func NewClient(apiKey string, opts ...ClientOption) (*Client, error) {
	apiKey = strings.TrimSpace(apiKey)
	if apiKey == "" {
		return nil, errors.New("waagent: empty API key")
	}
	c := &Client{
		baseURL:     DefaultBaseURL,
		apiKey:      apiKey,
		http:        &http.Client{},
		sendRetries: 3,
		mediaHosts: []string{
			"whatsapp.com",
			"whatsapp.net",
			"fbsbx.com",
			"facebook.com",
			"fbcdn.net",
		},
	}
	WithRateLimits(DefaultRateLimits)(c)
	for _, o := range opts {
		o(c)
	}
	if u, err := url.Parse(c.baseURL); err == nil && u.Hostname() != "" {
		c.mediaHosts = append(c.mediaHosts, u.Hostname())
	}
	return c, nil
}

// Fingerprint is a short, stable, non-secret id for the API key.
func (c *Client) Fingerprint() string { return KeyFingerprint(c.apiKey) }

// KeyFingerprint hashes an API key into a short id safe for logs and storage.
func KeyFingerprint(apiKey string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(apiKey)))
	return hex.EncodeToString(sum[:])[:16]
}

// ---------------------------------------------------------------- transport

type callOpts struct {
	op     string
	write  bool // a POST/DELETE whose side effect matters
	reqURL string
}

func (c *Client) do(
	ctx context.Context,
	req *http.Request,
	o callOpts,
) (*http.Response, error) {
	req.Header.Set("Authorization", "Bearer "+c.apiKey)
	var wrote atomic.Bool
	trace := &httptrace.ClientTrace{
		WroteRequest: func(httptrace.WroteRequestInfo) { wrote.Store(true) },
	}
	req = req.WithContext(httptrace.WithClientTrace(ctx, trace))

	resp, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil && !wrote.Load() {
			return nil, ctx.Err()
		}
		if o.write && wrote.Load() {
			return nil, &AmbiguousError{Op: o.op, Err: err}
		}
		return nil, fmt.Errorf("waagent: %s: %w", o.op, err)
	}
	if resp.StatusCode >= 400 {
		defer resp.Body.Close()
		e := decodeAPIError(resp, o.op)
		if o.write && resp.StatusCode >= 500 && resp.StatusCode != 503 {
			return nil, &AmbiguousError{Op: o.op, Err: e}
		}
		return nil, e
	}
	return resp, nil
}

func decodeAPIError(resp *http.Response, op string) *APIError {
	e := &APIError{Op: op, HTTPStatus: resp.StatusCode}
	if ra := resp.Header.Get("Retry-After"); ra != "" {
		if s, err := strconv.ParseFloat(ra, 64); err == nil && s >= 0 {
			e.RetryAfter = time.Duration(s * float64(time.Second))
		}
	}
	var env struct {
		Error struct {
			Message   string `json:"message"`
			Code      int    `json:"code"`
			FBTraceID string `json:"fbtrace_id"`
			ErrorData struct {
				Details string `json:"details"`
			} `json:"error_data"`
		} `json:"error"`
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if json.Unmarshal(body, &env) == nil {
		e.Code = env.Error.Code
		e.Message = env.Error.Message
		e.FBTraceID = env.Error.FBTraceID
		e.Details = env.Error.ErrorData.Details
	}
	return e
}

func (c *Client) postJSON(
	ctx context.Context,
	path string,
	body any,
	o callOpts,
) (*http.Response, error) {
	buf, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequest(
		http.MethodPost,
		c.baseURL+path,
		bytes.NewReader(buf),
	)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	return c.do(ctx, req, o)
}

// ------------------------------------------------------------------ updates

// GetUpdates long-polls for new messages. offset nil starts at the head
// (skips backlog); offset 0 replays what Meta retained (up to 30 days).
// After the first non-empty page always pass NextOffset back, including
// across empty polls, or a message arriving between two polls can be skipped.
func (c *Client) GetUpdates(
	ctx context.Context,
	offset *int64,
	limit, timeoutSec int,
) (*Updates, error) {
	if timeoutSec < 0 {
		timeoutSec = 0
	}
	if timeoutSec > MaxPollTimeout {
		timeoutSec = MaxPollTimeout
	}
	if limit <= 0 || limit > MaxPollLimit {
		limit = 50
	}
	q := url.Values{
		"limit":   {strconv.Itoa(limit)},
		"timeout": {strconv.Itoa(timeoutSec)},
	}
	if offset != nil {
		q.Set("offset", strconv.FormatInt(*offset, 10))
	}
	if err := c.pollLimit.Wait(ctx); err != nil {
		return nil, err
	}
	pctx, cancel := context.WithTimeout(
		ctx,
		time.Duration(timeoutSec+15)*time.Second,
	)
	defer cancel()
	req, err := http.NewRequest(
		http.MethodGet,
		c.baseURL+"/updates?"+q.Encode(),
		nil,
	)
	if err != nil {
		return nil, err
	}
	resp, err := c.do(pctx, req, callOpts{op: "updates"})
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNoContent {
		return &Updates{}, nil
	}
	var env updatesEnvelope
	if err := json.NewDecoder(resp.Body).Decode(&env); err != nil {
		return nil, fmt.Errorf("waagent: updates: bad body: %w", err)
	}
	if env.NextOffset == nil {
		return nil, errors.New("waagent: updates: response without next_offset")
	}
	u := &Updates{NextOffset: env.NextOffset}
	for _, e := range env.Entry {
		for _, ch := range e.Changes {
			if ch.Field != "" && ch.Field != "messages" {
				continue
			}
			u.Messages = append(u.Messages, ch.Value.Messages...)
			u.Statuses = append(u.Statuses, ch.Value.Statuses...)
			u.Contacts = append(u.Contacts, ch.Value.Contacts...)
		}
	}
	return u, nil
}

// ----------------------------------------------------------------- messages

// SendMessage posts one message and returns its wamid. 429 and 503 are
// retried (the message was certainly not sent); a 500 or a connection
// lost after writing returns *AmbiguousError and is not retried.
func (c *Client) SendMessage(
	ctx context.Context,
	m *OutboundMessage,
) (string, error) {
	if err := validateOutbound(m); err != nil {
		return "", err
	}
	var lastErr error
	for attempt := 0; attempt <= c.sendRetries; attempt++ {
		if err := c.msgLimit.Wait(ctx); err != nil {
			return "", err
		}
		resp, err := c.postJSON(
			ctx,
			"/messages",
			m,
			callOpts{op: "send", write: true},
		)
		if err == nil {
			defer resp.Body.Close()
			var out struct {
				Messages []struct {
					ID string `json:"id"`
				} `json:"messages"`
			}
			derr := json.NewDecoder(resp.Body).Decode(&out)
			if derr != nil || len(out.Messages) == 0 ||
				out.Messages[0].ID == "" {
				return "", errors.New(
					"waagent: send: 2xx without messages[0].id",
				)
			}
			return out.Messages[0].ID, nil
		}
		lastErr = err
		if !isRetryableSend(err) {
			return "", err
		}
		wait := backoff(attempt)
		if e := apiErr(err); e != nil && e.RetryAfter > 0 {
			wait = e.RetryAfter
		}
		if IsRateLimited(err) {
			c.msgLimit.Penalize(wait)
		}
		if err := sleepCtx(ctx, wait); err != nil {
			return "", err
		}
	}
	return "", lastErr
}

func validateOutbound(m *OutboundMessage) error {
	if m.To == "" {
		return errors.New("waagent: send: empty recipient")
	}
	if strings.HasPrefix(m.To, "agent:") {
		return errors.New("waagent: send: an agent:<id> cannot be a recipient")
	}
	if !strings.Contains(m.To, ":") {
		m.To = "user:" + m.To
	}
	switch m.Type {
	case TypeText:
		if m.Text == nil || strings.TrimSpace(m.Text.Body) == "" {
			return errors.New("waagent: send: empty text")
		}
		if runeLen(m.Text.Body) > MaxTextRunes {
			return fmt.Errorf(
				"waagent: send: text over %d characters",
				MaxTextRunes,
			)
		}
	case TypeImage, TypeVideo, TypeDocument, TypeAudio, TypeSticker:
		if m.Media == nil || m.Media.ID == "" {
			return errors.New("waagent: send: media message without media id")
		}
		if (m.Type == TypeAudio || m.Type == TypeSticker) &&
			m.Media.Caption != "" {
			return fmt.Errorf(
				"waagent: send: %s messages cannot carry a caption",
				m.Type,
			)
		}
		if runeLen(m.Media.Caption) > MaxCaptionRunes {
			return fmt.Errorf(
				"waagent: send: caption over %d characters",
				MaxCaptionRunes,
			)
		}
	default:
		return fmt.Errorf("waagent: send: unsupported outbound type %q", m.Type)
	}
	return nil
}

// SendText sends text, quoting replyTo when it is not empty.
func (c *Client) SendText(
	ctx context.Context,
	to, body, replyTo string,
) (string, error) {
	return c.SendMessage(
		ctx,
		&OutboundMessage{
			To:      to,
			Type:    TypeText,
			Text:    &TextContent{Body: body},
			ReplyTo: replyTo,
		},
	)
}

// SendMedia sends an uploaded media id as the given type.
func (c *Client) SendMedia(
	ctx context.Context,
	to string,
	t MessageType,
	mediaID, caption, filename, replyTo string,
) (string, error) {
	return c.SendMessage(ctx, &OutboundMessage{
		To:      to,
		Type:    t,
		ReplyTo: replyTo,
		Media: &OutboundMedia{
			ID:       mediaID,
			Caption:  caption,
			Filename: filename,
		},
	})
}

// ----------------------------------------------------------------- statuses

// MarkRead sends a read receipt, optionally with the typing indicator
// (shown for about 25 seconds or until the next message). Meta accepts
// this only for the creator's own messages (403/131005 otherwise), which
// makes it a cheap way to verify the sender.
func (c *Client) MarkRead(
	ctx context.Context,
	messageID string,
	typing bool,
) error {
	body := map[string]any{
		"messaging_product": messagingProduct,
		"status":            "read",
		"message_id":        messageID,
	}
	if typing {
		body["typing_indicator"] = map[string]string{"type": "text"}
	}
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		if err := c.statusLimit.Wait(ctx); err != nil {
			return err
		}
		resp, err := c.postJSON(
			ctx,
			"/statuses",
			body,
			callOpts{op: "statuses"},
		)
		if err == nil {
			defer resp.Body.Close()
			var out struct {
				Success bool `json:"success"`
			}
			if json.NewDecoder(resp.Body).Decode(&out) != nil || !out.Success {
				return errors.New("waagent: statuses: 2xx without success=true")
			}
			return nil
		}
		lastErr = err
		e := apiErr(err)
		if e == nil || !(e.HTTPStatus == 429 || e.HTTPStatus >= 500) {
			return err // receipts are idempotent, but 4xx will not change
		}
		wait := backoff(attempt)
		if e.RetryAfter > 0 {
			wait = e.RetryAfter
		}
		if e.HTTPStatus == 429 {
			c.statusLimit.Penalize(wait)
		}
		if err := sleepCtx(ctx, wait); err != nil {
			return err
		}
	}
	return lastErr
}

// TryTyping refreshes the typing indicator only if the status budget has room,
// so cosmetic refreshes never delay real work.
func (c *Client) TryTyping(ctx context.Context, messageID string) {
	if c.statusLimit.Remaining() <= 2 {
		return
	}
	_ = c.MarkRead(ctx, messageID, true)
}

// -------------------------------------------------------------------- media

// UploadMedia uploads bytes and returns a media id for SendMedia.
func (c *Client) UploadMedia(
	ctx context.Context,
	r io.Reader,
	filename, mimeType string,
) (string, error) {
	if mimeType == "" {
		mimeType = "application/octet-stream"
	}
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	_ = w.WriteField("messaging_product", messagingProduct)
	_ = w.WriteField("type", mimeType)
	h := make(textproto.MIMEHeader)
	h.Set(
		"Content-Disposition",
		fmt.Sprintf(
			`form-data; name="file"; filename=%q`,
			sanitizeFilename(filename),
		),
	)
	h.Set("Content-Type", mimeType)
	part, err := w.CreatePart(h)
	if err != nil {
		return "", err
	}
	if _, err := io.Copy(part, r); err != nil {
		return "", err
	}
	if err := w.Close(); err != nil {
		return "", err
	}
	payload := buf.Bytes()
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		req, err := http.NewRequest(
			http.MethodPost,
			c.baseURL+"/media",
			bytes.NewReader(payload),
		)
		if err != nil {
			return "", err
		}
		req.Header.Set("Content-Type", w.FormDataContentType())
		resp, err := c.do(ctx, req, callOpts{op: "media"})
		if err == nil {
			defer resp.Body.Close()
			var out struct {
				ID string `json:"id"`
			}
			if json.NewDecoder(resp.Body).Decode(&out) != nil || out.ID == "" {
				return "", errors.New("waagent: media: upload without id")
			}
			return out.ID, nil
		}
		lastErr = err
		e := apiErr(err)
		if e == nil || !(e.HTTPStatus == 429 || e.HTTPStatus >= 500) {
			// An orphaned upload is harmless, so 5xx retries are fine.
			return "", err
		}
		if err := sleepCtx(ctx, backoff(attempt)); err != nil {
			return "", err
		}
	}
	return "", lastErr
}

// GetMediaInfo returns the download URL and metadata of a media id.
func (c *Client) GetMediaInfo(
	ctx context.Context,
	mediaID string,
) (*MediaInfo, error) {
	req, err := http.NewRequest(
		http.MethodGet,
		c.baseURL+"/media/"+url.PathEscape(mediaID),
		nil,
	)
	if err != nil {
		return nil, err
	}
	resp, err := c.do(ctx, req, callOpts{op: "media"})
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var info MediaInfo
	err = json.NewDecoder(resp.Body).Decode(&info)
	if err != nil || info.URL == "" {
		return nil, errors.New("waagent: media: info without url")
	}
	if info.ID == "" {
		info.ID = mediaID
	}
	return &info, nil
}

// ErrMediaTooLarge is returned when a download exceeds maxBytes.
var ErrMediaTooLarge = errors.New(
	"waagent: media larger than the configured limit",
)

// DownloadMedia fetches a media id's bytes, refusing files above maxBytes
// (0 = MaxMediaBytes) and URLs outside the trusted media hosts.
func (c *Client) DownloadMedia(
	ctx context.Context,
	mediaID string,
	maxBytes int64,
) ([]byte, *MediaInfo, error) {
	if maxBytes <= 0 {
		maxBytes = MaxMediaBytes
	}
	info, err := c.GetMediaInfo(ctx, mediaID)
	if err != nil {
		return nil, nil, err
	}
	if int64(info.FileSize) > maxBytes {
		return nil, info, ErrMediaTooLarge
	}
	u, err := url.Parse(info.URL)
	if err != nil ||
		(u.Scheme != "https" && !c.isTrustedHost(u.Hostname(), true)) ||
		!c.isTrustedHost(u.Hostname(), false) {
		return nil, info, fmt.Errorf(
			"waagent: media: refusing download from untrusted URL host %q",
			u.Hostname(),
		)
	}
	req, err := http.NewRequest(http.MethodGet, info.URL, nil)
	if err != nil {
		return nil, info, err
	}
	resp, err := c.do(ctx, req, callOpts{op: "media"})
	if err != nil {
		return nil, info, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return nil, info, err
	}
	if int64(len(data)) > maxBytes {
		return nil, info, ErrMediaTooLarge
	}
	if info.SHA256 != "" {
		sum := sha256.Sum256(data)
		if !strings.EqualFold(hex.EncodeToString(sum[:]), info.SHA256) {
			return nil, info, errors.New("waagent: media: sha256 mismatch")
		}
	}
	if info.MimeType == "" {
		info.MimeType = resp.Header.Get("Content-Type")
	}
	return data, info, nil
}

// DeleteMedia removes media (uploaded, or sent to you) from Meta's servers.
func (c *Client) DeleteMedia(ctx context.Context, mediaID string) error {
	req, err := http.NewRequest(
		http.MethodDelete,
		c.baseURL+"/media/"+url.PathEscape(mediaID),
		nil,
	)
	if err != nil {
		return err
	}
	resp, err := c.do(ctx, req, callOpts{op: "media", write: true})
	if err != nil {
		return err
	}
	resp.Body.Close()
	return nil
}

// isTrustedHost: exact host or a subdomain of a trusted host. With
// localOnly it only accepts the configured base URL host (plain-HTTP tests).
func (c *Client) isTrustedHost(host string, localOnly bool) bool {
	host = strings.ToLower(host)
	if localOnly {
		u, err := url.Parse(c.baseURL)
		return err == nil && strings.EqualFold(u.Hostname(), host) &&
			u.Scheme == "http"
	}
	for _, h := range c.mediaHosts {
		h = strings.ToLower(h)
		if host == h || strings.HasSuffix(host, "."+h) {
			return true
		}
	}
	return false
}

// ------------------------------------------------------------------ helpers

func backoff(attempt int) time.Duration {
	d := time.Second << attempt
	if d > 30*time.Second {
		d = 30 * time.Second
	}
	return d
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func runeLen(s string) int { return len([]rune(s)) }

func sanitizeFilename(name string) string {
	name = strings.Map(func(r rune) rune {
		if r < 0x20 || r == '"' || r == '\\' || r == '/' {
			return '_'
		}
		return r
	}, name)
	if name == "" {
		return "file"
	}
	return name
}
