package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// withRequired adds what every config needs besides data_dir and the keys a test is about, unless the body sets it:
// the inbox and its one library.
func withRequired(s string) []byte {
	if !strings.Contains(s, "inbox =") {
		s = "inbox = \"/srv/inbox\"\n" + s
	}
	if !strings.Contains(s, "[[library]]") {
		s += "\n[[library]]\nid = \"main\"\npath = \"/srv/music\"\n"
	}
	return []byte(s)
}

func write(t *testing.T, s string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "segno.toml")
	if err := os.WriteFile(p, withRequired(s), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestLoad(t *testing.T) {
	c, err := Load(write(t, `
data_dir = "/var/lib/segno"
trusted_proxies = ["127.0.0.1", "172.18.0.5/12"]
[[library]]
id = "main"
name = "Music"
path = "/srv/music"
`))
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Proxies) != 2 || c.Proxies[0].String() != "127.0.0.1/32" || c.Proxies[1].String() != "172.16.0.0/12" {
		t.Fatalf("proxies %v", c.Proxies)
	}
	if c.Listen != ":7440" || c.DailyAt != "04:00" || c.InboxSettleSeconds != 60 || len(c.Libraries) != 1 || c.Libraries[0].ID != "main" {
		t.Fatalf("got %+v", c)
	}
}

