package push

import (
	"context"
	"time"
)

// Debounce runs fn at most once per every after a poke, with the latest state (fn reads it when it runs): the
// library.changed rule of contract §11.2 ("at most one per 2 s; the latest cursor wins"). poke never blocks.
func Debounce(ctx context.Context, every time.Duration, fn func()) (poke func()) {
	ch := make(chan struct{}, 1)
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-ch:
			}
			fn()
			select {
			case <-ctx.Done():
				return
			case <-time.After(every):
			}
		}
	}()
	return func() {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}
