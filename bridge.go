// SPDX-License-Identifier: LicenseRef-MITNC-1.0

package waagent

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"time"
)

// ChatConfig is one WhatsApp agent chat. Each agent created under
// Settings → Agents is its own chat with its own API key (up to five per
// WhatsApp account), so each ChatConfig is one "window" on the phone.
type ChatConfig struct {
	// ID keys stored state. Defaults to a fingerprint of the API key; set it
	// to keep sessions and the cursor when you regenerate the key.
	ID string
	// Name is used in logs and by Bridge.Send. Defaults to ID.
	Name   string
	APIKey string
	// LLM overrides Options.LLM for this chat (e.g. a persona per window).
	LLM LLM
}

// StartPoint chooses where a chat with no saved cursor starts reading.
type StartPoint int

const (
	StartNew     StartPoint = iota // only messages that arrive from now on
	StartBacklog                   // replay what Meta retained (up to 30 days)
)

// LabelMode controls the session label prefixed to replies.
type LabelMode int

const (
	LabelAuto LabelMode = iota // only when the chat has more than one session
	LabelNever
	LabelAlways
)

// Options configures a Bridge. Only LLM is required.
type Options struct {
	LLM    LLM
	Store  Store        // default: NewMemoryStore()
	Logger *slog.Logger // default: slog.Default()
	Texts  Texts        // empty fields use DefaultTexts()

	CommandPrefix   string // default "/"
	DisableCommands bool   // treat every message as LLM input
	DisableTyping   bool
	DisableMarkdown bool // send LLM text as is instead of converting Markdown
	Labels          LabelMode
	// SwitchOnQuote makes quoting another session's message activate it.
	SwitchOnQuote bool

	// BatchWindow merges messages sent in quick succession (a photo, then a
	// caption-like text) into one turn. Default 1.5s; negative disables.
	BatchWindow time.Duration
	// MaxInboundMediaBytes caps downloads. Default MaxMediaBytes (16 MiB).
	MaxInboundMediaBytes int64
	// DeleteInboundMedia removes media from Meta's servers after download.
	DeleteInboundMedia bool
	// ForwardReactions passes emoji reactions to the LLM as a short note.
	ForwardReactions bool
	// IdleTimeout starts a fresh context when a message arrives after this
	// long without activity in the active session. Zero disables it. Quoted
	// replies and sessions picked with /switch are never reset this way.
	IdleTimeout time.Duration
	// ReplyTimeout bounds one LLM call. Default 5 minutes.
	ReplyTimeout time.Duration
	// PollTimeout is the long-poll wait in seconds (max 25). Default 25.
	PollTimeout int
	StartFrom   StartPoint

	ClientOptions []ClientOption
	// OnStatus receives delivery statuses of sent messages.
	OnStatus func(chatID string, s Status)
}

// Bridge connects one or more WhatsApp agent chats to an LLM.
type Bridge struct {
	opts  Options
	log   *slog.Logger
	texts Texts
	store Store
	chats []*chat
}

type chat struct {
	b      *Bridge
	id     string
	name   string
	client *Client
	llm    LLM
	log    *slog.Logger
	inbox  chan InboundMessage

	turnMu sync.Mutex // one turn or proactive send at a time per chat

	inflightMu sync.Mutex
	inflight   context.CancelCauseFunc // cancels the running LLM turn (/stop)
	stoppedMu  sync.Mutex
	// ids of /stop and /clear messages that interrupted a turn
	stopped map[string]bool

	namesMu sync.Mutex
	names   map[string]string
}

