// SPDX-License-Identifier: LicenseRef-MITNC-1.0

package waagent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"strings"
)

var kindOfType = map[MessageType]PartKind{
	TypeImage:    PartImage,
	TypeAudio:    PartAudio,
	TypeVideo:    PartVideo,
	TypeDocument: PartDocument,
	TypeSticker:  PartSticker,
}

// toParts converts WhatsApp messages into LLM input. Media the LLM cannot
// take (per Capabilities) is not downloaded and becomes a text note.
func (c *chat) toParts(ctx context.Context, batch []InboundMessage) []Part {
	var caps Capabilities
	if cr, ok := c.llm.(CapabilityReporter); ok {
		caps = cr.Capabilities()
	}
	t := c.b.texts
	var parts []Part
	for _, m := range batch {
		switch {
		case m.Type == TypeText:
			if m.Text != nil && m.Text.Body != "" {
				parts = append(
					parts,
					Part{Kind: PartText, Text: m.Text.Body, SourceID: m.ID},
				)
			}

		case m.Type == TypeReaction:
			if m.Reaction == nil || m.Reaction.Emoji == "" {
				continue // an empty emoji removes a reaction
			}
			snippet := ""
			mid := m.Reaction.MessageID
			if b, ok, _ := c.b.store.LookupMessage(ctx, c.id, mid); ok {
				snippet = b.Snippet
			}
			parts = append(parts, Part{Kind: PartText, SourceID: m.ID,
				Text: fmt.Sprintf(t.ReactionNote, m.Reaction.Emoji, snippet)})

		case m.Type.IsMedia() && m.Media() != nil:
			parts = append(parts, c.mediaPart(ctx, m, caps))

		default:
			parts = append(parts, Part{Kind: PartText, SourceID: m.ID,
				Text: fmt.Sprintf(t.UnsupportedType, m.Type)})
		}
	}
	return parts
}

func (c *chat) mediaPart(
	ctx context.Context,
	m InboundMessage,
	caps Capabilities,
) Part {
	t := c.b.texts
	md := m.Media()
	kind := kindOfType[m.Type]
	name := t.kindName(kind, md.Voice)
	note := func(format string, args ...any) Part {
		s := fmt.Sprintf(format, args...)
		if md.Caption != "" {
			s += fmt.Sprintf(t.CaptionNote, md.Caption)
		}
		return Part{Kind: PartText, Text: s, SourceID: m.ID}
	}
	if !caps.accepts(kind) {
		return note(t.MediaNote, name, md.MimeType)
	}
	data, info, err := c.client.DownloadMedia(
		ctx,
		md.ID,
		c.b.opts.MaxInboundMediaBytes,
	)
	if errors.Is(err, ErrMediaTooLarge) {
		return note(t.MediaTooLarge, name)
	}
	if err != nil {
		c.log.Warn("media download failed", "type", m.Type, "err", err)
		return note(t.MediaFailed, name)
	}
	if c.b.opts.DeleteInboundMedia {
		if err := c.client.DeleteMedia(ctx, md.ID); err != nil {
			c.log.Debug("delete inbound media failed", "err", err)
		}
	}
	mt := md.MimeType
	if mt == "" && info != nil {
		mt = info.MimeType
	}
	if mt == "" {
		mt = http.DetectContentType(data)
	}
	return Part{Kind: kind, Text: md.Caption, Data: data, MIMEType: mt,
		Filename: md.Filename, Voice: md.Voice, SourceID: m.ID}
}

