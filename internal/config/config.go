// Package config reads the TOML config file (REQ-OPS-01). Only per-installation values are settings; everything else
// is a constant in the package that uses it.
package config

import (
	"fmt"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"time"

	"github.com/BurntSushi/toml"
)

// DefaultPath is used when SEGNO_CONFIG is not set.
const DefaultPath = "/etc/segno/segno.toml"

// Config is the whole config file.
type Config struct {
	ServerName string `toml:"server_name"`
	Listen     string `toml:"listen"`
	// TrustedProxies are the addresses or networks of reverse proxies in front of Segno (BP-AUTH-13); Proxies is the
	// parsed list.
	TrustedProxies    []string       `toml:"trusted_proxies"`
	Proxies           []netip.Prefix `toml:"-"`
	DataDir           string         `toml:"data_dir"`
	TranscodeCacheMiB int64          `toml:"transcode_cache_mib"`
	DailyAt           string         `toml:"daily_at"` // "HH:MM", local time: backup and pruning
	// Gain = false turns off computed gain (rsgain) even when rsgain is installed: tag values are served (REQ-RG-02).
	// For test servers that rescan often (REQ-OPS-01). Default true.
	Gain      *bool     `toml:"gain"`
	Libraries []Library `toml:"library"`
	// Inbox (required; ADR-13, REQ-SCAN-02): Segno manages the library. Album folders put
	// here are moved into the one [[library]] root, which belongs to Segno; both must be on one filesystem.
	Inbox string `toml:"inbox"`
	// InboxSettleSeconds: an album is imported once nothing in its folder has changed for this long (default 60).
	InboxSettleSeconds int     `toml:"inbox_settle_seconds"`
	Tools              Tools   `toml:"tools"`
	Artwork            Artwork `toml:"artwork"`
	// Tracker: a Gazelle tracker for the built-in artwork source builtin = "tracker". The API
	// key is not in this file: SEGNO_TRACKER_API_KEY in /etc/segno/env.
	Tracker Tracker `toml:"tracker"`
	// ResumeWindowMinutes (Segno Connect, REQ-OPS-01): a paused device keeps Play this long (default 10).
	ResumeWindowMinutes int `toml:"resume_window_minutes"`
}

// Tracker is the tracker's address, e.g. "https://tracker.example".
type Tracker struct {
	URL string `toml:"url"`
}

// Library is one library root. The id is explicit so a moved root keeps its library id (REQ-LIB-01).
type Library struct {
	ID   string `toml:"id"`
	Name string `toml:"name"`
	Path string `toml:"path"`
}

// Tools are optional explicit paths; empty means "look it up on PATH".
type Tools struct {
	FFmpeg  string `toml:"ffmpeg"`
	FFprobe string `toml:"ffprobe"`
	Magick  string `toml:"magick"`
	Rsgain  string `toml:"rsgain"`
}

// Artwork lists the artwork providers per kind (ADR-08): every "main" provider is asked and the best image
// wins; "fallback" providers only when no main delivered a usable one. Every provider is built in (no provider
// programs).
//
//	[[artwork.album.provider]]
//	builtin = "local"
//	[[artwork.album.provider]]
//	builtin = "deezer"
//	role = "fallback"
//	[[artwork.artist.provider]]
//	builtin = "deezer"
type Artwork struct {
	Album  ArtworkKind `toml:"album"`
	Artist ArtworkKind `toml:"artist"`
}

// ArtworkKind is the providers of one kind, in order.
type ArtworkKind struct {
	Providers []ArtworkProvider `toml:"provider"`
}

// ArtworkProvider is one built-in provider, at most once per kind; the builtin is its name. Role is "main" (default)
// or "fallback". The pause after each request is the provider's own (no name or pause_ms keys).
type ArtworkProvider struct {
	Builtin string `toml:"builtin"` // tracker, local, deezer, itunes
	Role    string `toml:"role"`
}

// builtinKinds are Segno's own providers and the kinds each serves.
var builtinKinds = map[string]map[string]bool{
	"tracker": {"album": true, "artist": true},
	"local":   {"album": true},
	"deezer":  {"album": true, "artist": true},
	"itunes":  {"album": true},
}

func (k *ArtworkKind) validate(kind string) error {
	seen := map[string]bool{}
	for i := range k.Providers {
		p := &k.Providers[i]
		switch {
		case p.Builtin == "":
			return fmt.Errorf("artwork.%s.provider %d: builtin is required (tracker, local, deezer, itunes)", kind, i+1)
		case !builtinKinds[p.Builtin][kind]:
			if len(builtinKinds[p.Builtin]) > 0 {
				return fmt.Errorf("artwork.%s.provider %d: builtin %q has no %s images", kind, i+1, p.Builtin, kind)
			}
			return fmt.Errorf("artwork.%s.provider %d: unknown builtin %q (tracker, local, deezer, itunes)", kind, i+1, p.Builtin)
		}
		if seen[p.Builtin] {
			return fmt.Errorf("artwork.%s.provider %q: listed twice", kind, p.Builtin)
		}
		seen[p.Builtin] = true
		if p.Role == "" {
			p.Role = "main"
		}
		if p.Role != "main" && p.Role != "fallback" {
			return fmt.Errorf("artwork.%s.provider %q: role must be main or fallback", kind, p.Builtin)
		}
	}
	return nil
}

