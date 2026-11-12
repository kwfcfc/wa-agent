// SPDX-License-Identifier: LGPL-3.0-or-later

package waagent

import (
	"bytes"
	"encoding/json"
	"strconv"
	"strings"
	"time"
)

// DefaultBaseURL is the WhatsApp Agent Platform API root (developer manual v1).
const DefaultBaseURL = "https://api.whatsapp.com/agent/v1"

const messagingProduct = "whatsapp"

// Documented caps. Text is limited to 4096 characters; replies are split
// below that so a chunk never trips the limit after formatting.
const (
	MaxTextRunes    = 4096
	SplitTextRunes  = 4000
	MaxCaptionRunes = 1024
	MaxPollTimeout  = 25  // seconds, server-side cap for GET /updates
	MaxPollLimit    = 100 // messages per GET /updates

	// Upload caps as reported by community SDKs that follow the manual.
	MaxImageBytes = 5 << 20
	MaxMediaBytes = 16 << 20
)

// MessageType is the "type" field of an inbound or outbound message.
type MessageType string

const (
	TypeText     MessageType = "text"
	TypeImage    MessageType = "image"
	TypeAudio    MessageType = "audio"
	TypeVideo    MessageType = "video"
	TypeDocument MessageType = "document"
	TypeSticker  MessageType = "sticker"
	TypeReaction MessageType = "reaction"
)

// IsMedia reports whether the type carries a media id.
func (t MessageType) IsMedia() bool {
	switch t {
	case TypeImage, TypeAudio, TypeVideo, TypeDocument, TypeSticker:
		return true
	}
	return false
}

// InboundMessage is one element of value.messages in GET /updates.
// Unknown types are kept: Type is set and Raw holds the original JSON.
type InboundMessage struct {
	ID        string          `json:"id"`
	From      string          `json:"from"` // "user:<id>"; pass it back unchanged as "to"
	Timestamp FlexTime        `json:"timestamp"`
	Type      MessageType     `json:"type"`
	Text      *TextContent    `json:"text,omitempty"`
	Image     *MediaContent   `json:"image,omitempty"`
	Audio     *MediaContent   `json:"audio,omitempty"`
	Video     *MediaContent   `json:"video,omitempty"`
	Document  *MediaContent   `json:"document,omitempty"`
	Sticker   *MediaContent   `json:"sticker,omitempty"`
	Reaction  *Reaction       `json:"reaction,omitempty"`
	Context   *MessageContext `json:"context,omitempty"`
	Raw       json.RawMessage `json:"raw,omitempty"`
}

// UnmarshalJSON keeps the raw payload so fields this package does not model
// (future message types) are still reachable.
func (m *InboundMessage) UnmarshalJSON(b []byte) error {
	type alias InboundMessage
	var a alias
	if err := json.Unmarshal(b, &a); err != nil {
		return err
	}
	*m = InboundMessage(a)
	if len(m.Raw) == 0 {
		m.Raw = append(json.RawMessage(nil), b...)
	}
	return nil
}

// Media returns the media object for media messages, or nil.
func (m *InboundMessage) Media() *MediaContent {
	switch m.Type {
	case TypeImage:
		return m.Image
	case TypeAudio:
		return m.Audio
	case TypeVideo:
		return m.Video
	case TypeDocument:
		return m.Document
	case TypeSticker:
		return m.Sticker
	}
	return nil
}

// Body returns the text body or the media caption.
func (m *InboundMessage) Body() string {
	if m.Text != nil {
		return m.Text.Body
	}
	if md := m.Media(); md != nil {
		return md.Caption
	}
	return ""
}

// QuotedID is the id of the message this one replies to, if any.
func (m *InboundMessage) QuotedID() string {
	if m.Context == nil {
		return ""
	}
	if m.Context.ID != "" {
		return m.Context.ID
	}
	return m.Context.MessageID
}

type TextContent struct {
	Body       string `json:"body"`
	PreviewURL bool   `json:"preview_url,omitempty"`
}

// MediaContent describes inbound media. SHA256 here is Base64, while
// GET /media/{id} reports hex; compare digests, not strings.
type MediaContent struct {
	ID       string `json:"id"`
	MimeType string `json:"mime_type,omitempty"`
	SHA256   string `json:"sha256,omitempty"`
	Caption  string `json:"caption,omitempty"`
	Filename string `json:"filename,omitempty"`
	Voice    bool   `json:"voice,omitempty"`
}