// deliver sends a reply: text is converted and split, media is uploaded.
// The first message quotes replyTo; every sent message is bound to the
// session so a later quoted reply routes back to it.
func (c *chat) deliver(
	ctx context.Context,
	to string,
	sess Session,
	reply *Reply,
	replyTo, notice string,
) error {
	label := c.label(ctx, sess)
	if notice != "" {
		label = strings.TrimSpace(label + "\n" + notice)
	}
	var errs []error
	quote := replyTo
	sent := func(id, snippet string) {
		quote = "" // only the first message quotes
		label = ""
		if id == "" {
			return
		}
		b := MessageBinding{
			MessageID: id,
			SessionID: sess.ID,
			Snippet:   snippetOf(snippet),
		}
		if err := c.b.store.BindMessage(ctx, c.id, b); err != nil {
			c.log.Warn("bind message failed", "err", err)
		}
	}
	sendText := func(s string) {
		if !c.b.opts.DisableMarkdown {
			s = MarkdownToWhatsApp(s)
		}
		if label != "" {
			s = label + "\n" + s
		}
		if strings.TrimSpace(s) == "" {
			return
		}
		for _, chunk := range SplitText(s, SplitTextRunes) {
			if ctx.Err() != nil {
				return
			}
			id, err := c.client.SendText(ctx, to, chunk, quote)
			if err != nil {
				errs = append(errs, err)
				if !IsAmbiguous(err) {
					continue
				}
			}
			sent(id, chunk)
		}
	}

	for _, p := range reply.Parts {
		if ctx.Err() != nil { // stopped mid-delivery
			errs = append(errs, context.Cause(ctx))
			break
		}
		if p.Kind == PartText {
			sendText(p.Text)
			continue
		}
		if len(p.Data) == 0 {
			if p.Text != "" {
				sendText(p.Text)
			}
			continue
		}
		caption, rest := p.Text, ""
		if !c.b.opts.DisableMarkdown {
			caption = MarkdownToWhatsApp(caption)
		}
		kind, mt, filename := outboundKind(p)
		if int64(len(p.Data)) > MaxMediaBytes {
			sendText(fmt.Sprintf(c.b.texts.FileTooLarge, filename))
			continue
		}
		if kind == TypeAudio || kind == TypeSticker {
			caption, rest = "", caption
		} else {
			if label != "" {
				caption = strings.TrimSpace(label + "\n" + caption)
			}
			caption, rest = truncateRunes(caption, MaxCaptionRunes)
		}
		mediaID, err := c.client.UploadMedia(
			ctx,
			bytes.NewReader(p.Data),
			filename,
			mt,
		)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		fn := ""
		if kind == TypeDocument {
			fn = filename
		}
		id, err := c.client.SendMedia(
			ctx,
			to,
			kind,
			mediaID,
			caption,
			fn,
			quote,
		)
		if err != nil {
			errs = append(errs, err)
			if !IsAmbiguous(err) {
				continue
			}
		}
		sent(id, firstNonEmpty(caption, "["+string(kind)+"] "+filename))
		if strings.TrimSpace(rest) != "" {
			sendText(rest)
		}
	}
	return errors.Join(errs...)
}

// outboundKind picks the WhatsApp type, MIME type and file name for a reply
// part. Images over the image cap and non-JPEG/PNG images go as documents;
// stickers must be WebP.
func outboundKind(p Part) (MessageType, string, string) {
	mt := p.MIMEType
	if mt == "" {
		mt = http.DetectContentType(p.Data)
	}
	if i := strings.IndexByte(mt, ';'); i >= 0 &&
		!strings.HasPrefix(mt, "audio/ogg") {
		mt = strings.TrimSpace(mt[:i])
	}
	var kind MessageType
	switch p.Kind {
	case PartImage:
		kind = TypeImage
		if len(p.Data) > MaxImageBytes ||
			(mt != "image/jpeg" && mt != "image/png") {
			kind = TypeDocument
		}
	case PartSticker:
		kind = TypeSticker
		if mt != "image/webp" {
			kind = TypeImage
			if mt != "image/jpeg" && mt != "image/png" {
				kind = TypeDocument
			}
		}
	case PartAudio:
		kind = TypeAudio
	case PartVideo:
		kind = TypeVideo
	default:
		kind = TypeDocument
	}
	name := p.Filename
	if name == "" {
		ext := ""
		if exts, _ := mime.ExtensionsByType(mt); len(exts) > 0 {
			ext = exts[0]
		}
		name = string(p.Kind) + ext
	}
	return kind, mt, name
}

func snippetOf(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > 80 {
		return string(r[:80]) + "…"
	}
	return s
}

func firstNonEmpty(v ...string) string {
	for _, s := range v {
		if strings.TrimSpace(s) != "" {
			return s
		}
	}
	return ""
}
