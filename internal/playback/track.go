package playback

import (
	"context"
	"database/sql"
	"segno/internal/catalog"
	"time"

	"segno/internal/store"
)

// What Segno learns from the holder's writes (contract §7.9.13, §7.9.15): plays (a song counts once per start when its
// played time reaches half its length or 4 minutes; a song of 30 s or less at 90 %), album starts (Recently Played,
// BP-CONN-28), album resume points (Continue Listening), the station's left-early skip rule and the station refill.
// Played time is the holder's forward progress while playing, never seek jumps. The tracking is in memory: a restart
// loses the progress of the songs playing then.

const (
	playMinSong   = 30 * time.Second
	playThreshold = 4 * time.Minute
	startHeard    = 30 * time.Second // a song start this long heard starts its whole album (BP-CONN-28)
	slackMs       = 2000             // a heartbeat may report a little more progress than wall time (clock and buffering)
)

type tracker struct {
	song      string
	startedAt int64 // when the song started: the first write's time minus its position (BP-CONN-39)
	credit    int64
	lastPos   int64
	lastAt    int64
	playing   bool
	counted   bool
	album     string // the album run being heard (station skip rule, Continue Listening)
	heard     int    // its songs counted as plays in this visit
	started   bool   // this song start started its album (albumStart, BP-CONN-28)
	visit     bool   // the album visit started: its resume point may open (BP-CONN-28)
	device    string // the holder of the last write (a play counted by settle)
	// playing when its lease expired: a regrant's write credits the outage as if there had been no expiry
	// (BP-CONN-23)
	expiredPlaying bool
}

