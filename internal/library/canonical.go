package library

import (
	"context"
	"sort"
	"strings"

	"segno/internal/store"
)

// Canonical artist names: an artist with a tracker id (ext_id) whose albums spell it in more
// than one way is shown under the tracker's name for that id (media.Names asks), not under "the spelling most of its
// albums use". Asked once per set of spellings; a new spelling asks again. Without an answer the spelling rule stays.

// CanonicalAsk is an artist whose tracker name is due: its id, tracker id and current spellings (the key for
// canonical_for).
type CanonicalAsk struct {
	ID, ExtID, Spellings string
}

// CanonicalDue lists the artists whose tracker name is due.
func CanonicalDue(ctx context.Context, st *store.Store) ([]CanonicalAsk, error) {
	rows, err := st.R.QueryContext(ctx, "SELECT ar.id, ar.ext_id, ar.canonical_for, aa.name FROM artists ar "+
		"JOIN album_artists aa ON aa.artist_id = ar.id JOIN albums a ON a.id = aa.album_id "+
		"WHERE ar.ext_id != '' AND ar.removed_at IS NULL AND a.removed_at IS NULL GROUP BY ar.id, aa.name ORDER BY ar.id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type acc struct {
		ext, asked string
		names      []string
	}
	by := map[string]*acc{}
	var order []string
	for rows.Next() {
		var id, ext, asked, name string
		if err := rows.Scan(&id, &ext, &asked, &name); err != nil {
			return nil, err
		}
		a := by[id]
		if a == nil {
			a = &acc{ext: ext, asked: asked}
			by[id] = a
			order = append(order, id)
		}
		a.names = append(a.names, name)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var out []CanonicalAsk
	for _, id := range order {
		a := by[id]
		if len(a.names) < 2 {
			continue
		}
		sort.Strings(a.names)
		if sp := strings.Join(a.names, "\x1f"); sp != a.asked {
			out = append(out, CanonicalAsk{ID: id, ExtID: a.ext, Spellings: sp})
		}
	}
	return out, nil
}

// SetCanonical stores the tracker's answer for the spellings it was asked for ("" = no name: the spelling rule) and
// refreshes the artist, so the name change reaches the clients through the change feed.
func SetCanonical(ctx context.Context, st *store.Store, ask CanonicalAsk, name string, now int64) error {
	return st.WriteSeq(ctx, func(tx *store.Tx) error {
		if _, err := tx.Exec("UPDATE artists SET canonical_name = ?, canonical_for = ? WHERE id = ?",
			strings.TrimSpace(name), ask.Spellings, ask.ID); err != nil {
			return err
		}
		return refreshArtist(tx, ask.ID, now)
	})
}
