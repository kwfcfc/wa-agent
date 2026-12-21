// SPDX-License-Identifier: LicenseRef-MITNC-1.0

package waagent

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

// Session is one LLM conversation inside a WhatsApp chat. A chat (one agent,
// one API key) holds any number of sessions; one is active at a time.
type Session struct {
	ID         string    `json:"id"`
	Name       string    `json:"name"`
	Seq        int       `json:"seq"`   // number shown to the user (#1, ...)
	Turns      int       `json:"turns"` // turns in the current context
	CreatedAt  time.Time `json:"created_at"`
	LastActive time.Time `json:"last_active"`
}

// MessageBinding remembers which session produced an outbound message, so a
// quoted reply to it can be routed back to that session.
type MessageBinding struct {
	MessageID string    `json:"message_id"`
	SessionID string    `json:"session_id"`
	Snippet   string    `json:"snippet"`
	At        time.Time `json:"at"`
}

// Store persists per-chat state: the poll cursor and unprocessed messages
// (for at-least-once delivery across restarts), sessions, message→session
// bindings, and the verified creator id. chatID is never the API key.
type Store interface {
	LoadInbox(
		ctx context.Context,
		chatID string,
	) (offset *int64, pending []InboundMessage, err error)
	// CommitPoll atomically records the next offset and queues the page's
	// messages, returning only those not already pending or acknowledged.
	CommitPoll(
		ctx context.Context,
		chatID string,
		nextOffset int64,
		msgs []InboundMessage,
	) (fresh []InboundMessage, err error)
	Ack(ctx context.Context, chatID string, messageIDs ...string) error

	Sessions(
		ctx context.Context,
		chatID string,
	) (sessions []Session, activeID string, err error)
	SaveSession(ctx context.Context, chatID string, s Session) error
	DeleteSession(ctx context.Context, chatID, sessionID string) error
	SetActiveSession(ctx context.Context, chatID, sessionID string) error

	BindMessage(ctx context.Context, chatID string, b MessageBinding) error
	LookupMessage(
		ctx context.Context,
		chatID, messageID string,
	) (MessageBinding, bool, error)

	Creator(ctx context.Context, chatID string) (string, error)
	SetCreator(ctx context.Context, chatID, userID string) error
}

const (
	maxAckedIDs = 2000
	maxBindings = 5000
)

type chatState struct {
	Offset   *int64                    `json:"offset,omitempty"`
	Pending  []InboundMessage          `json:"pending,omitempty"`
	Acked    []string                  `json:"acked,omitempty"`
	Sessions []Session                 `json:"sessions,omitempty"`
	Active   string                    `json:"active,omitempty"`
	Bindings map[string]MessageBinding `json:"bindings,omitempty"`
	Creator  string                    `json:"creator,omitempty"`
}

// MemoryStore keeps everything in memory. State is lost on restart, so the
// bridge starts from new messages and sessions start over.
type MemoryStore struct {
	mu    sync.Mutex
	chats map[string]*chatState
	// persist is called under mu after each change.
	persist func(map[string]*chatState) error
}

// NewMemoryStore returns an empty in-memory store.
func NewMemoryStore() *MemoryStore {
	return &MemoryStore{chats: map[string]*chatState{}}
}

func (m *MemoryStore) state(chatID string) *chatState {
	st, ok := m.chats[chatID]
	if !ok {
		st = &chatState{Bindings: map[string]MessageBinding{}}
		m.chats[chatID] = st
	}
	if st.Bindings == nil {
		st.Bindings = map[string]MessageBinding{}
	}
	return st
}

func (m *MemoryStore) changed() error {
	if m.persist == nil {
		return nil
	}
	return m.persist(m.chats)
}

func (m *MemoryStore) LoadInbox(
	_ context.Context,
	chatID string,
) (*int64, []InboundMessage, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	st := m.state(chatID)
	var off *int64
	if st.Offset != nil {
		v := *st.Offset
		off = &v
	}
	return off, append([]InboundMessage(nil), st.Pending...), nil
}

func (m *MemoryStore) CommitPoll(
	_ context.Context,
	chatID string,
	next int64,
	msgs []InboundMessage,
) ([]InboundMessage, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	st := m.state(chatID)
	seen := make(map[string]bool, len(st.Pending)+len(st.Acked))
	for _, p := range st.Pending {
		seen[p.ID] = true
	}
	for _, id := range st.Acked {
		seen[id] = true
	}
	var fresh []InboundMessage
	for _, msg := range msgs {
		if msg.ID == "" || seen[msg.ID] {
			continue
		}
		seen[msg.ID] = true
		fresh = append(fresh, msg)
	}
	st.Pending = append(st.Pending, fresh...)
	st.Offset = &next
	return fresh, m.changed()
}

