package library

import (
	"context"
	"testing"
)

// A scan that a previous process left running or queued is failed ("interrupted") at startup; finished scans keep
// their state (an upgrade must not leave a scan "running" for good).
func TestInterruptedScans(t *testing.T) {
	e := newEnv(t)
	for _, s := range []string{"running", "queued", "done", "failed"} {
		if _, err := e.st.W.Exec("INSERT INTO scans(library_id, trigger, full, state) VALUES('main', 'manual', 0, ?)", s); err != nil {
			t.Fatal(err)
		}
	}
	if err := NewManager(e.sc, nil).Interrupted(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := e.count("SELECT count(*) FROM scans WHERE state IN ('running', 'queued')"); n != 0 {
		t.Errorf("%d scans still running or queued", n)
	}
	if n := e.count("SELECT count(*) FROM scans WHERE state = 'failed' AND errors LIKE '%interrupted%' AND finished_at IS NOT NULL"); n != 2 {
		t.Errorf("%d interrupted scans, want 2", n)
	}
	if n := e.count("SELECT count(*) FROM scans WHERE state = 'done'"); n != 1 {
		t.Errorf("done scans changed: %d", n)
	}
}

// The scan reports progress after every album unit, so files_seen rises during a long scan.
func TestScanProgress(t *testing.T) {
	requireFFmpeg(t)
	e := newEnv(t)
	e.build(album("A/X", "A", "X", 200, "One", "Two"), album("B/Y", "B", "Y", 300, "Three"))
	var seen []int
	rep := &Report{Progress: func(r *Report) { seen = append(seen, r.FilesSeen) }}
	if err := e.sc.Scan(context.Background(), Request{}, rep); err != nil {
		t.Fatal(err)
	}
	if len(seen) != 2 || seen[len(seen)-1] != 3 || seen[0] == 0 {
		t.Errorf("progress = %v, want two calls ending at 3", seen)
	}
}
