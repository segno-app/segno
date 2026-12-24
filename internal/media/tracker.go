package media

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Tracker is the built-in "tracker" artwork source: a Gazelle tracker, asked through ajax.php with an API key
// (nothing else to set up). Albums: action=torrentgroup with the
// sidecar's album.id, image = group.wikiImage. Artists: action=artist with credits.artists[].id, image =
// response.image. Without an id or without an image it answers "none", and so does an image its host lost or no longer
// serves as an image (errImageMissing); a refused key, a tracker error or a host that is down is an error.
//
// Images on the tracker's own host (e.g. /i/<id>.jpg) answer 403 to the API key and to a plain request: Segno asks
// ajax.php?action=imgauth with the key for a short-lived signature (h, e = expiry in Unix seconds, u) and appends it to
// the image address. The signature is kept in memory and asked again a minute before e, and once more when the host
// refuses it. It is a credential: it never appears in the request log or in an error. Images on other hosts get no
// credentials at all and follow up to 3 redirects (e.g. imgur's http→https); the key and the signature never follow
// one.
type Tracker struct {
	URL    string // e.g. "https://tracker.example"
	Key    string // sent as the Authorization header to ajax.php (SEGNO_TRACKER_API_KEY)
	Client *http.Client
	Gap    time.Duration // between two requests to the tracker (trackerGap unless set)

	sigMu sync.Mutex // one imgauth at a time; guards sig; taken before mu
	sig   imageSig   // the last signature, zero when there is none
	mu    sync.Mutex
	next  time.Time // the earliest time for the next request
}

// imageSig is an imgauth answer: the query to append and when it expires.
type imageSig struct {
	query   url.Values
	expires time.Time
}

// sigMargin: a signature is asked again this long before it expires (it lasts a few minutes).
const sigMargin = time.Minute

// trackerGap keeps Segno well inside Gazelle's request limits (about 5 per 10 s); one lookup is two requests.
const trackerGap = 2 * time.Second

// maxTrackerAnswer caps an ajax.php answer: an artist answer lists every release with its torrents (over 1 MiB for
// a big artist).
const maxTrackerAnswer = 64 << 20

// TrackerKeyEnv is the environment variable with the API key (/etc/segno/env on the server).
const TrackerKeyEnv = "SEGNO_TRACKER_API_KEY"

var trackerID = regexp.MustCompile(`^[0-9]{1,12}$`)

