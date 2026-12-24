package playback

import (
	"context"
	"encoding/base64"
	"math"
	"net/url"
	"strconv"
	"strings"

	"segno/internal/catalog"
)

// Recently Played as album history (BP-CONN-28): GET /albums?sort=recent
// is every album started as an album (lastStartedAt, set by the play tracking), newest first, whatever became of it:
// finished, abandoned, skipped or still playing. The now-playing album comes first with progress playing. Each
// item is a LiveAlbum (progress and the caller's point). Paged by a cursor on (lastStartedAt, album id), so pages
// neither repeat nor skip an entry while the list stands still.

// LiveAlbum is an Album in a live REST answer (BP-CONN-28): its progress and the caller's resume point.
type LiveAlbum struct {
	*catalog.Album
	Progress *string      `json:"progress"` // playing | unfinished | finished | null (never started)
	Resume   *ResumePoint `json:"resume"`   // the caller's album point, null without one
}

// Album progress values (BP-CONN-28).
var (
	progressPlaying    = "playing"
	progressUnfinished = "unfinished"
	progressFinished   = "finished"
)

// progressOf is an album's progress for the caller: playing (the now-playing album), unfinished (an open point, or a
// start whose point went with its songs), finished (no point and a listen at or after the last start), else null.
func progressOf(a *catalog.Album, point bool, nowPlaying string) *string {
	switch {
	case a.ID == nowPlaying:
		return &progressPlaying
	case point:
		return &progressUnfinished
	case a.Finished():
		return &progressFinished
	case a.Started():
		return &progressUnfinished
	}
	return nil
}

// LiveAlbums replaces every *catalog.Album in items by a LiveAlbum for user (BP-CONN-28): one read of the points, one
// of the now-playing album. Other items stay as they are.
func (s *Service) LiveAlbums(ctx context.Context, user string, items []any) ([]any, error) {
	var albums []*catalog.Album
	for _, it := range items {
		if a, ok := it.(*catalog.Album); ok {
			albums = append(albums, a)
		}
	}
	if len(albums) == 0 {
		return items, nil
	}
	live, err := s.liveAlbums(ctx, user, albums, s.NowPlayingAlbum(ctx, user))
	if err != nil {
		return nil, err
	}
	out := make([]any, len(items))
	j := 0
	for i, it := range items {
		if _, ok := it.(*catalog.Album); ok {
			out[i], j = live[j], j+1
		} else {
			out[i] = it
		}
	}
	return out, nil
}

func (s *Service) liveAlbums(ctx context.Context, user string, albums []*catalog.Album, nowPlaying string) ([]*LiveAlbum, error) {
	ids := make([]string, len(albums))
	for i, a := range albums {
		ids[i] = a.ID
	}
	points, err := albumPoints(ctx, s.St.R, user, ids)
	if err != nil {
		return nil, err
	}
	out := make([]*LiveAlbum, len(albums))
	for i, a := range albums {
		pt := points[a.ID]
		if pt != nil {
			pt.Target = albumTarget(a)
		}
		out[i] = &LiveAlbum{Album: a, Progress: progressOf(a, pt != nil, nowPlaying), Resume: pt}
	}
	return out, nil
}

// WithoutResume is items with every LiveAlbum's resume left out: what an album list's ETag is computed over
// (BP-CONN-28), so a point that moves with every track does not invalidate every cached page.
func WithoutResume(items []any) []any {
	out := make([]any, len(items))
	for i, it := range items {
		if la, ok := it.(*LiveAlbum); ok {
			cp := *la
			cp.Resume = nil
			it = &cp
		}
		out[i] = it
	}
	return out
}

// RecentPage is the cursor-list answer of sort=recent (§2.5 cursor lists).
type RecentPage struct {
	Items   []any  `json:"items"`
	Cursor  string `json:"cursor"`
	HasMore bool   `json:"hasMore"`
}

// recentCursor is the position after the last entry of a page: its lastStartedAt and album id. A first page that
// holds only the now-playing album has the top as its position (at = MaxInt64, id "").
type recentCursor struct {
	at int64
	id string
}

func (c recentCursor) String() string {
	return base64.RawURLEncoding.EncodeToString([]byte(strconv.FormatInt(c.at, 10) + "." + c.id))
}

func parseRecentCursor(s string) (recentCursor, bool) {
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return recentCursor{}, false
	}
	t, id, ok := strings.Cut(string(b), ".")
	n, err := strconv.ParseInt(t, 10, 64)
	if !ok || err != nil || (id == "" && n != math.MaxInt64) {
		return recentCursor{}, false
	}
	return recentCursor{n, id}, true
}

