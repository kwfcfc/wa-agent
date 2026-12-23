// SPDX-License-Identifier: LicenseRef-MITNC-1.0

package waagent

import (
	"context"
	"time"
)

// PartKind is the kind of content in a turn or a reply.
type PartKind string

const (
	PartText     PartKind = "text"
	PartImage    PartKind = "image"
	PartAudio    PartKind = "audio"
	PartVideo    PartKind = "video"
	PartDocument PartKind = "document"
	PartSticker  PartKind = "sticker"
)

// Part is one piece of content. For media, Data holds the bytes and Text
// the caption. Inbound parts also carry the WhatsApp message id.
type Part struct {
	Kind     PartKind
	Text     string
	Data     []byte
	MIMEType string
	Filename string
	Voice    bool   // audio recorded as a voice note
	SourceID string // inbound WhatsApp message id
}

// TextPart is a convenience constructor.
func TextPart(s string) Part { return Part{Kind: PartText, Text: s} }

// Turn is what the bridge hands to the LLM: one or more WhatsApp messages
// (sent within the batch window) for one session of one chat.
type Turn struct {
	// ChatID is the stable id of the agent chat (key fingerprint or
	// configured ID).
	ChatID      string
	ChatName    string
	SessionID   string // the LLM conversation this turn belongs to
	SessionName string
	UserID      string // "user:<id>" of the creator
	UserName    string // WhatsApp profile name, when Meta sends it
	Parts       []Part
	// FirstTurn is true for the first turn of a fresh context: a new
	// session, or after /clear, Reply.EndSession or an idle reset. Adapters
	// with server-side conversations create one here.
	FirstTurn bool
	// QuotedText is a short snippet of the agent message the user
	// replied to, when the reply was routed by quoting.
	QuotedText string
	MessageIDs []string
	Time       time.Time
}

// Text joins all text parts and captions.
func (t *Turn) Text() string {
	var s string
	for _, p := range t.Parts {
		if p.Text == "" {
			continue
		}
		if s != "" {
			s += "\n"
		}
		s += p.Text
	}
	return s
}

// Reply is the LLM's answer. Text parts are converted from Markdown and
// split; media parts are uploaded and sent in order.
type Reply struct {
	Parts []Part
	// NoReply suppresses any message (e.g. after a tool already replied).
	NoReply bool
	// EndSession ends the conversation after this reply is delivered: the
	// LLM is notified (EndByModel) and the next message starts a fresh context.
	EndSession bool
}

// TextReply is a convenience constructor.
func TextReply(s string) *Reply { return &Reply{Parts: []Part{TextPart(s)}} }

// LLM turns a WhatsApp turn into a reply. Implementations own conversation
// history and should key it by (ChatID, SessionID): the bridge guarantees
// turns of one chat are delivered one at a time, in order.
type LLM interface {
	Reply(ctx context.Context, turn *Turn) (*Reply, error)
}

// LLMFunc adapts a function to LLM.
type LLMFunc func(ctx context.Context, turn *Turn) (*Reply, error)

func (f LLMFunc) Reply(
	ctx context.Context,
	t *Turn,
) (*Reply, error) {
	return f(ctx, t)
}

// Capabilities says which inbound media an LLM can take as bytes. Media of
// other kinds is replaced by a short text note so the model still knows
// something was sent. An LLM that does not implement CapabilityReporter is
// treated as text-only.
type Capabilities struct {
	Image    bool
	Audio    bool
	Video    bool
	Document bool
	Sticker  bool
}

func (c Capabilities) accepts(k PartKind) bool {
	switch k {
	case PartText:
		return true
	case PartImage:
		return c.Image
	case PartAudio:
		return c.Audio
	case PartVideo:
		return c.Video
	case PartDocument:
		return c.Document
	case PartSticker:
		return c.Sticker
	}
	return false
}

// CapabilityReporter is optionally implemented by an LLM.
type CapabilityReporter interface {
	Capabilities() Capabilities
}

// SessionResetter is optionally implemented by an LLM that keeps history.
// It is called whenever a session's context ends (see lifecycle.go);
// implement SessionEnder instead to also receive the reason.
type SessionResetter interface {
	ResetSession(ctx context.Context, chatID, sessionID string) error
}
