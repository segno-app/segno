package library

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"segno/internal/store"
	"segno/internal/worker"
)

// Segno manages the library (REQ-SCAN-02, BP-SCAN-05). New albums arrive in the inbox folder; once an album folder has
// been unchanged for InboxSettle it is moved (one rename, same filesystem) into the managed library root as
// <root>/<album id>/, keeping its files, names and disc folders as they are. An album whose sidecar id (album.id) is
// already in the library replaces it: the old folder goes to <root>/.trash/ and the new one takes its folder, so the
// scanner keeps the album id and matches the songs by disc and track (requirements §1.2 rules), with their plays and
// ratings. Segno never opens an existing file for writing: it only renames, creates directories and deletes the
// trash after TrashDays, so hardlinked originals stay as they are. Everything else is the scanner's job.

// Inbox timings (constants, REQ-OPS-01).
const (
	InboxSettle = time.Minute
	inboxLook   = 30 * time.Second
	TrashDays   = 30
	TrashDir    = ".trash"
)

// Import outcomes, as stored in imports.kind.
const (
	ImportNew      = "new"
	ImportReplaced = "replaced"
	ImportFailed   = "failed"
	ImportRestored = "restored" // a trash entry put back (the web page)
	ImportDeleted  = "deleted"  // an album moved to the trash from the web page
)

// albumDirName is a managed album folder: a Segno album id. The scanner gives a new album found in such a folder that
// id (identity.go), so folder and album match.
var albumDirName = regexp.MustCompile(`^al_[A-Za-z0-9_-]{12}$`)

// Inbox moves albums from the inbox folder into the managed root.
type Inbox struct {
	St     *store.Store
	Dir    string // the inbox folder
	Root   Root   // the managed library root
	Mgr    *Manager
	Log    *slog.Logger
	Now    func() time.Time
	Settle time.Duration // InboxSettle unless set (tests)

	mu     sync.Mutex
	seen   map[string]seenUnit // inbox unit dir -> fingerprint and when it was first seen so
	failed map[string]string   // inbox unit dir -> fingerprint of a failed attempt (not tried again until it changes)
	reason map[string]string   // inbox unit dir -> why it failed (the web page)
	// unreadable: inbox folders Segno cannot read (permissions), logged once each.
	unreadable map[string]bool
	// pending: sidecar album id -> library folder of an album moved in whose scan may not have committed yet, so a
	// second version of it (same pass, or before that scan) replaces it instead of becoming a second folder.
	pending map[string]string
	moves   sync.Mutex // one import or restore at a time
	wk      worker.Waker
	// Sidecars: when set, an album folder named by a torrent id ("Anything-12345") and
	// without a segno.json gets one from the tracker before it is moved; nil = folder names mean nothing.
	Sidecars SidecarSource
	// For the web page: the next look (Run), whether the library was halted at the last one, and the folder being
	// moved now (so the page never shows "imports in about 0 s" without saying why it has not moved yet).
	nextLook time.Time
	halted   bool // or not there
	rootGone bool // the library was not there at the last look (logged once)
	active   string
}

type seenUnit struct {
	fp    string
	since time.Time
}

// NewInbox returns the worker; call Run.
func NewInbox(st *store.Store, dir string, root Root, mgr *Manager, log *slog.Logger) *Inbox {
	return &Inbox{St: st, Dir: dir, Root: root, Mgr: mgr, Log: log, Now: time.Now, Settle: InboxSettle,
		seen: map[string]seenUnit{}, failed: map[string]string{}, reason: map[string]string{}, pending: map[string]string{},
		unreadable: map[string]bool{}}
}

// SameFilesystem reports an error unless a and b are on one filesystem (a move must be a rename).
func SameFilesystem(a, b string) error {
	var sa, sb syscall.Stat_t
	if err := syscall.Stat(a, &sa); err != nil {
		return err
	}
	if err := syscall.Stat(b, &sb); err != nil {
		return err
	}
	if sa.Dev != sb.Dev {
		return fmt.Errorf("%s and %s are on different filesystems: albums are moved with a rename", a, b)
	}
	return nil
}

// Run looks at the inbox every 30 s, as soon as a folder has settled (nextWait) or when woken (a Retry), and empties
// the trash once a day, until ctx ends. It runs the workers' loop (internal/worker).
func (in *Inbox) Run(ctx context.Context) {
	lastTrash := time.Time{}
	go worker.Loop(ctx, &in.wk, "inbox", in.Log, func() time.Duration {
		wait := in.nextWait()
		in.mu.Lock()
		in.nextLook = in.Now().Add(wait) // the web page's countdown
		in.mu.Unlock()
		return wait
	}, inboxLook, func(ctx context.Context) (bool, error) {
		if _, err := in.Once(ctx); err != nil && ctx.Err() == nil && in.Log != nil {
			in.Log.Error("inbox", "err", err) // logged here: the next look follows the countdown, not a backoff
		}
		if in.Now().Sub(lastTrash) > 24*time.Hour {
			if err := in.PruneTrash(); err != nil && in.Log != nil {
				in.Log.Warn("trash", "err", err)
			}
			lastTrash = in.Now()
		}
		return false, nil // moved albums are scanned by their own request; the next look follows nextWait
	})
}

