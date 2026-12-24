// Package worker is the one loop every background worker runs: gain, waveforms, accents,
// artwork, artist names and the inbox. Work while there is work; then sleep until a wake (a scan
// commit, a request) or the idle time; after an error, wait the backoff and ignore wakes, so a broken item or tool
// cannot spin.
package worker

import (
	"context"
	"log/slog"
	"sync"
	"time"
)

// Waker wakes every loop waiting on it. The zero value is ready.
type Waker struct {
	mu sync.Mutex
	ch chan struct{}
}

// Wake makes every waiting loop look now.
func (w *Waker) Wake() {
	w.mu.Lock()
	if w.ch != nil {
		close(w.ch)
	}
	w.ch = make(chan struct{})
	w.mu.Unlock()
}

// wait is the channel the next Wake closes; taken before looking for work, so a wake during the look is not lost.
func (w *Waker) wait() <-chan struct{} {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.ch == nil {
		w.ch = make(chan struct{})
	}
	return w.ch
}

// Every is a fixed idle time for Loop.
func Every(d time.Duration) func() time.Duration { return func() time.Duration { return d } }

// Loop runs once until ctx ends. once reports whether it did work: then it runs again at once; else Loop sleeps until
// a wake or idle() (asked after each look, so it can follow a countdown); after an error (logged as name) it waits
// backoff.
func Loop(ctx context.Context, wk *Waker, name string, log *slog.Logger, idle func() time.Duration, backoff time.Duration,
	once func(context.Context) (bool, error)) {
	for {
		wake := wk.wait()
		did, err := once(ctx)
		if ctx.Err() != nil {
			return
		}
		var sleep <-chan struct{}
		var wait time.Duration
		switch {
		case err != nil:
			if log != nil {
				log.Error(name, "err", err)
			}
			wait = backoff
		case did:
			continue
		default:
			sleep, wait = wake, idle()
		}
		select {
		case <-ctx.Done():
			return
		case <-sleep:
		case <-time.After(wait):
		}
	}
}