// New validates the configuration and creates a Bridge.
func New(opts Options, chats ...ChatConfig) (*Bridge, error) {
	if len(chats) == 0 {
		return nil, errors.New("waagent: no chats configured")
	}
	if opts.Store == nil {
		opts.Store = NewMemoryStore()
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	if opts.CommandPrefix == "" {
		opts.CommandPrefix = "/"
	}
	if opts.BatchWindow == 0 {
		opts.BatchWindow = 1500 * time.Millisecond
	}
	if opts.MaxInboundMediaBytes <= 0 {
		opts.MaxInboundMediaBytes = MaxMediaBytes
	}
	if opts.ReplyTimeout <= 0 {
		opts.ReplyTimeout = 5 * time.Minute
	}
	if opts.PollTimeout <= 0 || opts.PollTimeout > MaxPollTimeout {
		opts.PollTimeout = MaxPollTimeout
	}
	b := &Bridge{
		opts:  opts,
		log:   opts.Logger,
		texts: opts.Texts.withDefaults(),
		store: opts.Store,
	}
	seen := map[string]bool{}
	for _, cc := range chats {
		client, err := NewClient(cc.APIKey, opts.ClientOptions...)
		if err != nil {
			return nil, fmt.Errorf("chat %q: %w", cc.Name, err)
		}
		id := cc.ID
		if id == "" {
			id = client.Fingerprint()
		}
		if seen[id] || seen["key:"+client.Fingerprint()] {
			return nil, fmt.Errorf(
				"waagent: chat %q configured twice (one poller per API key)",
				id,
			)
		}
		seen[id], seen["key:"+client.Fingerprint()] = true, true
		name := cc.Name
		if name == "" {
			name = id
		}
		llm := cc.LLM
		if llm == nil {
			llm = opts.LLM
		}
		if llm == nil {
			return nil, fmt.Errorf("waagent: chat %q has no LLM", name)
		}
		b.chats = append(b.chats, &chat{
			b: b, id: id, name: name, client: client, llm: llm,
			log:     b.log.With("chat", name),
			inbox:   make(chan InboundMessage, 256),
			names:   map[string]string{},
			stopped: map[string]bool{},
		})
	}
	return b, nil
}

// Run polls every chat until ctx is cancelled. A chat that hits a fatal
// error (invalid key, another poller on the same key) stops on its own;
// Run returns when ctx ends or every chat has stopped.
func (b *Bridge) Run(ctx context.Context) error {
	var wg sync.WaitGroup
	errs := make([]error, len(b.chats))
	for i, c := range b.chats {
		wg.Add(1)
		go func(i int, c *chat) {
			defer wg.Done()
			cctx, cancel := context.WithCancel(ctx)
			defer cancel()
			done := make(chan struct{})
			go func() { c.work(cctx); close(done) }()
			err := c.poll(cctx)
			if err != nil && ctx.Err() == nil {
				c.log.Error("chat stopped", "err", err)
				errs[i] = fmt.Errorf("chat %q: %w", c.name, err)
			}
			cancel()
			<-done
		}(i, c)
	}
	wg.Wait()
	if ctx.Err() != nil {
		return nil
	}
	return errors.Join(errs...)
}

// Send delivers a proactive message (a reminder, a finished job) to the
// creator of the named chat, in its active session. The creator must have
// messaged the agent at least once.
func (b *Bridge) Send(
	ctx context.Context,
	chatNameOrID string,
	reply *Reply,
) error {
	for _, c := range b.chats {
		if c.name == chatNameOrID || c.id == chatNameOrID {
			return c.sendProactive(ctx, reply)
		}
	}
	return fmt.Errorf("waagent: unknown chat %q", chatNameOrID)
}

// ------------------------------------------------------------------ polling

func (c *chat) poll(ctx context.Context) error {
	store := c.b.store
	offset, pending, err := store.LoadInbox(ctx, c.id)
	if err != nil {
		return fmt.Errorf("load inbox: %w", err)
	}
	for _, m := range pending { // unprocessed before the last shutdown
		if !c.enqueue(ctx, m) {
			return nil
		}
	}
	if offset == nil && c.b.opts.StartFrom == StartBacklog {
		zero := int64(0)
		offset = &zero
	}
	c.log.Info("polling started", "resume", offset != nil)

	var conflicts []time.Time
	failures := 0
	for ctx.Err() == nil {
		u, err := c.client.GetUpdates(ctx, offset, 50, c.b.opts.PollTimeout)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			switch {
			case IsAuth(err):
				return fmt.Errorf("API key rejected, "+
					"copy it again from the agent's Chat info: %w", err)
			case IsPollConflict(err):
				now := time.Now()
				conflicts = append(conflicts, now)
				for len(conflicts) > 0 &&
					now.Sub(conflicts[0]) > 10*time.Minute {
					conflicts = conflicts[1:]
				}
				if len(conflicts) >= 3 {
					return ErrPollConflict
				}
				c.log.Warn("another poller replaced ours; pausing", "err", err)
				if sleepCtx(ctx, time.Minute) != nil {
					return nil
				}
			default:
				failures++
				wait := backoff(min(failures, 5))
				if e := apiErr(err); e != nil && e.RetryAfter > 0 {
					wait = e.RetryAfter
				}
				c.log.Warn("poll failed", "err", err, "retry_in", wait)
				if sleepCtx(ctx, wait) != nil {
					return nil
				}
			}
			continue
		}
		failures = 0
		if u.NextOffset == nil { // 204: keep the same offset
			continue
		}
		c.rememberNames(u)
		for _, s := range u.Statuses {
			if s.Status == "failed" {
				c.log.Warn("message delivery failed",
					"id", s.ID, "errors", string(s.Errors))
			}
			if c.b.opts.OnStatus != nil {
				c.b.opts.OnStatus(c.id, s)
			}
		}
		fresh, err := store.CommitPoll(ctx, c.id, *u.NextOffset, u.Messages)
		if err != nil {
			c.log.Error("store commit failed; will re-read this page",
				"err", err)
			_ = sleepCtx(ctx, 5*time.Second)
			continue
		}
		next := *u.NextOffset
		offset = &next
		for _, m := range fresh {
			c.preempt(ctx, m)
			if !c.enqueue(ctx, m) {
				return nil
			}
		}
	}
	return nil
}

