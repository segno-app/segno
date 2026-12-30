// Command segno is the Segno music server.
//
//	segno [serve]                 run the server (config: $SEGNO_CONFIG or /etc/segno/segno.toml)
//	segno backup <file>           consistent copy of the database (REQ-OPS-02)
//	segno passwd <user>           set a user's password, read from stdin (ADR-09)
//	segno useradd [--admin] <user>   create a user, password read from stdin (default not admin; BP-AUTH-06)
//	segno userdel <user>          delete a user with everything that is theirs; the last admin stays (BP-AUTH-11)
//	segno token create [--user <name>] <device-name>   new device token, printed once (no app login)
//	segno token list | revoke <device-id>   every device with its user; revoke deletes the device and its token
//	segno tools                   show the external tools and their versions (REQ-TOOL-01)
//	segno check-sidecars <dir>…   validate every sidecar (segno.json) below the directories, read-only (REQ-TAG-03)
//	segno autodj-dislike --user <name> --station <id> <file>   add dislikes, one album id per line (# comments)
//	segno version                 (also --version)
package main

import (
	"bufio"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"segno/internal/auth"
	"segno/internal/catalog"
	"segno/internal/config"
	"segno/internal/httpapi"
	"segno/internal/library"
	"segno/internal/media"
	"segno/internal/playback"
	"segno/internal/push"
	"segno/internal/store"
)

// Version is set at build time with -ldflags "-X main.Version=…".
var Version = "0.0.0-dev"

func main() {
	args := os.Args[1:]
	cmd := "serve"
	if len(args) > 0 {
		cmd, args = args[0], args[1:]
	}
	var err error
	switch cmd {
	case "serve":
		if !serve() {
			os.Exit(1) // serve logs its own error
		}
	case "backup":
		err = backup(args)
	case "passwd":
		err = passwd(args)
	case "useradd":
		err = useradd(args)
	case "userdel":
		err = userdel(args)
	case "token":
		err = token(os.Stdout, args)
	case "tools":
		err = tools()
	case "check-sidecars":
		err = checkSidecars(args)
	case "autodj-dislike":
		err = autodjDislike(args)
	case "version", "--version", "-version":
		fmt.Println(Version)
	default:
		err = fmt.Errorf("unknown command %q (serve, backup, passwd, useradd, userdel, token, tools, check-sidecars, autodj-dislike, version)", cmd)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "segno:", err)
		os.Exit(1)
	}
}

func toolPaths(c *config.Config) map[string]string {
	return map[string]string{"ffmpeg": c.Tools.FFmpeg, "ffprobe": c.Tools.FFprobe, "magick": c.Tools.Magick,
		"rsgain": c.Tools.Rsgain}
}

// serve runs the server until it stops and reports whether it ended without an error. Every line,
// the error that stops it included, goes to the JSON log on stderr (journald under systemd).
func serve() bool {
	// SEGNO_LOG_LEVEL (debug, info, warn, error; default info) in /etc/segno/env. debug adds one
	// line per web request Segno makes (media.NetLog).
	var level slog.Level
	if err := level.UnmarshalText([]byte(os.Getenv("SEGNO_LOG_LEVEL"))); err != nil {
		level = slog.LevelInfo
	}
	log := slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: level}))
	if err := runServer(log); err != nil {
		log.Error("stopped", "err", err)
		return false
	}
	return true
}

