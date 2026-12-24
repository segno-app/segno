package web

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"segno/internal/auth"
	"segno/internal/catalog"
	"segno/internal/playback"
)

// The web page's Connect remote (contract §7.9.14): the live queue is a card at the
// top of the Queues page; every page knows whether something plays (the nav's equalizer glyph, the album page's
// playing row). The web never plays audio. Cookie routes call the same services as the API, as device admin-web:
// GET /live/events (WebSocket), POST /live/command and POST /live/transfer, which answer JSON to the page script and
// 303 back to /queues to a plain form.

// liveNav is what every page shows of the live view.
type liveNav struct {
	Playing bool   // the live queue plays
	SongID  string // its current song (the album page's playing row)
	Device  string
	PosMs   int64
}

func (s *Pages) liveNav(r *http.Request, u auth.User) liveNav {
	var n liveNav
	if s.Play == nil {
		return n
	}
	l, err := s.Play.Live(r.Context(), u.ID, webDevice(u))
	if err != nil || l.Queue == nil || l.Queue.State != "playing" || l.Queue.Lease == nil || l.Queue.Now == nil {
		return n
	}
	return liveNav{Playing: true, SongID: l.Queue.Now.SongID, Device: l.Queue.Lease.DeviceName, PosMs: l.Queue.PositionMsAt}
}

// queueTitle is a queue's title: the item at its cursor, the album name inside an album run, else the song title
// (queues have no names for display, contract §7.9.15).
func queueTitle(q *playback.Queue, songs map[string]*catalog.Song) string {
	if q.CurrentSongID == nil {
		return "Empty queue"
	}
	so := songs[*q.CurrentSongID]
	if so == nil {
		return "Unavailable song"
	}
	if q.AlbumIDs != nil {
		ids, i := *q.AlbumIDs, q.CurrentIndex
		same := func(j int) bool { return j >= 0 && j < len(ids) && ids[j] != nil && *ids[j] == so.AlbumID }
		if same(i-1) || same(i+1) {
			return so.AlbumName
		}
	}
	return so.Title
}

// ago is a relative date ("6 days ago"), like the apps.
func (s *Pages) ago(ts string) string {
	t, err := time.Parse("2006-01-02T15:04:05.000Z", ts)
	if err != nil {
		return ""
	}
	if a := fmtAgo(s.Now().Sub(t)); a != "now" {
		return a
	}
	return "just now"
}

// errorText is the sentence for a ?error= code of a form post (contract §7.9.14), never the code.
func errorText(code, device string) string {
	if device == "" {
		device = "The device"
	}
	switch code {
	case "no_answer":
		return device + " didn't respond. Try again or pick another device."
	case "cannot_play":
		return device + " couldn't start playback."
	case "song_unavailable":
		return device + " couldn't play that song. Try another one."
	case "device_offline":
		return device + " is offline. Pick another device."
	case "index_mismatch":
		return "The queue changed in the meantime. Try again."
	case "end_of_queue":
		return "That's the end of the queue."
	case "empty_queue":
		return "The queue is empty. Play something first."
	case "not_found":
		return "That queue no longer exists."
	}
	return "That didn't work. Try again."
}

// liveEvents is GET /live/events: the push channel for the page script, with the web session.
func (s *Pages) liveEvents(w http.ResponseWriter, r *http.Request, u auth.User) {
	if s.Push == nil {
		http.NotFound(w, r)
		return
	}
	s.Push.ServeShared(w, r, u.ID, webDevice(u)) // one connection per tab
}

func isJSON(r *http.Request) bool {
	return strings.HasPrefix(r.Header.Get("Content-Type"), "application/json")
}

// liveCommand is POST /live/command: the remote's buttons, the rows' "Play from here" and "Make live".
func (s *Pages) liveCommand(w http.ResponseWriter, r *http.Request, u auth.User) {
	var in playback.CommandInput
	if isJSON(r) {
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			http.Error(w, "bad JSON", http.StatusBadRequest)
			return
		}
	} else {
		in.Action, in.QueueID, in.CommandID = r.PostFormValue("action"), r.PostFormValue("queueId"), r.PostFormValue("commandId")
		in.PlaylistID, in.AlbumID = r.PostFormValue("playlistId"), r.PostFormValue("albumId")
		if v := r.PostFormValue("index"); v != "" {
			if n, err := strconv.Atoi(v); err == nil {
				in.Index = &n
			}
		}
		if v := r.PostFormValue("songId"); v != "" {
			in.SongID = &v
		}
		if v := r.PostFormValue("positionMs"); v != "" {
			if n, err := strconv.ParseInt(v, 10, 64); err == nil {
				in.PositionMs = &n
			}
		} else if v := r.PostFormValue("position"); v != "" { // the no-JS seek: m:ss or seconds
			if ms, ok := parseClock(v); ok {
				in.PositionMs = &ms
			}
		}
	}
	if in.Action == "restart" { // the finished card's Play again: back to the first item, then Play by the Play rule
		idx, pos := 0, int64(0)
		jump := playback.CommandInput{Action: "jump", Index: &idx, PositionMs: &pos}
		if in.CommandID != "" {
			jump.CommandID = in.CommandID + "-jump" // a repeat of the request does not go back to the start again
		}
		if res, err := s.Play.Command(r.Context(), u.ID, webDevice(u), jump); err != nil {
			s.liveAnswer(w, r, u, res, err, "")
			return
		}
		in = playback.CommandInput{Action: "play", CommandID: in.CommandID}
	}
	res, err := s.Play.Command(r.Context(), u.ID, webDevice(u), in)
	s.liveAnswer(w, r, u, res, err, "")
}