// nextWait is the time until the next look: inboxLook, or less when a folder settles before that, so an album is
// moved when its countdown ends, not up to 30 s later. With a settle time below inboxLook the inbox is looked at
// every settle time, so a new folder is first seen within that time and imports within about twice the settle
// time, not after up to 30 s plus the settle time.
// While the library is halted nothing moves: inboxLook.
func (in *Inbox) nextWait() time.Duration {
	in.mu.Lock()
	defer in.mu.Unlock()
	if in.halted {
		return inboxLook
	}
	d := min(inboxLook, max(in.Settle, time.Second))
	now := in.Now()
	for dir, s := range in.seen {
		if in.failed[dir] == s.fp {
			continue
		}
		if t := s.since.Add(in.Settle).Sub(now); t < d {
			d = t
		}
	}
	return max(d, time.Second)
}

// Once imports every settled album of the inbox and returns how many it moved. It requests one quick scan of the
// moved folders.
func (in *Inbox) Once(ctx context.Context) (int, error) {
	// Nothing moves into a library that is missing files, nor into the folder where its disk should be mounted: the album
	// would be hidden below the mount (BP-SCAN-05). The albums wait here.
	halted := Halted(ctx, in.St, in.Root.ID) != nil
	rootErr := in.rootPresent(ctx)
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	in.mu.Lock()
	logged := in.rootGone
	in.rootGone = rootErr != nil
	in.halted = halted || rootErr != nil
	in.mu.Unlock()
	if rootErr != nil && !logged && in.Log != nil {
		in.Log.Error("inbox: albums wait, the library is not there (is its disk mounted?)", "err", rootErr)
	}
	if rootErr == nil && logged && in.Log != nil {
		in.Log.Info("inbox: the library is there again, imports resume")
	}
	if halted || rootErr != nil {
		return 0, nil
	}
	unreadable := map[string]bool{}
	dirs, _, err := Walk(in.Dir, "", func(rel, reason string) {
		if strings.HasPrefix(reason, "cannot read") {
			unreadable[rel] = true
			in.mu.Lock()
			logged := in.unreadable[rel]
			in.unreadable[rel] = true
			in.mu.Unlock()
			if !logged && in.Log != nil {
				in.Log.Warn("inbox: folder not readable by Segno (it needs read and write access)", "dir", rel, "reason", reason)
			}
		}
	})
	if err != nil {
		return 0, err
	}
	in.mu.Lock()
	for d := range in.unreadable {
		if !unreadable[d] {
			delete(in.unreadable, d) // fixed or gone: log again if it comes back
		}
	}
	in.mu.Unlock()
	units := Units(dirs, func(children []*Dir) bool { return discSiblings(in.Dir, children) })
	now := in.Now()
	in.mu.Lock()
	current := map[string]bool{}
	var ready []Unit
	for _, u := range units {
		fp := settleFingerprint(filepath.Join(in.Dir, filepath.FromSlash(u.Dir)))
		current[u.Dir] = true
		s, ok := in.seen[u.Dir]
		if !ok || s.fp != fp {
			in.seen[u.Dir] = seenUnit{fp, now}
			continue
		}
		if in.failed[u.Dir] == fp || now.Sub(s.since) < in.Settle {
			continue
		}
		ready = append(ready, u)
	}
	for d := range in.seen {
		if !current[d] {
			delete(in.seen, d)
			delete(in.failed, d)
			delete(in.reason, d)
		}
	}
	in.mu.Unlock()
	var scopes []string
	parents := map[string]error{} // torrent folders whose disc folders are ready: nil = sidecar written, they regroup
	for _, u := range ready {
		if err := ctx.Err(); err != nil {
			return len(scopes), err
		}
		in.mu.Lock()
		in.active = u.Dir
		in.mu.Unlock()
		target, err := in.readable(u, unreadable)
		regroup := false
		if err == nil {
			regroup, err = in.parentSidecar(ctx, u, parents)
		}
		if err == nil && !regroup {
			target, err = in.importUnit(ctx, u)
		}
		in.mu.Lock()
		in.active = ""
		in.mu.Unlock()
		if regroup {
			continue // the next look groups the torrent folder with its new sidecar as one album, which settles again
		}
		if err != nil {
			in.mu.Lock()
			in.failed[u.Dir] = settleFingerprint(filepath.Join(in.Dir, filepath.FromSlash(u.Dir)))
			in.reason[u.Dir] = err.Error()
			in.mu.Unlock()
			in.record(ctx, u.Dir, "", "", ImportFailed, err.Error(), "")
			if in.Log != nil {
				in.Log.Warn("inbox: not imported", "dir", u.Dir, "reason", err.Error())
			}
			continue
		}
		scopes = append(scopes, target)
	}
	if len(scopes) > 0 {
		if in.Mgr != nil {
			// Like file changes: queued behind a running scan, which may not see the moved folders.
			if _, _, err := in.Mgr.Request(ctx, Request{LibraryID: in.Root.ID, Scopes: scopes}, TriggerChange); err != nil {
				return len(scopes), err
			}
		}
	}
	return len(scopes), nil
}