func runServer(log *slog.Logger) error {
	media.NetLog = log
	store.Log = log
	cfg, err := config.Load(config.PathFromEnv())
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	t := media.CheckTools(ctx, toolPaths(cfg))
	for _, tool := range []media.Tool{t.FFmpeg, t.FFprobe, t.Magick, t.Rsgain} {
		log.Info("tool", "name", tool.Name, "path", tool.Path, "version", tool.Version, "problem", tool.Err)
	}
	if !t.FFmpeg.OK() || !t.FFprobe.OK() {
		return errors.New("ffmpeg and ffprobe are required (REQ-TOOL-01)")
	}

	if err := os.MkdirAll(cfg.DataDir, 0o750); err != nil {
		return err
	}
	st, err := store.Open(ctx, cfg.DataDir)
	if err != nil {
		return err
	}
	defer st.Close()
	if v, err := st.SchemaVersion(ctx); err == nil {
		log.Info("schema", "version", v) // after any "migrated" lines
	} else {
		log.Warn("schema", "err", err)
	}

	a := &auth.Auth{St: st, Now: time.Now}
	if has, err := a.HasUser(ctx); err != nil {
		return err
	} else if !has { // the variables are read only while no user exists (BP-AUTH-04)
		pw, err := adminPassword()
		if err != nil {
			return err
		}
		if err := a.EnsureAdmin(ctx, os.Getenv("SEGNO_ADMIN_USER"), pw); err != nil {
			return err
		}
	}
	serverID, err := st.ServerID(ctx)
	if err != nil {
		return err
	}
	// Push and queues before anything writes, so every commit reaches library.changed.
	boot, err := st.NextBoot(ctx)
	if err != nil {
		return err
	}
	hub := push.NewHub(boot, serverID, log)
	cat := &catalog.Catalog{St: st, Now: time.Now}
	_, lastSeq, err := cat.LibraryChanged(ctx, 0)
	if err != nil {
		return err
	}
	pushChanged := push.Debounce(ctx, 2*time.Second, func() {
		data, head, err := cat.LibraryChanged(ctx, lastSeq)
		if err != nil {
			log.Error("library.changed", "err", err)
			return
		}
		lastSeq = head
		hub.Publish("", "", "library.changed", data)
	})
	// The search index and the genre list are rebuilt in the background after commits (at most once a second, a scan
	// commits per album), so the first request after a playlist edit or a scan does not wait for them.
	warmSearch := push.Debounce(ctx, time.Second, func() { cat.WarmCaches(ctx) })
	st.OnCommit = func() {
		pushChanged()
		warmSearch()
	}
	play := playback.NewService(st, hub, log)
	play.Cat = cat
	cat.ResumeFeed = playback.FeedPoints // the feed's resume items (BP-CONN-28)
	if err := play.Start(ctx); err != nil {
		return err
	}
	go play.Run(ctx)
	// Playlist pictures (Shelf/Fan, contract §7.9.15): rebuilt in the background after playlist writes.
	if art := media.NewPlaylistArt(st, cfg.DataDir, t, log); art != nil {
		cat.OnPlaylistChange = art.Poke
		go art.Run(ctx)
	} else {
		if err := media.ClearGeneratedPlaylistArt(ctx, st); err != nil {
			log.Warn("playlist pictures", "clear_err", err)
		}
		log.Warn("playlist pictures", "problem", "no ImageMagick 7 (magick): playlists show their mosaic")
	}

	// Segno manages its one library (ADR-13, REQ-FS-01; the inbox is required). The library root must exist: created
	// here it could land on the system disk while the music disk is not mounted. The inbox is created
	// when missing. Both are used at their resolved paths: the walk does not follow a link at its start.
	lib := cfg.Libraries[0]
	root := library.Root{ID: lib.ID, Path: lib.Path}
	if _, err := os.Stat(root.Path); err != nil {
		return fmt.Errorf("library %s: %w (create it once; Segno does not)", root.ID, err)
	}
	if real, err := filepath.EvalSymlinks(root.Path); err == nil {
		root.Path = real
	}
	if err := os.MkdirAll(cfg.Inbox, 0o755); err != nil {
		return err
	}
	if real, err := filepath.EvalSymlinks(cfg.Inbox); err == nil {
		cfg.Inbox = real
	}
	if config.Within(cfg.Inbox, root.Path) || config.Within(root.Path, cfg.Inbox) {
		return fmt.Errorf("inbox %s and library %s overlap", cfg.Inbox, root.Path)
	}
	if err := library.SameFilesystem(cfg.Inbox, root.Path); err != nil {
		return err
	}
	sc := &library.Scanner{St: st, Root: root, DataDir: cfg.DataDir, Now: time.Now, Log: log}
	if err := sc.RemoveUnconfigured(ctx); err != nil {
		return err
	}
	mgr := library.NewManager(sc, log)
	var onCommit []func() // gain and the other derived workers look for work after each scan commit
	mgr.OnCommit = func() {
		for _, f := range onCommit {
			f()
		}
	}
	mgr.OnPrune = func() {
		if err := play.Prune(ctx); err != nil {
			log.Error("queue prune", "err", err)
		}
	}
	if !cfg.GainEnabled() {
		log.Info("gain = false in the config: gain from tags only (REQ-RG-02)")
	} else if t.Rsgain.OK() {
		g := media.NewGain(st, t.Rsgain.Path, t.Rsgain.Version, root.Path, log)
		onCommit = append(onCommit, g.Wake)
		g.Run(ctx, media.GainWorkers())
	} else {
		log.Warn("rsgain missing: gain from tags only (REQ-RG-02)")
	}

	api := httpapi.New(log)
	api.Version, api.ServerID, api.Config, api.Tools = Version, serverID, cfg, t
	if t.Magick.OK() {
		if api.Covers, err = media.NewRenderer(t.Magick.Path, t.Magick.Version, cfg.DataDir); err != nil {
			return err
		}
		cat.CoverSizes = media.CoverSizes
	} else {
		log.Warn("ImageMagick missing: covers are served as original only (REQ-TOOL-01)")
	}
	// Without a working Opus encoder the server runs without the transcode feature (format=opus answers 404).
	if settings, err := media.EncoderSettings(ctx, t.FFmpeg.Path, cfg.DataDir); err != nil {
		log.Error("Opus encoder check failed: no transcodes", "err", err)
	} else {
		stored, err := st.Meta(ctx, "transcode_settings")
		if err != nil {
			return err
		}
		if api.Trans, err = media.NewTranscoder(ctx, t.FFmpeg.Path, filepath.Join(library.CacheDir(cfg.DataDir), "transcodes"), settings,
			stored, cfg.TranscodeCacheMiB<<20, log); err != nil {
			return err
		}
		if err := st.SetMeta(ctx, "transcode_settings", settings); err != nil {
			return err
		}
		log.Info("transcoder", "settings", settings, "cleared", settings != stored)
		api.Trans.OnDone = api.TranscodeDone
	}
	// Waveforms and accents; accents need ImageMagick (REQ-TOOL-01).
	derived := media.NewDerived(st, t.FFmpeg.Path, t.FFprobe.Path, api.Covers, root.Path, log)
	derived.OnReady = api.DerivedReady
	onCommit = append(onCommit, derived.Wake)
	derived.Run(ctx)
	api.Derived = derived
	// Artwork from the built-in providers: one request at a time, after each scan commit.
	tracker := media.TrackerFrom(cfg) // shared: artwork and inbox sidecars (ADR-08)
	providers := media.ProvidersFrom(cfg, tracker, t.FFmpeg.Path)
	for _, p := range providers.Problems() { // also under "Degraded" on the admin page
		log.Warn("artwork", "problem", p)
	}
	art := media.NewArtwork(st, cfg.DataDir, root.Path, providers, log)
	if t.Magick.OK() {
		art.Magick = t.Magick.Path // candidates are scored; without it the first image found wins
	}
	art.OnChange = derived.Wake // a new cover needs its accent
	if err := art.Reconcile(ctx); err != nil {
		return err
	}
	if err := art.ProvidersChanged(ctx); err != nil { // "skipped" ones are looked up once a provider is configured
		return err
	}
	onCommit = append(onCommit, art.Wake)
	art.Run(ctx)
	// Canonical artist names from the tracker for artists with several spellings.
	if tracker != nil && tracker.Problem() == "" {
		names := media.NewNames(st, tracker, log)
		onCommit = append(onCommit, names.Wake)
		names.Run(ctx)
	}
	api.Artwork = art
	api.Auth, api.Cat, api.Scans, api.Play, api.Push = a, cat, mgr, play, hub
	// Scans start once every OnCommit hook is in place.
	if err := mgr.Interrupted(ctx); err != nil {
		return err
	}
	mgrDone := make(chan struct{})
	go func() { mgr.Run(ctx); close(mgrDone) }()
	// The database closes (deferred above) only after the manager has recorded how the running scan ended.
	defer func() {
		select {
		case <-mgrDone:
		case <-time.After(15 * time.Second):
			log.Warn("scan manager did not stop within 15 s")
		}
	}()
	mgr.Request(ctx, library.Request{}, library.TriggerStartup)    // safety net (REQ-SCAN-02)
	os.RemoveAll(filepath.Join(cfg.DataDir, "cache", "downloads")) // copies left by a download cut off by a restart
	inbox := library.NewInbox(st, cfg.Inbox, root, mgr, log)
	inbox.Settle = time.Duration(cfg.InboxSettleSeconds) * time.Second
	if tracker != nil && tracker.Problem() == "" {
		inbox.Sidecars = tracker // album folders named by a torrent id get their segno.json from the tracker
	}
	api.Inbox = inbox
	inbox.Run(ctx)
	log.Info("inbox", "dir", cfg.Inbox, "library", root.Path)
	go daily(ctx, cfg.DailyAt, cfg.DataDir, st, a, mgr, log)
	srv := &http.Server{Addr: cfg.Listen, Handler: api.Handler(), ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout: 120 * time.Second,                                 // BP-OPS-01
		ErrorLog:    slog.NewLogLogger(log.Handler(), slog.LevelError)} // net/http's own errors into the JSON log
	ln, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		return err
	}
	go func() {
		<-ctx.Done()
		api.SetStatus(httpapi.StatusShuttingDown)
		hub.Shutdown("stop") // hijacked WebSocket connections are not closed by srv.Shutdown
		shut, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		srv.Shutdown(shut)
	}()
	api.SetStatus(httpapi.StatusOK)
	log.Info("listening", "addr", ln.Addr().String(), "version", Version)
	if has, err := a.HasUser(ctx); err == nil && !has {
		log.Warn("no user yet: open the web page to create the admin", "addr", ln.Addr().String()) // BP-AUTH-04
	}
	if err := srv.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// daily runs the database backup, the tombstone pruning, the device retention (BP-AUTH-10) and the integrity check at daily_at (REQ-OPS-02, BP-FEED-02).