func (c *chat) enqueue(ctx context.Context, m InboundMessage) bool {
	select {
	case c.inbox <- m:
		return true
	case <-ctx.Done():
		return false
	}
}

func (c *chat) rememberNames(u *Updates) {
	c.namesMu.Lock()
	defer c.namesMu.Unlock()
	for _, ct := range u.Contacts {
		if ct.Profile.Name == "" {
			continue
		}
		for _, id := range []string{ct.UserID, ct.WaID} {
			if id != "" {
				c.names[id] = ct.Profile.Name
				if !strings.Contains(id, ":") {
					c.names["user:"+id] = ct.Profile.Name
				}
			}
		}
		// A single contact describes the page's sender.
		if len(u.Contacts) == 1 {
			for _, m := range u.Messages {
				c.names[m.From] = ct.Profile.Name
			}
		}
	}
}

func (c *chat) nameOf(user string) string {
	c.namesMu.Lock()
	defer c.namesMu.Unlock()
	return c.names[user]
}

// ------------------------------------------------------------------- worker

// work drains the inbox one turn at a time, merging messages that arrive
// within the batch window. Commands and reactions are never merged.
func (c *chat) work(ctx context.Context) {
	var carry *InboundMessage
	for {
		var first InboundMessage
		if carry != nil {
			first, carry = *carry, nil
		} else {
			select {
			case <-ctx.Done():
				return
			case first = <-c.inbox:
			}
		}
		batch := []InboundMessage{first}
		if c.mergeable(first) && c.b.opts.BatchWindow > 0 {
			deadline := time.Now().Add(3 * c.b.opts.BatchWindow)
			timer := time.NewTimer(c.b.opts.BatchWindow)
		collect:
			for {
				select {
				case <-ctx.Done():
					timer.Stop()
					return
				case m := <-c.inbox:
					if !c.mergeable(m) || m.From != first.From {
						carry = &m
						timer.Stop()
						break collect
					}
					batch = append(batch, m)
					// slide the window, but never past 3x
					wait := time.Until(deadline)
					if wait > c.b.opts.BatchWindow {
						wait = c.b.opts.BatchWindow
					}
					if !timer.Stop() {
						select {
						case <-timer.C:
						default:
						}
					}
					timer.Reset(max(wait, 0))
				case <-timer.C:
					break collect
				}
			}
		}
		c.handle(ctx, batch)
	}
}

func (c *chat) mergeable(m InboundMessage) bool {
	if m.Type == TypeReaction {
		return false
	}
	_, _, isCmd := c.parseCommand(m)
	return !isCmd
}