// progressCond is the SQL of the progress filter (alias a, the user's row u; args: user): unfinished and finished as
// progressOf has them for albums that are not playing.
var progressCond = map[string]string{
	"unfinished": " AND (EXISTS " + pointOf + " OR u.last_listened_at IS NULL OR u.last_listened_at < u.last_started_at)",
	"finished":   " AND NOT EXISTS " + pointOf + " AND u.last_listened_at >= u.last_started_at",
}

const pointOf = "(SELECT 1 FROM resume_points r WHERE r.user_id = ? AND r.kind = 'album' AND r.target_id = a.id)"

// RecentAlbums answers GET /albums?sort=recent: limit (default 20, at most catalog.PageSize), cursor, progress
// (unfinished | finished; the now-playing album is neither) and the album filters of §5.2. Newest first only; offset,
// letter and order=asc are 400.
func (s *Service) RecentAlbums(ctx context.Context, user string, p url.Values) (*RecentPage, error) {
	limit := 20
	if v := p.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > catalog.PageSize {
			return nil, &ErrBadParam{"limit", "1 to 500"}
		}
		limit = n
	}
	if p.Get("offset") != "" {
		return nil, &ErrBadParam{"offset", "sort=recent pages with cursor"}
	}
	if p.Get("letter") != "" { // the letter index is sort=name's (not left to the sort check in the filter)
		return nil, &ErrBadParam{"letter", "only with sort=name"}
	}
	if o := p.Get("order"); o != "" && o != "desc" {
		return nil, &ErrBadParam{"order", "sort=recent is newest first"}
	}
	progress := p.Get("progress")
	if _, ok := progressCond[progress]; progress != "" && !ok {
		return nil, &ErrBadParam{"progress", "unfinished or finished"}
	}
	var after *recentCursor
	if v := p.Get("cursor"); v != "" {
		c, ok := parseRecentCursor(v)
		if !ok {
			return nil, &ErrBadParam{"cursor", "not a cursor of this list"}
		}
		after = &c
	}
	cond, condArgs, err := catalog.AlbumFilter(p)
	if err != nil {
		return nil, err
	}
	nowPlaying := s.NowPlayingAlbum(ctx, user)
	// The now-playing album leads the first page when it passes the filters; the rows below never hold it.
	first := ""
	if nowPlaying != "" && after == nil && progress == "" {
		var n int
		s.St.R.QueryRowContext(ctx, "SELECT count(*) FROM albums a"+catalog.UDJoin("albums", "u", "a", user)+"WHERE a.id = ? AND ("+cond+")",
			append([]any{nowPlaying}, condArgs...)...).Scan(&n)
		if n > 0 {
			first = nowPlaying
		}
	}
	// From the user's started albums (user_albums_started), newest first.
	q := "SELECT a.id, u.last_started_at FROM user_albums u INDEXED BY user_albums_started JOIN albums a ON a.id = u.album_id " +
		"WHERE u.user_id = ? AND u.last_started_at IS NOT NULL AND a.id != ? AND (" + cond + ")" // parenthesised (BP-CONN-28)
	args := append([]any{user, nowPlaying}, condArgs...)
	if progress != "" {
		q += progressCond[progress]
		args = append(args, user)
	}
	if after != nil {
		q += " AND (u.last_started_at < ? OR (u.last_started_at = ? AND a.id < ?))"
		args = append(args, after.at, after.at, after.id)
	}
	n := limit
	if first != "" {
		n--
	}
	rows, err := s.St.R.QueryContext(ctx, q+" ORDER BY u.last_started_at DESC, a.id DESC LIMIT ?", append(args, n+1)...)
	if err != nil {
		return nil, err
	}
	var list []recentCursor
	for rows.Next() {
		var c recentCursor
		if err := rows.Scan(&c.id, &c.at); err != nil {
			rows.Close()
			return nil, err
		}
		list = append(list, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	page := &RecentPage{Items: []any{}, Cursor: p.Get("cursor")}
	if len(list) > n {
		list, page.HasMore = list[:n], true
	}
	// The cursor is the last row's place, or the top when the page holds only the now-playing album.
	if len(list) > 0 {
		page.Cursor = list[len(list)-1].String()
	} else if first != "" {
		page.Cursor = recentCursor{math.MaxInt64, ""}.String()
	}
	ids := make([]string, 0, len(list)+1)
	if first != "" {
		ids = append(ids, first)
	}
	for _, c := range list {
		ids = append(ids, c.id)
	}
	if len(ids) == 0 {
		return page, nil
	}
	objs, err := s.Cat.Objects(ctx, "album", user, ids)
	if err != nil {
		return nil, err
	}
	albums := make([]*catalog.Album, 0, len(objs))
	for _, o := range objs {
		albums = append(albums, o.(*catalog.Album)) // in ids order; one removed between the two reads is left out
	}
	live, err := s.liveAlbums(ctx, user, albums, nowPlaying)
	if err != nil {
		return nil, err
	}
	for _, la := range live {
		page.Items = append(page.Items, la)
	}
	return page, nil
}