// NewTracker returns the source; requests with credentials do not follow redirects (the key and the signature must
// not travel elsewhere). Images on other hosts follow up to 3 (see get).
func NewTracker(base, key string) *Tracker {
	return &Tracker{URL: strings.TrimRight(base, "/"), Key: key, Gap: trackerGap,
		Client: &http.Client{Transport: loggingTransport{},
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
}

// Problem is what keeps the source from working ("" when nothing does), for the start log and the admin page.
func (t *Tracker) Problem() string {
	if t.Key == "" {
		return TrackerKeyEnv + " is not set (put it in /etc/segno/env and restart)"
	}
	return ""
}

// Fetch returns the image for req, nil when there is none.
func (t *Tracker) Fetch(ctx context.Context, req ArtRequest) ([]byte, error) {
	if p := t.Problem(); p != "" {
		return nil, errors.New(p)
	}
	var action, id string
	switch req.Kind {
	case "album":
		action, id = "torrentgroup", req.AlbumID
	case "artist":
		action, id = "artist", req.ArtistID
	default:
		return nil, fmt.Errorf("tracker: kind %q", req.Kind)
	}
	if !trackerID.MatchString(id) {
		return nil, nil // no tracker id in the sidecar: nothing to look up
	}
	var ans struct {
		Status   string `json:"status"`
		Error    string `json:"error"`
		Response struct {
			Image string `json:"image"` // artist
			Group struct {
				WikiImage string `json:"wikiImage"` // torrentgroup
			} `json:"group"`
		} `json:"response"`
	}
	body, err := t.get(ctx, t.URL+"/ajax.php?action="+action+"&id="+id, authKey, maxTrackerAnswer, "") // any content type: Gazelle forks differ, the JSON decides
	if err != nil {
		return nil, fmt.Errorf("tracker %s %s: %w", action, id, err)
	}
	if err := json.Unmarshal(body, &ans); err != nil {
		return nil, fmt.Errorf("tracker %s %s: answer is not JSON: %v", action, id, err)
	}
	if ans.Status != "success" {
		return nil, fmt.Errorf("tracker %s %s: %s %s", action, id, ans.Status, ans.Error)
	}
	img := ans.Response.Image + ans.Response.Group.WikiImage // only one of them is set
	img = strings.TrimSpace(html.UnescapeString(img))
	if img == "" {
		return nil, nil
	}
	u, err := url.Parse(t.URL + "/")
	if err == nil {
		u, err = u.Parse(img)
	}
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") {
		return nil, fmt.Errorf("tracker %s %s: bad image address %q", action, id, img)
	}
	base, _ := url.Parse(t.URL)
	var data []byte
	if u.Host == base.Host && u.Scheme == base.Scheme {
		data, err = t.trackerImage(ctx, u)
	} else {
		data, err = t.get(ctx, u.String(), authNone, maxProviderImage, "image/")
	}
	var missing errImageMissing
	if errors.As(err, &missing) {
		return nil, nil // this one image is gone or moved: "none" for this item, the source stays healthy
	}
	if err != nil {
		return nil, fmt.Errorf("tracker %s %s: image %s: %w", action, id, u.Redacted(), err)
	}
	return data, nil
}

// errImageMissing: the image host answered for this one image (gone, moved more than 3 times or off http(s), not an
// image, too large), not about the
// tracker or the host as a whole (an imgur 301 for one artist must not mark the whole source Failing). Fetch
// answers "none" for it. Refused credentials, 429, 5xx and network errors stay errors.
type errImageMissing struct{ why string }

func (e errImageMissing) Error() string { return e.why }

// trackerImage fetches an image from the tracker's own host with the imgauth signature (asked when there is none or it
// is about to expire, and once more when the host refuses it).
func (t *Tracker) trackerImage(ctx context.Context, u *url.URL) ([]byte, error) {
	var refused string // the signature the host refused
	for {
		sig, err := t.signature(ctx, refused)
		if err != nil {
			return nil, err
		}
		signed := *u
		q := signed.Query()
		for k, v := range sig.query {
			q[k] = v
		}
		signed.RawQuery = q.Encode()
		data, err := t.get(ctx, signed.String(), authSigned, maxProviderImage, "image/")
		var no errSignatureRefused
		if refused == "" && errors.As(err, &no) {
			refused = sig.query.Encode()
			continue
		}
		return data, err
	}
}

// signature returns the kept signature while it is valid for at least sigMargin and is not the refused one, else asks
// imgauth. One job asks at a time; a job that waited here takes the new answer.
func (t *Tracker) signature(ctx context.Context, refused string) (imageSig, error) {
	t.sigMu.Lock()
	defer t.sigMu.Unlock()
	sig := t.sig
	if sig.query != nil && time.Until(sig.expires) > sigMargin && (refused == "" || sig.query.Encode() != refused) {
		return sig, nil
	}
	t.sig = imageSig{} // expired or refused: not handed out again, also when imgauth fails now
	body, err := t.get(ctx, t.URL+"/ajax.php?action=imgauth", authKey, 1<<16, "")
	if err != nil {
		return imageSig{}, fmt.Errorf("imgauth: %w", err)
	}
	var ans struct {
		Status   string                     `json:"status"`
		Error    string                     `json:"error"`
		Response map[string]json.RawMessage `json:"response"`
	}
	if err := json.Unmarshal(body, &ans); err != nil {
		return imageSig{}, fmt.Errorf("imgauth: answer is not JSON: %v", err)
	}
	if ans.Status != "success" {
		return imageSig{}, fmt.Errorf("imgauth: %s %s", ans.Status, ans.Error)
	}
	sig = imageSig{query: url.Values{}}
	for _, k := range []string{"h", "e", "u"} {
		v := jsonScalar(ans.Response[k])
		if v == "" {
			return imageSig{}, fmt.Errorf("imgauth: the answer has no %q", k)
		}
		sig.query.Set(k, v)
	}
	e, err := strconv.ParseInt(sig.query.Get("e"), 10, 64)
	if err != nil {
		return imageSig{}, errors.New("imgauth: the expiry is not a number")
	}
	sig.expires = time.Unix(e, 0)
	if time.Until(sig.expires) <= 0 {
		return imageSig{}, errors.New("imgauth: the signature has already expired (is the server clock right?)")
	}
	t.sig = sig
	return sig, nil
}

// jsonScalar is a JSON string or number as text ("" for anything else).
func jsonScalar(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var n json.Number
	if json.Unmarshal(raw, &n) == nil {
		return n.String()
	}
	return ""
}

// errSignatureRefused: the tracker's host did not accept the image signature (it expired or was never valid).
type errSignatureRefused struct{ code int }

func (e errSignatureRefused) Error() string {
	return fmt.Sprintf("HTTP %d: the image signature was refused", e.code)
}

type auth int

const (
	authNone   auth = iota // another host: no credentials
	authKey                // ajax.php: the API key
	authSigned             // the tracker's own images: the imgauth signature in the query
)

// wait takes the next free slot and waits for it, so requests of several jobs keep the gap too; done moves the next slot
// to a gap after the end of a request.
func (t *Tracker) wait(ctx context.Context) error {
	t.mu.Lock()
	now := time.Now()
	slot := now
	if t.next.After(now) {
		slot = t.next
	}
	t.next = slot.Add(t.Gap)
	t.mu.Unlock()
	wait := slot.Sub(now)
	if wait > 0 {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
	}
	return nil
}

func (t *Tracker) done() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if n := time.Now().Add(t.Gap); n.After(t.next) {
		t.next = n
	}
}

