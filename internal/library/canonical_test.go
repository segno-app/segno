package library

import (
	"context"
	"testing"
)

// Canonical names: an artist with a tracker id and two spellings is due once; the tracker's name becomes its name; a
// new spelling makes it due again; an artist with one spelling is never asked.
func TestCanonicalArtistName(t *testing.T) {
	e := newEnv(t)
	credit := func(name string) map[string]any {
		return map[string]any{"artists": []any{map[string]any{"id": 7, "name": name}}}
	}
	a1 := album("Yngwie/1984", "Yngwie Malmsteen", "Rising Force", 300, "One")
	a1.Sidecar = map[string]any{"version": 1, "album": map[string]any{"id": 1, "name": "Rising Force", "credits": credit("Yngwie Malmsteen")}}
	a2 := album("Yngwie/1985", "Yngwie J. Malmsteen", "Marching Out", 300, "One")
	a2.Sidecar = map[string]any{"version": 1, "album": map[string]any{"id": 2, "name": "Marching Out", "credits": credit("Yngwie J. Malmsteen")}}
	a3 := album("Other/2001", "Other", "Solo", 300, "One")
	a3.Sidecar = map[string]any{"version": 1, "album": map[string]any{"id": 3, "name": "Solo", "credits": map[string]any{"artists": []any{map[string]any{"id": 8, "name": "Other"}}}}}
	e.build(a1, a2, a3)
	e.scan(Request{})
	ctx := context.Background()
	due, err := CanonicalDue(ctx, e.st)
	if err != nil || len(due) != 1 || due[0].ExtID != "7" {
		t.Fatalf("due %+v %v", due, err)
	}
	before := e.one("SELECT name FROM artists WHERE ext_id = '7'")
	want := "Yngwie Malmsteen"
	if before == want {
		want = "Yngwie J. Malmsteen"
	}
	if err := SetCanonical(ctx, e.st, due[0], want, 1); err != nil {
		t.Fatal(err)
	}
	if got := e.one("SELECT name FROM artists WHERE ext_id = '7'"); got != want {
		t.Errorf("name %q, want %q", got, want)
	}
	if due, _ := CanonicalDue(ctx, e.st); len(due) != 0 {
		t.Errorf("due again %+v", due)
	}
	e.scan(Request{}) // a rescan keeps the tracker's name
	if got := e.one("SELECT name FROM artists WHERE ext_id = '7'"); got != want {
		t.Errorf("after rescan %q", got)
	}
	a4 := album("Yngwie/1986", "Yngwie Malmsteen's Rising Force", "Trilogy", 300, "One")
	a4.Sidecar = map[string]any{"version": 1, "album": map[string]any{"id": 4, "name": "Trilogy", "credits": credit("Yngwie Malmsteen's Rising Force")}}
	e.build(a4)
	e.scan(Request{})
	if due, _ := CanonicalDue(ctx, e.st); len(due) != 1 {
		t.Errorf("a new spelling is not due: %+v", due)
	}
}