// The library changes only through Segno; the check (a quick scan: every folder listed and compared, unchanged
// folders not read) finds what went missing or changed behind Segno's back, drive failure or a bug, halts the
// library and shows it on every admin page (REQ-SCAN-02, BP-SCAN-05).
func daily(ctx context.Context, at, dataDir string, st *store.Store, a *auth.Auth, mgr *library.Manager, log *slog.Logger) {
	hm, _ := time.Parse("15:04", at)
	for {
		now := time.Now()
		next := time.Date(now.Year(), now.Month(), now.Day(), hm.Hour(), hm.Minute(), 0, 0, now.Location())
		if !next.After(now) {
			next = next.AddDate(0, 0, 1)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Until(next)):
		}
		if err := dailyBackup(ctx, st, filepath.Join(dataDir, "backups"), time.Now()); err != nil {
			log.Error("daily backup", "err", err)
		}
		mgr.Prune()
		if out, gone, err := a.PruneDevices(ctx); err != nil {
			log.Error("device retention", "err", err)
		} else if out+gone > 0 {
			log.Info("device retention (BP-AUTH-10)", "signedOut", out, "deleted", gone)
		}
		mgr.Request(ctx, library.Request{}, library.TriggerDaily)
	}
}

// keptBackups is how many daily database copies stay in data_dir/backups (REQ-OPS-02).
const keptBackups = 7