// rootPresent returns an error when the library is not there, most likely because its disk is not mounted: the root
// or the folder of an album in it is gone. One album is enough, and it also tells when something else
// lies in the folder below the mount; single missing albums are the scan's job (checkManaged).
func (in *Inbox) rootPresent(ctx context.Context) error {
	if _, err := os.Stat(in.Root.Path); err != nil {
		return err
	}
	var dir string
	err := in.St.R.QueryRowContext(ctx, `SELECT dir FROM albums WHERE library_id = ?1 AND removed_at IS NULL AND dir != '.'
		AND dir NOT IN (SELECT dir FROM expected_changes WHERE library_id = ?1) LIMIT 1`, in.Root.ID).Scan(&dir)
	if errors.Is(err, sql.ErrNoRows) {
		return nil // no albums yet
	}
	if err != nil {
		return err
	}
	_, err = os.Lstat(filepath.Join(in.Root.Path, filepath.FromSlash(dir)))
	return err
}

// readable refuses a unit Segno cannot read completely (REQ-FS-01): a folder at or below it that
// cannot be listed, or an audio file that cannot be opened. Moved anyway, the album would come in partly or empty,
// and with a sidecar id it would replace a good version. It stays in the inbox with the reason until it is fixed.
func (in *Inbox) readable(u Unit, unreadable map[string]bool) (string, error) {
	for rel := range unreadable {
		if rel == u.Dir || strings.HasPrefix(rel, u.Dir+"/") {
			return "", fmt.Errorf("cannot read the folder %s (the segno user needs read and write access)", rel)
		}
	}
	for _, d := range u.Dirs {
		for _, e := range d.Audio {
			f, err := os.Open(filepath.Join(in.Dir, filepath.FromSlash(d.Rel), e.Name))
			if err != nil {
				return "", fmt.Errorf("cannot read %s: %v (the segno user needs read access to the files)", path.Join(d.Rel, e.Name), errors.Unwrap(err))
			}
			f.Close()
		}
	}
	return "", nil
}

// SidecarSource returns the segno.json content for a torrent id (media.Tracker).
type SidecarSource interface {
	Sidecar(ctx context.Context, torrentID string) ([]byte, error)
}

// torrentFolder is an inbox album folder named by its torrent id: a name ending in "-digits", e.g.
// "Artist - Album - 2023 (WEB - FLAC)-12345" (only this form).
var torrentFolder = regexp.MustCompile(`^.+-([0-9]{1,12})$`)

// TorrentID is the torrent id an inbox folder name carries, "" when it carries none.
func TorrentID(folder string) string {
	m := torrentFolder.FindStringSubmatch(folder)
	if m == nil {
		return ""
	}
	return m[1]
}

// fetchSidecar writes the tracker's segno.json into an inbox album folder named by a torrent id that has none. A
// new file in the inbox only (never into the library, and no existing file is touched); the import then reads it
// like one put there by hand.
func (in *Inbox) fetchSidecar(ctx context.Context, u Unit) (Unit, error) {
	e, err := in.trackerSidecar(ctx, u.Dir)
	if err != nil || e == nil {
		return u, err
	}
	// The rest of the import reads the unit's sidecars from its listing: the album folder first.
	if len(u.Dirs) > 0 && u.Dirs[0].Rel == u.Dir {
		d := *u.Dirs[0]
		d.Sidecars = []Entry{*e}
		u.Dirs = append([]*Dir{&d}, u.Dirs[1:]...)
	} else {
		u.Dirs = append([]*Dir{{Rel: u.Dir, Sidecars: []Entry{*e}}}, u.Dirs...)
	}
	return u, nil
}

