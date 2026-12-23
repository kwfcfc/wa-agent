// SPDX-License-Identifier: LicenseRef-MITNC-1.0

package waagent

import (
	"context"
	"sync"
	"time"
)

// Per-agent budgets from the manual, counted per method over a rolling
// 60 seconds. Polls keep one request of headroom because local stamps are
// taken before network latency and a fresh process starts with an empty window.
var DefaultRateLimits = RateLimits{Messages: 12, Statuses: 12, Updates: 14}

// RateLimits sets per-minute budgets. Zero disables the local limiter
// for that method.
type RateLimits struct {
	Messages int
	Statuses int
	Updates  int
}

// rateWindow is a rolling-window limiter: short bursts (a 3-chunk reply)
// go through, and callers wait only when the window is full.
type rateWindow struct {
	mu     sync.Mutex
	limit  int
	window time.Duration
	stamps []time.Time
	now    func() time.Time
}

func newRateWindow(limit int) *rateWindow {
	return &rateWindow{limit: limit, window: time.Minute, now: time.Now}
}

func (w *rateWindow) prune(now time.Time) {
	i := 0
	for i < len(w.stamps) && now.Sub(w.stamps[i]) >= w.window {
		i++
	}
	w.stamps = w.stamps[i:]
}

// reserve takes a slot if one is free, else returns how long to wait.
func (w *rateWindow) reserve() time.Duration {
	if w == nil || w.limit <= 0 {
		return 0
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	now := w.now()
	w.prune(now)
	if len(w.stamps) < w.limit {
		w.stamps = append(w.stamps, now)
		return 0
	}
	d := w.window - now.Sub(w.stamps[0])
	if d <= 0 {
		d = time.Millisecond
	}
	return d
}

// Wait blocks until a slot is reserved or ctx ends.
func (w *rateWindow) Wait(ctx context.Context) error {
	for {
		d := w.reserve()
		if d == 0 {
			return nil
		}
		t := time.NewTimer(d)
		select {
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		case <-t.C:
		}
	}
}

// TryAcquire reserves a slot without waiting.
func (w *rateWindow) TryAcquire() bool { return w.reserve() == 0 }

// Remaining reports free slots in the current window.
func (w *rateWindow) Remaining() int {
	if w == nil || w.limit <= 0 {
		return 1 << 30
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.prune(w.now())
	return w.limit - len(w.stamps)
}

// Penalize treats the window as full for d after a server-side 429.
func (w *rateWindow) Penalize(d time.Duration) {
	if w == nil || w.limit <= 0 {
		return
	}
	if d <= 0 || d > w.window {
		d = w.window
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	fillAt := w.now().Add(-w.window + d)
	w.stamps = w.stamps[:0]
	for i := 0; i < w.limit; i++ {
		w.stamps = append(w.stamps, fillAt)
	}
}