// dailyBackup writes backups/segno-YYYY-MM-DD.db with VACUUM INTO (safe while the server runs; the live segno.db
// must not be copied directly) and removes all but the newest keptBackups.
func dailyBackup(ctx context.Context, st *store.Store, dir string, now time.Time) error {
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return err
	}
	p := filepath.Join(dir, "segno-"+now.Format("2006-01-02")+".db")
	if _, err := os.Stat(p); err != nil {
		if err := st.Backup(ctx, p); err != nil {
			return err
		}
	}
	old, _ := filepath.Glob(filepath.Join(dir, "segno-????-??-??.db"))
	sort.Strings(old)
	for len(old) > keptBackups {
		os.Remove(old[0])
		old = old[1:]
	}
	return nil
}

func passwd(args []string) error {
	if len(args) != 1 {
		return errors.New("usage: segno passwd <user>  (new password on stdin)")
	}
	cfg, err := config.Load(config.PathFromEnv())
	if err != nil {
		return err
	}
	st, err := store.Open(context.Background(), cfg.DataDir)
	if err != nil {
		return err
	}
	defer st.Close()
	line, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if err != nil && line == "" {
		return err
	}
	a := &auth.Auth{St: st, Now: time.Now}
	out, err := a.SetPassword(context.Background(), args[0], strings.TrimRight(line, "\r\n"))
	if err == nil {
		fmt.Println(signedOutLine(out))
	}
	return err
}

