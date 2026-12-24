package catalog

import (
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"strconv"
	"strings"

	"segno/internal/store"
)

// The change feed (contract §5.1, ADR-05, BP-FEED-01/02). A cursor carries the feed epoch (a restored backup has
// another one, so its cursors answer {op: reset}), the phase and the position:
//
//	snapshot: epoch.s.head.kind.lastID  (kind = index into snapshotKinds)
//	changes:  epoch.c.seq

// ErrCursorExpired is 410 cursor_expired; ErrBadCursor is 400.
var (
	ErrCursorExpired = errors.New("cursor expired")
	ErrBadCursor     = errors.New("bad cursor")
)

// Change is one feed entry.
type Change struct {
	Op   string `json:"op"`
	Type string `json:"type,omitempty"`
	ID   string `json:"id,omitempty"`
	Data any    `json:"data,omitempty"`
}

// Feed is one page of GET /library/changes.
type Feed struct {
	Phase   string   `json:"phase"`
	Changes []Change `json:"changes"`
	Cursor  string   `json:"cursor"`
	HasMore bool     `json:"hasMore"`
	// Head is the ETag value: the changes cursor at the current head (contract §5.1).
	Head string `json:"-"`
}

type snapKind struct {
	typ, table string
	userdata   bool
}

// Snapshot order: artists, albums, songs, playlists, then userdata, then the user's album resume points (BP-CONN-28);
// each in id order. A snapshot cursor stores the index into this list.
var snapshotKinds = []snapKind{{"artist", "artists", false}, {"album", "albums", false}, {"song", "songs", false},
	{"playlist", "playlists", false}, {"userdata", "artists", true}, {"userdata", "albums", true}, {"userdata", "songs", true},
	{"resume", "resume_points", false}}

// resumeFeedID is the feed id of an album resume point: type "resume", id "album:<albumId>" (BP-CONN-28).
func resumeFeedID(album string) string { return "album:" + album }

var udPrefix = map[string]string{"artists": "artist:", "albums": "album:", "songs": "song:"}
var tableType = map[string]string{"artists": "artist", "albums": "album", "songs": "song", "playlists": "playlist"}

func encodeCursor(parts ...string) string {
	return "c_" + base64.RawURLEncoding.EncodeToString([]byte(strings.Join(parts, ".")))
}

func decodeCursor(c string) ([]string, error) {
	b, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(c, "c_"))
	if err != nil || !strings.HasPrefix(c, "c_") {
		return nil, ErrBadCursor
	}
	return strings.SplitN(string(b), ".", 5), nil
}

// Changes answers GET /library/changes for user (playlists: those user can see). types filters the entity types
// (nil = all).
func (c *Catalog) Changes(ctx context.Context, user, cursor string, limit int, types map[string]bool) (*Feed, error) {
	if limit < 1 || limit > PageSize {
		limit = PageSize
	}
	want := func(t string) bool { return types == nil || types[t] }
	// One read transaction per page: the page is a consistent snapshot of the database.
	tx, err := c.St.R.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	f, err := store.ReadFeedState(tx)
	if err != nil {
		return nil, err
	}
	feed := &Feed{Changes: []Change{}, Head: encodeCursor(f.Epoch, "c", strconv.FormatInt(f.Head, 10))}
	if cursor == "" {
		return c.snapshot(ctx, tx, user, f, f.Head, 0, "", limit, want, feed)
	}
	parts, err := decodeCursor(cursor)
	if err != nil {
		return nil, err
	}
	if parts[0] != f.Epoch {
		// Another database (restored backup): drop the index and snapshot again.
		feed.Phase = "snapshot"
		feed.Changes = []Change{{Op: "reset"}}
		feed.Cursor = encodeCursor(f.Epoch, "s", strconv.FormatInt(f.Head, 10), "0", "")
		feed.HasMore = true
		return feed, nil
	}
	switch {
	case len(parts) == 5 && parts[1] == "s":
		head, err1 := strconv.ParseInt(parts[2], 10, 64)
		kind, err2 := strconv.Atoi(parts[3])
		if err1 != nil || err2 != nil || kind < 0 || kind > len(snapshotKinds) {
			return nil, ErrBadCursor
		}
		if head < f.PrunedThrough {
			return nil, ErrCursorExpired
		}
		return c.snapshot(ctx, tx, user, f, head, kind, parts[4], limit, want, feed)
	case len(parts) == 3 && parts[1] == "c":
		seq, err := strconv.ParseInt(parts[2], 10, 64)
		if err != nil || seq > f.Head {
			return nil, ErrBadCursor
		}
		if seq < f.PrunedThrough {
			return nil, ErrCursorExpired
		}
		return c.changes(ctx, tx, user, f, seq, limit, want, feed)
	}
	return nil, ErrBadCursor
}

