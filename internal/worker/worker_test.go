package worker

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

// A wake makes an idle loop look again at once; after an error it waits the backoff and ignores wakes.
func TestLoop(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var wk Waker
	var runs atomic.Int32
	fail := atomic.Bool{}
	go Loop(ctx, &wk, "test", nil, Every(time.Hour), time.Hour, func(context.Context) (bool, error) {
		runs.Add(1)
		if fail.Load() {
			return false, errors.New("boom")
		}
		return false, nil
	})
	waitFor := func(n int32) {
		t.Helper()
		for deadline := time.Now().Add(2 * time.Second); runs.Load() < n; {
			if time.Now().After(deadline) {
				t.Fatalf("runs = %d, want %d", runs.Load(), n)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	waitFor(1)
	fail.Store(true)
	wk.Wake()
	waitFor(2) // the wake ran it again; this run failed
	wk.Wake()
	time.Sleep(50 * time.Millisecond)
	if n := runs.Load(); n != 2 {
		t.Fatalf("a wake during the backoff ran it: %d runs", n)
	}
}
