package playback

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"time"
)

// repeatKeep is how long the answer of a command, edit or transfer is kept for a repeat (BP-CONN-38). Shorter than
// LeaseTTL - LeaseRenew, so a lease in a repeated answer lasts until its holder's first heartbeat. Tests shorten it.
var repeatKeep = 30 * time.Second

// repeatKey names one request: a repeat is the same device, commandId, call and body.
type repeatKey struct {
	user, device, id string
	body             [sha256.Size]byte
}

// repeatable is a request with a commandId: running, or answered less than repeatKeep ago.
type repeatable struct {
	done chan struct{} // closed once res and err are set
	res  *CommandResult
	err  error
}

// once runs a request that carries a commandId, or answers a repeat of it (a connection lost before the answer makes
// HTTP clients send again) without running it. A first run goes on when its connection is lost. A refused request is
// not kept, except no_player: a load or switch it answers has made its queue live (§7.9.7). Without a valid id the
// request just runs.
func (s *Service) once(ctx context.Context, user, device, id, call string, in any,
	run func(context.Context) (*CommandResult, error)) (*CommandResult, error) {
	if device == "" || !validCommandID(id) {
		return run(ctx)
	}
	body, err := json.Marshal(in)
	if err != nil {
		return nil, err
	}
	key := repeatKey{user, device, id, sha256.Sum256(append([]byte(call+"\n"), body...))}
	s.mu.Lock()
	first := s.repeats[key]
	if first == nil {
		p := &repeatable{done: make(chan struct{}), err: errors.New("the first request did not finish")}
		s.repeats[key] = p
		s.mu.Unlock()
		defer func() {
			forget := func() { s.mu.Lock(); delete(s.repeats, key); s.mu.Unlock() }
			var ec *ErrCode
			if p.err == nil || errors.As(p.err, &ec) && ec.Code == "no_player" {
				time.AfterFunc(repeatKeep, forget)
			} else {
				forget()
			}
			close(p.done)
		}()
		p.res, p.err = run(context.WithoutCancel(ctx))
		return p.res, p.err
	}
	s.mu.Unlock()
	select {
	case <-first.done:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	s.info("repeated request", "call", call, "commandId", id, "device", s.deviceName(ctx, s.St.R, device),
		"client", s.deviceClient(ctx, s.St.R, device), "err", errString(first.err))
	if first.err != nil {
		return first.res, first.err
	}
	return s.answerAgain(ctx, user, device, *first.res)
}

// answerAgain is a kept answer with the queue and the lease as they are now. A play_here whose lease is gone (another
// device plays, or the queue was paused, since) becomes applied: the device must not start.
func (s *Service) answerAgain(ctx context.Context, user, device string, res CommandResult) (*CommandResult, error) {
	if res.Queue == nil {
		return &res, nil
	}
	r, err := load(ctx, s.St.R, user, res.QueueID)
	if err != nil {
		return nil, err
	}
	res.Queue = s.render(ctx, s.St.R, r, device, true)
	if res.Lease != nil {
		if r.leased() && r.leaseID.String == *res.Lease.LeaseID {
			res.Lease = res.Queue.Lease
		} else {
			res.Lease, res.Target, res.Outcome = nil, nil, "applied"
		}
	}
	return &res, nil
}
