package httpapi

import (
	"context"
	"sync"
	"testing"

	"segno/internal/catalog"
	"segno/internal/media"
)

// Computed gain (REQ-RG-01/02): rsgain fills replayGain for every album without touching the files (REQ-FS-01); the
// feed carries the new values but the generation stays.
func TestAPIGain(t *testing.T) {
	e := newAPI(t)
	tools := media.CheckTools(context.Background(), nil)
	if !tools.Rsgain.OK() {
		t.Skip("rsgain missing")
	}
	var lib catalog.LibraryInfo
	e.do("GET", "/api/v1/library", "", 200, &lib)
	cursor, _ := e.sync("", "500")
	before := treeState(t, e.root)

	g := media.NewGain(e.st, tools.Rsgain.Path, tools.Rsgain.Version, e.root, nil)
	albums := 0
	for {
		did, err := g.RunOnce(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if !did {
			break
		}
		if albums++; albums > 20 {
			t.Fatal("gain does not converge")
		}
	}
	if albums != 5 {
		t.Errorf("computed %d albums, want 5", albums)
	}
	if after := treeState(t, e.root); after != before {
		t.Errorf("gain changed the library:\n%s\n---\n%s", before, after)
	}
	var obj struct {
		Album catalog.Album
		Songs []catalog.Song
	}
	ids := e.songIDs("First")
	var song catalog.Song
	e.song(ids[0], &song)
	e.do("GET", "/api/v1/albums/"+song.AlbumID+"?include=songs", "", 200, &obj)
	rg := obj.Songs[0].ReplayGain
	if rg.TrackGainDb == nil || rg.TrackPeak == nil || rg.AlbumGainDb == nil || obj.Album.ReplayGain == nil ||
		*obj.Album.ReplayGain.AlbumGainDb != *rg.AlbumGainDb {
		t.Fatalf("gain not served: %+v / %+v", rg, obj.Album.ReplayGain)
	}
	// Two sines at the same level: about +3.8 dB to reach -18 LUFS.
	if *rg.TrackGainDb < -10 || *rg.TrackGainDb > 20 || *rg.TrackPeak <= 0 || *rg.TrackPeak > 1 {
		t.Errorf("implausible gain %v peak %v", *rg.TrackGainDb, *rg.TrackPeak)
	}
	var lib2 catalog.LibraryInfo
	e.do("GET", "/api/v1/library", "", 200, &lib2)
	if lib2.Generation != lib.Generation {
		t.Error("derived gain moved the generation")
	}
	_, changes := e.sync(cursor, "500")
	if len(changes) < 5+8 {
		t.Errorf("feed after gain: %v", changes)
	}
}

// Several workers never take the same album (GainWorkers).
func TestAPIGainParallel(t *testing.T) {
	e := newAPI(t)
	tools := media.CheckTools(context.Background(), nil)
	if !tools.Rsgain.OK() {
		t.Skip("rsgain missing")
	}
	g := media.NewGain(e.st, tools.Rsgain.Path, tools.Rsgain.Version, e.root, nil)
	var mu sync.Mutex
	total := 0
	var wg sync.WaitGroup
	for range 3 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				did, err := g.RunOnce(context.Background())
				if err != nil {
					t.Error(err)
					return
				}
				if !did {
					return
				}
				mu.Lock()
				total++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if total != 5 {
		t.Errorf("computed %d albums with 3 workers, want 5 (each once)", total)
	}
}
