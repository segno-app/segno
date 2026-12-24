package library

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"segno/internal/synthlib"
)

func TestParseSidecar(t *testing.T) {
	o, warnings, err := ParseSidecar([]byte(`{"version": 1, "album": {
		"id": 1337, "name": "METAL FORTH", "releaseType": 1, "tags": ["metal", "kawaii.metal"], "year": 2025,
		"credits": {"artists": [{"id": 12, "name": "BABYMETAL"}], "composers": [{"id": 9, "name": "X"}],
		            "with": [{"id": 1, "name": "Bloodywood"}, {"id": 2, "name": "Electric Callboy"}, {"id": 3}]},
		"edition": {"confirmed": false, "title": "Japan", "catalogueNumber": "TFCC-1", "recordLabel": "Toy's Factory",
		            "media": "CD", "year": 2026},
		"wikiBody": "ignored"},
		"extra": {"anything": [1, {"x": "y"}], "Album": 3}}`))
	if err != nil {
		t.Fatal(err)
	}
	want := &AlbumInfo{Name: "METAL FORTH", Year: 2025, ReleaseTypes: []string{"Album"}, Tags: []string{"metal", "kawaii metal"},
		Artists: []ArtistRef{{"12", "BABYMETAL"}}, With: []ArtistRef{{"1", "Bloodywood"}, {"2", "Electric Callboy"}},
		EditionTitle: "Japan", EditionCatalogNumber: "TFCC-1", EditionRecordLabel: "Toy's Factory", Media: "CD", EditionYear: 2026}
	if o.Version != 1 || o.AlbumID != "1337" || !reflect.DeepEqual(o.Info, want) {
		t.Errorf("got %+v %+v", o, o.Info)
	}
	// Nothing inside "extra" is looked at; edition.confirmed and the unused credit roles are known but not used.
	if !reflect.DeepEqual(warnings, []string{"album.credits.with[2]: wrong type, dropped", "album.wikiBody: unknown field, ignored"}) {
		t.Errorf("warnings %q", warnings)
	}
	// The tracker's numbering (REQ-TAG-06); any other value is Unknown with one warning.
	for rt, want := range map[string]string{`1`: "Album", `3`: "Soundtrack", `5`: "EP", `6`: "Anthology",
		`7`: "Compilation", `9`: "Single", `"11"`: "Live", `13`: "Remix", `14`: "Bootleg", `15`: "Interview", `17`: "Demo",
		`18`: "Concert Recording", `19`: "DJ Mix", `8`: "Unknown", `99`: "Unknown", `"EP"`: "Unknown"} {
		o, warnings, err := ParseSidecar([]byte(`{"version": 1, "album": {"releaseType": ` + rt + `}}`))
		wantWarnings := 0
		if want == "Unknown" {
			wantWarnings = 1
		}
		if err != nil || !reflect.DeepEqual(o.Info.ReleaseTypes, []string{want}) || len(warnings) != wantWarnings {
			t.Errorf("releaseType %s: %v %q %v", rt, o.Info.ReleaseTypes, warnings, err)
		}
	}
}