func (c *chat) handle(ctx context.Context, batch []InboundMessage) {
	store := c.b.store
	ids := make([]string, len(batch))
	for i, m := range batch {
		ids[i] = m.ID
	}
	ack := func() {
		actx := context.WithoutCancel(ctx)
		if err := store.Ack(actx, c.id, ids...); err != nil {
			c.log.Error("ack failed", "err", err)
		}
	}
	first, last := batch[0], batch[len(batch)-1]

	if first.Type == TypeReaction && !c.b.opts.ForwardReactions {
		ack()
		return
	}

	typing := !c.b.opts.DisableTyping
	if !c.verifySender(ctx, first.From, last.ID, typing) {
		ack()
		return
	}

	c.turnMu.Lock()
	defer c.turnMu.Unlock()

	if cmd, arg, ok := c.parseCommand(first); ok && len(batch) == 1 {
		c.runCommand(ctx, first, cmd, arg)
		ack()
		return
	}

	r, err := c.route(ctx, batch)
	if err != nil {
		c.log.Error("session routing failed", "err", err)
		return // leave pending; retried on restart
	}
	sess := r.session
	turn := &Turn{
		ChatID: c.id, ChatName: c.name,
		SessionID: sess.ID, SessionName: sess.Name, FirstTurn: r.first,
		UserID: first.From, UserName: c.nameOf(first.From),
		Parts: c.toParts(ctx, batch), QuotedText: r.quoted,
		MessageIDs: ids, Time: last.Timestamp.Time,
	}

	// The turn context is what /stop cancels: generation and delivery.
	tctx, tcancel := context.WithCancelCause(ctx)
	defer tcancel(nil)
	c.beginTurn(tcancel)
	defer c.endTurn()

	stopTyping := func() {}
	if typing {
		stopTyping = c.keepTyping(tctx, last.ID)
	}
	lctx, cancel := context.WithTimeout(tctx, c.b.opts.ReplyTimeout)
	reply, err := c.llm.Reply(lctx, turn)
	cancel()
	stopTyping()

	stopped := errors.Is(context.Cause(tctx), errStoppedByUser)
	switch {
	case stopped:
		c.log.Info("turn stopped by user", "session", sess.ID)
		ack()
		return
	case err != nil && ctx.Err() != nil:
		return // shutting down: leave pending
	case err != nil:
		c.log.Error("LLM failed", "session", sess.ID, "err", err)
		reply = TextReply(c.b.texts.LLMError)
	}
	if reply != nil && !reply.NoReply && len(reply.Parts) > 0 {
		if err := c.deliver(
			tctx,
			first.From,
			sess,
			reply,
			last.ID,
			r.notice,
		); err != nil {
			c.log.Error("reply delivery incomplete",
				"session", sess.ID, "err", err)
		}
	}
	if reply != nil && reply.EndSession && context.Cause(tctx) == nil {
		if _, err := c.endSession(ctx, sess, EndByModel); err != nil {
			c.log.Error("end session failed", "err", err)
		}
	}
	ack()
}

// verifySender confirms the sender is the agent's creator. Meta accepts a
// read receipt only for the creator's own messages, so the receipt (which
// is sent anyway) doubles as the check.
func (c *chat) verifySender(
	ctx context.Context,
	from, lastID string,
	typing bool,
) bool {
	creator, err := c.b.store.Creator(ctx, c.id)
	if err != nil {
		c.log.Error("load creator failed", "err", err)
	}
	err = c.client.MarkRead(ctx, lastID, typing)
	switch {
	case err == nil:
		if creator != from {
			if err := c.b.store.SetCreator(ctx, c.id, from); err != nil {
				c.log.Error("save creator failed", "err", err)
			}
		}
		return true
	case IsNotCreator(err):
		c.log.Warn("dropped a message from a sender " +
			"who is not the agent's creator")
		return false
	case from == creator:
		c.log.Warn("read receipt failed", "err", err)
		return true
	default:
		c.log.Warn("could not verify sender; dropping message", "err", err)
		return false
	}
}

// keepTyping refreshes the ~25 s typing indicator every 20 s while the LLM
// works, skipping refreshes when the status budget is low.
func (c *chat) keepTyping(ctx context.Context, messageID string) func() {
	tctx, cancel := context.WithCancel(ctx)
	go func() {
		t := time.NewTicker(20 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-tctx.Done():
				return
			case <-t.C:
				c.client.TryTyping(tctx, messageID)
			}
		}
	}()
	return cancel
}

// ------------------------------------------------------------------ routing