// parentSidecar handles a ready unit below a top-level inbox folder named by a torrent id: disc folders without disc
// markers or matching tags are one album only by the parent's sidecar (§1.2), and the tracker's sidecar comes too late
// if each disc is fetched for on its own. It writes the sidecar into the torrent folder and reports regroup: the unit
// waits for the next look, which groups the folder as one album. parents remembers each folder's result for this look,
// so its other discs wait too (or fail with the same reason).
func (in *Inbox) parentSidecar(ctx context.Context, u Unit, parents map[string]error) (regroup bool, err error) {
	top, _, nested := strings.Cut(u.Dir, "/")
	if !nested {
		return false, nil // the unit is the torrent folder itself: importUnit fetches
	}
	if err, ok := parents[top]; ok {
		return err == nil, err
	}
	in.moves.Lock()
	e, err := in.trackerSidecar(ctx, top)
	in.moves.Unlock()
	if err == nil && e == nil {
		return false, nil // no tracker, no torrent id, or the folder has its own sidecar
	}
	parents[top] = err
	return err == nil, err
}

// trackerSidecar writes the tracker's segno.json into the inbox folder rel when its name carries a torrent id and it
// has no sidecar, and returns its entry (nil when nothing was fetched). Callers hold in.moves.
func (in *Inbox) trackerSidecar(ctx context.Context, rel string) (*Entry, error) {
	src := filepath.Join(in.Dir, filepath.FromSlash(rel))
	if in.Sidecars == nil || FindSidecar(src) != "" {
		return nil, nil // no tracker, or the folder has its own sidecar (it wins)
	}
	id := TorrentID(path.Base(rel))
	if id == "" {
		return nil, nil
	}
	data, err := in.Sidecars.Sidecar(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("sidecar from the tracker (torrent %s): %v", id, err)
	}
	if _, _, err := ParseSidecar(data); err != nil {
		return nil, fmt.Errorf("sidecar from the tracker (torrent %s): %v", id, err)
	}
	f, err := os.OpenFile(filepath.Join(src, SidecarFile), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return nil, fmt.Errorf("writing the sidecar from the tracker: %v", err)
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return nil, fmt.Errorf("writing the sidecar from the tracker: %v", err)
	}
	if err := f.Close(); err != nil {
		return nil, err
	}
	if in.Log != nil {
		in.Log.Info("inbox: sidecar from the tracker", "dir", rel, "torrent", id)
	}
	return &Entry{Name: SidecarFile, Size: int64(len(data))}, nil
}

// importUnit moves one album folder into the managed root and returns its folder name there.
func (in *Inbox) importUnit(ctx context.Context, u Unit) (string, error) {
	in.moves.Lock()
	defer in.moves.Unlock()
	if u.Dir == "." {
		return "", errors.New("audio files directly in the inbox: put each album in a folder of its own")
	}
	src := filepath.Join(in.Dir, filepath.FromSlash(u.Dir))
	u, err := in.fetchSidecar(ctx, u)
	if err != nil {
		return "", err
	}
	extID, err := in.sidecarID(u)
	if err != nil {
		return "", err
	}
	// The same sidecar album id as a live album of the managed root: a replacement. A tombstone with that id gives
	// its old folder name back (the scan revives that album), so folder and album id stay equal.
	var oldID, oldDir string
	revive := ""
	if extID != "" {
		var removed bool
		err := in.St.R.QueryRowContext(ctx, "SELECT id, dir, removed_at IS NOT NULL FROM albums WHERE library_id = ? AND ext_id = ? "+
			"ORDER BY removed_at IS NOT NULL, created_at LIMIT 1", in.Root.ID, extID).Scan(&oldID, &oldDir, &removed)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return "", err
		}
		if removed {
			if albumDirName.MatchString(oldDir) {
				revive = oldDir
			}
			oldID, oldDir = "", ""
		}
		if oldID == "" {
			if dir := in.pendingDir(ctx, extID); dir != "" {
				oldID, oldDir = dir, dir // moved in earlier, not scanned yet
			}
		}
	}
	if oldID != "" && (oldDir == "." || strings.Contains(oldDir, "/")) {
		return "", fmt.Errorf("album id %s is already in the library at %q, not in a folder of its own; not replaced", extID, oldDir)
	}
	if oldID != "" {
		// One album id in several library folders: replacing one folder would hand its songs' ids (and plays) to the
		// other's tracks. Refuse; the admin decides.
		var elsewhere int
		in.St.R.QueryRowContext(ctx, "SELECT count(*) FROM songs WHERE album_id = ? AND "+FilePresent+" AND NOT "+sqlUnder("path"),
			oldID, oldDir, oldDir, oldDir).Scan(&elsewhere)
		if elsewhere > 0 {
			return "", fmt.Errorf("album id %s is in several library folders; not replaced", extID)
		}
	}
	target, kind, trashed := NewID("al_"), ImportNew, ""
	if revive != "" {
		if _, err := os.Lstat(filepath.Join(in.Root.Path, revive)); errors.Is(err, os.ErrNotExist) {
			target = revive
		}
	}
	if oldID != "" {
		target, kind = oldDir, ImportReplaced
		trashed = in.trashSlot(oldDir)
		if err := ExpectChange(ctx, in.St, in.Root.ID, oldDir, in.Now().UnixMilli()); err != nil {
			return "", err
		}
		if err := os.MkdirAll(filepath.Join(in.Root.Path, TrashDir), 0o755); err != nil {
			return "", err
		}
		if err := os.Rename(filepath.Join(in.Root.Path, oldDir), filepath.Join(in.Root.Path, filepath.FromSlash(trashed))); err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				return "", fmt.Errorf("moving the old version to the trash: %w", err)
			}
			trashed = "" // the old folder was already gone: nothing in the trash
		}
	}
	rollback := func(cause error) error {
		if trashed == "" {
			return cause
		}
		if err := os.Rename(filepath.Join(in.Root.Path, filepath.FromSlash(trashed)), filepath.Join(in.Root.Path, oldDir)); err != nil {
			return fmt.Errorf("%v; the old version could not be put back and is in %s: %v", cause, trashed, err)
		}
		return cause
	}
	dst := filepath.Join(in.Root.Path, target)
	if _, err := os.Lstat(dst); err == nil {
		return "", rollback(fmt.Errorf("%s already exists in the library", target)) // never overwrite
	}
	if err := os.Rename(src, dst); err != nil {
		return "", rollback(fmt.Errorf("moving into the library: %w", err))
	}
	albumID := oldID
	if albumID == "" {
		albumID = target // the scanner gives the new album its folder's name as id (or revives the tombstone of that id)
	}
	if extID != "" {
		in.mu.Lock()
		in.pending[extID] = target
		in.mu.Unlock()
	}
	in.removeEmptyParents(u.Dir)
	in.record(ctx, u.Dir, target, albumID, kind, "", trashed)
	if in.Log != nil {
		in.Log.Info("inbox: imported", "dir", u.Dir, "to", target, "kind", kind, "sidecarId", extID)
	}
	return target, nil
}