func (c *Catalog) snapshot(ctx context.Context, tx *sql.Tx, user string, f store.FeedState, head int64, kind int, last string, limit int,
	want func(string) bool, feed *Feed) (*Feed, error) {
	feed.Phase = "snapshot"
	for ; kind < len(snapshotKinds); kind, last = kind+1, "" {
		k := snapshotKinds[kind]
		if !want(k.typ) {
			continue
		}
		if k.typ == "resume" {
			if c.ResumeFeed == nil {
				continue
			}
			n := limit - len(feed.Changes)
			ids, err := queryIDs(ctx, tx, "SELECT target_id FROM resume_points WHERE user_id = ? AND kind = 'album' AND "+
				"target_id > ? ORDER BY target_id LIMIT ?", user, last, n)
			if err != nil {
				return nil, err
			}
			points, err := c.ResumeFeed(ctx, tx, user, ids)
			if err != nil {
				return nil, err
			}
			for _, id := range ids {
				if p := points[id]; p != nil {
					feed.Changes = append(feed.Changes, Change{Op: "upsert", Type: "resume", ID: resumeFeedID(id), Data: p})
				}
			}
			if len(ids) == n {
				feed.Cursor = encodeCursor(f.Epoch, "s", strconv.FormatInt(head, 10), strconv.Itoa(kind), ids[len(ids)-1])
				feed.HasMore = true
				return feed, nil
			}
			continue
		}
		n := limit - len(feed.Changes)
		q, args := "SELECT id FROM "+k.table+" WHERE removed_at IS NULL AND id > ? ORDER BY id LIMIT ?", []any{last, n}
		if k.userdata { // the user's rows of live items (REQ-LIB-01)
			t := udTable[k.table]
			q = "SELECT x.id FROM " + t[0] + " u JOIN " + k.table + " x ON x.id = u." + t[1] + " WHERE u.user_id = ? AND " +
				"x.removed_at IS NULL AND u." + t[1] + " > ? ORDER BY u." + t[1] + " LIMIT ?"
			args = []any{user, last, n}
		}
		ids, err := queryIDs(ctx, tx, q, args...)
		if err != nil {
			return nil, err
		}
		typ := tableType[k.table]
		if k.userdata && typ == "album" {
			typ = albumUserdata
		}
		objs, err := c.objects(ctx, tx, typ, user, ids, true)
		if err != nil {
			return nil, err
		}
		for _, o := range objs {
			feed.Changes = append(feed.Changes, entry(k, o))
		}
		if len(ids) > 0 {
			last = ids[len(ids)-1]
		}
		// A full batch of ids may have more rows of this kind after it, even when some were not visible (another
		// user's private playlists) and the page is not full.
		if len(feed.Changes) >= limit || len(ids) == n {
			feed.Cursor = encodeCursor(f.Epoch, "s", strconv.FormatInt(head, 10), strconv.Itoa(kind), last)
			feed.HasMore = true
			return feed, nil
		}
	}
	// The snapshot is complete; the same cursor continues with the changes since its start.
	feed.Cursor = encodeCursor(f.Epoch, "c", strconv.FormatInt(head, 10))
	feed.HasMore = true
	return feed, nil
}

func entry(k snapKind, o any) Change {
	if !k.userdata {
		return Change{Op: "upsert", Type: k.typ, ID: ObjectID(o), Data: o}
	}
	var ud any
	switch v := o.(type) {
	case *Album:
		ud = v.ud
	case *Song:
		ud = v.ud
	case *Artist:
		ud = v.ud
	}
	return Change{Op: "upsert", Type: "userdata", ID: udPrefix[k.table] + ObjectID(o), Data: ud}
}

