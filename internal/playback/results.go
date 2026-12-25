package playback

import (
	"context"
	"time"

	"segno/internal/catalog"
	"segno/internal/library"
)

// queue.command and its result (contract §7.9.8, §7.9.9): Segno sends a command to one device's sockets; the device confirms
// with the Segno-Command header (and Segno-Command-Error on failure) on the write that carries it out. Without an
// answer within ResultWait (6 s: 1 s past CommandTTL) the sender gets command.failed {no_answer}. In memory only.

// resultTimeout is ResultWait; tests shorten it.
var resultTimeout = ResultWait

type pendingCommand struct {
	user, sender, target string
	timer                *time.Timer
	done                 chan struct{}
	ok                   bool
	reason               string
	then                 func(ok bool, reason string) // what follows its result (a routed start, Segno's own command)
	start                *routedStart                 // a routed start that granted target a lease (sendStart)
}

// routedStart is the lease a routed start (play, load, switch) granted, with the queue version it was sent at.
type routedStart struct {
	queue, lease string
	version      int64
	at           int64 // when it was sent (ms)
	used         bool  // the target wrote with lease (under s.mu): it plays, keep it
}

// markStartUsed records that device's accepted write used lease, the lease of a pending routed start (not the
// queue version, which another device's edit also moves).
func (s *Service) markStartUsed(user, lease string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, p := range s.pending {
		if k.user == user && p.start != nil && p.start.lease == lease {
			p.start.used = true
		}
	}
}

// startUsed reports whether r's holder wrote with st's lease since the start was sent: recorded by its write, or seen
// in r (it played the queue since then).
func (s *Service) startUsed(st *routedStart, r *row) bool {
	s.mu.Lock()
	used := st.used
	s.mu.Unlock()
	return used || r.playedBy.Valid && r.playedBy.String == r.holder() && r.playedAt.Int64 > st.at
}

// cmdKey keys the pending commands: a command id is the client's choice, so it is looked up per user.
type cmdKey struct{ user, id string }

// commandID is the id a command runs under: the client's own when it is valid and not pending for the user already,
// else a fresh one; the answer's commandId says which (§7.9.5).
func (s *Service) commandID(user, id string) string {
	if validCommandID(id) {
		s.mu.Lock()
		_, busy := s.pending[cmdKey{user, id}]
		s.mu.Unlock()
		if !busy {
			return id
		}
	}
	return newCommandID()
}

// validCommandID: a client's command id is 1 to 64 bytes of [A-Za-z0-9_-] (§7.9.5).
func validCommandID(id string) bool {
	if id == "" || len(id) > 64 {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-') {
			return false
		}
	}
	return true
}

func newCommandID() string { return library.NewID("cmd_") }

// sendCommand publishes queue.command to target and, when a sender waits for it, tracks the result. data needs
// queueId and action; commandId, args, from and expiresAt are filled in. It returns the command id.
func (s *Service) sendCommand(ctx context.Context, user, sender, target string, data map[string]any) string {
	return s.sendTracked(ctx, user, sender, target, data, nil)
}

// sendTracked is sendCommand for a routed start: start is attached to the pending command before it goes out (also to
// Segno's own command, which its caller registered), so its answer can be matched.
func (s *Service) sendTracked(ctx context.Context, user, sender, target string, data map[string]any, start *routedStart) string {
	id := stringOf(data["commandId"]) // a client's id was checked by commandID
	if id == "" {
		id = newCommandID()
	}
	data["commandId"] = id
	key := cmdKey{user, id}
	if data["args"] == nil {
		data["args"] = map[string]any{}
	}
	if _, ok := data["playback"]; !ok {
		data["playback"] = nil
	}
	if _, ok := data["lease"]; !ok {
		data["lease"] = nil
	}
	if sender != "" {
		data["from"] = s.deviceRef(ctx, s.St.R, sender)
	} else {
		data["from"] = nil
	}
	data["expiresAt"] = catalog.FormatTime(s.Now().Add(CommandTTL).UnixMilli())
	// items is a notice of an edit Segno already applied (§7.9.6): nothing for the sender to wait for, so not tracked.
	if sender != "" && sender != target && data["action"] != "stop" && data["action"] != "items" {
		p := &pendingCommand{user: user, sender: sender, target: target, done: make(chan struct{}), start: start}
		if start != nil {
			// Without an answer the lease goes back, unless the target wrote with it meanwhile.
			p.then = func(ok bool, reason string) {
				if !ok && reason == "no_answer" {
					s.dropUnanswered(context.WithoutCancel(ctx), user, target, start)
				}
			}
		}
		s.track(key, p, resultTimeout)
	} else if sender == "" {
		s.mu.Lock()
		if p := s.pending[key]; p != nil { // Segno's own start (end of queue): its revert needs the lease it granted
			p.start = start
			p.target = target // the device the Play rule picked answers it; set before the command goes out
			p.timer.Reset(resultTimeout)
		}
		s.mu.Unlock()
	}
	if s.Push != nil {
		s.Push.Publish(user, target, "queue.command", data)
	}
	s.info("queue.command", "action", data["action"], "queue", data["queueId"], "to", s.deviceName(ctx, s.St.R, target),
		"toClient", s.deviceClient(ctx, s.St.R, target),
		"from", s.deviceName(ctx, s.St.R, sender), "commandId", id)
	return id
}

