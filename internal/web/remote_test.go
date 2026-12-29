package web

import (
	"os"
	"reflect"
	"strings"
	"testing"

	"segno/internal/catalog"
	"segno/internal/playback"
)

// A song that is gone is a row of its own, "Unavailable song", so the list always has one row per item: live.js
// and the indices after the gap stay right, and the card has nothing to reload for.
func TestTrackListUnavailableSong(t *testing.T) {
	songs := []*catalog.Song{song("1", "a", 1), song("2", "a", 2), nil, song("4", "a", 4), song("5", "b", 1), nil}
	rows := map[int]*listRow{}
	for _, e := range trackList(songs, 2, false) {
		if e.Row != nil {
			rows[e.Row.Index] = e.Row
		}
		if e.Block != nil {
			for _, d := range e.Block.Discs {
				for i := range d.Rows {
					rows[d.Rows[i].Index] = &d.Rows[i]
				}
			}
		}
	}
	if len(rows) != len(songs) {
		t.Fatalf("%d rows for %d items", len(rows), len(songs))
	}
	for _, i := range []int{2, 5} {
		r := rows[i]
		if r == nil || !r.Unavailable || r.Song == nil || r.Song.Title != "Unavailable song" || r.Num != "–" {
			t.Fatalf("row %d: %+v", i, r)
		}
	}
	if !rows[2].Current || rows[5].Current || rows[0].Unavailable {
		t.Fatalf("current or unavailable flags: %+v %+v %+v", rows[2], rows[5], rows[0])
	}
}

// The menu's reason when no device can take the music.
func TestOutputReason(t *testing.T) {
	if got := outputReason(nil); got != "No player is online. Open Segno on a device that plays." {
		t.Fatalf("no rows: %q", got)
	}
	if got := outputReason([]outputRow{{Name: "Pixel", Disabled: true}}); !strings.HasPrefix(got, "No player is online") {
		t.Fatalf("all offline: %q", got)
	}
	if got := outputReason([]outputRow{{Name: "Pixel", Disabled: true}, {Name: "Mac"}}); got != "Nothing is playing; pick a device." {
		t.Fatalf("one online: %q", got)
	}
}

// Unused queueCard fields and CSS selectors stay out.
func TestNoDeadWebCode(t *testing.T) {
	card := reflect.TypeOf(queueCard{})
	for _, f := range []string{"Pct", "State", "DeviceKind", "LeftMs", "ProgPct", "Items"} {
		if _, ok := card.FieldByName(f); ok {
			t.Errorf("queueCard.%s is unused", f)
		}
	}
	css, err := os.ReadFile("static/segno.css")
	if err != nil {
		t.Fatal(err)
	}
	for _, sel := range []string{".lrow.cursor", ".lrow.is-now", ".lrow.played", ".eqg", "button.lrow", ".queue-side", ".clamp1"} {
		if strings.Contains(string(css), sel) {
			t.Errorf("segno.css still has %s", sel)
		}
	}
}

// An empty live queue's chip names just the device, like the finished state ("Paused on X" says nothing is paused).
func TestLiveChipEmptyQueue(t *testing.T) {
	devID, devName := "d1", "Galaxy S25"
	pt := &playback.PlayTarget{DeviceID: &devID, DeviceName: &devName, Reason: "lastPlayer"}
	l := &playback.Live{
		Queue:      &playback.Queue{ItemCount: 0},
		PlayTarget: pt,
		Devices:    []playback.LiveDevice{{DeviceID: "d1", DeviceName: "Galaxy S25", Kind: "phone", Online: true, CanPlay: true}},
	}
	if c := liveChip(l); c.Text != "Galaxy S25" || c.Class != "paused" {
		t.Fatalf("empty: %+v", c)
	}
	l.Queue.ItemCount = 3
	if c := liveChip(l); c.Text != "Paused on Galaxy S25" {
		t.Fatalf("not empty: %+v", c)
	}
}