func (c *Catalog) changes(ctx context.Context, tx *sql.Tx, user string, f store.FeedState, after int64, limit int, want func(string) bool,
	feed *Feed) (*Feed, error) {
	feed.Phase = "changes"
	var parts []string
	var args []any
	for _, k := range []string{"artists", "albums", "songs", "playlists"} {
		if want(tableType[k]) {
			parts = append(parts, "SELECT '"+k+"', 0, id, changed_seq, removed_at IS NOT NULL FROM "+k+" WHERE changed_seq > ?")
			args = append(args, after)
		}
		if want("userdata") && k != "playlists" { // the user's rows of live items (REQ-LIB-01)
			t := udTable[k]
			parts = append(parts, "SELECT '"+k+"', 1, u."+t[1]+", u.ud_seq, 0 FROM "+t[0]+" u INDEXED BY "+t[0]+"_seq JOIN "+k+
				" x ON x.id = u."+t[1]+" WHERE u.user_id = ? AND u.ud_seq > ? AND x.removed_at IS NULL")
			args = append(args, user, after)
		}
	}
	if want("resume") && c.ResumeFeed != nil { // the user's album resume points, deletes included (BP-CONN-28)
		parts = append(parts, "SELECT 'resume_log', 0, l.target_id, l.seq, NOT EXISTS (SELECT 1 FROM resume_points r "+
			"WHERE r.user_id = l.user_id AND r.kind = 'album' AND r.target_id = l.target_id) FROM resume_log l "+
			"INDEXED BY resume_log_seq WHERE l.user_id = ? AND l.seq > ?")
		args = append(args, user, after)
	}
	feed.Cursor = encodeCursor(f.Epoch, "c", strconv.FormatInt(after, 10))
	// At the head nothing can be newer (f was read in this transaction): an idle poll costs no table reads.
	if len(parts) == 0 || after >= f.Head {
		return feed, nil
	}
	rows, err := tx.QueryContext(ctx, strings.Join(parts, " UNION ALL ")+" ORDER BY 4 LIMIT ?", append(args, limit+1)...)
	if err != nil {
		return nil, err
	}
	type row struct {
		table   string
		ud      bool
		id      string
		seq     int64
		removed bool
	}
	var list []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.table, &r.ud, &r.id, &r.seq, &r.removed); err != nil {
			rows.Close()
			return nil, err
		}
		list = append(list, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(list) > limit {
		list, feed.HasMore = list[:limit], true
	}
	// Load the upserted objects per table in one query each.
	// Albums read only for userdata records load without audioFormat (BP-OBJ-01: it reads every song of the albums).
	need := map[string][]string{}
	content := map[string]bool{}
	for _, r := range list {
		if !r.removed && !r.ud {
			content[r.table+"/"+r.id] = true
		}
	}
	var resumeIDs []string
	for _, r := range list {
		if r.removed {
			continue
		}
		if r.table == "resume_log" {
			resumeIDs = append(resumeIDs, r.id)
			continue
		}
		key := r.table
		if r.table == "albums" && !content[r.table+"/"+r.id] {
			key = albumUserdata
		}
		need[key] = append(need[key], r.id)
	}
	loaded := map[string]any{}
	for table, ids := range need {
		typ := tableType[table]
		if table == albumUserdata {
			typ, table = albumUserdata, "albums"
		}
		objs, err := c.objects(ctx, tx, typ, user, ids, true)
		if err != nil {
			return nil, err
		}
		for _, o := range objs {
			loaded[table+"/"+ObjectID(o)] = o
		}
	}
	var points map[string]any
	if len(resumeIDs) > 0 {
		if points, err = c.ResumeFeed(ctx, tx, user, resumeIDs); err != nil {
			return nil, err
		}
	}
	for _, r := range list {
		if r.table == "resume_log" {
			if p := points[r.id]; p != nil && !r.removed {
				feed.Changes = append(feed.Changes, Change{Op: "upsert", Type: "resume", ID: resumeFeedID(r.id), Data: p})
			} else {
				feed.Changes = append(feed.Changes, Change{Op: "delete", Type: "resume", ID: resumeFeedID(r.id)})
			}
			feed.Cursor = encodeCursor(f.Epoch, "c", strconv.FormatInt(r.seq, 10))
			continue
		}
		o, ok := loaded[r.table+"/"+r.id]
		switch {
		case r.ud && ok:
			feed.Changes = append(feed.Changes, entry(snapKind{table: r.table, userdata: true}, o))
		case r.ud:
		case r.removed || !ok:
			feed.Changes = append(feed.Changes, Change{Op: "delete", Type: tableType[r.table], ID: r.id})
		default:
			feed.Changes = append(feed.Changes, Change{Op: "upsert", Type: tableType[r.table], ID: r.id, Data: o})
		}
		feed.Cursor = encodeCursor(f.Epoch, "c", strconv.FormatInt(r.seq, 10))
	}
	if !feed.HasMore {
		// Everything up to the head that this user can see is in this page: other users' user data and resume points
		// move the head too, and a cursor left behind them would never reach it (no 304, a full query every poll).
		feed.Cursor = encodeCursor(f.Epoch, "c", strconv.FormatInt(f.Head, 10))
	}
	return feed, nil
}