var libraryID = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)

// Load reads and validates the file at path.
func Load(path string) (*Config, error) {
	c := &Config{ServerName: "Segno", Listen: ":7440", TranscodeCacheMiB: 2048, DailyAt: "04:00", InboxSettleSeconds: 60}
	md, err := toml.DecodeFile(path, c)
	if err != nil {
		return nil, fmt.Errorf("config %s: %w", path, err)
	}
	if undec := md.Undecoded(); len(undec) > 0 {
		return nil, fmt.Errorf("config %s: unknown key %q", path, undec[0].String())
	}
	if err := c.validate(); err != nil {
		return nil, fmt.Errorf("config %s: %w", path, err)
	}
	return c, nil
}

func (c *Config) validate() error {
	if c.DataDir == "" {
		return fmt.Errorf("data_dir is required")
	}
	if !filepath.IsAbs(c.DataDir) {
		return fmt.Errorf("data_dir must be absolute: %q", c.DataDir)
	}
	for _, v := range c.TrustedProxies {
		p, err := netip.ParsePrefix(v)
		if err != nil {
			a, aerr := netip.ParseAddr(v)
			if aerr != nil {
				return fmt.Errorf("trusted_proxies: %q is not an IP address or network", v)
			}
			a = a.Unmap()
			p = netip.PrefixFrom(a, a.BitLen())
		}
		c.Proxies = append(c.Proxies, p.Masked())
	}
	if _, err := time.Parse("15:04", c.DailyAt); err != nil {
		return fmt.Errorf("daily_at must be HH:MM: %q", c.DailyAt)
	}
	if c.TranscodeCacheMiB <= 0 {
		return fmt.Errorf("transcode_cache_mib must be positive")
	}
	if err := c.Artwork.Album.validate("album"); err != nil {
		return err
	}
	if err := c.Artwork.Artist.validate("artist"); err != nil {
		return err
	}
	for _, p := range append(c.Artwork.Album.Providers, c.Artwork.Artist.Providers...) {
		if p.Builtin == "tracker" {
			if u, err := url.Parse(c.Tracker.URL); err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
				return fmt.Errorf("builtin = \"tracker\" needs [tracker] url = \"https://…\"")
			}
		}
	}
	if c.InboxSettleSeconds < 1 {
		return fmt.Errorf("inbox_settle_seconds must be at least 1")
	}
	if c.Inbox == "" {
		return fmt.Errorf("inbox is required: Segno manages its library and takes new albums from the inbox")
	}
	if !filepath.IsAbs(c.Inbox) {
		return fmt.Errorf("inbox must be absolute: %q", c.Inbox)
	}
	if len(c.Libraries) != 1 {
		return fmt.Errorf("exactly one [[library]] is needed, the one Segno manages")
	}
	lib := c.Libraries[0]
	if !libraryID.MatchString(lib.ID) {
		return fmt.Errorf("library id %q: want 1-32 of [a-z0-9_-]", lib.ID)
	}
	if !filepath.IsAbs(lib.Path) {
		return fmt.Errorf("library %q: path must be absolute: %q", lib.ID, lib.Path)
	}
	// REQ-FS-01: the data directory must not be inside the library root (the scanner would read it as music).
	if within(c.DataDir, lib.Path) || within(lib.Path, c.DataDir) {
		return fmt.Errorf("library %q and data_dir overlap", lib.ID)
	}
	if within(c.Inbox, lib.Path) || within(lib.Path, c.Inbox) || within(c.Inbox, c.DataDir) || within(c.DataDir, c.Inbox) {
		return fmt.Errorf("inbox overlaps the library or data_dir")
	}
	return nil
}

// Within reports whether path is root or below it (main checks the resolved paths with it).
func Within(path, root string) bool { return within(path, root) }

// within reports whether path is root or below it.
func within(path, root string) bool {
	rel, err := filepath.Rel(filepath.Clean(root), filepath.Clean(path))
	return err == nil && rel != ".." && !(len(rel) > 3 && rel[:3] == ".."+string(filepath.Separator))
}

// GainEnabled reports whether computed gain is wanted (default true).
func (c *Config) GainEnabled() bool { return c.Gain == nil || *c.Gain }

// PathFromEnv returns SEGNO_CONFIG or DefaultPath.
func PathFromEnv() string {
	if p := os.Getenv("SEGNO_CONFIG"); p != "" {
		return p
	}
	return DefaultPath
}