// pendingDir is the library folder of an album with sidecar id extID that was moved in but whose scan has not
// committed yet, "" when there is none. An entry is dropped once the folder is scanned (an album has that folder) or
// gone, so a later import of the same id after a delete is a new import, not a replacement.
func (in *Inbox) pendingDir(ctx context.Context, extID string) string {
	in.mu.Lock()
	dir, ok := in.pending[extID]
	in.mu.Unlock()
	if !ok {
		return ""
	}
	var scanned int
	in.St.R.QueryRowContext(ctx, "SELECT count(*) FROM albums WHERE library_id = ? AND dir = ?", in.Root.ID, dir).Scan(&scanned)
	if _, err := os.Lstat(filepath.Join(in.Root.Path, dir)); scanned > 0 || err != nil {
		in.mu.Lock()
		if in.pending[extID] == dir {
			delete(in.pending, extID)
		}
		in.mu.Unlock()
		return ""
	}
	return dir
}

// settleFingerprint is every entry below dir, hidden ones and temporary files included (names, sizes, mtimes), so an
// album still being copied by rsync or a downloader is left alone, and modes, so an album refused for
// permissions is tried again once they are fixed.
func settleFingerprint(dir string) string {
	var b strings.Builder
	filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			b.WriteString(p + "\x00err\n")
			return nil
		}
		if info, err := d.Info(); err == nil {
			fmt.Fprintf(&b, "%s\x00%d\x00%d\x00%o\n", p, info.Size(), info.ModTime().UnixNano(), info.Mode()) // mode: a fixed chmod is retried
		}
		return nil
	})
	return b.String()
}

// sidecarID returns album.id from the unit's sidecars as the scanner reads them (album.go): the album folder's
// first, else the first disc folder's that has one; "" without. An unreadable sidecar anywhere in the unit is an
// error: the album stays in the inbox until it is fixed.
func (in *Inbox) sidecarID(u Unit) (string, error) {
	id := ""
	for _, d := range u.Dirs { // sorted by Rel: the album folder first
		if len(d.Sidecars) == 0 { // the walk lists segno.json when it is a regular file
			continue
		}
		rel := path.Join(d.Rel, SidecarFile)
		if d.Sidecars[0].Size > MaxSidecarBytes {
			return "", fmt.Errorf("%s: larger than %d bytes", rel, MaxSidecarBytes)
		}
		data, err := os.ReadFile(filepath.Join(in.Dir, filepath.FromSlash(rel)))
		if err != nil {
			return "", fmt.Errorf("%s: %v", rel, err)
		}
		o, _, err := ParseSidecar(data)
		if err != nil {
			return "", fmt.Errorf("%s: %v", rel, err)
		}
		if id == "" {
			id = o.AlbumID
		}
	}
	return id, nil
}

// record writes one line of the import log.
func (in *Inbox) record(ctx context.Context, source, target, albumID, kind, reason, trash string) {
	in.St.W.ExecContext(ctx, "INSERT INTO imports(at, source, target, album_id, kind, reason, trash) VALUES(?, ?, ?, ?, ?, ?, ?)",
		in.Now().UnixMilli(), source, target, albumID, kind, reason, trash)
}