type routed struct {
	session Session
	quoted  string // snippet of the quoted agent message
	first   bool   // first turn of a fresh context
	notice  string // shown before the reply (idle reset)
}

// route picks the session for a turn: the session that produced a quoted
// message wins, otherwise the active session; one is created if needed.
// An active session idle for longer than IdleTimeout gets a fresh context.
func (c *chat) route(
	ctx context.Context,
	batch []InboundMessage,
) (routed, error) {
	store := c.b.store
	sessions, active, err := store.Sessions(ctx, c.id)
	if err != nil {
		return routed{}, err
	}
	byID := map[string]Session{}
	for _, s := range sessions {
		byID[s.ID] = s
	}
	target, quoted := "", ""
	for _, m := range batch {
		q := m.QuotedID()
		if q == "" {
			continue
		}
		if bnd, ok, err := store.LookupMessage(ctx, c.id, q); err == nil && ok {
			if _, exists := byID[bnd.SessionID]; exists {
				target, quoted = bnd.SessionID, bnd.Snippet
				break
			}
		}
	}
	if target == "" {
		target = active
	}
	s, ok := byID[target]
	notice := ""
	if !ok {
		if s, err = c.createSession(ctx, sessions, ""); err != nil {
			return routed{}, err
		}
		active = s.ID
	} else if idle := time.Since(s.LastActive); quoted == "" &&
		c.b.opts.IdleTimeout > 0 && s.Turns > 0 &&
		idle > c.b.opts.IdleTimeout {
		if s, err = c.endSession(ctx, s, EndIdle); err != nil {
			return routed{}, err
		}
		active = s.ID
		notice = c.idleNotice(idle)
	}
	if s.ID != active && c.b.opts.SwitchOnQuote {
		if err := store.SetActiveSession(ctx, c.id, s.ID); err != nil {
			return routed{}, err
		}
	}
	r := routed{quoted: quoted, first: s.Turns == 0, notice: notice}
	s.Turns++
	s.LastActive = time.Now()
	r.session = s
	return r, store.SaveSession(ctx, c.id, s)
}

func (c *chat) createSession(
	ctx context.Context,
	existing []Session,
	name string,
) (Session, error) {
	seq := 1
	for _, s := range existing {
		if s.Seq >= seq {
			seq = s.Seq + 1
		}
	}
	if name == "" {
		name = fmt.Sprintf(c.b.texts.DefaultSessionName, seq)
	}
	now := time.Now()
	s := Session{
		ID:         newSessionID(),
		Name:       name,
		Seq:        seq,
		CreatedAt:  now,
		LastActive: now,
	}
	if err := c.b.store.SaveSession(ctx, c.id, s); err != nil {
		return Session{}, err
	}
	return s, c.b.store.SetActiveSession(ctx, c.id, s.ID)
}

func newSessionID() string {
	var b [8]byte
	_, _ = io.ReadFull(rand.Reader, b[:])
	return hex.EncodeToString(b[:])
}

func (c *chat) label(ctx context.Context, s Session) string {
	switch c.b.opts.Labels {
	case LabelNever:
		return ""
	case LabelAuto:
		sessions, _, err := c.b.store.Sessions(ctx, c.id)
		if err != nil || len(sessions) < 2 {
			return ""
		}
	}
	return fmt.Sprintf(c.b.texts.SessionLabel, s.Seq, s.Name)
}

// --------------------------------------------------------------- proactive

func (c *chat) sendProactive(ctx context.Context, reply *Reply) error {
	if reply == nil || len(reply.Parts) == 0 {
		return nil
	}
	creator, err := c.b.store.Creator(ctx, c.id)
	if err != nil {
		return err
	}
	if creator == "" {
		return ErrCreatorUnknown
	}
	c.turnMu.Lock()
	defer c.turnMu.Unlock()
	sessions, active, err := c.b.store.Sessions(ctx, c.id)
	if err != nil {
		return err
	}
	var sess *Session
	for i := range sessions {
		if sessions[i].ID == active {
			sess = &sessions[i]
		}
	}
	if sess == nil {
		s, err := c.createSession(ctx, sessions, "")
		if err != nil {
			return err
		}
		sess = &s
	}
	return c.deliver(ctx, creator, *sess, reply, "", "")
}
