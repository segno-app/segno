package library

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// In the managed library (BP-SCAN-05), a folder or file that is gone without Segno having moved it halts the library
// (every scan fails and writes nothing, the inbox waits) until it is back or the admin accepts the loss.
func TestManagedMissingFolderHalts(t *testing.T) {
	ie := newInboxEnv(t)
	ctx := context.Background()
	ie.drop(album("A/One", "A", "One", 300, "a1", "a2"), album("B/Two", "B", "Two", 400, "b1"))
	moved := ie.pass()
	if len(moved) != 2 {
		t.Fatalf("moved %v", moved)
	}
	live := func() int { return ie.count("SELECT count(*) FROM songs WHERE removed_at IS NULL") }
	one := ie.one("SELECT dir FROM albums WHERE name = 'One'")
	two := ie.one("SELECT dir FROM albums WHERE name = 'Two'")

	// The folder vanishes behind Segno's back (a half-mounted disk, a slip in the shell).
	away := filepath.Join(t.TempDir(), "away")
	if err := os.Rename(filepath.Join(ie.root, one), away); err != nil {
		t.Fatal(err)
	}
	rep := ie.scan(Request{})
	if !rep.Failed || rep.Removed != 0 || live() != 3 {
		t.Fatalf("missing folder: failed %v removed %d live %d", rep.Failed, rep.Removed, live())
	}
	h := Halted(ctx, ie.st, "main")
	if len(h) != 1 || h[0].Path != one || h[0].Reason != MissingFolder {
		t.Fatalf("halt = %v", h)
	}
	// A scan of another folder (the watcher) is widened to the whole library and fails too.
	if rep := ie.scan(Request{Scopes: []string{two}}); !rep.Failed || live() != 3 {
		t.Fatalf("scoped scan while halted: failed %v live %d", rep.Failed, live())
	}
	// The inbox moves nothing, and Delete is refused.
	ie.drop(album("C/Three", "C", "Three", 500, "c1"))
	if n, err := ie.in.Once(ctx); n != 0 || err != nil {
		t.Fatalf("inbox moved %d (%v) while halted", n, err)
	}
	if err := ie.in.Delete(ctx, ie.one("SELECT id FROM albums WHERE name = 'Two'")); err != ErrHalted {
		t.Fatalf("delete while halted: %v", err)
	}
	// Back in place: the next scan clears the halt and nothing was lost.
	if err := os.Rename(away, filepath.Join(ie.root, one)); err != nil {
		t.Fatal(err)
	}
	if rep := ie.scan(Request{}); rep.Failed || rep.Removed != 0 || Halted(ctx, ie.st, "main") != nil || live() != 3 {
		t.Fatalf("after putting it back: failed %v removed %d halt %v", rep.Failed, rep.Removed, Halted(ctx, ie.st, "main"))
	}
}

func TestManagedMissingFileHaltsAndAccept(t *testing.T) {
	ie := newInboxEnv(t)
	ctx := context.Background()
	ie.drop(album("A/One", "A", "One", 300, "a1", "a2"))
	ie.pass()
	one := ie.one("SELECT dir FROM albums WHERE name = 'One'")
	if err := os.Remove(filepath.Join(ie.root, one, "02 a2.flac")); err != nil {
		t.Fatal(err)
	}
	rep := ie.scan(Request{Scopes: []string{one}})
	h := Halted(ctx, ie.st, "main")
	if !rep.Failed || rep.Removed != 0 || len(h) != 1 || h[0].Path != one || !strings.Contains(h[0].Reason, "02 a2.flac") {
		t.Fatalf("missing file: failed %v removed %d halt %v", rep.Failed, rep.Removed, h)
	}
	// The admin accepts the loss: only then is the song removed.
	if n, err := AcceptMissing(ctx, ie.st, "main", ie.now.UnixMilli()); n != 1 || err != nil {
		t.Fatalf("accept: %d %v", n, err)
	}
	rep = ie.scan(Request{})
	if rep.Failed || rep.Removed != 1 || Halted(ctx, ie.st, "main") != nil {
		t.Fatalf("after accept: failed %v removed %d errors %v", rep.Failed, rep.Removed, rep.Errors)
	}
	if n := ie.count("SELECT count(*) FROM expected_changes"); n != 0 {
		t.Errorf("expected changes left: %d", n)
	}
	// The same loss again later is a new halt, not a standing permission.
	if err := os.Remove(filepath.Join(ie.root, one, "01 a1.flac")); err != nil {
		t.Fatal(err)
	}
	if rep := ie.scan(Request{}); !rep.Failed {
		t.Fatalf("second loss did not halt")
	}
}

// Delete, a replacement and a restore are Segno's own changes: they apply without a halt.
func TestManagedOwnChangesApply(t *testing.T) {
	ie := newInboxEnv(t)
	ctx := context.Background()
	ie.drop(album("A/One", "A", "One", 300, "a1", "a2"), album("B/Two", "B", "Two", 400, "b1"))
	ie.pass()
	id := ie.one("SELECT id FROM albums WHERE name = 'One'")
	if err := ie.in.Delete(ctx, id); err != nil {
		t.Fatal(err)
	}
	rep := ie.scan(Request{Scopes: []string{id}})
	if rep.Failed || rep.Removed != 2 || Halted(ctx, ie.st, "main") != nil {
		t.Fatalf("delete: failed %v removed %d errors %v", rep.Failed, rep.Removed, rep.Errors)
	}
	trash, err := ie.in.Trash(ctx)
	if err != nil || len(trash) != 1 {
		t.Fatalf("trash %v %v", trash, err)
	}
	if err := ie.in.Restore(ctx, trash[0].Name); err != nil {
		t.Fatal(err)
	}
	rep = ie.scan(Request{Scopes: []string{id}})
	if rep.Failed || rep.Revived != 2 || ie.count("SELECT count(*) FROM songs WHERE removed_at IS NULL") != 3 {
		t.Fatalf("restore: failed %v revived %d errors %v", rep.Failed, rep.Revived, rep.Errors)
	}
	if rep := ie.scan(Request{Full: true}); rep.Failed || rep.Removed != 0 {
		t.Fatalf("full scan after: failed %v removed %d", rep.Failed, rep.Removed)
	}
}

// A library id that vanished from the config is refused, not emptied.
func TestManagedUnconfiguredRefused(t *testing.T) {
	ie := newInboxEnv(t)
	ie.drop(album("A/One", "A", "One", 300, "a1"))
	ie.pass()
	ie.sc.Root.ID = "renamed"
	if err := ie.sc.RemoveUnconfigured(context.Background()); err == nil {
		t.Fatal("unconfigured library accepted")
	}
	if n := ie.count("SELECT count(*) FROM songs WHERE removed_at IS NULL"); n != 1 {
		t.Fatalf("songs tombstoned: %d live", n)
	}
}