// removeEmptyParents removes the folders above a moved album that it left empty (an artist folder whose albums all
// moved), up to the inbox itself. os.Remove only removes empty directories.
func (in *Inbox) removeEmptyParents(rel string) {
	for d := path.Dir(rel); d != "." && d != "/" && d != ""; d = path.Dir(d) {
		if os.Remove(filepath.Join(in.Dir, filepath.FromSlash(d))) != nil {
			return
		}
	}
}

// PruneTrash deletes trash entries older than TrashDays (by the time in their name; the files' own mtimes are those
// of the originals).
func (in *Inbox) PruneTrash() error {
	entries, err := os.ReadDir(filepath.Join(in.Root.Path, TrashDir))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	cutoff := in.Now().Add(-TrashDays * 24 * time.Hour)
	for _, e := range entries {
		name := e.Name()
		_, at, ok := trashName(name)
		if !ok || at.After(cutoff) {
			continue
		}
		if err := os.RemoveAll(filepath.Join(in.Root.Path, TrashDir, name)); err != nil {
			return err
		}
		if in.Log != nil {
			in.Log.Info("trash: deleted", "entry", name)
		}
	}
	return nil
}

// TrashEntry is one replaced (or restored-over) album version in the trash.
type TrashEntry struct {
	Name, Dir string // the entry's folder name, and the library folder it came from
	At        time.Time
	AlbumID   string // the album of Dir (live, or deleted)
	AlbumName string
	Artist    string
	Live      bool   // an album is in Dir now (the entry is a replaced version)
	Reason    string // ImportReplaced, ImportDeleted, ImportRestored ("" unknown)
	Tracks    int
	Size      int64
	Expires   time.Time
	CoverID   string // the album's cover (faded on the page)
	// From the entry's own segno.json (the album row is the replacing version for a replaced entry), so editions
	// with one album id can be told apart: "2009 · Deluxe Edition", "CD"; Discs counts folders with audio (>1 shown).
	Edition, Media string
	Discs          int
}

// sidecarEdition reads the edition ("year · title", either part may be missing) and media of the segno.json in dir;
// "" for what is not there or an unreadable file.
func sidecarEdition(dir string) (edition, media string) {
	p := FindSidecar(dir)
	if p == "" {
		return "", ""
	}
	data, err := os.ReadFile(p)
	if err != nil {
		return "", ""
	}
	o, _, err := ParseSidecar(data)
	if err != nil || o == nil || o.Info == nil {
		return "", ""
	}
	var parts []string
	if o.Info.EditionYear > 0 {
		parts = append(parts, fmt.Sprint(o.Info.EditionYear))
	}
	if o.Info.EditionTitle != "" {
		parts = append(parts, o.Info.EditionTitle)
	}
	return strings.Join(parts, " · "), o.Info.Media
}

// trashSlot is a free trash path for the library folder dir: ".trash/<dir>-<YYYYMMDD-HHMMSS>" at now, a second later
// while that name is taken (two replacements of one album in the same second collided: "file exists"). The name stays
// in the one format trashName, the trash page and pruning read. Callers hold in.moves.
func (in *Inbox) trashSlot(dir string) string {
	at := in.Now().UTC()
	for {
		name := dir + "-" + at.Format("20060102-150405")
		if _, err := os.Lstat(filepath.Join(in.Root.Path, TrashDir, name)); errors.Is(err, os.ErrNotExist) {
			return path.Join(TrashDir, name)
		}
		at = at.Add(time.Second)
	}
}

// trashName splits "<dir>-<YYYYMMDD-HHMMSS>".
func trashName(name string) (string, time.Time, bool) {
	i := strings.LastIndex(name, "-")
	if i < 0 {
		return "", time.Time{}, false
	}
	j := strings.LastIndex(name[:i], "-")
	if j <= 0 {
		return "", time.Time{}, false
	}
	at, err := time.Parse("20060102-150405", name[j+1:])
	if err != nil {
		return "", time.Time{}, false
	}
	return name[:j], at, true
}

