// SPDX-License-Identifier: LicenseRef-MITNC-1.0

package waagent

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Built-in commands manage the sessions of one chat:
//
//	/new [name]    start a session and make it active
//	/list          list sessions (/sessions)
//	/switch <n>    activate a session by number or name (/use)
//	/rename <name> rename the active session
//	/clear         end the active session's context and start over (/reset)
//	/stop          cancel the reply being generated (/cancel)
//	/delete [n]    delete a session (/del)
//	/help
//
// Any other "/word" is passed to the LLM unchanged.
var commandAliases = map[string]string{
	"new": "new", "list": "list", "sessions": "list", "ls": "list",
	"switch": "switch", "use": "switch", "rename": "rename",
	"clear": "clear", "reset": "clear", "delete": "delete", "del": "delete",
	"stop": "stop", "cancel": "stop",
	"help": "help",
}

func (c *chat) parseCommand(m InboundMessage) (cmd, arg string, ok bool) {
	if c.b.opts.DisableCommands || m.Type != TypeText || m.Text == nil {
		return "", "", false
	}
	body := strings.TrimSpace(m.Text.Body)
	if !strings.HasPrefix(body, c.b.opts.CommandPrefix) {
		return "", "", false
	}
	body = strings.TrimPrefix(body, c.b.opts.CommandPrefix)
	word, rest, _ := strings.Cut(body, " ")
	cmd, ok = commandAliases[strings.ToLower(word)]
	return cmd, strings.TrimSpace(rest), ok
}

func (c *chat) runCommand(
	ctx context.Context,
	m InboundMessage,
	cmd, arg string,
) {
	text, err := c.command(ctx, m, cmd, arg)
	if err != nil {
		c.log.Error("command failed", "cmd", cmd, "err", err)
		text = c.b.texts.LLMError
	}
	if _, err := c.client.SendText(ctx, m.From, text, m.ID); err != nil {
		c.log.Warn("command reply failed", "err", err)
	}
}

func (c *chat) command(
	ctx context.Context,
	m InboundMessage,
	cmd, arg string,
) (string, error) {
	t := c.b.texts
	store := c.b.store
	sessions, active, err := store.Sessions(ctx, c.id)
	if err != nil {
		return "", err
	}
	label := func(s Session) string {
		return fmt.Sprintf("#%d %s", s.Seq, s.Name)
	}
	find := func(q string) (Session, bool) {
		q = strings.TrimPrefix(strings.TrimSpace(q), "#")
		if n, err := strconv.Atoi(q); err == nil {
			for _, s := range sessions {
				if s.Seq == n {
					return s, true
				}
			}
		}
		for _, s := range sessions {
			if strings.EqualFold(s.Name, q) || s.ID == q {
				return s, true
			}
		}
		return Session{}, false
	}
	current, hasCurrent := Session{}, false
	for _, s := range sessions {
		if s.ID == active {
			current, hasCurrent = s, true
		}
	}

	switch cmd {
	case "help":
		return t.Help, nil

	case "stop":
		// The cancel already happened in the poll loop (preempt); by the time
		// this runs, the interrupted turn has returned.
		if c.didStop(m.ID) {
			return t.Stopped, nil
		}
		return t.NothingToStop, nil

	case "new":
		s, err := c.createSession(ctx, sessions, arg)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf(t.NewSession, label(s)), nil

	case "list":
		if len(sessions) == 0 {
			return t.NoSessions, nil
		}
		lines := []string{t.ListHeader}
		for _, s := range sessions {
			mark := "  "
			if s.ID == active {
				mark = "▶"
			}
			lines = append(
				lines,
				fmt.Sprintf(
					t.ListLine,
					mark,
					s.Seq,
					s.Name,
					s.LastActive.Local().Format("01-02 15:04"),
				),
			)
		}
		return strings.Join(lines, "\n"), nil

	case "switch":
		if arg == "" {
			return t.UsageSwitch, nil
		}
		s, ok := find(arg)
		if !ok {
			return fmt.Sprintf(t.NotFound, arg), nil
		}
		if err := store.SetActiveSession(ctx, c.id, s.ID); err != nil {
			return "", err
		}
		s.LastActive = time.Now() // an explicit switch is not an idle return
		if err := store.SaveSession(ctx, c.id, s); err != nil {
			return "", err
		}
		return fmt.Sprintf(t.Switched, label(s)), nil

	case "rename":
		if arg == "" {
			return t.UsageRename, nil
		}
		if !hasCurrent {
			return t.NoSessions, nil
		}
		current.Name = arg
		if err := store.SaveSession(ctx, c.id, current); err != nil {
			return "", err
		}
		return fmt.Sprintf(t.Renamed, label(current)), nil

	case "clear":
		if !hasCurrent {
			return t.NoSessions, nil
		}
		if _, err := c.endSession(ctx, current, EndCleared); err != nil {
			return "", err
		}
		msg := fmt.Sprintf(t.Cleared, label(current))
		if c.didStop(m.ID) {
			msg = t.Stopped + "\n" + msg
		}
		return msg, nil

	case "delete":
		target, ok := current, hasCurrent
		if arg != "" {
			target, ok = find(arg)
		}
		if !ok {
			if arg == "" {
				return t.NoSessions, nil
			}
			return fmt.Sprintf(t.NotFound, arg), nil
		}
		c.notifyEnd(ctx, target.ID, EndDeleted)
		if err := store.DeleteSession(ctx, c.id, target.ID); err != nil {
			return "", err
		}
		msg := fmt.Sprintf(t.Deleted, label(target))
		if target.ID == active {
			var next *Session
			for i := range sessions {
				s := &sessions[i]
				if s.ID != target.ID &&
					(next == nil || s.LastActive.After(next.LastActive)) {
					next = s
				}
			}
			if next != nil {
				err := store.SetActiveSession(ctx, c.id, next.ID)
				if err != nil {
					return "", err
				}
				msg += "\n" + fmt.Sprintf(t.Switched, label(*next))
			}
		}
		return msg, nil
	}
	return t.Help, nil
}
