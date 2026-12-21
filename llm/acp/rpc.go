// SPDX-License-Identifier: LicenseRef-MITNC-1.0

package acp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"strconv"
	"sync"
	"time"
)

// conn is one agent process speaking JSON-RPC 2.0 over stdio, one JSON
// object per line (ACP's stdio transport).
type conn struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	wmu    sync.Mutex
	handle func(method string, params json.RawMessage) (any, *rpcError)
	log    *slog.Logger

	mu      sync.Mutex
	nextID  int64
	pending map[int64]chan rpcResponse
	subs    map[string]func(json.RawMessage) // session/update by sessionId
	exitErr error

	done chan struct{} // closed once the process has exited
}

type rpcError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *rpcError) Error() string {
	s := fmt.Sprintf("acp: agent error %d: %s", e.Code, e.Message)
	if d := string(e.Data); d != "" && d != "null" {
		s += " " + truncate(d, 300)
	}
	return s
}

type rpcResponse struct {
	result json.RawMessage
	err    error
}

// wire is any incoming frame. A frame with a method is a request (with id)
// or a notification (without); a frame with only an id is a response.
type wire struct {
	ID     json.RawMessage `json:"id,omitempty"`
	Method string          `json:"method,omitempty"`
	Params json.RawMessage `json:"params,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *rpcError       `json:"error,omitempty"`
}

func startConn(
	cfg Config,
	log *slog.Logger,
	handle func(string, json.RawMessage) (any, *rpcError),
) (*conn, error) {
	cmd := exec.Command(cfg.Command[0], cfg.Command[1:]...)
	cmd.Dir = cfg.Dir
	cmd.Env = agentEnv(os.Environ(), cfg)
	cmd.Stderr = cfg.Stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("acp: start %q: %w", cfg.Command[0], err)
	}
	log.Debug("acp: agent environment", "vars", envNames(cmd.Env))
	c := &conn{
		cmd: cmd, stdin: stdin, handle: handle, log: log,
		pending: map[int64]chan rpcResponse{},
		subs:    map[string]func(json.RawMessage){},
		done:    make(chan struct{}),
	}
	go c.read(stdout)
	return c, nil
}

func (c *conn) read(r io.Reader) {
	br := bufio.NewReaderSize(r, 64<<10)
	for {
		line, err := br.ReadBytes('\n')
		if len(bytes.TrimSpace(line)) > 0 {
			c.dispatch(line)
		}
		if err != nil {
			break
		}
	}
	werr := c.cmd.Wait()
	c.mu.Lock()
	c.exitErr = errors.New("acp: agent process exited")
	if werr != nil {
		c.exitErr = fmt.Errorf("acp: agent process exited: %w", werr)
	}
	for id, ch := range c.pending {
		ch <- rpcResponse{err: c.exitErr}
		delete(c.pending, id)
	}
	c.mu.Unlock()
	close(c.done)
}

func (c *conn) dispatch(line []byte) {
	var m wire
	if err := json.Unmarshal(line, &m); err != nil {
		c.log.Warn("acp: ignoring a line that is not JSON-RPC",
			"line", truncate(string(line), 200))
		return
	}
	switch {
	case m.Method != "" && len(m.ID) > 0:
		go c.serve(m)
	case m.Method == "session/update":
		var n struct {
			SessionID string          `json:"sessionId"`
			Update    json.RawMessage `json:"update"`
		}
		if json.Unmarshal(m.Params, &n) != nil {
			return
		}
		c.mu.Lock()
		fn := c.subs[n.SessionID]
		c.mu.Unlock()
		if fn != nil {
			fn(n.Update) // in the read loop, so updates keep their order
		}
	case m.Method != "":
		// other notifications are not needed
	case len(m.ID) > 0:
		id, err := strconv.ParseInt(string(m.ID), 10, 64)
		if err != nil {
			return
		}
		c.mu.Lock()
		ch := c.pending[id]
		delete(c.pending, id)
		c.mu.Unlock()
		if ch == nil {
			return
		}
		if m.Error != nil {
			ch <- rpcResponse{err: m.Error}
		} else {
			ch <- rpcResponse{result: m.Result}
		}
	}
}

// serve answers a request the agent sent to us.
func (c *conn) serve(m wire) {
	res, rerr := c.handle(m.Method, m.Params)
	out := map[string]any{"jsonrpc": "2.0", "id": m.ID}
	if rerr != nil {
		out["error"] = rerr
	} else {
		out["result"] = res
	}
	if err := c.write(out); err != nil {
		c.log.Warn("acp: answering agent request failed",
			"method", m.Method, "err", err)
	}
}

func (c *conn) write(v any) error {
	// Marshal escapes newlines and U+2028/2029: one frame per line.
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	b = append(b, '\n')
	c.wmu.Lock()
	defer c.wmu.Unlock()
	_, err = c.stdin.Write(b)
	return err
}

// send writes a request and returns the channel its response arrives on.
func (c *conn) send(
	method string,
	params any,
) (int64, <-chan rpcResponse, error) {
	ch := make(chan rpcResponse, 1)
	c.mu.Lock()
	if c.exitErr != nil {
		err := c.exitErr
		c.mu.Unlock()
		return 0, nil, err
	}
	c.nextID++
	id := c.nextID
	c.pending[id] = ch
	c.mu.Unlock()
	err := c.write(map[string]any{
		"jsonrpc": "2.0", "id": id, "method": method, "params": params,
	})
	if err != nil {
		c.forget(id)
		return 0, nil, fmt.Errorf("acp: %s: %w", method, err)
	}
	return id, ch, nil
}

func (c *conn) forget(id int64) {
	c.mu.Lock()
	delete(c.pending, id)
	c.mu.Unlock()
}

// call sends a request and decodes its result into out (which may be nil).
func (c *conn) call(ctx context.Context, method string, params, out any) error {
	id, ch, err := c.send(method, params)
	if err != nil {
		return err
	}
	select {
	case r := <-ch:
		return decode(r, out)
	case <-ctx.Done():
		c.forget(id)
		return ctx.Err()
	}
}

func decode(r rpcResponse, out any) error {
	if r.err != nil {
		return r.err
	}
	if out == nil || len(r.result) == 0 || string(r.result) == "null" {
		return nil
	}
	return json.Unmarshal(r.result, out)
}

func (c *conn) notify(method string, params any) error {
	return c.write(map[string]any{
		"jsonrpc": "2.0", "method": method, "params": params,
	})
}

func (c *conn) subscribe(sessionID string, fn func(json.RawMessage)) {
	c.mu.Lock()
	c.subs[sessionID] = fn
	c.mu.Unlock()
}

func (c *conn) unsubscribe(sessionID string) {
	c.mu.Lock()
	delete(c.subs, sessionID)
	c.mu.Unlock()
}

func (c *conn) alive() bool {
	select {
	case <-c.done:
		return false
	default:
		return true
	}
}

// close ends stdin (ACP agents shut down on EOF) and kills the process if
// it has not exited within grace.
func (c *conn) close(grace time.Duration) {
	_ = c.stdin.Close()
	select {
	case <-c.done:
	case <-time.After(grace):
		_ = c.cmd.Process.Kill()
		<-c.done
	}
}

func truncate(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}