func (m *MemoryStore) Ack(
	_ context.Context,
	chatID string,
	ids ...string,
) error {
	if len(ids) == 0 {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	st := m.state(chatID)
	drop := make(map[string]bool, len(ids))
	for _, id := range ids {
		drop[id] = true
	}
	kept := st.Pending[:0]
	for _, p := range st.Pending {
		if !drop[p.ID] {
			kept = append(kept, p)
		}
	}
	st.Pending = kept
	st.Acked = append(st.Acked, ids...)
	if n := len(st.Acked); n > maxAckedIDs {
		st.Acked = append([]string(nil), st.Acked[n-maxAckedIDs:]...)
	}
	return m.changed()
}

func (m *MemoryStore) Sessions(
	_ context.Context,
	chatID string,
) ([]Session, string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	st := m.state(chatID)
	out := append([]Session(nil), st.Sessions...)
	sort.Slice(out, func(i, j int) bool { return out[i].Seq < out[j].Seq })
	return out, st.Active, nil
}

func (m *MemoryStore) SaveSession(
	_ context.Context,
	chatID string,
	s Session,
) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	st := m.state(chatID)
	for i := range st.Sessions {
		if st.Sessions[i].ID == s.ID {
			st.Sessions[i] = s
			return m.changed()
		}
	}
	st.Sessions = append(st.Sessions, s)
	return m.changed()
}

func (m *MemoryStore) DeleteSession(
	_ context.Context,
	chatID, sessionID string,
) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	st := m.state(chatID)
	kept := st.Sessions[:0]
	for _, s := range st.Sessions {
		if s.ID != sessionID {
			kept = append(kept, s)
		}
	}
	st.Sessions = kept
	if st.Active == sessionID {
		st.Active = ""
	}
	for id, b := range st.Bindings {
		if b.SessionID == sessionID {
			delete(st.Bindings, id)
		}
	}
	return m.changed()
}

func (m *MemoryStore) SetActiveSession(
	_ context.Context,
	chatID, sessionID string,
) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.state(chatID).Active = sessionID
	return m.changed()
}

func (m *MemoryStore) BindMessage(
	_ context.Context,
	chatID string,
	b MessageBinding,
) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	st := m.state(chatID)
	if b.At.IsZero() {
		b.At = time.Now()
	}
	st.Bindings[b.MessageID] = b
	if len(st.Bindings) > maxBindings {
		all := make([]MessageBinding, 0, len(st.Bindings))
		for _, v := range st.Bindings {
			all = append(all, v)
		}
		sort.Slice(
			all,
			func(i, j int) bool { return all[i].At.Before(all[j].At) },
		)
		for _, v := range all[:len(all)-maxBindings] {
			delete(st.Bindings, v.MessageID)
		}
	}
	return m.changed()
}

func (m *MemoryStore) LookupMessage(
	_ context.Context,
	chatID, messageID string,
) (MessageBinding, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.state(chatID).Bindings[messageID]
	return b, ok, nil
}

func (m *MemoryStore) Creator(
	_ context.Context,
	chatID string,
) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.state(chatID).Creator, nil
}

func (m *MemoryStore) SetCreator(
	_ context.Context,
	chatID, userID string,
) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.state(chatID).Creator = userID
	return m.changed()
}

// NewFileStore returns a store that keeps state in memory and rewrites a
// JSON file (mode 0600, atomic rename) after every change. Fine for a
// personal agent; implement Store on a database for anything larger.
func NewFileStore(path string) (*MemoryStore, error) {
	m := NewMemoryStore()
	data, err := os.ReadFile(path)
	switch {
	case err == nil:
		if err := json.Unmarshal(data, &m.chats); err != nil {
			return nil, err
		}
		if m.chats == nil {
			m.chats = map[string]*chatState{}
		}
	case errors.Is(err, os.ErrNotExist):
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return nil, err
		}
	default:
		return nil, err
	}
	m.persist = func(chats map[string]*chatState) error {
		buf, err := json.Marshal(chats)
		if err != nil {
			return err
		}
		tmp := path + ".tmp"
		if err := os.WriteFile(tmp, buf, 0o600); err != nil {
			return err
		}
		return os.Rename(tmp, path)
	}
	return m, nil
}
