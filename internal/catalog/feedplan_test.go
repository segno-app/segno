package catalog

import (
	"context"
	"strings"
	"testing"

	"segno/internal/store"
)

// The feed's userdata arms and the library.changed probe must use the user tables' ud_seq indexes; a scan of a
// table on every poll cost 20 ms per idle poll (measured).
func TestFeedUserdataUsesPartialIndex(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	for _, k := range []string{"user_artists", "user_albums", "user_songs"} {
		for _, q := range []string{
			"SELECT 1 FROM " + k + " INDEXED BY " + k + "_seq WHERE user_id = 'u_1' AND ud_seq > ?", // as the feed asks
			"SELECT 1 FROM " + k + " WHERE ud_seq > ?1 LIMIT 1",
		} {
			rows, err := st.R.QueryContext(ctx, "EXPLAIN QUERY PLAN "+q, 5)
			if err != nil {
				t.Fatal(err)
			}
			var plan []string
			for rows.Next() {
				var id, parent, nu int
				var d string
				if err := rows.Scan(&id, &parent, &nu, &d); err != nil {
					t.Fatal(err)
				}
				plan = append(plan, d)
			}
			rows.Close()
			if p := strings.Join(plan, "; "); !strings.Contains(p, k+"_seq") {
				t.Errorf("%s: plan %q does not use %s_seq", q, p, k)
			}
		}
	}
}