// Trash lists the trash, newest first.
func (in *Inbox) Trash(ctx context.Context) ([]TrashEntry, error) {
	entries, err := os.ReadDir(filepath.Join(in.Root.Path, TrashDir))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []TrashEntry
	for _, e := range entries {
		dir, at, ok := trashName(e.Name())
		if !ok || !e.IsDir() || !albumDirName.MatchString(dir) {
			continue
		}
		t := TrashEntry{Name: e.Name(), Dir: dir, At: at, Expires: at.Add(TrashDays * 24 * time.Hour)}
		var removed bool
		in.St.R.QueryRowContext(ctx, "SELECT id, name, json_extract(doc, '$.artistName'), removed_at IS NOT NULL, "+
			"coalesce(upload_cover_id, art_cover_id, '') FROM albums WHERE library_id = ? AND dir = ? ORDER BY removed_at IS NOT NULL LIMIT 1",
			in.Root.ID, dir).Scan(&t.AlbumID, &t.AlbumName, &t.Artist, &removed, &t.CoverID)
		t.Live = t.AlbumID != "" && !removed
		in.St.R.QueryRowContext(ctx, "SELECT kind FROM imports WHERE trash = ? ORDER BY id DESC LIMIT 1",
			path.Join(TrashDir, e.Name())).Scan(&t.Reason)
		folder := filepath.Join(in.Root.Path, TrashDir, e.Name())
		t.Edition, t.Media = sidecarEdition(folder)
		audioDirs := map[string]bool{}
		filepath.WalkDir(folder, func(p string, d os.DirEntry, err error) error {
			if err == nil && !d.IsDir() {
				if fi, err := d.Info(); err == nil {
					t.Size += fi.Size()
				}
				if IsAudio(d.Name()) {
					t.Tracks++
					audioDirs[filepath.Dir(p)] = true
				}
			}
			return nil
		})
		t.Discs = len(audioDirs)
		out = append(out, t)
	}
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j].At.After(out[j-1].At); j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out, nil
}

