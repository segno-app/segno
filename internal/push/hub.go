// Package push is the WebSocket push channel (contract §11, ADR-05, BP-PUSH-01): one hub and one ring buffer for the
// whole server. Event ids are boot<<32 + n, with boot a counter persisted in the database, so an id from before a
// restart is never inside the buffer and a reconnect with it gets resync.
package push

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/coder/websocket"
)

// Published values (GET /server push, BP-PUSH-01).
const (
	HeartbeatMs   = 25000
	keepEvents    = 1000
	keepFor       = 10 * time.Minute
	maxPerUser    = 10
	maxShared     = 4               // connections of one shared device (web tabs)
	sendBuffer    = keepEvents + 16 // a full replay plus hello and resync fits
	writeTimeout  = 10 * time.Second
	closeReplaced = websocket.StatusCode(4001)
	// CloseQuit is the client's close when the app quits (§11.1): the device's presence ends at once (§7.9.7).
	CloseQuit = websocket.StatusCode(4000)
)

// Envelope is one event on the wire (contract §11.2, Connect v2).
type Envelope struct {
	ID   int64  `json:"id,string"`
	Type string `json:"type"`
	At   string `json:"at"`
	Data any    `json:"data"`
}

type event struct {
	id     int64
	at     time.Time
	user   string // "" = every user
	device string // "" = every device of user
	frame  []byte
}

func (e *event) for_(user, device string) bool {
	return (e.user == "" || e.user == user) && (e.device == "" || e.device == device)
}

type conn struct {
	user, device string
	key          string // h.conns key: the device, or device#n for a shared device (the web page's tabs)
	id           int64  // connection id, for the log
	ws           *websocket.Conn
	send         chan []byte
	done         chan struct{}
	once         sync.Once
	code         websocket.StatusCode
	reason       string
}

// close asks the writer to close the connection with code (only the first call counts). Call it under h.mu.
func (c *conn) close(code websocket.StatusCode, reason string) {
	c.once.Do(func() {
		c.code, c.reason = code, reason
		close(c.done)
	})
}

// Hub fans events out to the open connections and keeps the recent ones for resume.
type Hub struct {
	Now      func() time.Time
	Log      *slog.Logger
	ServerID string

	mu    sync.Mutex
	boot  int64
	base  int64
	last  int64
	buf   []*event // oldest first, ids consecutive
	conns map[string]*conn
	down  bool

	shared  int64 // counter for ServeShared keys
	connSeq int64 // connection ids for the log

	// Describe gives a device's name and client ("segno-macos/2.4.0 laptop") for the log (set by the playback
	// service); nil: ids only.
	Describe func(device string) (name, client string)

	// liveRev returns the user's current liveRevision for the Connect v2 hello frame; nil: 0.
	liveRev func(user string) int64

	// presence runs after a connection opens (after hello, online) and after it ends; left: the device is gone at once,
	// with no presence grace (an app quit or a sign-out, §7.9.7).
	presence func(user, device string, online, left bool)
	// grace runs under h.mu in the same step as the change of h.conns: on as a device's connection is removed without a
	// quit or a sign-out, off as one is added. So the device is never away in between, and a sign-out always finds the
	// grace. It must not call the hub.
	grace func(device string, on bool)
}

// SetDescribe sets the device lookup for the socket log.
func (h *Hub) SetDescribe(fn func(device string) (name, client string)) {
	h.mu.Lock()
	h.Describe = fn
	h.mu.Unlock()
}

// SetLiveRevision sets the callback used to populate liveRevision in hello frames.
func (h *Hub) SetLiveRevision(fn func(user string) int64) {
	h.mu.Lock()
	h.liveRev = fn
	h.mu.Unlock()
}

// SetPresence sets the connect/disconnect hook (Segno Connect: live.updated with device presence, right after hello)
// and the hook that starts and ends the presence grace.
func (h *Hub) SetPresence(changed func(user, device string, online, left bool), grace func(device string, on bool)) {
	h.mu.Lock()
	h.presence, h.grace = changed, grace
	h.mu.Unlock()
}

func (h *Hub) notifyPresence(user, device string, online, left bool) {
	h.mu.Lock()
	fn := h.presence
	h.mu.Unlock()
	if fn != nil {
		fn(user, device, online, left)
	}
}