// resetTrack starts the tracking anew at r's current item (Segno moved it: a command, an edit, a load, a station
// start). The queue's "listen counted" mark stays only while the item is still a later track of the listened run
// (BP-CONN-22): a move to the run's first track or elsewhere is a new pass.
func (s *Service) resetTrack(r *row) {
	if l := s.listenedIn(r.id); l != "" {
		albums := albumIDs(context.Background(), s.St.R, r.items)
		if r.idx < 0 || r.idx >= len(albums) || albums[r.idx] == nil || *albums[r.idx] != l ||
			r.currentSong() == albumEnds(context.Background(), s.St.R, l).first {
			s.setListened(r.id, "")
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.Now().UnixMilli()
	s.tracks[r.id] = &tracker{song: r.currentSong(), startedAt: now - max(r.pos, 0), lastPos: r.pos, lastAt: now,
		playing: r.state == "playing" && r.leased(), device: r.holder()}
}

// resetLater is resetTrack for a place a switch gives (a load reusing the queue too, BP-Q-05), after the commit and
// under trackMu, once the song playing there until now is settled (old: the live queue before the write; when it is
// r, its tracking would otherwise be replaced unsettled, BP-CONN-06). newVisit: the album or playlist is visited anew
// (a load, a finished queue played again): the queue's listen mark ends (BP-CONN-22), as on a new queue.
func (s *Service) resetLater(ev *events, r, old *row, now int64, newVisit bool) {
	if old != nil && old.id == r.id && old.leased() {
		s.settleLater(ev, old, now)
	}
	cp := *r
	cp.items = append([]string(nil), r.items...)
	ev.then(func(ctx context.Context) {
		s.trackMu.Lock()
		defer s.trackMu.Unlock()
		if newVisit {
			s.setListened(cp.id, "")
		}
		s.resetTrack(&cp)
	})
}

// restartLater is the tracking after a DJ queue's long-break restart (BP-CONN-34 rule 3): the same song from 0:00 is a
// new start (BP-CONN-06), whatever write confirms it (a routed target's state at a position past 0, a heartbeat), so
// the song's credit starts anew while its album visit goes on; a song not tracked is tracked anew.
func (s *Service) restartLater(ev *events, r, old *row, now int64) {
	if old != nil && old.id == r.id && old.leased() {
		s.settleLater(ev, old, now)
	}
	cp := *r
	cp.items = append([]string(nil), r.items...)
	ev.then(func(ctx context.Context) {
		s.trackMu.Lock()
		defer s.trackMu.Unlock()
		s.mu.Lock()
		t := s.tracks[cp.id]
		s.mu.Unlock()
		if t == nil || t.song != cp.currentSong() {
			s.resetTrack(&cp)
			return
		}
		s.restartTrack(cp.id, t, s.Now().UnixMilli())
	})
}

// playTrack is the tracking after a play here on r (playHere): on the song already tracked (a holder's own resume,
// play here elsewhere) it goes on with the time up to now settled, so a pause and resume neither loses the song's
// credit nor counts it twice (BP-CONN-06: once per song start); else it starts anew. A play from 0:00 is a new
// start of the song (contract §7.9.13: a jump back to its start); it keeps the station's album visit. It runs
// after the commit, as it takes trackMu.
func (s *Service) playTrack(ev *events, r *row, wasFinished bool) {
	cp := *r
	ev.then(func(ctx context.Context) {
		s.nudgeResume(ctx, cp.user, runAlbum(ctx, s.St.R, &cp)) // it plays: off the Continue shelf (BP-CONN-22)
		s.trackMu.Lock()
		defer s.trackMu.Unlock()
		s.mu.Lock()
		t := s.tracks[cp.id]
		s.mu.Unlock()
		if t == nil || wasFinished || t.song != cp.currentSong() {
			s.resetTrack(&cp)
			return
		}
		now := s.Now().UnixMilli()
		s.settle(ctx, cp.user, cp.id, cp.items, t, now)
		if album := runAlbum(ctx, s.St.R, &cp); album != "" && s.listenedIn(cp.id) != album && s.albumStart(ctx, cp.user, album, t) {
			s.segnoResume(ctx, cp.user, t.device, album, t.song, t.lastPos, t) // before a restart drops the start
		}
		if cp.pos == 0 {
			t = s.restartTrack(cp.id, t, now)
		}
		t.lastPos, t.lastAt, t.playing, t.device = cp.pos, now, true, cp.holder()
	})
}

// restartTrack replaces t by a new start of its song at now (0:00), in the same album visit. Under trackMu.
func (s *Service) restartTrack(queue string, t *tracker, now int64) *tracker {
	n := &tracker{song: t.song, startedAt: now, lastAt: now, album: t.album, heard: t.heard, visit: t.visit,
		device: t.device}
	s.mu.Lock()
	s.tracks[queue] = n
	s.mu.Unlock()
	return n
}

// settleLater settles r's tracking after the commit when Segno ends or pauses its playing while the holder was alive
// (a lease dropped by a load, a play here elsewhere, a release or an unanswered start; a pause Segno applies),
// unless the tracking was replaced meanwhile. now is the write's time. A lease that ran out credits nothing: the
// holder was silent past the TTL, maybe asleep (BP-CONN-23); the tracking only stops, keeping its last write, so a
// regrant's write can credit the outage.
func (s *Service) settleLater(ev *events, r *row, now int64) {
	s.mu.Lock()
	t := s.tracks[r.id]
	s.mu.Unlock()
	if t == nil {
		return
	}
	user, id := r.user, r.id
	cp := *r // where it stopped, for the album point
	cp.items = append([]string(nil), r.items...)
	expired := r.leased() && r.leaseExpires.Valid && r.leaseExpires.Int64 <= now
	ev.then(func(ctx context.Context) {
		s.trackMu.Lock()
		defer s.trackMu.Unlock()
		s.mu.Lock()
		cur := s.tracks[id]
		s.mu.Unlock()
		switch {
		case cur != t:
		case expired:
			if t.lastAt < now { // not when a regrant's write was tracked first (the sweep's after-work ran late)
				t.expiredPlaying, t.playing = t.playing, false
			}
		default:
			wasPlaying := t.playing
			s.settle(ctx, user, id, cp.items, t, now)
			if wasPlaying && cp.state == "playing" && !cp.finished { // only a stop of playing music
				s.albumStopped(ctx, user, &cp, t)
			}
		}
	})
}

// albumStopped is the album side of a stop Segno makes (settleLater): no holder write follows, so the point is
// written here, from the settled tracking, as a holder's pause would (BP-CONN-22); settle counted an album play
// already, if any (BP-CONN-31). Under trackMu.
func (s *Service) albumStopped(ctx context.Context, user string, r *row, t *tracker) {
	if t.song != r.currentSong() {
		return
	}
	albums := albumIDs(ctx, s.St.R, r.items)
	if r.idx < 0 || r.idx >= len(albums) || albums[r.idx] == nil {
		return
	}
	album := *albums[r.idx]
	ends := albumEnds(ctx, s.St.R, album)
	if !ends.inQueue(r.items) || s.listenedIn(r.id) == album {
		return
	}
	s.albumStart(ctx, user, album, t) // its point is written just below
	s.segnoResume(ctx, user, t.device, album, t.song, t.lastPos, t)
}

// settle credits t with the time since its last write while it was playing, capped by what was left of the song and
// by renewMs + 2 s slack (one heartbeat interval; a longer silence is no evidence of playing), counts the play when
// that reaches the threshold (items: the queue it belongs to), and stops crediting until the next write. Under
// trackMu.
func (s *Service) settle(ctx context.Context, user, queue string, items []string, t *tracker, now int64) {
	if !t.playing || t.song == "" {
		return
	}
	dur := duration(ctx, s.St.R, t.song)
	add := min(max(now-t.lastAt, 0), max(dur-t.lastPos, 0), LeaseRenew.Milliseconds()+slackMs)
	t.credit, t.lastPos, t.lastAt, t.playing = t.credit+add, t.lastPos+add, now, false
	if !t.counted && countsAsPlay(dur, t.credit) {
		t.counted = true
		t.heard++
		s.livePlay(ctx, user, t.device, queue, items, t)
	}
}

// livePlay records t's song as played (recordLivePlay). When that counted an album play of an album whole in items,
// the queue's run is marked listened, so the visit writes no point and starts nothing until it goes back to the
// album's first track (BP-CONN-31, as a listen did under BP-CONN-22); not when a Segno move replaced the tracking
// meanwhile, whose pass is new. Under trackMu.
func (s *Service) livePlay(ctx context.Context, user, device, queue string, items []string, t *tracker) {
	album, whole := s.recordLivePlay(ctx, user, device, queue, t.song, items, t.startedAt, t.credit)
	if !whole {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.tracks[queue] == t {
		s.listened[queue] = album
	}
}

func (s *Service) forgetTrack(id string) {
	s.mu.Lock()
	delete(s.tracks, id)
	delete(s.listened, id)
	s.mu.Unlock()
}

// listenedIn is the album whose listen the queue's current run counted (BP-CONN-22): kept per queue, not per tracker,
// so a Segno move, a replay after the end or a trip to the next album and back neither writes its point again nor
// counts a second listen. It is cleared when the run's first track plays again (a new pass), and lost on a
// restart.
func (s *Service) listenedIn(queue string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.listened[queue]
}

func (s *Service) setListened(queue, album string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if album == "" {
		delete(s.listened, queue)
	} else {
		s.listened[queue] = album
	}
}

// afterHolderWrite updates the tracking for one holder write (before → after) and does what follows from it: the
// station refill after a track change runs once the tracking is done, outside trackMu (its write's after-work may
// settle a tracker, settleLater). regranted: the write got its expired lease back (regrant).
func (s *Service) afterHolderWrite(ctx context.Context, user, device string, before, after *row, in PlaybackInput, regranted bool) {
	if after.id == "" {
		return
	}
	s.trackWrite(ctx, user, device, before, after, in, regranted)
	if in.Kind == "track" {
		s.refill(ctx, user, device, after.id)
	}
}

// trackWrite is the tracking step of afterHolderWrite: plays, the station skip rule, album resume points.
func (s *Service) trackWrite(ctx context.Context, user, device string, before, after *row, in PlaybackInput, regranted bool) {
	s.trackMu.Lock() // one holder write at a time; tracker fields are only touched under trackMu
	defer s.trackMu.Unlock()
	now := s.Now().UnixMilli()
	s.mu.Lock()
	t := s.tracks[after.id]
	if t == nil || t.song != before.currentSong() { // by the song: Segno's own index shifts keep it
		t = &tracker{song: before.currentSong(), startedAt: now - max(before.pos, 0), lastPos: before.pos, lastAt: now,
			playing: before.state == "playing"}
		s.tracks[after.id] = t
	}
	s.mu.Unlock()

	if regranted && t.expiredPlaying {
		t.playing = true // the lease came back: credit the outage as if there had been no expiry (BP-CONN-23)
	}
	t.expiredPlaying = false
	t.device = device
	durBefore := duration(ctx, s.St.R, t.song)
	// A track write is a song change, except cause resume to the item already current: the holder goes on with the song
	// after a play here or a takeover, which keeps the song's start (BP-CONN-33).
	changed := in.Kind == "track" && !(in.Cause == "resume" && after.idx == before.idx &&
		after.currentSong() == before.currentSong())
	creditBefore := t.credit
	// Credit the time since the last write while it was playing.
	if t.playing && t.song != "" {
		elapsed := max(now-t.lastAt, 0)
		switch {
		case changed || in.Kind == "seek" || in.Kind == "state" && after.finished:
			// a song left, a seek, or the queue's end (whatever position the finishing write carries)
			t.credit += min(elapsed, max(durBefore-t.lastPos, 0))
		default:
			if d := after.pos - t.lastPos; d > 0 {
				t.credit += min(d, elapsed+slackMs)
			}
		}
	}
	if !t.counted && t.song != "" && countsAsPlay(durBefore, t.credit) {
		t.counted = true
		t.heard++
		s.livePlay(ctx, user, device, after.id, before.items, t) // an album play marks the run listened
	}
	listened := s.listenedIn(after.id)

	albums := albumIDs(ctx, s.St.R, after.items)
	albumAt := func(items []*string, i int) string {
		if i >= 0 && i < len(items) && items[i] != nil {
			return *items[i]
		}
		return ""
	}
	bAlbums := albums
	if !equal(before.items, after.items) {
		bAlbums = albumIDs(ctx, s.St.R, before.items)
	}
	prevAlbum := albumAt(bAlbums, before.idx)
	if t.album == "" {
		t.album = prevAlbum // a reset tracker has no album yet
	}
	prevStart, prevEnd := runBounds(bAlbums, before.idx) // the station skip rule's album run
	prevEnds := albumEnds(ctx, s.St.R, prevAlbum)
	prevWhole := prevAlbum != "" && prevEnds.inQueue(before.items)
	prevLast := prevWhole && before.currentSong() == prevEnds.last
	// The song just credited reached 30 s: its album is started (BP-CONN-28), unless the play above counted its
	// album play (which moved lastStartedAt itself, BP-CONN-31).
	startedNow := prevWhole && listened != prevAlbum && s.albumStart(ctx, user, prevAlbum, t)
	leftAt := min(t.lastPos+t.credit-creditBefore, durBefore) // where the credited song was left
	// Back to 0:00 on the same song (a seek, or playing from 0:00 after a stop or pause) is a new start.
	if !changed && after.pos == 0 && (in.Kind == "seek" || (in.Kind == "state" && after.state == "playing" && !t.playing)) {
		t = s.restartTrack(after.id, t, now)
	}
	// The start opens the point where it plays, unless the album play just counted. A pause or stop writes it
	// below, and so does a move to the next item (+1); a jump elsewhere leaves it at the song left.
	if startedNow {
		switch {
		case !changed && !(in.Kind == "state" && after.state != "playing"):
			s.segnoResume(ctx, user, device, prevAlbum, after.currentSong(), after.pos, t)
		case changed && after.idx != before.idx+1 && !(prevLast && t.counted && prevAlbum != albumAt(albums, after.idx)):
			s.segnoResume(ctx, user, device, prevAlbum, before.currentSong(), leftAt, t)
		}
	}
	if changed {
		nextAlbum := albumAt(albums, after.idx)
		if prevAlbum != nextAlbum {
			// Left an album by the user's hand (cause next, previous or jump): the station skip rule (§7.9.5) when it
			// was left before its last track with fewer than half its tracks heard. The album's resume point stays
			// (BP-CONN-28).
			byHand := in.Cause == "next" || in.Cause == "previous" || in.Cause == "jump"
			if st := after.stationID(); st != "" && prevAlbum != "" && t.album == prevAlbum && byHand {
				// Only a whole album counts (BP-CONN-40): one split by an edit (its items not all in this run) or
				// queued in part by hand (fewer items than the station queues) never does.
				run := prevEnd - prevStart + 1
				if before.idx < prevEnd && t.heard*2 < run && s.Cat != nil && countAlbum(bAlbums, prevAlbum) == run &&
					run >= albumSize(ctx, s.St.R, prevAlbum) {
					if err := s.recordSkip(ctx, user, st, prevAlbum, s.Now()); err != nil {
						s.info("station skip", "err", err)
					} else {
						s.info("station skip", "queue", after.id, "station", st, "album", prevAlbum, "heard", t.heard)
					}
				}
			}
			// A jump away from the album's played last track ends its point too (BP-CONN-28 rule 4); a move to the
			// next item is handled below.
			if prevLast && listened != prevAlbum && after.idx != before.idx+1 && t.counted {
				s.dropResume(ctx, user, prevAlbum)
			}
		}
		// Continue Listening (contract §7.9.15), only for an album with all its tracks in the queue (BP-CONN-27).
		if after.idx == before.idx+1 && prevAlbum != "" {
			switch {
			case nextAlbum == prevAlbum:
				if listened != nextAlbum && prevEnds.inQueue(after.items) {
					s.segnoResume(ctx, user, device, nextAlbum, after.currentSong(), 0, t)
				}
			case prevLast:
				// The album's last track was left without an album play: the point stays at the last track, unless
				// that track counted as a play, which leaves nothing to resume (BP-CONN-28 rule 4). After an album
				// play there is no point to keep.
				if listened != prevAlbum {
					s.leftLast(ctx, user, device, prevAlbum, prevEnds.last, t)
				}
			case prevWhole && listened != prevAlbum:
				// Another song between the album's tracks (BP-CONN-27): the point moves to the album's next track in the
				// queue with the visit's credit, so the album is picked up again after the interruption.
				// With none of its tracks later in the queue (its order edited), the point stays at the song left.
				if next := nextOfAlbum(after.items, albums, after.idx, prevAlbum); next != "" {
					s.segnoResume(ctx, user, device, prevAlbum, next, 0, t)
				} else {
					s.segnoResume(ctx, user, device, prevAlbum, before.currentSong(), leftAt, t)
				}
			}
		}
		album := nextAlbum
		n := &tracker{song: after.currentSong(), startedAt: now - max(after.pos, 0), album: album, device: device}
		if album == t.album {
			n.heard, n.visit = t.heard, t.visit
		}
		t = n
		s.mu.Lock()
		s.tracks[after.id] = t
		s.mu.Unlock()
	}
	album := albumAt(albums, after.idx)
	ends := albumEnds(ctx, s.St.R, album)
	whole := album != "" && ends.inQueue(after.items)
	if changed && listened != "" && listened == album && after.currentSong() == ends.first {
		// The listened run's first track plays again (repeat all, or a replay from the start): a new pass, which
		// starts a point only once it is started again (30 s heard) and may count a new listen.
		s.setListened(after.id, "")
		listened, t.heard, t.visit = "", 0, false
	}
	if in.Kind == "state" && after.state != "playing" && whole && listened != album {
		if after.finished && after.currentSong() == ends.last {
			s.leftLast(ctx, user, device, album, ends.last, t) // the queue ended on the album's last track (BP-CONN-28)
		} else {
			s.segnoResume(ctx, user, device, album, after.currentSong(), after.pos, t)
		}
	}
	if in.Kind == "state" && after.state == "playing" && before.state != "playing" && whole {
		s.nudgeResume(ctx, user, album) // it starts playing: the shelf leaves it out now (BP-CONN-22)
	}
	t.lastPos, t.lastAt, t.playing = after.pos, now, after.state == "playing" && after.leased()
}

// runBounds is the album run around index i (consecutive items of one album; contract §7.9.15).
func runBounds(albums []*string, i int) (int, int) {
	if i < 0 || i >= len(albums) || albums[i] == nil {
		return i, i
	}
	a := *albums[i]
	start, end := i, i
	for start > 0 && albums[start-1] != nil && *albums[start-1] == a {
		start--
	}
	for end+1 < len(albums) && albums[end+1] != nil && *albums[end+1] == a {
		end++
	}
	return start, end
}

// albumTracks is an album's live tracks: the first and last in album order (disc, track, sort title, id: the
// include=songs order) and the set. Empty for "" or an album without live tracks.
type albumTracks struct {
	first, last string
	ids         map[string]bool
}

func albumEnds(ctx context.Context, db q, album string) albumTracks {
	t := albumTracks{ids: map[string]bool{}}
	if album == "" {
		return t
	}
	rows, err := db.QueryContext(ctx, "SELECT id FROM songs WHERE album_id = ? AND removed_at IS NULL "+
		"ORDER BY disc, track IS NULL, track, sort_key, id", album)
	if err != nil {
		return t
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if rows.Scan(&id) == nil {
			if t.first == "" {
				t.first = id
			}
			t.last, t.ids[id] = id, true
		}
	}
	return t
}

// inQueue reports whether every live track of the album is somewhere in items, in any order, other songs allowed in
// between (BP-CONN-27), for an album of two or more tracks. Only such an
// album writes or deletes its resume point and counts listens: a playlist or mix with a few of its songs leaves
// Continue Listening alone.
func (t albumTracks) inQueue(items []string) bool {
	if len(t.ids) < 2 {
		return false
	}
	seen := map[string]bool{}
	for _, id := range items {
		if t.ids[id] {
			seen[id] = true
		}
	}
	return len(seen) == len(t.ids)
}

// nextOfAlbum is the first item of album after index i (queue order), "" when none follows.
func nextOfAlbum(items []string, albums []*string, i int, album string) string {
	for j := i + 1; j < len(items) && j < len(albums); j++ {
		if albums[j] != nil && *albums[j] == album {
			return items[j]
		}
	}
	return ""
}

// leftLast is the album's point when its run is left at its last track (a move to another album, or the queue's end)
// without an album play (BP-CONN-28 rule 4): it stays at the last track at 0:00 while that track did not count as a
// play (t, its tracking: skipped or left early), and is deleted once it did, since resuming would only replay the
// song just heard. The album keeps lastStartedAt and stays unfinished in Recently Played. Under trackMu.
func (s *Service) leftLast(ctx context.Context, user, device, album, last string, t *tracker) {
	if !t.counted || t.song != last {
		s.segnoResume(ctx, user, device, album, last, 0, t)
		return
	}
	s.dropResume(ctx, user, album)
}

// segnoResume writes the album's resume point at song and pos (Continue Listening by Segno). A visit starts a point only once it started (30 s of a song heard,
// albumStart; BP-CONN-28); an existing point is updated in any case.
func (s *Service) segnoResume(ctx context.Context, user, device, album, song string, pos int64, t *tracker) {
	if s.Cat == nil || album == "" || song == "" {
		return
	}
	_, order, err := s.albumOrder(ctx, user, album, true)
	if err != nil {
		return
	}
	idx := -1
	for i, id := range order {
		if id == song {
			idx = i
			break
		}
	}
	if idx < 0 {
		return
	}
	if _, err := s.putResume(ctx, user, device, album, song, idx, pos, t.visit); err != nil {
		s.info("album resume", "album", album, "err", err)
	}
}

// nudgeResume sends resume.updated for the album's point, unchanged, when the album starts or stops being the
// now-playing album (BP-CONN-22), so the apps refresh Continue Listening. Nothing when it has no point.
func (s *Service) nudgeResume(ctx context.Context, user, album string) {
	if album == "" {
		return
	}
	p, err := s.GetResume(ctx, user, album)
	if err != nil || p == nil {
		return
	}
	s.publish(user, "", "resume.updated", p.bare())
}

// runAlbum is the album of r's current item when all the album's tracks are in r (the albums that keep resume points,
// BP-CONN-27), else "".
func runAlbum(ctx context.Context, db q, r *row) string {
	if r == nil || r.idx < 0 || r.idx >= len(r.items) {
		return ""
	}
	album := albumIDs(ctx, db, r.items[r.idx:r.idx+1])[0] // the current song's only
	if album == nil || !albumEnds(ctx, db, *album).inQueue(r.items) {
		return ""
	}
	return *album
}

// NowPlayingAlbum is the album of the live queue's current whole-album run while it plays or is paused inside the
// resume window (BP-CONN-22): Continue Listening leaves it out, sort=recent puts it first with
// progress playing (BP-CONN-28). "" when there is none.
func (s *Service) NowPlayingAlbum(ctx context.Context, user string) string {
	r, err := liveRow(ctx, s.St.R, user)
	if err != nil {
		return ""
	}
	return s.nowPlayingAlbum(ctx, s.St.R, user, r)
}

// nowPlayingAlbum is NowPlayingAlbum for the live row r read in db (also the live view's nowPlayingAlbumId, §7.9.3).
func (s *Service) nowPlayingAlbum(ctx context.Context, db q, user string, r *row) string {
	if r == nil || r.finished {
		return ""
	}
	now := s.Now().UnixMilli()
	if !(r.leased() && r.state == "playing") {
		ls := getLiveState(ctx, db, user)
		if !ls.pausedAt.Valid || now >= ls.pausedAt.Int64+s.ResumeWindow.Milliseconds() {
			return ""
		}
	}
	return runAlbum(ctx, db, r)
}

// albumStart starts album (BP-CONN-28) when t, a song start of it, has 30 s heard (a song of 30 s or less: 90 %,
// where it counts as a play) and has not started it yet: the visit may open its point, and the album's and its
// artists' lastStartedAt move to now (startAlbum). true when it started it now. The caller checked that the album is
// whole in the queue and its listen not counted in this pass. Under trackMu.
func (s *Service) albumStart(ctx context.Context, user, album string, t *tracker) bool {
	if t.started || album == "" || t.song == "" {
		return false
	}
	need := startHeard.Milliseconds()
	if dur := duration(ctx, s.St.R, t.song); dur > 0 && dur <= playMinSong.Milliseconds() {
		need = dur * 9 / 10
	}
	if t.credit < need || !s.startAlbum(ctx, user, album) {
		return false
	}
	t.started, t.visit = true, true
	return true
}

// startAlbum sets user's lastStartedAt of the album and of its own artists to now (markStarted) and sends
// userdata.updated for the album (BP-CONN-28). false when the write failed: the caller tries again on the next write.
func (s *Service) startAlbum(ctx context.Context, user, album string) bool {
	at := s.Now().UnixMilli()
	if err := s.St.WriteSeq(ctx, func(tx *store.Tx) error { return markStarted(tx, user, album, at) }); err != nil {
		s.info("album start", "album", album, "err", err)
		return false
	}
	s.publishAlbum(ctx, user, album)
	return true
}

// markStarted moves user's lastStartedAt of the album and of its own artists (album artists, not for a compilation)
// to at in tx, a user-data change in the feed like a play (BP-CONN-28): an album start, and a listen.
func markStarted(tx *store.Tx, user, album string, at int64) error {
	const set = "last_started_at = max(coalesce(last_started_at, 0), ?)"
	if err := catalog.TouchUserdata(tx, "albums", user, album, set, at); err != nil {
		return err
	}
	rows, err := tx.Query("SELECT DISTINCT aa.artist_id FROM album_artists aa JOIN albums al ON al.id = aa.album_id "+
		"WHERE aa.album_id = ? AND aa.role = 1 AND NOT coalesce(json_extract(al.doc, '$.isCompilation'), 0) "+
		"ORDER BY aa.artist_id", album)
	if err != nil {
		return err
	}
	var artists []string
	for rows.Next() {
		var a string
		if err := rows.Scan(&a); err != nil {
			rows.Close()
			return err
		}
		artists = append(artists, a)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, a := range artists { // each row its own sequence number (the feed pages by ud_seq)
		if err := catalog.TouchUserdata(tx, "artists", user, a, set, at); err != nil {
			return err
		}
	}
	return nil
}

// publishAlbum sends userdata.updated to user's devices for the album after Segno wrote user's user data: an album
// start (lastStartedAt, BP-CONN-28) or an album play (playCount, lastPlayedAt, lastListenedAt; BP-CONN-30, BP-CONN-31).
func (s *Service) publishAlbum(ctx context.Context, user, album string) {
	var rating, plays int
	var starred, played, started, listened sql.NullInt64
	if err := s.St.R.QueryRowContext(ctx, "SELECT rating, starred_at, play_count, last_played_at, last_started_at, "+
		"last_listened_at FROM user_albums WHERE user_id = ? AND album_id = ?", user, album).
		Scan(&rating, &starred, &plays, &played, &started, &listened); err != nil {
		return // no event of zeroed fields (BP-CONN-30)
	}
	s.publish(user, "", "userdata.updated", map[string]any{"kind": "album", "id": album, "rating": rating,
		"starredAt": optTime(starred), "playCount": plays, "lastPlayedAt": optTime(played),
		"lastStartedAt": optTime(started), "lastListenedAt": optTime(listened), "updatedBy": nil})
}

// albumSize is the number of songs a station queues of album: those not removed or hidden (Catalog.Album).
func albumSize(ctx context.Context, db q, album string) int {
	n := 0
	db.QueryRowContext(ctx, "SELECT count(*) FROM songs WHERE album_id = ? AND removed_at IS NULL AND hidden_at IS NULL", album).Scan(&n)
	return n
}

// countAlbum is the number of items of album in albums.
func countAlbum(albums []*string, album string) int {
	n := 0
	for _, a := range albums {
		if a != nil && *a == album {
			n++
		}
	}
	return n
}