// signedOutLine names the devices a password change signed out (built-in tokens stop working too).
func signedOutLine(names []string) string {
	if len(names) == 0 {
		return "password set; no device was signed in"
	}
	return fmt.Sprintf("password set; signed out %d device(s), which need a new login or token: %s", len(names), strings.Join(names, ", "))
}

// useradd creates a user, like passwd: config from $SEGNO_CONFIG, password from the first line of stdin (BP-AUTH-06; the
// web Users page does the same).
func useradd(args []string) error {
	const usage = "usage: segno useradd [--admin] <user>  (password on stdin)"
	admin, name, err := useraddArgs(args)
	if err != nil {
		return errors.New(usage)
	}
	cfg, err := config.Load(config.PathFromEnv())
	if err != nil {
		return err
	}
	st, err := store.Open(context.Background(), cfg.DataDir)
	if err != nil {
		return err
	}
	defer st.Close()
	line, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if err != nil && line == "" {
		return err
	}
	a := &auth.Auth{St: st, Now: time.Now}
	u, err := a.AddUser(context.Background(), name, strings.TrimRight(line, "\r\n"), admin)
	if err != nil {
		return err
	}
	fmt.Printf("created user %s (%s, admin %v)\n", u.Name, u.ID, u.IsAdmin)
	return nil
}

// userdel deletes a user with their devices, user data, plays, queues and playlists (BP-AUTH-11). A running server
// refuses the deleted devices' tokens at once; a push connection already open stays until it closes (the web Users
// page also closes those).
func userdel(args []string) error {
	if len(args) != 1 || strings.HasPrefix(args[0], "-") {
		return errors.New("usage: segno userdel <user>")
	}
	cfg, err := config.Load(config.PathFromEnv())
	if err != nil {
		return err
	}
	st, err := store.Open(context.Background(), cfg.DataDir)
	if err != nil {
		return err
	}
	defer st.Close()
	a := &auth.Auth{St: st, Now: time.Now}
	u, devices, err := a.DeleteUser(context.Background(), args[0])
	if err != nil {
		return err
	}
	fmt.Printf("deleted user %s (%s) with %d device(s)\n", u.Name, u.ID, len(devices))
	return nil
}

// token issues, lists and revokes device tokens from the shell: for a client build that has the server
// URL and a token built in instead of the app's login. It writes the database directly, like passwd; a revoked token
// is refused on its next request (the server checks every request against the database).
func token(out io.Writer, args []string) error {
	const usage = "usage: segno token create [--user <name>] <device-name> | token list | token revoke <device-id>"
	if len(args) == 0 {
		return errors.New(usage)
	}
	cfg, err := config.Load(config.PathFromEnv())
	if err != nil {
		return err
	}
	st, err := store.Open(context.Background(), cfg.DataDir)
	if err != nil {
		return err
	}
	defer st.Close()
	return tokenCmd(context.Background(), &auth.Auth{St: st, Now: time.Now}, out, os.Stderr, args, usage)
}