// NewHub returns a hub whose event ids start above boot<<32.
func NewHub(boot int64, serverID string, log *slog.Logger) *Hub {
	b := boot << 32
	return &Hub{Now: time.Now, Log: log, ServerID: serverID, boot: boot, base: b, last: b, conns: map[string]*conn{}}
}

// FormatTime is the contract's timestamp format (§2.10).
func FormatTime(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000Z") }

// Publish sends an event to user's devices (user "" = everyone; device "" = all of the user's devices) and keeps it
// for resume. A connection whose send buffer is full is closed with 1013 (slow consumer); it reconnects with since.
func (h *Hub) Publish(user, device, typ string, data any) {
	h.mu.Lock()
	defer h.mu.Unlock()
	now := h.Now()
	h.last++
	e := &event{id: h.last, at: now, user: user, device: device}
	var err error
	if e.frame, err = json.Marshal(Envelope{e.id, typ, FormatTime(now), data}); err != nil {
		if h.Log != nil {
			h.Log.Error("push event", "type", typ, "err", err)
		}
		return
	}
	h.buf = append(h.buf, e)
	h.trimLocked(now)
	for _, c := range h.conns {
		if e.for_(c.user, c.device) {
			h.sendLocked(c, e.frame)
		}
	}
}

func (h *Hub) trimLocked(now time.Time) {
	drop := 0
	for drop < len(h.buf) && (len(h.buf)-drop > keepEvents || now.Sub(h.buf[drop].at) > keepFor) {
		drop++
	}
	if drop > 0 {
		h.buf = append(h.buf[:0:0], h.buf[drop:]...)
	}
}

func (h *Hub) sendLocked(c *conn, frame []byte) {
	select {
	case c.send <- frame:
	default:
		c.close(websocket.StatusTryAgainLater, "slow consumer")
	}
}

// Online reports whether device has an open push connection (Device.online, contract §3.4; take-over, §7.5).
func (h *Hub) Online(device string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.conns[device] != nil
}

// ServeShared is Serve for a device that may have several connections at once (the web session: one per tab,
// contract §7.9.14). Its connections never replace each other and do not count as its presence.
func (h *Hub) ServeShared(w http.ResponseWriter, r *http.Request, user, device string) {
	h.mu.Lock()
	h.shared++
	key := device + "#" + strconv.FormatInt(h.shared, 10)
	h.mu.Unlock()
	h.serve(w, r, user, device, key)
}

// Disconnect closes device's connection (logout, a new login, device revoke): the device is gone at once (§7.9.7),
// not only once the client has answered the close.
func (h *Hub) Disconnect(device string) {
	h.mu.Lock()
	user := ""
	for k, c := range h.conns {
		if c.device == device {
			c.close(websocket.StatusPolicyViolation, "signed out")
			delete(h.conns, k)
			user = c.user
		}
	}
	h.mu.Unlock()
	if user != "" {
		h.notifyPresence(user, device, false, true)
	}
}

// Shutdown sends server.shutdown to everyone, gives the writers a moment to deliver it and closes all connections
// with 1001. Later connections are refused.
func (h *Hub) Shutdown(reason string) {
	h.Publish("", "", "server.shutdown", map[string]any{"reason": reason})
	h.mu.Lock()
	h.down = true
	list := make([]*conn, 0, len(h.conns))
	for _, c := range h.conns {
		list = append(list, c)
	}
	h.mu.Unlock()
	deadline := time.Now().Add(time.Second)
	for _, c := range list {
		for len(c.send) > 0 && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
		h.mu.Lock() // every close happens under h.mu, so unregister reads code and reason without a race
		c.close(websocket.StatusGoingAway, "server shutdown")
		h.mu.Unlock()
	}
}

// Serve is GET /api/v1/events for an authenticated user and device: it upgrades to WebSocket, sends hello (and
// resync or the missed events when since is given) and then the live events until the connection ends.
func (h *Hub) Serve(w http.ResponseWriter, r *http.Request, user, device string) {
	h.serve(w, r, user, device, device)
}

func (h *Hub) serve(w http.ResponseWriter, r *http.Request, user, device, key string) {
	var since int64 = -1
	if v := r.URL.Query().Get("since"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < 0 {
			http.Error(w, "since: an event id", http.StatusBadRequest)
			return
		}
		since = n
	}
	ws, err := websocket.Accept(w, r, nil)
	if err != nil {
		return // Accept wrote the error response
	}
	h.mu.Lock()
	h.connSeq++
	id := h.connSeq
	h.mu.Unlock()
	c := &conn{user: user, device: device, key: key, id: id, ws: ws, send: make(chan []byte, sendBuffer), done: make(chan struct{})}
	if !h.register(c, since) {
		ws.Close(websocket.StatusTryAgainLater, "too many connections")
		h.logConn("socket refused", c, "reason", "too many connections")
		return
	}
	opened := time.Now()
	h.logConn("socket open", c, "since", since, "shared", key != device)
	h.notifyPresence(user, device, true, false)
	peer, failed := h.write(r.Context(), c)
	var ce websocket.CloseError
	errors.As(peer, &ce)
	code, reason, removed := h.unregister(c, ce.Code == CloseQuit)
	// How the connection ended (§11.1): Segno closed it, the client closed it with a code, or it dropped.
	args := []any{"seconds", int(time.Since(opened).Seconds())}
	switch {
	case code != 0:
		args = append(args, "by", "segno", "code", int(code), "reason", reason)
	case errors.Is(peer, errDataMessage):
		args = append(args, "by", "segno", "code", int(websocket.StatusPolicyViolation), "reason", errDataMessage.Error())
	case ce.Code != 0:
		args = append(args, "by", "client", "code", int(ce.Code), "reason", ce.Reason)
	case failed != nil: // a write or ping failed: its error is the cause, not the read side's
		args = append(args, "by", "drop", "err", failed.Error())
	default:
		args = append(args, "by", "drop", "err", peer.Error())
	}
	h.logConn("socket closed", c, args...)
	if removed { // else a newer connection replaced it, or Disconnect has told presence already
		h.notifyPresence(user, device, false, ce.Code == CloseQuit)
	}
}

// errDataMessage: the client sent a data message, which it never does (§11.1); Segno closes with 1008.
var errDataMessage = errors.New("unexpected data message")

// logConn logs a connection's open or close with its device id, the device's name and client, and the connection id.
func (h *Hub) logConn(msg string, c *conn, args ...any) {
	if h.Log == nil {
		return
	}
	h.mu.Lock()
	fn := h.Describe
	h.mu.Unlock()
	name, client := "", ""
	if fn != nil {
		name, client = fn(c.device)
	}
	h.Log.Info(msg, append([]any{"device", c.device, "name", name, "client", client, "conn", c.id}, args...)...)
}

// register adds c (closing the device's older connection with 4001) and queues hello plus resync or the replay, all
// under the lock, so no event falls between the replay and the live stream.
func (h *Hub) register(c *conn, since int64) bool {
	h.mu.Lock()
	revFn := h.liveRev
	h.mu.Unlock()
	var liveRevision int64
	if revFn != nil {
		liveRevision = revFn(c.user)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.down {
		return false
	}
	shared := c.key != c.device
	// maxPerUser counts the user's other devices (one connection each, key == device); shared connections (web tabs)
	// never count, so tabs cannot lock a phone out, and a tab is limited by maxShared instead, not by this.
	n := 0
	for _, o := range h.conns {
		if !shared && o.user == c.user && o.device != c.device && o.key == o.device {
			n++
		}
	}
	if n >= maxPerUser {
		return false
	}
	if old := h.conns[c.key]; old != nil {
		old.close(closeReplaced, "replaced")
	}
	if shared {
		// At most maxShared connections per shared device: the oldest ones go, as when another tab takes over (4001).
		var mine []*conn
		for _, o := range h.conns {
			if o.device == c.device && o.key != o.device {
				mine = append(mine, o)
			}
		}
		sort.Slice(mine, func(i, j int) bool { return mine[i].id < mine[j].id })
		for i := 0; i+maxShared <= len(mine); i++ {
			mine[i].close(closeReplaced, "replaced")
			delete(h.conns, mine[i].key) // gone now, not when its writer notices
		}
	}
	h.conns[c.key] = c
	if h.grace != nil && !shared {
		h.grace(c.device, false)
	}
	now := h.Now()
	h.trimLocked(now)
	var replay []*event
	resync := ""
	switch {
	case since < 0:
	case since < h.base || since > h.last:
		resync = "restart"
	case since == h.last:
	case len(h.buf) == 0 || since < h.buf[0].id-1:
		resync = "gap"
	default:
		for _, e := range h.buf[since-h.buf[0].id+1:] {
			if e.for_(c.user, c.device) {
				replay = append(replay, e)
			}
		}
	}
	// hello and resync carry the latest id, except on a resume, where hello carries since: the replayed events
	// that follow have larger ids (ids increase on a connection, §11.1).
	helloID := h.last
	if since >= 0 && resync == "" {
		helloID = since
	}
	frame := func(id int64, typ string, data any) []byte {
		b, _ := json.Marshal(Envelope{id, typ, FormatTime(now), data})
		return b
	}
	c.send <- frame(helloID, "hello", map[string]any{
		"serverId":     h.ServerID,
		"boot":         h.boot,
		"serverTime":   FormatTime(now),
		"deviceId":     c.device,
		"heartbeatMs":  HeartbeatMs,
		"liveRevision": liveRevision,
		"resumed":      since >= 0 && resync == "",
	})
	if resync != "" {
		c.send <- frame(h.last, "resync", map[string]any{"reason": resync})
	}
	for _, e := range replay {
		c.send <- e.frame
	}
	return true
}

// unregister removes c, starting the device's presence grace unless the app quit, and returns how Segno closed it
// (code 0: Segno did not) and whether c was still the device's connection (not replaced, not ended by Disconnect).
func (h *Hub) unregister(c *conn, quit bool) (code websocket.StatusCode, reason string, removed bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if removed = h.conns[c.key] == c; removed {
		delete(h.conns, c.key)
		if h.grace != nil && !quit && c.key == c.device {
			h.grace(c.device, true)
		}
	}
	return c.code, c.reason, removed
}

// write sends queued frames and pings every heartbeat until the connection ends. It returns the read side's error
// (a websocket.CloseError when the client closed with a close frame) and the error of a failed write or ping. The
// client only sends control frames, so the read side just answers pings and notices the close (as
// websocket.Conn.CloseRead, which drops the close code).
func (h *Hub) write(ctx context.Context, c *conn) (peer, failed error) {
	ctx, cancel := context.WithCancel(ctx)
	read := make(chan error, 1)
	go func() {
		defer cancel()
		_, _, err := c.ws.Reader(ctx)
		if err == nil {
			err = errDataMessage
			c.ws.Close(websocket.StatusPolicyViolation, errDataMessage.Error())
		}
		read <- err
	}()
	defer func() {
		select { // the connection is closed by now, so the read side ends at once
		case peer = <-read:
		case <-time.After(time.Second):
			peer = errors.New("read side did not end")
		}
	}()
	ping := time.NewTicker(HeartbeatMs * time.Millisecond)
	defer ping.Stop()
	for {
		select {
		case b := <-c.send:
			b = withServerTime(b, h.Now())
			wctx, cancel := context.WithTimeout(ctx, writeTimeout)
			err := c.ws.Write(wctx, websocket.MessageText, b)
			cancel()
			if err != nil {
				c.ws.CloseNow()
				return nil, err
			}
		case <-ping.C:
			pctx, cancel := context.WithTimeout(ctx, writeTimeout)
			err := c.ws.Ping(pctx)
			cancel()
			if err != nil {
				c.ws.CloseNow()
				return nil, err
			}
		case <-c.done:
			c.ws.Close(c.code, c.reason)
			return nil, nil
		case <-ctx.Done(): // the client closed, the read side failed, or the request ended
			c.ws.CloseNow()
			return nil, nil
		}
	}
}

// withServerTime adds serverTime, the time the frame is written to the socket (§2.10 format,
// §7.9.2), to an envelope frame. Kept frames are stored without it, so a replayed event carries its real send time.
func withServerTime(frame []byte, now time.Time) []byte {
	if len(frame) < 2 || frame[len(frame)-1] != '}' {
		return frame
	}
	out := make([]byte, 0, len(frame)+42)
	out = append(out, frame[:len(frame)-1]...)
	out = append(out, `,"serverTime":"`...)
	out = append(out, FormatTime(now)...)
	return append(out, `"}`...)
}