func TestParseSidecarInvalid(t *testing.T) {
	for _, tc := range []struct{ name, body, want string }{
		{"truncated", `{"version": 1, "album": {`, "not a JSON object"},
		{"array", `[1]`, "not a JSON object"},
		{"null", `null`, "not a JSON object"},
		{"no version", `{"album": {}}`, "version"},
		{"version 2", `{"version": 2, "album": {}}`, "version"},
		{"version string", `{"version": "1"}`, "version"},
		{"bom only", "\xef\xbb\xbf", "not a JSON object"},
		{"latin1", "{\"version\": 1, \"album\": {\"name\": \"Caf\xe9\"}}", "UTF-8"},
		{"too large", `{"version": 1, "x": "` + strings.Repeat("a", MaxSidecarBytes) + `"}`, "larger"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, _, err := ParseSidecar([]byte(tc.body)); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestCheckSidecarFile(t *testing.T) {
	root := t.TempDir()
	ctx := context.Background()
	err := synthlib.Build(ctx, root, []synthlib.Album{
		{Dir: "A", Tracks: []synthlib.Track{{File: "01 x.flac"}},
			Sidecar: map[string]any{"version": 1, "album": map[string]any{"name": "X", "Year": 2001}}},
		{Dir: "B", Tracks: []synthlib.Track{{File: "01.flac"}}, RawSidecar: []byte(`{"version":1,`)},
	})
	if err != nil {
		t.Fatal(err)
	}
	rep, err := CheckSidecarFile(filepath.Join(root, "A"))
	// Keys are matched exactly: "Year" is a typo.
	if err != nil || rep.Error != "" || !reflect.DeepEqual(rep.Warnings, []string{"album.Year: unknown field, ignored"}) {
		t.Errorf("A: %+v %v", rep, err)
	}
	rep, err = CheckSidecarFile(filepath.Join(root, "B"))
	if err != nil || rep.Error == "" {
		t.Errorf("B: %+v %v", rep, err)
	}
	if rep.Path != filepath.Join(root, "B", SidecarFile) {
		t.Errorf("B path %q", rep.Path)
	}
	if _, err := CheckSidecarFile(t.TempDir()); !os.IsNotExist(err) {
		t.Errorf("no sidecar: err = %v", err)
	}
}

func TestDiscMarker(t *testing.T) {
	for name, want := range map[string]int{"CD1": 1, "cd 2": 2, "Disc_3": 3, "disk-10": 10, "CD": 0, "Discography": 0,
		"CD1 Bonus": 1, "Album CD2": 2, "Album (Disc 2)": 2, "ACDC 2": 0, "CD0": 0, "2001 Album": 0} {
		if got := DiscMarker(name); got != want {
			t.Errorf("DiscMarker(%q) = %d, want %d", name, got, want)
		}
	}
}

func TestParseSidecarBOM(t *testing.T) {
	if _, _, err := ParseSidecar([]byte("\xef\xbb\xbf{\"version\": 1}")); err != nil {
		t.Fatal(err)
	}
}

func TestFindSidecar(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "navidrome.json"), []byte(`{"version":1}`), 0o644)
	if FindSidecar(dir) != "" {
		t.Fatal("navidrome.json used")
	}
	own := filepath.Join(dir, SidecarFile)
	os.WriteFile(own, []byte(`{"version":1}`), 0o644)
	if FindSidecar(dir) != own {
		t.Fatal("segno.json not found")
	}
}

// The documented template parses without warnings (docs/templates/segno.json).
func TestTemplate(t *testing.T) {
	data, err := os.ReadFile("../../docs/templates/segno.json")
	if err != nil {
		t.Fatal(err)
	}
	o, warnings, err := ParseSidecar(data)
	if err != nil || len(warnings) != 0 {
		t.Fatalf("err %v warnings %v", err, warnings)
	}
	if o.AlbumID != "12345" || o.Info.Year != 1969 || o.Info.EditionCatalogNumber != "FCD 8393-2" || len(o.Info.With) != 1 ||
		o.Info.Tags[1] != "swamp rock" || o.Info.EditionYear != 1987 || o.Info.Media != "CD" {
		t.Errorf("parsed = %+v", o.Info)
	}
}

func TestWithoutAlbumWarns(t *testing.T) {
	_, warns, err := ParseSidecar([]byte(`{"version": 1, "credits": {}}`))
	want := []string{`credits: unknown field, ignored`, `no "album" object: the description is ignored`}
	if err != nil || !reflect.DeepEqual(warns, want) {
		t.Fatalf("%q %v", warns, err)
	}
}

// Keys are matched exactly, no case folding.
func TestKeysAreExact(t *testing.T) {
	o, warns, _ := ParseSidecar([]byte(`{"version": 1, "album": {"ID": 5, "name": "X", "credits": {"Artists": [{"name": "A", "mbid": "x"}]},
		"releasetype": 1, "edition": {"Media": "CD"}}}`))
	want := []string{"album.ID: unknown field, ignored", "album.credits.Artists: unknown field, ignored",
		"album.edition.Media: unknown field, ignored", "album.releasetype: unknown field, ignored"}
	if !reflect.DeepEqual(warns, want) {
		t.Fatalf("%q", warns)
	}
	if o.AlbumID != "" || o.Info.Name != "X" || o.Info.Artists != nil || o.Info.Media != "" || o.Info.ReleaseTypes != nil {
		t.Fatalf("%+v", o.Info)
	}
}

func TestGenreName(t *testing.T) {
	for in, want := range map[string]string{"heavy metal": "Heavy Metal", "j-pop": "J-Pop", "AOR": "AOR", "2010s": "2010s",
		"kawaii metal": "Kawaii Metal", "UK garage": "UK Garage", " female  vocalist ": "Female Vocalist", "élégie": "Élégie"} {
		if got := GenreName(in); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
}
