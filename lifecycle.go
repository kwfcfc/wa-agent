// SPDX-License-Identifier: LGPL-3.0-or-later

package waagent

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// Conversation lifecycle.
//
// A turn ends when the reply is delivered and the WhatsApp messages are
// acknowledged. A conversation (session context) ends in one of four ways,
// all handled by endSession:
//
//	/clear                 the user starts over in the same session slot
//	/delete                the session is removed
//	Reply.EndSession       the model decides the conversation is finished
//	Options.IdleTimeout    the next message after a long pause starts fresh
//
// Ending a conversation tells the LLM (SessionEnder or SessionResetter) and
// then always rotates the session id, keeping the number and name. The new
// id is unknown upstream, so the next turn starts from an empty context even
// if the upstream reset failed, and quoted replies to pre-reset messages no
// longer route into the new context.
//
// A generation in progress can be cut short with /stop (or by /clear),
// which cancels the turn's context: no reply, no error message, nothing
// stored by adapters that only save history on success.

// EndReason says why a session's context ended.
type EndReason string

const (
	EndCleared EndReason = "clear"  // the user sent /clear
	EndDeleted EndReason = "delete" // the user sent /delete
	EndByModel EndReason = "model"  // the reply set EndSession
	EndIdle    EndReason = "idle"   // IdleTimeout elapsed before a new message
)

// SessionEnder is optionally implemented by an LLM that wants to know why
// a context ended (for example to summarise into long-term memory on idle,
// or to delete a server-side conversation). It takes precedence over
// SessionResetter. Errors are logged; the bridge starts a fresh context anyway.
type SessionEnder interface {
	EndSession(ctx context.Context, chatID, sessionID string, reason EndReason) error
}

var errStoppedByUser = errors.New("waagent: stopped by user")

// notifyEnd tells the LLM a context ended.
func (c *chat) notifyEnd(ctx context.Context, sessionID string, reason EndReason) {
	var err error
	switch l := c.llm.(type) {
	case SessionEnder:
		err = l.EndSession(ctx, c.id, sessionID, reason)
	case SessionResetter:
		err = l.ResetSession(ctx, c.id, sessionID)
	}
	if err != nil {
		c.log.Warn("upstream session reset failed; continuing with a fresh session id",
			"session", sessionID, "reason", reason, "err", err)
	}
}

// endSession ends s's context and returns the same slot under a new id.
func (c *chat) endSession(ctx context.Context, s Session, reason EndReason) (Session, error) {
	c.notifyEnd(ctx, s.ID, reason)
	store := c.b.store
	_, active, err := store.Sessions(ctx, c.id)
	if err != nil {
		return Session{}, err
	}
	fresh := s
	fresh.ID = newSessionID()
	fresh.Turns = 0
	fresh.LastActive = time.Now()
	if err := store.DeleteSession(ctx, c.id, s.ID); err != nil {
		return Session{}, err
	}
	if err := store.SaveSession(ctx, c.id, fresh); err != nil {
		return Session{}, err
	}
	if active == s.ID {
		if err := store.SetActiveSession(ctx, c.id, fresh.ID); err != nil {
			return Session{}, err
		}
	}
	c.log.Info("session context ended", "seq", s.Seq, "reason", reason)
	return fresh, nil
}

// beginTurn registers the cancel function of the running turn.
func (c *chat) beginTurn(cancel context.CancelCauseFunc) {
	c.inflightMu.Lock()
	c.inflight = cancel
	c.inflightMu.Unlock()
}

func (c *chat) endTurn() {
	c.inflightMu.Lock()
	c.inflight = nil
	c.inflightMu.Unlock()
}

// interrupt cancels the running turn, if any. Called from the poll loop so
// /stop takes effect while the worker is still busy with that turn.
func (c *chat) interrupt() bool {
	c.inflightMu.Lock()
	defer c.inflightMu.Unlock()
	if c.inflight == nil {
		return false
	}
	c.inflight(errStoppedByUser)
	c.inflight = nil
	return true
}

// preempt runs in the poll loop for each new message: /stop and /clear from
// the creator cancel the turn in progress before they reach the queue.
func (c *chat) preempt(ctx context.Context, m InboundMessage) {
	cmd, _, ok := c.parseCommand(m)
	if !ok || (cmd != "stop" && cmd != "clear") {
		return
	}
	if creator, err := c.b.store.Creator(ctx, c.id); err != nil || creator == "" || creator != m.From {
		return // only the verified creator may interrupt
	}
	if c.interrupt() {
		c.stoppedMu.Lock()
		c.stopped[m.ID] = true
		c.stoppedMu.Unlock()
	}
}

// didStop reports (once) whether command message id interrupted a turn.
func (c *chat) didStop(id string) bool {
	c.stoppedMu.Lock()
	defer c.stoppedMu.Unlock()
	hit := c.stopped[id]
	delete(c.stopped, id)
	return hit
}

// idleNotice formats the note shown when IdleTimeout started a new context.
func (c *chat) idleNotice(idle time.Duration) string {
	return fmt.Sprintf(c.b.texts.IdleReset, humanDuration(idle))
}

func humanDuration(d time.Duration) string {
	switch {
	case d >= 48*time.Hour:
		return fmt.Sprintf("%d 天", int(d.Hours()/24))
	case d >= time.Hour:
		return fmt.Sprintf("%d 小时", int(d.Hours()))
	case d >= time.Minute:
		return fmt.Sprintf("%d 分钟", int(d.Minutes()))
	default:
		return fmt.Sprintf("%d 秒", int(d.Seconds()))
	}
}