// followImageRedirect lets the credential-less client follow up to 3 redirects to http(s) addresses.
func followImageRedirect(r *http.Request, via []*http.Request) error {
	if len(via) > 3 || r.URL.Scheme != "http" && r.URL.Scheme != "https" {
		return http.ErrUseLastResponse
	}
	return nil
}

// get fetches one address, waiting the gap between requests.
func (t *Tracker) get(ctx context.Context, addr string, a auth, limit int64, wantType string) ([]byte, error) {
	if err := t.wait(ctx); err != nil {
		return nil, err
	}
	defer t.done()
	if a == authSigned {
		ctx = withSecretQuery(ctx) // the request log leaves the signature out
	}
	r, err := http.NewRequestWithContext(ctx, http.MethodGet, addr, nil)
	if err != nil {
		return nil, errors.New("bad address")
	}
	r.Header.Set("User-Agent", "segno")
	client := t.Client
	switch a {
	case authKey:
		r.Header.Set("Authorization", t.Key)
	case authNone:
		// no Authorization, no signature; up to 3 redirects, http(s) and public addresses only (BP-SEC-06), else the 3xx answer is kept (= "none")
		client = &http.Client{CheckRedirect: followImageRedirect, Transport: webClient.Transport}
	}
	resp, err := client.Do(r)
	if err != nil {
		if errors.Is(err, errNotPublic) {
			return nil, errImageMissing{err.Error()}
		}
		var ue *url.Error
		if a == authSigned && errors.As(err, &ue) {
			plain := *r.URL
			plain.RawQuery = ""
			ue.URL = plain.Redacted() // the signed address is a credential
		}
		return nil, err
	}
	defer resp.Body.Close()
	switch {
	case a == authKey && (resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden):
		return nil, fmt.Errorf("HTTP %d from %s: the API key was refused (%s)", resp.StatusCode, r.URL.Host, TrackerKeyEnv)
	case a == authSigned && (resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden):
		return nil, errSignatureRefused{resp.StatusCode}
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return nil, fmt.Errorf("HTTP %d from %s (no credentials sent: another host)", resp.StatusCode, r.URL.Host)
	case resp.StatusCode == http.StatusTooManyRequests:
		return nil, errors.New("HTTP 429: too many requests")
	case wantType == "image/" && resp.StatusCode >= 300 && resp.StatusCode < 500:
		return nil, errImageMissing{fmt.Sprintf("HTTP %d from %s", resp.StatusCode, r.URL.Host)}
	case resp.StatusCode >= 300 && resp.StatusCode < 400:
		return nil, fmt.Errorf("HTTP %d: redirects are not followed", resp.StatusCode)
	case resp.StatusCode != http.StatusOK:
		return nil, fmt.Errorf("HTTP %d from %s", resp.StatusCode, r.URL.Host)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(strings.ToLower(ct), wantType) {
		if wantType == "image/" {
			return nil, errImageMissing{fmt.Sprintf("content type %q, want an image", ct)}
		}
		return nil, fmt.Errorf("content type %q, want %s", ct, wantType)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		if wantType == "image/" {
			return nil, errImageMissing{fmt.Sprintf("larger than %d bytes", limit)}
		}
		return nil, fmt.Errorf("larger than %d bytes", limit)
	}
	return data, nil
}

// Sidecar is the segno.json for a torrent: ajax.php?action=torrent,
// the group as album (id, releaseType, year, name, credits, tags), the torrent as edition (remaster title, catalogue
// number, label and year when it is a remaster, else the group's catalogue number and label; media always), and
// the torrent's own fields in extra (Segno does not read them). HTML entities are decoded, as the tracker escapes
// text.
func (t *Tracker) Sidecar(ctx context.Context, torrentID string) ([]byte, error) {
	if p := t.Problem(); p != "" {
		return nil, errors.New(p)
	}
	if !trackerID.MatchString(torrentID) {
		return nil, fmt.Errorf("bad torrent id %q", torrentID)
	}
	body, err := t.get(ctx, t.URL+"/ajax.php?action=torrent&id="+torrentID, authKey, maxTrackerAnswer, "")
	if err != nil {
		return nil, err
	}
	var ans struct {
		Status   string `json:"status"`
		Error    string `json:"error"`
		Response struct {
			Group struct {
				ID              json.Number                `json:"id"`
				Name            string                     `json:"name"`
				Year            json.Number                `json:"year"`
				ReleaseType     json.Number                `json:"releaseType"`
				RecordLabel     string                     `json:"recordLabel"`
				CatalogueNumber string                     `json:"catalogueNumber"`
				Tags            []string                   `json:"tags"`
				MusicInfo       map[string]json.RawMessage `json:"musicInfo"`
			} `json:"group"`
			Torrent map[string]json.RawMessage `json:"torrent"`
		} `json:"response"`
	}
	dec := json.NewDecoder(strings.NewReader(string(body)))
	dec.UseNumber()
	if err := dec.Decode(&ans); err != nil {
		return nil, fmt.Errorf("answer is not JSON: %v", err)
	}
	if ans.Status != "success" {
		return nil, fmt.Errorf("%s %s", ans.Status, ans.Error)
	}
	g, tor := ans.Response.Group, ans.Response.Torrent
	if g.ID == "" || g.Name == "" {
		return nil, errors.New("the answer has no torrent group")
	}
	str := func(k string) string {
		var s string
		json.Unmarshal(tor[k], &s)
		return html.UnescapeString(s)
	}
	credits := map[string]any{}
	for _, k := range []string{"artists", "with", "composers", "conductor", "dj", "producer", "remixedBy"} {
		var list []struct {
			ID   json.Number `json:"id"`
			Name string      `json:"name"`
		}
		json.Unmarshal(g.MusicInfo[k], &list)
		out := []map[string]any{}
		for _, a := range list {
			out = append(out, map[string]any{"id": a.ID, "name": html.UnescapeString(a.Name)})
		}
		credits[k] = out
	}
	tags := []string{}
	for _, tg := range g.Tags {
		tags = append(tags, html.UnescapeString(tg))
	}
	var remastered bool
	json.Unmarshal(tor["remastered"], &remastered)
	edition := map[string]any{"confirmed": remastered, "media": str("media")}
	if remastered {
		edition["title"], edition["catalogueNumber"], edition["recordLabel"] =
			str("remasterTitle"), str("remasterCatalogueNumber"), str("remasterRecordLabel")
		var y json.Number
		if json.Unmarshal(tor["remasterYear"], &y) == nil && y != "" && y != "0" {
			edition["year"] = y
		}
	} else {
		edition["catalogueNumber"], edition["recordLabel"] = html.UnescapeString(g.CatalogueNumber), html.UnescapeString(g.RecordLabel)
	}
	album := map[string]any{"id": g.ID, "name": html.UnescapeString(g.Name), "credits": credits, "tags": tags, "edition": edition}
	if g.Year != "" && g.Year != "0" {
		album["year"] = g.Year
	}
	if g.ReleaseType != "" {
		album["releaseType"] = g.ReleaseType
	}
	extra := map[string]any{}
	for name, k := range map[string]string{"torrentid": "id", "infoHash": "infoHash", "filePath": "filePath", "scene": "scene", "username": "username"} {
		if v, ok := tor[k]; ok {
			extra[name] = v // the key names existing sidecars use
		}
	}
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(map[string]any{"version": 1, "album": album, "extra": extra}); err != nil {
		return nil, err
	}
	return []byte(b.String()), nil
}

// ArtistName is the tracker's own name for an artist id (canonical artist names).
func (t *Tracker) ArtistName(ctx context.Context, artistID string) (string, error) {
	if p := t.Problem(); p != "" {
		return "", errors.New(p)
	}
	if !trackerID.MatchString(artistID) {
		return "", fmt.Errorf("bad artist id %q", artistID)
	}
	body, err := t.get(ctx, t.URL+"/ajax.php?action=artist&id="+artistID, authKey, maxTrackerAnswer, "")
	if err != nil {
		return "", err
	}
	var ans struct {
		Status   string `json:"status"`
		Error    string `json:"error"`
		Response struct {
			Name string `json:"name"`
		} `json:"response"`
	}
	if err := json.Unmarshal(body, &ans); err != nil {
		return "", fmt.Errorf("answer is not JSON: %v", err)
	}
	if ans.Status != "success" {
		return "", fmt.Errorf("%s %s", ans.Status, ans.Error)
	}
	return strings.TrimSpace(html.UnescapeString(ans.Response.Name)), nil
}