// liveTransfer is POST /live/transfer: the output menu.
func (s *Pages) liveTransfer(w http.ResponseWriter, r *http.Request, u auth.User) {
	var in struct {
		ToDeviceID string `json:"toDeviceId"`
		CommandID  string `json:"commandId"`
	}
	if isJSON(r) {
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			http.Error(w, "bad JSON", http.StatusBadRequest)
			return
		}
	} else {
		in.ToDeviceID, in.CommandID = r.PostFormValue("toDeviceId"), r.PostFormValue("commandId")
	}
	res, err := s.Play.Transfer(r.Context(), u.ID, webDevice(u), in.ToDeviceID, in.CommandID)
	s.liveAnswer(w, r, u, res, err, in.ToDeviceID)
}

// liveAnswer is the API's answer for the script, or a 303 to /queues for a form. A form post that was sent to a
// device waits up to the result timeout for its answer, since the page cannot get it later. toDevice is the device a
// transfer asked for: a device_offline error names it.
func (s *Pages) liveAnswer(w http.ResponseWriter, r *http.Request, u auth.User, res *playback.CommandResult, err error,
	toDevice string) {
	code, device := "", ""
	var ec *playback.ErrCode
	var c *playback.ErrConflict
	switch {
	case errors.As(err, &ec):
		code = ec.Code
	case errors.As(err, &c):
		code = c.Code
	case errors.Is(err, playback.ErrNotFound):
		code = "not_found"
	case err != nil:
		code = "invalid_request"
	}
	if isJSON(r) {
		w.Header().Set("Content-Type", "application/json")
		if err != nil {
			status := http.StatusBadRequest
			body := map[string]any{"code": code}
			if ec != nil {
				status = ec.Status
				body["title"] = ec.Title
				if ec.Devices != nil {
					body["devices"] = ec.Devices
				}
			} else if c != nil {
				status = http.StatusConflict
			} else if code == "not_found" {
				status = http.StatusNotFound
			}
			w.WriteHeader(status)
			json.NewEncoder(w).Encode(body)
			return
		}
		w.WriteHeader(http.StatusAccepted)
		json.NewEncoder(w).Encode(res)
		return
	}
	if code == "device_offline" {
		device = toDevice
	}
	if err == nil && res != nil && res.Outcome == "sent" {
		if res.Target != nil {
			device = res.Target.DeviceID
		}
		if ok, reason, known := s.Play.WaitCommand(r.Context(), u.ID, res.CommandID, playback.ResultWait); known && !ok {
			code = reason
		}
	}
	q := url.Values{}
	switch code {
	case "":
	case "no_player":
		q.Set("output", "no_player")
	default:
		q.Set("error", code)
		if device != "" {
			q.Set("device", device)
		}
	}
	to := "/queues"
	if len(q) > 0 {
		to += "?" + q.Encode()
	}
	http.Redirect(w, r, to, http.StatusSeeOther)
}

