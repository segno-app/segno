package catalog

import (
	"context"
	"database/sql"
	"errors"

	"segno/internal/store"
)

// SetAlbumRating sets user's rating of an album, 0..5 (0 clears; contract §5.5). User data moves ud_seq, never
// changed_seq or generation. The rating also moves the ud_seq of user's rows of the album's own artists (album
// artists, not guests), whose meanRating it changes, as a play moves its artists' (BP-RATE-01).
func (c *Catalog) SetAlbumRating(ctx context.Context, user, id string, rating int) error {
	return c.St.WriteSeq(ctx, func(tx *store.Tx) error {
		var one int
		if err := tx.QueryRow("SELECT 1 FROM albums WHERE id = ? AND removed_at IS NULL", id).Scan(&one); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrNotFound
			}
			return err
		}
		if err := TouchUserdata(tx, "albums", user, id, "rating = ?", rating); err != nil {
			return err
		}
		artists, err := queryIDs(ctx, tx, "SELECT DISTINCT aa.artist_id FROM album_artists aa JOIN artists ar ON ar.id = aa.artist_id "+
			"WHERE aa.album_id = ? AND aa.role = 1 AND ar.removed_at IS NULL ORDER BY aa.artist_id", id)
		if err != nil {
			return err
		}
		for _, a := range artists { // each row its own sequence number (the feed pages by ud_seq)
			if err := TouchUserdata(tx, "artists", user, a, ""); err != nil {
				return err
			}
		}
		return nil
	})
}

// AlbumUserdata reads user's rating and starredAt of an album (the userdata.updated event, contract §7.9.10).
func (c *Catalog) AlbumUserdata(ctx context.Context, user, id string) (int, *string, error) {
	var rating int
	var at sql.NullInt64
	err := c.St.R.QueryRowContext(ctx, "SELECT coalesce(ua.rating, 0), ua.starred_at FROM albums a"+UDJoin("albums", "ua", "a", user)+
		"WHERE a.id = ?", id).Scan(&rating, &at)
	if err != nil {
		return 0, nil, err
	}
	return rating, optTime(at), nil
}

// TouchUserdata writes user's row of an item of table ("songs", "albums", "artists") with a new ud_seq: set (such as
// "rating = ?", "" = none) with args applied to the row, made with defaults first when it does not exist yet.
func TouchUserdata(tx *store.Tx, table, user, id, set string, args ...any) error {
	t := udTable[table]
	seq := tx.NextSeq()
	if _, err := tx.Exec("INSERT INTO "+t[0]+" (user_id, "+t[1]+", ud_seq) VALUES (?, ?, ?) ON CONFLICT DO UPDATE SET ud_seq = excluded.ud_seq",
		user, id, seq); err != nil {
		return err
	}
	if set == "" {
		return nil
	}
	_, err := tx.Exec("UPDATE "+t[0]+" SET "+set+" WHERE user_id = ? AND "+t[1]+" = ?", append(args, user, id)...)
	return err
}

// User data is per user over the one shared library (REQ-LIB-01): one row per user and item in user_songs,
// user_albums and user_artists, no row = rating 0, not starred, no plays. Reads join the caller's rows.

// userLit is user as an SQL string literal, for the joins of fixed queries. User ids are Segno's own ("u_1", "u_" plus
// random characters); anything else reads as no user, so a join finds no rows.
func userLit(user string) string {
	if user == "" || len(user) > 64 {
		return "''"
	}
	for _, r := range user {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-') {
			return "''"
		}
	}
	return "'" + user + "'"
}

// udTable is the user-data table of a content table and its item column.
var udTable = map[string][2]string{"songs": {"user_songs", "song_id"}, "albums": {"user_albums", "album_id"},
	"artists": {"user_artists", "artist_id"}}

// UDJoin is "LEFT JOIN <user table> <alias> ON <alias>.user_id = '<user>' AND <alias>.<item> = <item alias>.id" for
// table ("songs", "albums", "artists") joined to the content row aliased item.
func UDJoin(table, alias, item, user string) string {
	t := udTable[table]
	return " LEFT JOIN " + t[0] + " " + alias + " ON " + alias + ".user_id = " + userLit(user) + " AND " + alias + "." + t[1] +
		" = " + item + ".id "
}