// LibraryInfo is GET /library (contract §5.1).
type LibraryInfo struct {
	Generation string         `json:"generation"`
	Counts     map[string]int `json:"counts"`
	LastScanAt *string        `json:"lastScanAt"`
	Scanning   bool           `json:"scanning"`
	Libraries  []Ref          `json:"libraries"`
}

// Library returns the counts and generation; libraries and scanning come from the caller.
func (c *Catalog) Library(ctx context.Context, user string) (*LibraryInfo, error) {
	gen, err := c.Generation(ctx)
	if err != nil {
		return nil, err
	}
	info := &LibraryInfo{Generation: gen, Counts: map[string]int{"playlists": 0}}
	var ar, al, so, pl int
	var last sql.NullInt64
	if err := c.St.R.QueryRowContext(ctx, "SELECT (SELECT count(*) FROM artists INDEXED BY artists_list WHERE removed_at IS NULL), "+
		"(SELECT count(*) FROM albums INDEXED BY albums_list WHERE removed_at IS NULL), "+
		"(SELECT count(*) FROM songs INDEXED BY songs_list WHERE removed_at IS NULL), "+
		"(SELECT count(*) FROM playlists p WHERE removed_at IS NULL AND "+visible+"), "+
		"(SELECT max(last_scan_at) FROM libraries)", user).Scan(&ar, &al, &so, &pl, &last); err != nil {
		return nil, err
	}
	info.Counts["artists"], info.Counts["albums"], info.Counts["songs"], info.Counts["playlists"] = ar, al, so, pl
	info.LastScanAt = optTime(last)
	return info, nil
}

// LibraryChanged is the data of the library.changed push event (contract §11.2): the head cursor, the generation and
// the feed types with a change after the sequence number after. It returns the head to pass as after next time.
func (c *Catalog) LibraryChanged(ctx context.Context, after int64) (map[string]any, int64, error) {
	f, err := store.ReadFeedState(c.St.R)
	if err != nil {
		return nil, after, err
	}
	types := []string{}
	for _, k := range []struct{ typ, query string }{
		{"artist", "SELECT 1 FROM artists WHERE changed_seq > ? LIMIT 1"},
		{"album", "SELECT 1 FROM albums WHERE changed_seq > ? LIMIT 1"},
		{"song", "SELECT 1 FROM songs WHERE changed_seq > ? LIMIT 1"},
		{"playlist", "SELECT 1 FROM playlists WHERE changed_seq > ? LIMIT 1"},
		// Any user's user data: the event goes to every device, like resume (each feed then reads its own user's rows).
		{"userdata", "SELECT 1 FROM user_artists WHERE ud_seq > ?1 UNION ALL SELECT 1 FROM user_albums WHERE ud_seq > ?1 " +
			"UNION ALL SELECT 1 FROM user_songs WHERE ud_seq > ?1 LIMIT 1"},
		{"resume", "SELECT 1 FROM resume_log WHERE seq > ? LIMIT 1"}, // album resume points (BP-CONN-28)
	} {
		var one int
		if err := c.St.R.QueryRowContext(ctx, k.query, after).Scan(&one); err == nil {
			types = append(types, k.typ)
		} else if !errors.Is(err, sql.ErrNoRows) {
			return nil, after, err
		}
	}
	return map[string]any{"cursor": encodeCursor(f.Epoch, "c", strconv.FormatInt(f.Head, 10)), "types": types,
		"generation": "g_" + strconv.FormatInt(f.Generation, 10)}, f.Head, nil
}