type Reaction struct {
	MessageID string `json:"message_id"`
	Emoji     string `json:"emoji"`
}

// MessageContext marks a quoted reply. The manual's outbound form uses
// message_id; inbound payloads may use id, so both are accepted.
type MessageContext struct {
	ID        string `json:"id,omitempty"`
	MessageID string `json:"message_id,omitempty"`
	From      string `json:"from,omitempty"`
}

// Status is one element of value.statuses (delivery state of a message we sent).
type Status struct {
	ID          string          `json:"id"`
	Status      string          `json:"status"`
	Timestamp   FlexTime        `json:"timestamp"`
	RecipientID string          `json:"recipient_id,omitempty"`
	Errors      json.RawMessage `json:"errors,omitempty"`
}

// Contact is one element of value.contacts; only the display name is used.
type Contact struct {
	Profile struct {
		Name string `json:"name"`
	} `json:"profile"`
	UserID string `json:"user_id,omitempty"`
	WaID   string `json:"wa_id,omitempty"`
}

// Updates is one parsed GET /updates page. NextOffset is nil for a 204.
type Updates struct {
	NextOffset *int64
	Messages   []InboundMessage
	Statuses   []Status
	Contacts   []Contact
}

type updatesEnvelope struct {
	Object string `json:"object"`
	Entry  []struct {
		Changes []struct {
			Field string `json:"field"`
			Value struct {
				Messages []InboundMessage `json:"messages"`
				Statuses []Status         `json:"statuses"`
				Contacts []Contact        `json:"contacts"`
			} `json:"value"`
		} `json:"changes"`
	} `json:"entry"`
	NextOffset *int64 `json:"next_offset"`
}

// MediaInfo is the body of GET /media/{id}. SHA256 is hex.
type MediaInfo struct {
	ID       string  `json:"id"`
	URL      string  `json:"url"`
	MimeType string  `json:"mime_type"`
	SHA256   string  `json:"sha256"`
	FileSize FlexInt `json:"file_size"`
}

// OutboundMessage is the body of POST /messages, minus messaging_product.
type OutboundMessage struct {
	To      string
	Type    MessageType
	Text    *TextContent
	Media   *OutboundMedia // for image/audio/video/document/sticker
	ReplyTo string         // inbound message id to quote
}

// OutboundMedia references an uploaded media id.
type OutboundMedia struct {
	ID       string `json:"id"`
	Caption  string `json:"caption,omitempty"`  // image, video, document
	Filename string `json:"filename,omitempty"` // document
}

func (o *OutboundMessage) MarshalJSON() ([]byte, error) {
	body := map[string]any{
		"messaging_product": messagingProduct,
		"to":                o.To,
		"type":              o.Type,
	}
	if o.Type == TypeText {
		body["text"] = o.Text
	} else {
		body[string(o.Type)] = o.Media
	}
	if o.ReplyTo != "" {
		body["context"] = map[string]string{"message_id": o.ReplyTo}
	}
	return json.Marshal(body)
}

// FlexTime decodes a Unix timestamp sent as a number or a numeric string.
type FlexTime struct{ time.Time }

func (t *FlexTime) UnmarshalJSON(b []byte) error {
	s := strings.Trim(string(bytes.TrimSpace(b)), `"`)
	if s == "" || s == "null" {
		return nil
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		parsed, perr := time.Parse(time.RFC3339, s)
		if perr != nil {
			return nil // never fail a whole poll over a timestamp
		}
		t.Time = parsed
		return nil
	}
	t.Time = time.Unix(n, 0)
	return nil
}

func (t FlexTime) MarshalJSON() ([]byte, error) {
	if t.IsZero() {
		return []byte("null"), nil
	}
	return []byte(strconv.FormatInt(t.Unix(), 10)), nil
}

// FlexInt decodes an integer sent as a number or a numeric string.
type FlexInt int64

func (n *FlexInt) UnmarshalJSON(b []byte) error {
	s := strings.Trim(string(bytes.TrimSpace(b)), `"`)
	if s == "" || s == "null" {
		return nil
	}
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return nil
	}
	*n = FlexInt(v)
	return nil
}