func tokenCmd(ctx context.Context, a *auth.Auth, out, info io.Writer, args []string, usage string) error {
	switch args[0] {
	case "create":
		var user, name string
		for i := 1; i < len(args); i++ {
			switch {
			case args[i] == "--user" && i+1 < len(args):
				user = args[i+1]
				i++
			case name == "" && !strings.HasPrefix(args[i], "-"):
				name = args[i]
			default:
				return errors.New(usage)
			}
		}
		if name == "" {
			return errors.New(usage)
		}
		tok, d, err := a.IssueToken(ctx, user, name)
		if errors.Is(err, auth.ErrNotFound) {
			return fmt.Errorf("no user %q", user)
		}
		if err != nil {
			return err
		}
		// The token alone on stdout (redirectable into a properties file); the rest on stderr.
		fmt.Fprintf(info, "device %s (%q, user %s); the token below is shown once, send it as Authorization: Bearer <token>\n",
			d.ID, d.Name, d.UserID)
		fmt.Fprintln(out, tok)
		return nil
	case "list":
		if len(args) != 1 {
			return errors.New(usage)
		}
		list, err := a.AllDevices(ctx, "")
		if err != nil {
			return err
		}
		tw := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
		fmt.Fprintln(tw, "ID\tUSER\tNAME\tPLATFORM\tAPP\tCREATED\tLAST USED\tTOKEN")
		for _, d := range list {
			state := "active"
			if !d.Active {
				state = "signed out"
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", d.ID, d.UserName, d.Name, d.Platform,
				strings.TrimSpace(d.App+" "+d.AppVersion), time.UnixMilli(d.CreatedAt).Format("2006-01-02 15:04"),
				time.UnixMilli(d.LastSeenAt).Format("2006-01-02 15:04"), state)
		}
		return tw.Flush()
	case "revoke":
		if len(args) != 2 {
			return errors.New(usage)
		}
		if err := a.RevokeDevice(ctx, args[1]); errors.Is(err, auth.ErrNotFound) {
			return fmt.Errorf("no device %q", args[1])
		} else if err != nil {
			return err
		}
		fmt.Fprintf(info, "device %s removed; its token is refused from now on\n", args[1])
		return nil
	}
	return errors.New(usage)
}

func useraddArgs(args []string) (admin bool, name string, err error) {
	for _, a := range args {
		switch {
		case a == "--admin":
			admin = true
		case name == "" && !strings.HasPrefix(a, "-"):
			name = a
		default:
			return false, "", errors.New("bad arguments")
		}
	}
	if name == "" {
		return false, "", errors.New("bad arguments")
	}
	return admin, name, nil
}

// autodjDislike adds the user's dislikes on a station from a file of album ids (one per line, blank lines and # comments
// skipped). It writes the database directly, like passwd: safe while the service
// runs (WAL, busy timeout, one short transaction per album) and nothing caches dislikes. Idempotent.
func autodjDislike(args []string) error {
	const usage = "usage: segno autodj-dislike --user <name> --station <id> <file>"
	var user, station, file string
	for i := 0; i < len(args); i++ {
		switch {
		case (args[i] == "--user" || args[i] == "--station") && i+1 < len(args):
			if args[i] == "--user" {
				user = args[i+1]
			} else {
				station = args[i+1]
			}
			i++
		case file == "" && !strings.HasPrefix(args[i], "-"):
			file = args[i]
		default:
			return errors.New(usage)
		}
	}
	if user == "" || station == "" || file == "" {
		return errors.New(usage)
	}
	data, err := os.ReadFile(file)
	if err != nil {
		return err
	}
	cfg, err := config.Load(config.PathFromEnv())
	if err != nil {
		return err
	}
	st, err := store.Open(context.Background(), cfg.DataDir)
	if err != nil {
		return err
	}
	defer st.Close()
	r, err := importDislikes(context.Background(), st, user, station, string(data))
	if err != nil {
		return err
	}
	for _, id := range r.unknown {
		fmt.Fprintln(os.Stderr, "unknown or removed album:", id)
	}
	fmt.Printf("%d added, %d already present, %d unknown\n", r.added, r.present, len(r.unknown))
	return nil
}

type dislikeImport struct {
	added, present int
	unknown        []string
}