// Restore puts a trash entry back as its library folder; the version there now goes to the trash in its place, so a
// restore can be undone the same way. The scan keeps the album id and matches the songs as for a replacement.
func (in *Inbox) Restore(ctx context.Context, name string) error {
	in.moves.Lock()
	defer in.moves.Unlock()
	dir, _, ok := trashName(name)
	if !ok || strings.ContainsAny(name, `/\`) || name == "." || name == ".." || !albumDirName.MatchString(dir) {
		return fmt.Errorf("not a trash entry: %q", name)
	}
	src := filepath.Join(in.Root.Path, TrashDir, name)
	if fi, err := os.Lstat(src); err != nil || !fi.IsDir() {
		return fmt.Errorf("not a trash entry: %q", name)
	}
	if Halted(ctx, in.St, in.Root.ID) != nil {
		return ErrHalted
	}
	if err := ExpectChange(ctx, in.St, in.Root.ID, dir, in.Now().UnixMilli()); err != nil {
		return err
	}
	cur := filepath.Join(in.Root.Path, dir)
	trashed := ""
	if _, err := os.Lstat(cur); err == nil {
		trashed = in.trashSlot(dir)
		if err := os.Rename(cur, filepath.Join(in.Root.Path, filepath.FromSlash(trashed))); err != nil {
			return fmt.Errorf("moving the current version to the trash: %w", err)
		}
	}
	if err := os.Rename(src, cur); err != nil {
		if trashed != "" {
			os.Rename(filepath.Join(in.Root.Path, filepath.FromSlash(trashed)), cur)
		}
		return fmt.Errorf("restoring: %w", err)
	}
	in.record(ctx, path.Join(TrashDir, name), dir, dir, ImportRestored, "", trashed)
	if in.Log != nil {
		in.Log.Info("trash: restored", "entry", name, "to", dir, "current version to", trashed)
	}
	if in.Mgr != nil { // the swap is done; a lost scan request is made up by the startup scan and the daily check
		if _, _, err := in.Mgr.Request(ctx, Request{LibraryID: in.Root.ID, Scopes: []string{dir}}, TriggerChange); err != nil && in.Log != nil {
			in.Log.Warn("trash: restored, scan not requested", "dir", dir, "err", err)
		}
	}
	return nil
}

// What a waiting album folder is doing (WaitingAlbum.State).
const (
	WaitSettling  = "settling"  // unchanged for less than the settle time (or not looked at yet)
	WaitReady     = "ready"     // settled; moved at the next look, or after the albums moved before it
	WaitImporting = "importing" // being moved now
	WaitPaused    = "paused"    // the library is missing files: nothing moves until that is resolved
	WaitFailed    = "failed"
)

// WaitingAlbum is an album folder in the inbox now, for the web page.
type WaitingAlbum struct {
	Dir     string
	Files   int
	State   string        // Wait*
	Left    time.Duration // until the look that imports it, while it settles (0 once ready)
	Settled int           // percent of the settle time passed
	Failed  string        // why it was not imported (State failed)
}

// Waiting lists the album folders in the inbox now: settling ones with the time left, failed ones with the reason.
// The time left runs to the look that will import the folder: a folder not looked at yet settles from the next look
// on, and one whose files changed since the last look starts again there.
func (in *Inbox) Waiting() []WaitingAlbum {
	var out []WaitingAlbum
	dirs, _, err := Walk(in.Dir, "", func(rel, reason string) {
		if strings.HasPrefix(reason, "cannot read") { // permissions: shown, or the album would just be missing
			out = append(out, WaitingAlbum{Dir: rel, Failed: reason + " (the segno user needs read and write access)"})
		}
	})
	if err != nil {
		return nil
	}
	now := in.Now()
	in.mu.Lock()
	defer in.mu.Unlock()
	look := in.nextLook
	if look.Before(now) {
		look = now // no look scheduled (tests) or one running now
	}
	merged := map[string]int{} // torrent folder -> its entry in out
	for _, u := range Units(dirs, func(children []*Dir) bool { return discSiblings(in.Dir, children) }) {
		w := WaitingAlbum{Dir: u.Dir, Failed: in.reason[u.Dir], State: WaitSettling}
		for _, d := range u.Dirs {
			w.Files += len(d.Audio)
		}
		switch sn, ok := in.seen[u.Dir]; {
		case w.Failed != "":
			w.State = WaitFailed
		case in.halted:
			w.State = WaitPaused
		case u.Dir == in.active:
			w.State, w.Settled = WaitImporting, 100
		case !ok:
			w.Left = look.Add(in.Settle).Sub(now) // first seen at the next look
		default:
			due := sn.since.Add(in.Settle)
			if due.Before(look) {
				due = look
			}
			w.Left = max(due.Sub(now), 0)
			if in.Settle > 0 {
				w.Settled = int(min(100, 100*now.Sub(sn.since)/in.Settle))
			}
			if w.Left == 0 {
				w.State, w.Settled = WaitReady, 100
			}
		}
		// Disc folders of a torrent folder still without its sidecar become one album once it is fetched
		// (parentSidecar): one entry for the folder, as it will move.
		if top, _, nested := strings.Cut(u.Dir, "/"); nested && in.Sidecars != nil && TorrentID(top) != "" &&
			dirs[top] != nil && len(dirs[top].Sidecars) == 0 {
			if i, ok := merged[top]; ok {
				m := &out[i]
				m.Files += w.Files
				m.Left, m.Settled = max(m.Left, w.Left), min(m.Settled, w.Settled)
				if m.Failed == "" && w.Failed != "" || m.State == WaitReady && w.State != WaitReady {
					m.State, m.Failed = w.State, w.Failed // the entry shows what holds the folder back
				}
				continue
			}
			w.Dir = top
			merged[top] = len(out)
		}
		out = append(out, w)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Dir < out[j].Dir })
	return out
}

// Retry forgets a failed attempt and looks at the inbox now (the folder still has to be settled).
func (in *Inbox) Retry(dir string) {
	in.mu.Lock()
	for d := range in.reason { // a torrent folder's entry stands for its disc folders (Waiting)
		if d == dir || strings.HasPrefix(d, dir+"/") {
			delete(in.failed, d)
			delete(in.reason, d)
		}
	}
	in.mu.Unlock()
	in.wk.Wake()
}

// Delete moves an album's folder of the managed root to the trash (the web page's "Delete…"); the scan then
// tombstones the album and its songs, and Restore puts it back within TrashDays.
func (in *Inbox) Delete(ctx context.Context, albumID string) error {
	in.moves.Lock()
	defer in.moves.Unlock()
	var dir string
	if err := in.St.R.QueryRowContext(ctx, "SELECT dir FROM albums WHERE id = ? AND library_id = ? AND removed_at IS NULL",
		albumID, in.Root.ID).Scan(&dir); err != nil {
		return fmt.Errorf("no such album")
	}
	if dir == "." || strings.Contains(dir, "/") {
		return fmt.Errorf("the album is not in a folder of its own (%s); not deleted", dir)
	}
	if Halted(ctx, in.St, in.Root.ID) != nil {
		return ErrHalted
	}
	// Checked before the change is recorded: a scan would take the album for deleted.
	if _, err := os.Lstat(filepath.Join(in.Root.Path, dir)); err != nil {
		return fmt.Errorf("the album's folder is not there (is the music disk mounted?): %w", err)
	}
	if err := ExpectChange(ctx, in.St, in.Root.ID, dir, in.Now().UnixMilli()); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(in.Root.Path, TrashDir), 0o755); err != nil {
		return err
	}
	trashed := in.trashSlot(dir)
	if err := os.Rename(filepath.Join(in.Root.Path, dir), filepath.Join(in.Root.Path, filepath.FromSlash(trashed))); err != nil {
		return fmt.Errorf("moving the album to the trash: %w", err)
	}
	in.record(ctx, dir, "", albumID, ImportDeleted, "", trashed)
	if in.Log != nil {
		in.Log.Info("album deleted (to the trash)", "album", albumID, "trash", trashed)
	}
	if in.Mgr != nil {
		if _, _, err := in.Mgr.Request(ctx, Request{LibraryID: in.Root.ID, Scopes: []string{dir}}, TriggerChange); err != nil && in.Log != nil {
			in.Log.Warn("delete: scan not requested", "err", err)
		}
	}
	return nil
}