// parseClock reads "m:ss" or seconds as milliseconds.
func parseClock(v string) (int64, bool) {
	v = strings.TrimSpace(v)
	if m, sec, ok := strings.Cut(v, ":"); ok {
		mi, err1 := strconv.Atoi(m)
		si, err2 := strconv.Atoi(sec)
		if err1 != nil || err2 != nil || mi < 0 || si < 0 {
			return 0, false
		}
		return int64(mi*60+si) * 1000, true
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 {
		return 0, false
	}
	return int64(n) * 1000, true
}

// endOfQueue is POST /settings/end-of-queue: "At the end of a queue: Stop / Continue with [station]" (contract §7.9.12).
func (s *Pages) endOfQueue(w http.ResponseWriter, r *http.Request, u auth.User) {
	mode, station := "stop", ""
	if v := r.PostFormValue("end"); v != "" && v != "stop" {
		mode, station = "station", v
	}
	msg, bad := "Saved: at the end of a queue Segno stops.", false
	if mode == "station" {
		msg = "Saved: at the end of a queue Segno continues with the station."
	}
	if err := s.Play.SetEndOfQueue(r.Context(), u.ID, mode, station); err != nil {
		msg, bad = "Not saved: "+err.Error(), true
	}
	q := url.Values{"msg": {msg}}
	if bad {
		q.Set("bad", "1")
	}
	http.Redirect(w, r, "/queues?"+q.Encode(), http.StatusSeeOther)
}

// The live card's device chip: one place for the device. Class: playing (accent dot), paused (grey),
// offline (hollow). The chip and the output menu's check both come from the lease holder and follow
// live.updated together.
type chip struct{ Text, Class, Kind string } // Kind: the device icon

func liveChip(l *playback.Live) chip {
	if q := l.Queue; q != nil && (q.Finished || q.ItemCount == 0) { // finished or empty: just the device Play goes to
		id, name := "", ""
		if t := l.PlayTarget; t != nil && t.DeviceName != nil {
			id, name = *t.DeviceID, *t.DeviceName
		} else if lp := l.LastPlayer; lp != nil {
			id, name = lp.DeviceID, lp.DeviceName
		}
		if name != "" {
			kind := ""
			for _, d := range l.Devices {
				if d.DeviceID == id {
					kind = d.Kind
				}
			}
			return chip{name, "paused", kind}
		}
	}
	if q := l.Queue; q != nil && q.Lease != nil {
		name, kind := q.Lease.DeviceName, ""
		for _, d := range l.Devices {
			if d.DeviceID == q.Lease.DeviceID {
				name, kind = d.DeviceName, d.Kind
			}
		}
		if q.State == "playing" {
			return chip{name, "playing", kind}
		}
		return chip{"Paused on " + name, "paused", kind}
	}
	if lp := l.LastPlayer; lp != nil {
		if lp.Online {
			return chip{"Paused on " + lp.DeviceName, "paused", lp.Kind}
		}
		return chip{lp.DeviceName + " is offline", "offline", lp.Kind}
	}
	for _, d := range l.Devices {
		if d.Online && d.CanPlay {
			return chip{"Pick a device", "paused", ""}
		}
	}
	return chip{"No device online", "offline", ""}
}

// playTip is the Play button's tooltip: where Play goes.
func playTip(l *playback.Live) string {
	if l.PlayTarget != nil && l.PlayTarget.DeviceName != nil {
		return "Play resumes on " + *l.PlayTarget.DeviceName
	}
	if l.LastPlayer != nil && l.LastPlayer.Online {
		return "Play resumes on " + l.LastPlayer.DeviceName
	}
	return "Pick a device to play"
}

// outputRow is one device in the output menu: name, platform icon and a sub line. The lease holder is never shown
// offline: without its push connection it is "Playing · Reconnecting…" (it still plays and writes; Segno just cannot
// send it a command until it reconnects). live.js builds the same rows from live.updated.
type outputRow struct {
	ID, Name, Platform, Kind, Sub string
	Holder, Disabled              bool
}

func outputRows(s *Pages, l *playback.Live) []outputRow {
	var out []outputRow
	playing := l.Queue != nil && l.Queue.State == "playing"
	for _, d := range l.Devices {
		if !d.CanPlay { // scripts and other non-players are not outputs
			continue
		}
		r := outputRow{ID: d.DeviceID, Name: d.DeviceName, Platform: d.Platform, Kind: d.Kind, Holder: d.IsHolder}
		switch {
		case d.IsHolder:
			r.Sub = "Paused"
			if playing {
				r.Sub = "Playing"
			}
			if d.Online {
				r.Sub += " · " + appLabel(d.AppName, d.App)
			} else {
				r.Sub += " · Reconnecting…"
			}
		case d.Online:
			r.Sub = "Online · " + appLabel(d.AppName, d.App)
		default:
			r.Sub, r.Disabled = "Offline · seen "+s.ago(d.LastSeenAt), true
		}
		out = append(out, r)
	}
	return out
}

// outputReason is the output menu's first line when Play found no player: pick one, or none can take the music.
// live.js has the same rule.
func outputReason(rows []outputRow) string {
	for _, r := range rows {
		if !r.Disabled {
			return "Nothing is playing; pick a device."
		}
	}
	return "No player is online. Open Segno on a device that plays."
}

// appLabel is the app as the device names it (Segno-Device appName, §7.9.17), else its id.
func appLabel(appName, app string) string {
	if appName != "" {
		return appName
	}
	return app
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
