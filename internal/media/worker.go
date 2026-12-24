package media

import (
	"context"
	"log/slog"
	"time"

	"segno/internal/worker"
)

// The media workers run worker.Loop (one loop for every background worker).
type waker = worker.Waker

func loop(ctx context.Context, wk *waker, name string, log *slog.Logger, idle, backoff time.Duration,
	once func(context.Context) (bool, error)) {
	worker.Loop(ctx, wk, name, log, worker.Every(idle), backoff, once)
}

// Worker timings (constants, REQ-OPS-01).
const (
	workerIdle    = 10 * time.Minute // a safety net: scans and requests wake the workers
	workerBackoff = time.Minute
)