func TestLoadErrors(t *testing.T) {
	for _, tc := range []struct{ name, body, want string }{
		{"no data dir", ``, "data_dir is required"},
		{"unknown key", "data_dir = \"/d\"\nlease_ttl = 3", "unknown key"},
		{"bad id", "data_dir = \"/d\"\n[[library]]\nid = \"Main Lib\"\npath = \"/m\"", "library id"},
		{"data inside root", "data_dir = \"/m/segno\"\n[[library]]\nid = \"a\"\npath = \"/m\"", "overlap"},
		{"root inside data", "data_dir = \"/d\"\n[[library]]\nid = \"a\"\npath = \"/d/music\"", "overlap"},
		{"bad daily time", "data_dir = \"/d\"\ndaily_at = \"4am\"", "daily_at"},
		{"bad proxy", "data_dir = \"/d\"\ntrusted_proxies = [\"proxy.example\"]", "trusted_proxies"},
		{"no inbox", "inbox = \"\"\ndata_dir = \"/d\"", "inbox is required"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Load(write(t, tc.body))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestWithin(t *testing.T) {
	for _, tc := range []struct {
		path, root string
		want       bool
	}{
		{"/m", "/m", true}, {"/m/a", "/m", true}, {"/ma", "/m", false}, {"/", "/m", false}, {"/m/../x", "/m", false},
		{"/m/..data", "/m", true},
	} {
		if got := within(tc.path, tc.root); got != tc.want {
			t.Errorf("within(%q, %q) = %v", tc.path, tc.root, got)
		}
	}
}

func TestGainFlag(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "segno.toml")
	os.WriteFile(p, withRequired("data_dir = \""+filepath.Join(dir, "data")+"\"\ngain = false\n"), 0o644)
	c, err := Load(p)
	if err != nil || c.GainEnabled() {
		t.Fatalf("gain = false: %v %v", c.GainEnabled(), err)
	}
	os.WriteFile(p, withRequired("data_dir = \""+filepath.Join(dir, "data")+"\"\n"), 0o644)
	if c, _ := Load(p); !c.GainEnabled() {
		t.Fatal("gain must default to on")
	}
}

func TestInboxConfig(t *testing.T) {
	dir := t.TempDir()
	for _, c := range []struct{ body, err string }{
		{`inbox = "/srv/inbox"` + "\n[[library]]\nid = \"main\"\npath = \"/srv/music\"\n", ""},
		{`inbox = "inbox"` + "\n[[library]]\nid = \"main\"\npath = \"/srv/music\"\n", "absolute"},
		{`inbox = "/srv/inbox"` + "\n[[library]]\nid = \"a\"\npath = \"/srv/a\"\n[[library]]\nid = \"b\"\npath = \"/srv/b\"\n", "exactly one"},
		{`inbox = "/srv/music/inbox"` + "\n[[library]]\nid = \"main\"\npath = \"/srv/music\"\n", "overlaps"},
	} {
		p := filepath.Join(dir, "segno.toml")
		os.WriteFile(p, withRequired("data_dir = \"/srv/data\"\n"+c.body), 0o644)
		_, err := Load(p)
		if (err == nil) != (c.err == "") || err != nil && !strings.Contains(err.Error(), c.err) {
			t.Errorf("%q: %v", c.body, err)
		}
	}
}

func TestTrackerConfig(t *testing.T) {
	cfg, err := Load(write(t, "data_dir = \"/srv/data\"\n[tracker]\nurl = \"https://tracker.example\"\n"+
		"[[artwork.album.provider]]\nbuiltin = \"tracker\"\n[[artwork.artist.provider]]\nbuiltin = \"tracker\"\nrole = \"fallback\"\n"))
	if err != nil {
		t.Fatal(err)
	}
	if pr := cfg.Artwork.Artist.Providers[0]; pr.Builtin != "tracker" || pr.Role != "fallback" || cfg.Tracker.URL != "https://tracker.example" {
		t.Errorf("%+v %+v", pr, cfg.Tracker)
	}
}

func TestArtworkProvidersConfig(t *testing.T) {
	dir := t.TempDir()
	for _, c := range []struct{ body, err string }{
		{"[[artwork.album.provider]]\nbuiltin = \"local\"\n", ""},
		{"[[artwork.album.provider]]\nbuiltin = \"deezer\"\n[[artwork.album.provider]]\nbuiltin = \"deezer\"\n", "listed twice"},
		{"[[artwork.artist.provider]]\nbuiltin = \"deezer\"\nrole = \"backup\"\n", "main or fallback"},
		{"[[artwork.artist.provider]]\nrole = \"main\"\n", "builtin is required"},
		{"[[artwork.artist.provider]]\nbuiltin = \"deezer\"\npause_ms = 0\n", "unknown key"}, // fixed pause per provider
		{"[[artwork.artist.provider]]\nbuiltin = \"deezer\"\nname = \"x\"\n", "unknown key"},
		{"[[artwork.artist.provider]]\ncommand = [\"/x\"]\n", "unknown key"}, // no provider programs
		{"[[artwork.artist.provider]]\nbuiltin = \"tracker\"\n", "needs [tracker] url"},
		{"[[artwork.artist.provider]]\nbuiltin = \"other\"\n", "unknown builtin"},
		{"[[artwork.artist.provider]]\nbuiltin = \"local\"\n", "has no artist images"},
		{"[[artwork.album.provider]]\nbuiltin = \"itunes\"\n[[artwork.album.provider]]\nbuiltin = \"deezer\"\n[[artwork.album.provider]]\nbuiltin = \"local\"\n", ""},
	} {
		p := filepath.Join(dir, "segno.toml")
		os.WriteFile(p, withRequired("data_dir = \"/srv/data\"\n"+c.body), 0o644)
		cfg, err := Load(p)
		if (err == nil) != (c.err == "") || err != nil && !strings.Contains(err.Error(), c.err) {
			t.Errorf("%q: %v", c.body, err)
			continue
		}
		if err == nil {
			if pr := cfg.Artwork.Album.Providers[0]; pr.Role != "main" {
				t.Errorf("defaults: %+v", pr)
			}
		}
	}
}

// The packaged segno.toml loads (its built-in providers are valid names for their kinds).
func TestPackagedConfig(t *testing.T) {
	c, err := Load("../../packaging/deb/segno.toml")
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Artwork.Album.Providers) != 3 || c.Artwork.Artist.Providers[0].Builtin != "deezer" {
		t.Errorf("%+v", c.Artwork)
	}
}