// answeredKeep is how long a result stays readable for WaitCommand after it came in.
const answeredKeep = 10 * time.Second

// track registers p as the pending command key, failing with no_answer after wait.
func (s *Service) track(key cmdKey, p *pendingCommand, wait time.Duration) {
	s.mu.Lock() // the timer starts after p is in the map, so it always finds it
	s.pending[key] = p
	p.timer = time.AfterFunc(wait, func() { s.finish(key, p, "", false, "no_answer") })
	s.mu.Unlock()
}

// startLease is the lease a pending routed start granted to by ("" when id is not one).
func (s *Service) startLease(user, id, by string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if p := s.pending[cmdKey{user, id}]; p != nil && p.target == by && p.start != nil {
		return p.start.lease
	}
	return ""
}

// CommandResult is called for a write that carries Segno-Command (by = the writing device; reason "" = done).
func (s *Service) CommandResult(user, by, id, reason string) {
	s.resolve(user, id, by, reason == "", reason)
}

// resolve is the result of the user's command id (by = the answering device, "" = Segno itself).
func (s *Service) resolve(user, id, by string, ok bool, reason string) {
	s.finish(cmdKey{user, id}, nil, by, ok, reason)
}

// finish resolves the pending command key; want, when set, is the one its timer belongs to (a later command under the
// same id is left alone).
func (s *Service) finish(key cmdKey, want *pendingCommand, by string, ok bool, reason string) {
	id := key.id
	s.mu.Lock()
	p := s.pending[key]
	if p != nil && (by != "" && by != p.target || want != nil && p != want) {
		p = nil // only the target answers its command, and a timer ends only its own
	}
	var target string
	if p != nil {
		delete(s.pending, key)
		target = p.target // read under s.mu
		if s.answered == nil {
			s.answered = map[cmdKey]*pendingCommand{}
		}
		s.answered[key] = p // a WaitCommand that looks only now still gets the result
		time.AfterFunc(answeredKeep, func() {
			s.mu.Lock()
			if s.answered[key] == p {
				delete(s.answered, key)
			}
			s.mu.Unlock()
		})
	}
	s.mu.Unlock()
	if p == nil {
		return
	}
	p.timer.Stop()
	p.ok, p.reason = ok, reason
	if p.then != nil {
		defer p.then(ok, reason)
	}
	s.handoffResult(key.user, id, ok, reason) // a takeover: move the lease, or keep the old holder
	defer close(p.done)                       // after the event, so a waiter sees it published
	ctx := context.Background()
	who := s.deviceRef(ctx, s.St.R, target)
	client := s.deviceClient(ctx, s.St.R, target)
	if p.sender == "" { // Segno's own command: nobody to tell
		s.info("command result", "commandId", id, "by", who.DeviceName, "byClient", client, "ok", ok, "reason", reason)
		return
	}
	if ok {
		s.publish(p.user, p.sender, "command.done", map[string]any{"commandId": id, "by": who})
		s.info("command.done", "commandId", id, "by", who.DeviceName, "byClient", client)
		return
	}
	s.publish(p.user, p.sender, "command.failed", map[string]any{"commandId": id, "reason": reason, "by": who})
	s.info("command.failed", "commandId", id, "by", who.DeviceName, "byClient", client, "reason", reason)
}

// WaitCommand waits up to d for the result of command id (the web's no-JS forms, contract §7.9.14). known is false for a
// command nobody waits for (already answered, or not a sent command).
func (s *Service) WaitCommand(ctx context.Context, user, id string, d time.Duration) (ok bool, reason string, known bool) {
	s.mu.Lock()
	p := s.pending[cmdKey{user, id}]
	if p == nil {
		p = s.answered[cmdKey{user, id}]
	}
	s.mu.Unlock()
	if p == nil {
		return true, "", false
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-p.done:
		return p.ok, p.reason, true
	case <-t.C:
		return false, "no_answer", true
	case <-ctx.Done():
		return false, "no_answer", true
	}
}

func stringOf(v any) string {
	s, _ := v.(string)
	return s
}
