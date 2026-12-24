package media

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"segno/internal/library"
	"segno/internal/store"
)

// Names asks the tracker for the canonical name of artists with several spellings (library/
// canonical.go), one at a time in the background, after scan commits. A failed lookup is not repeated until the next
// start (or a new spelling); the spelling rule stays meanwhile.
type Names struct {
	St      *store.Store
	Tracker interface {
		ArtistName(ctx context.Context, artistID string) (string, error)
	}
	Log *slog.Logger
	Now func() time.Time

	mu     sync.Mutex
	wk     waker
	failed map[string]string // artist id -> the spellings that failed
}

func NewNames(st *store.Store, tr *Tracker, log *slog.Logger) *Names {
	return &Names{St: st, Tracker: tr, Log: log, Now: time.Now, failed: map[string]string{}}
}

// Wake makes it look now.
func (n *Names) Wake() { n.wk.Wake() }

// Once asks for every due artist and reports how many names it stored.
func (n *Names) Once(ctx context.Context) (int, error) {
	due, err := library.CanonicalDue(ctx, n.St)
	if err != nil {
		return 0, err
	}
	stored := 0
	for _, ask := range due {
		n.mu.Lock()
		skip := n.failed[ask.ID] == ask.Spellings
		n.mu.Unlock()
		if skip {
			continue
		}
		name, err := n.Tracker.ArtistName(ctx, ask.ExtID)
		if ctx.Err() != nil {
			return stored, ctx.Err()
		}
		if err != nil {
			n.mu.Lock()
			n.failed[ask.ID] = ask.Spellings
			n.mu.Unlock()
			if n.Log != nil {
				n.Log.Warn("artist name from the tracker", "artist", ask.ID, "trackerId", ask.ExtID, "err", err)
			}
			continue
		}
		if err := library.SetCanonical(ctx, n.St, ask, name, n.Now().UnixMilli()); err != nil {
			return stored, err
		}
		stored++
	}
	return stored, nil
}

// Run looks for due artists until ctx ends: after each round it waits for a wake (a scan commit) or an hour.
func (n *Names) Run(ctx context.Context) {
	go loop(ctx, &n.wk, "artist names", n.Log, time.Hour, time.Hour, func(ctx context.Context) (bool, error) {
		_, err := n.Once(ctx)
		return false, err
	})
}