func importDislikes(ctx context.Context, st *store.Store, user, station, ids string) (dislikeImport, error) {
	var r dislikeImport
	var userID string
	if err := st.R.QueryRowContext(ctx, "SELECT id FROM users WHERE name = ?", user).Scan(&userID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return r, fmt.Errorf("no user %q", user)
		}
		return r, err
	}
	play := &playback.Service{St: st, Now: time.Now}
	for _, line := range strings.Split(ids, "\n") {
		id, _, _ := strings.Cut(line, "#")
		if id = strings.TrimSpace(id); id == "" {
			continue
		}
		var n int
		if err := st.R.QueryRowContext(ctx, "SELECT count(*) FROM autodj_dislikes WHERE user_id = ? AND station = ? AND album_id = ?",
			userID, station, id).Scan(&n); err != nil {
			return r, err
		}
		switch err := play.RecordDislike(ctx, userID, station, id, true); {
		case errors.Is(err, playback.ErrNoAlbum):
			r.unknown = append(r.unknown, id)
		case err != nil:
			return r, err // ErrNoStation included: nothing sensible to do per line
		case n > 0:
			r.present++
		default:
			r.added++
		}
	}
	return r, nil
}

func backup(args []string) error {
	if len(args) != 1 {
		return errors.New("usage: segno backup <file>")
	}
	cfg, err := config.Load(config.PathFromEnv())
	if err != nil {
		return err
	}
	if _, err := os.Stat(args[0]); err == nil {
		return fmt.Errorf("%s exists", args[0])
	}
	st, err := store.Open(context.Background(), cfg.DataDir)
	if err != nil {
		return err
	}
	defer st.Close()
	return st.Backup(context.Background(), args[0])
}

func tools() error {
	paths := map[string]string{}
	if cfg, err := config.Load(config.PathFromEnv()); err == nil {
		paths = toolPaths(cfg)
	}
	t := media.CheckTools(context.Background(), paths)
	for _, tool := range []media.Tool{t.FFmpeg, t.FFprobe, t.Magick, t.Rsgain} {
		state := "ok"
		if !tool.OK() {
			state = tool.Err
		}
		fmt.Printf("%-8s %-10s %-40s %s\n", tool.Name, tool.Version, tool.Path, state)
	}
	return nil
}

// checkSidecars walks the directories (read-only, symlinks not followed) and reports every sidecar (segno.json) with an
// error or warnings, then the counts.
func checkSidecars(roots []string) error {
	if len(roots) == 0 {
		return errors.New("usage: segno check-sidecars <dir>...")
	}
	var files, invalid, withWarnings, warnings int
	for _, root := range roots {
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				fmt.Printf("ERROR   %s: %v\n", path, err)
				return nil
			}
			if d.IsDir() || !library.IsSidecarName(d.Name()) || !d.Type().IsRegular() {
				return nil
			}
			files++
			rep, err := library.CheckSidecarFile(filepath.Dir(path))
			if err != nil {
				fmt.Printf("ERROR   %s: %v\n", path, err)
				invalid++
				return nil
			}
			if rep.Error != "" {
				fmt.Printf("ERROR   %s: %s\n", path, rep.Error)
				invalid++
			}
			if len(rep.Warnings) > 0 {
				withWarnings++
				warnings += len(rep.Warnings)
				for _, w := range rep.Warnings {
					fmt.Printf("WARNING %s: %s\n", path, w)
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	fmt.Printf("\n%d sidecar files: %d invalid (ignored as a whole), %d with warnings (%d warnings)\n",
		files, invalid, withWarnings, warnings)
	return nil
}

// adminPassword is SEGNO_ADMIN_PASSWORD, or the content of the file SEGNO_ADMIN_PASSWORD_FILE names (one trailing
// newline dropped; for container secrets). Both set is an error.
func adminPassword() (string, error) {
	pw, file := os.Getenv("SEGNO_ADMIN_PASSWORD"), os.Getenv("SEGNO_ADMIN_PASSWORD_FILE")
	if file == "" {
		return pw, nil
	}
	if pw != "" {
		return "", errors.New("set SEGNO_ADMIN_PASSWORD or SEGNO_ADMIN_PASSWORD_FILE, not both")
	}
	b, err := os.ReadFile(file)
	if err != nil {
		return "", fmt.Errorf("SEGNO_ADMIN_PASSWORD_FILE: %w", err)
	}
	pw = strings.TrimSuffix(strings.TrimSuffix(string(b), "\n"), "\r")
	if pw == "" {
		return "", errors.New("SEGNO_ADMIN_PASSWORD_FILE: the file is empty")
	}
	return pw, nil
}
