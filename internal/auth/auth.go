// Package auth holds the user, devices and device tokens (contract §3, BP-AUTH-01/02/04).
package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"segno/internal/devkind"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/crypto/bcrypt"

	"segno/internal/store"
)

// Errors the HTTP layer maps to problem codes.
var (
	ErrBadCredentials = errors.New("bad credentials")
	ErrPasswordShort  = errors.New("password shorter than 8 characters")
	ErrPasswordLong   = errors.New("password longer than 72 bytes")
	ErrBadName        = errors.New("user name is empty, longer than 64 characters or has surrounding spaces")
	ErrNotFound       = errors.New("not found")
	ErrDeviceTaken    = errors.New("device id belongs to another user")
)

// MinPassword is the minimum password length (contract §14); MaxPassword is bcrypt's limit.
const (
	MinPassword = 8
	MaxPassword = 72
)

// BcryptCost is the bcrypt cost (BP-AUTH-02); tests lower it.
var BcryptCost = 12

var (
	dummyOnce sync.Once
	dummyHash []byte
)

// User is the one user (REQ-LIB-01).
type User struct {
	ID, Name  string
	IsAdmin   bool
	CreatedAt int64
}

// Device is a signed-in client install (contract §3.4).
type Device struct {
	ID, UserID, Name, Platform, App, AppVersion string
	CreatedAt, LastSeenAt                       int64
	// Device info (§7.9.17): Name is the name the device reports (Segno-Device), Label the admin's note from token
	// creation (Devices page only; the name until the device reports one). OtherInstall: a different installId seen
	// with this token.
	Label, InstallID, Model, OtherInstall string
	NameReported                          bool
	KindReported                          string // the latest kind the device reported; Kind() is the effective one
	// AppName is the app's display name ("Segno for Mac"); CanPlay: the device reported player=1 (§7.9.17).
	AppName string
	CanPlay bool
	// Retired: the entries of the same installation that Login or Adopt just deleted (BP-AUTH-09); not stored.
	Retired []string
}

// Kind is the device's effective kind: the reported kind, else other.
func (d Device) Kind() string {
	return devkind.Effective(d.KindReported)
}

// Auth reads and writes users and devices.
type Auth struct {
	St  *store.Store
	Now func() time.Time

	hasUser atomic.Bool // a user exists (HasUser)
}

// EnsureAdmin creates the first admin from the given credentials when no user exists and both are set (BP-AUTH-04, the
// route for scripted and container installs). With no user and no credentials the server starts and the web page asks
// for the admin (CreateFirstAdmin).
func (a *Auth) EnsureAdmin(ctx context.Context, name, password string) error {
	if name == "" && password == "" {
		return nil
	}
	if has, err := a.HasUser(ctx); err != nil || has {
		return err // a user exists: the variables are ignored
	}
	if name == "" || password == "" {
		return errors.New("SEGNO_ADMIN_USER and SEGNO_ADMIN_PASSWORD go together: set both or neither")
	}
	err := a.CreateFirstAdmin(ctx, name, password)
	if errors.Is(err, ErrSetupDone) {
		return nil
	}
	return err
}

// checkName is the rule for a user name: not empty, no surrounding spaces, at most MaxUserName bytes.
func checkName(name string) error {
	if name == "" || strings.TrimSpace(name) != name || len(name) > MaxUserName {
		return ErrBadName
	}
	return nil
}

// hashPassword checks the length rule (MinPassword to MaxPassword bytes) and hashes the password.
func hashPassword(password string) ([]byte, error) {
	if len(password) < MinPassword {
		return nil, ErrPasswordShort
	}
	if len(password) > MaxPassword {
		return nil, ErrPasswordLong
	}
	return bcrypt.GenerateFromPassword([]byte(password), BcryptCost)
}

// ErrSetupDone: a user exists, so there is no first admin to create any more.
var ErrSetupDone = errors.New("a user exists already")

// MaxUserName is the longest user name the first-run form takes.
const MaxUserName = 64

// HasUser reports whether a user exists. The last admin is never deleted (DeleteUser), so a true answer is kept and
// not asked again.
func (a *Auth) HasUser(ctx context.Context) (bool, error) {
	if a.hasUser.Load() {
		return true, nil
	}
	var n int
	if err := a.St.R.QueryRowContext(ctx, "SELECT count(*) FROM users").Scan(&n); err != nil {
		return false, err
	}
	if n > 0 {
		a.hasUser.Store(true)
	}
	return n > 0, nil
}

// CreateFirstAdmin creates the admin (id u_1) while no user exists (BP-AUTH-04): from the environment at start or from
// the web page's first-run form. ErrSetupDone once a user exists, also for the second of two forms sent at once.
func (a *Auth) CreateFirstAdmin(ctx context.Context, name, password string) error {
	if has, err := a.HasUser(ctx); err != nil || has {
		if err == nil {
			err = ErrSetupDone
		}
		return err
	}
	if err := checkName(name); err != nil {
		return err
	}
	h, err := hashPassword(password)
	if err != nil {
		return err
	}
	err = a.St.Write(ctx, func(tx *sql.Tx) error {
		var n int
		if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM users").Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			return ErrSetupDone
		}
		_, err := tx.ExecContext(ctx, "INSERT INTO users(id, name, password_hash, is_admin, created_at) VALUES('u_1', ?, ?, 1, ?)",
			name, string(h), a.Now().UnixMilli())
		return err
	})
	if err == nil || errors.Is(err, ErrSetupDone) {
		a.hasUser.Store(true)
	}
	return err
}

// ErrUserExists is returned by AddUser for a name already taken.
var ErrUserExists = errors.New("user already exists")

// AddUser creates a user (`segno useradd`, the web Users page, BP-AUTH-06). The id is "u_" plus random characters (the
// first admin keeps "u_1"). Name and password follow checkName and hashPassword.
func (a *Auth) AddUser(ctx context.Context, name, password string, admin bool) (User, error) {
	if err := checkName(name); err != nil {
		return User{}, err
	}
	h, err := hashPassword(password)
	if err != nil {
		return User{}, err
	}
	var b [9]byte
	rand.Read(b[:])
	u := User{ID: "u_" + base64.RawURLEncoding.EncodeToString(b[:]), Name: name, IsAdmin: admin, CreatedAt: a.Now().UnixMilli()}
	err = a.St.Write(ctx, func(tx *sql.Tx) error {
		var n int
		if err := tx.QueryRow("SELECT count(*) FROM users WHERE name = ?", name).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			return ErrUserExists
		}
		_, err := tx.Exec("INSERT INTO users(id, name, password_hash, is_admin, created_at) VALUES(?, ?, ?, ?, ?)",
			u.ID, u.Name, string(h), u.IsAdmin, u.CreatedAt)
		return err
	})
	if err != nil {
		return User{}, err
	}
	return u, nil
}

// SetPassword sets a user's password from the shell (`segno passwd`) and revokes all of the user's tokens; it returns
// the names of the devices that were signed in (built-in tokens included), so the command can say so.
func (a *Auth) SetPassword(ctx context.Context, name, password string) ([]string, error) {
	h, err := hashPassword(password)
	if err != nil {
		return nil, err
	}
	var out []string
	err = a.St.Write(ctx, func(tx *sql.Tx) error {
		res, err := tx.Exec("UPDATE users SET password_hash = ? WHERE name = ?", string(h), name)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrNotFound
		}
		rows, err := tx.Query("UPDATE devices SET token_hash = NULL, signed_out_at = ? WHERE token_hash IS NOT NULL AND "+
			"user_id = (SELECT id FROM users WHERE name = ?) RETURNING name", a.Now().UnixMilli(), name)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var n string
			if err := rows.Scan(&n); err != nil {
				return err
			}
			out = append(out, n)
		}
		return rows.Err()
	})
	return out, err
}

// ErrLastAdmin: DeleteUser refuses the only admin (the server needs one, and HasUser relies on a user existing).
var ErrLastAdmin = errors.New("the last admin cannot be deleted")

// userTables are the tables that hold a user's own state by user_id; DeleteUser empties them for the user.
var userTables = []string{"user_songs", "user_albums", "user_artists", "plays", "queues", "live_state", "resume_points",
	"resume_log", "autodj_dislikes", "autodj_served", "user_settings", "idempotency"}

// DeleteUser removes the user named name with everything that is theirs (BP-AUTH-11): devices and tokens, user data,
// plays, queues, live state, resume points, Auto-DJ state and settings. Own playlists lose their songs and become
// tombstones, so other users' feeds drop a public one (BP-FEED-02). The shared library stays. It returns the user and
// the ids of the devices that were deleted, so the caller can close their connections.
func (a *Auth) DeleteUser(ctx context.Context, name string) (User, []string, error) {
	var u User
	var devices []string
	err := a.St.WriteSeq(ctx, func(tx *store.Tx) error {
		devices = nil
		var err error
		if u, err = scanUser(tx.QueryRowContext(ctx, "SELECT "+userCols+" FROM users WHERE name = ?", name)); errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		} else if err != nil {
			return err
		}
		if u.IsAdmin {
			var admins int
			if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM users WHERE is_admin = 1").Scan(&admins); err != nil {
				return err
			}
			if admins <= 1 {
				return ErrLastAdmin
			}
		}
		rows, err := tx.QueryContext(ctx, "DELETE FROM devices WHERE user_id = ? RETURNING id", u.ID)
		if err != nil {
			return err
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return err
			}
			devices = append(devices, id)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for _, t := range userTables {
			if _, err := tx.ExecContext(ctx, "DELETE FROM "+t+" WHERE user_id = ?", u.ID); err != nil {
				return fmt.Errorf("%s: %w", t, err)
			}
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM playlist_songs WHERE playlist_id IN (SELECT id FROM playlists WHERE owner_id = ?)", u.ID); err != nil {
			return err
		}
		pls, err := tx.QueryContext(ctx, "SELECT id FROM playlists WHERE owner_id = ? AND removed_at IS NULL", u.ID)
		if err != nil {
			return err
		}
		var ids []string
		for pls.Next() {
			var id string
			if err := pls.Scan(&id); err != nil {
				pls.Close()
				return err
			}
			ids = append(ids, id)
		}
		pls.Close()
		if err := pls.Err(); err != nil {
			return err
		}
		if len(ids) > 0 {
			tx.MarkContent() // playlists are content: generation moves (BP-SCAN-03)
		}
		for _, id := range ids {
			if _, err := tx.ExecContext(ctx, "UPDATE playlists SET removed_at = ?, cover_id = NULL, changed_seq = ? WHERE id = ?",
				a.Now().UnixMilli(), tx.NextSeq(), id); err != nil {
				return err
			}
		}
		_, err = tx.ExecContext(ctx, "DELETE FROM users WHERE id = ?", u.ID)
		return err
	})
	return u, devices, err
}

func newToken() (string, []byte) {
	var b [32]byte
	rand.Read(b[:])
	t := base64.RawURLEncoding.EncodeToString(b[:])
	return t, hashToken(t)
}

func hashToken(t string) []byte {
	h := sha256.Sum256([]byte(t))
	return h[:]
}

const userCols = "id, name, is_admin, created_at"

func scanUser(row interface{ Scan(...any) error }) (User, error) {
	var u User
	err := row.Scan(&u.ID, &u.Name, &u.IsAdmin, &u.CreatedAt)
	return u, err
}

// Login checks the credentials and issues a new token for the device; an existing (user, device) gets its old token
// revoked and its name updated (contract §3.1). A device id that belongs to another user is refused (ErrDeviceTaken,
// BP-AUTH-08): a sign-in never takes a device row over.
func (a *Auth) Login(ctx context.Context, name, password string, d Device) (string, User, Device, error) {
	return a.login(ctx, name, password, d, false)
}

// LoginWeb is Login for the web page: the device is the user's web session, devkind.WebDeviceOf (d.ID is ignored).
func (a *Auth) LoginWeb(ctx context.Context, name, password string, d Device) (string, User, Device, error) {
	return a.login(ctx, name, password, d, true)
}

func (a *Auth) login(ctx context.Context, name, password string, d Device, web bool) (string, User, Device, error) {
	var u User
	var hash string
	err := a.St.R.QueryRowContext(ctx, "SELECT "+userCols+", password_hash FROM users WHERE name = ?", name).
		Scan(&u.ID, &u.Name, &u.IsAdmin, &u.CreatedAt, &hash)
	if err != nil {
		// Same work and the same answer for an unknown user (contract §14).
		dummyOnce.Do(func() { dummyHash, _ = bcrypt.GenerateFromPassword([]byte("dummy password"), BcryptCost) })
		bcrypt.CompareHashAndPassword(dummyHash, []byte(password))
		return "", User{}, Device{}, ErrBadCredentials
	}
	if bcrypt.CompareHashAndPassword([]byte(hash), []byte(password)) != nil {
		return "", User{}, Device{}, ErrBadCredentials
	}
	if web {
		d.ID = devkind.WebDeviceOf(u.ID)
	}
	return a.signIn(ctx, u, d)
}

// SignInBrowser gives a browser of the signed-in user u a player device of its own (BP-AUTH-12), without the password:
// the caller has checked u's web session. d carries the browser's install id; a browser that had an entry gets it back
// with a new token (BP-AUTH-09).
func (a *Auth) SignInBrowser(ctx context.Context, u User, d Device) (string, Device, error) {
	token, _, dev, err := a.signIn(ctx, u, d)
	return token, dev, err
}

// signIn issues a new token for u's device d, whose credentials the caller has checked.
func (a *Auth) signIn(ctx context.Context, u User, d Device) (string, User, Device, error) {
	token, th := newToken()
	now := a.Now().UnixMilli()
	// The name is the one the device reports (§7.9.17); an empty one keeps the stored name (or the id). Platform, app
	// and version fill a new row only (the web page's device); an app reports them in Segno-Device (§7.9.17).
	devName := CleanDeviceName(d.Name)
	reported := devName != ""
	var retired []string
	err := a.St.Write(ctx, func(tx *sql.Tx) error {
		retired = nil
		id := d.ID
		if d.InstallID != "" {
			// One entry per installation (BP-AUTH-09): an id this user has no row for signs in to the entry that already
			// has this install id, so a new id from the same install does not add a second one.
			var owner string
			err := tx.QueryRowContext(ctx, "SELECT user_id FROM devices WHERE id = ?", id).Scan(&owner)
			if errors.Is(err, sql.ErrNoRows) || (err == nil && owner != u.ID) {
				var known string
				switch err := tx.QueryRowContext(ctx, "SELECT id FROM devices WHERE user_id = ? AND install_id = ? AND id != ? "+
					"ORDER BY last_seen_at DESC, id LIMIT 1", u.ID, d.InstallID, devkind.WebDeviceOf(u.ID)).Scan(&known); {
				case err == nil:
					id = known
				case !errors.Is(err, sql.ErrNoRows):
					return err
				}
			} else if err != nil {
				return err
			}
		}
		name := devName
		if !reported {
			name = id
		}
		// The install id is stored here, in the same transaction, so a second sign-in at the same moment finds it; a
		// row that has one keeps it (a different one is ReportChange's "another install").
		res, err := tx.ExecContext(ctx, "INSERT INTO devices(id, user_id, name, platform, app, app_version, token_hash, created_at, "+
			"last_seen_at, name_reported, install_id) VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT(id) DO UPDATE SET user_id = excluded.user_id, "+
			"name = CASE WHEN excluded.name_reported = 1 THEN excluded.name ELSE devices.name END, name_reported = max(devices.name_reported, excluded.name_reported), "+
			"token_hash = excluded.token_hash, signed_out_at = NULL, last_seen_at = excluded.last_seen_at, "+
			"install_id = CASE WHEN devices.install_id = '' THEN excluded.install_id ELSE devices.install_id END "+
			"WHERE devices.user_id = excluded.user_id",
			id, u.ID, name, d.Platform, d.App, d.AppVersion, th, now, now, reported, d.InstallID)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err == nil && n == 0 {
			return ErrDeviceTaken // the row exists and is another user's: left as it was
		}
		d.ID = id
		if d.InstallID != "" {
			retired, err = retireInstall(ctx, tx, u.ID, d.InstallID, id)
		}
		return err
	})
	if err != nil {
		return "", User{}, Device{}, err
	}
	dev, err := a.Device(ctx, u.ID, d.ID)
	dev.Retired = retired
	return token, u, dev, err
}

// retireInstall deletes the user's other entries with installID besides keep (BP-AUTH-09) and returns their ids. An
// installation holds one token at a time, so their tokens are not in use any more.
func retireInstall(ctx context.Context, tx *sql.Tx, userID, installID, keep string) ([]string, error) {
	rows, err := tx.QueryContext(ctx, "DELETE FROM devices WHERE user_id = ? AND install_id = ? AND id NOT IN (?, ?) RETURNING id",
		userID, installID, keep, devkind.WebDeviceOf(userID))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// Adopt runs on the first request of a device that has never reported an install id (a token from the Devices page or
// `segno token create`, or a sign-in whose request had no Segno-Device installId); token is the request's. When another
// entry of the same user already has installID, that entry takes over d's token and label and d is deleted, so the
// installation keeps one entry, its history and its id (BP-AUTH-09); the user's other entries with installID go too.
// It returns the entry the request now belongs to, with Retired set to the deleted ids; d itself when no entry has
// installID or d's token is gone. A request that finds its token already moved (a request at the same moment adopted
// it) gets the entry with Retired empty.
func (a *Auth) Adopt(ctx context.Context, d Device, installID, token string) (Device, error) {
	if installID == "" || d.InstallID != "" || devkind.IsWeb(d.ID) {
		return d, nil
	}
	th := hashToken(token)
	var keep string
	var retired []string
	err := a.St.Write(ctx, func(tx *sql.Tx) error {
		keep, retired = "", nil
		var label string
		switch err := tx.QueryRowContext(ctx, "SELECT label FROM devices WHERE id = ? AND install_id = '' AND token_hash = ?",
			d.ID, th).Scan(&label); {
		case errors.Is(err, sql.ErrNoRows):
			// Already adopted (the token sits on the entry now), or signed out or revoked meanwhile: nothing to move.
			err := tx.QueryRowContext(ctx, "SELECT id FROM devices WHERE user_id = ? AND token_hash = ? AND id != ?",
				d.UserID, th, d.ID).Scan(&keep)
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return err
		case err != nil:
			return err
		}
		var known string
		switch err := tx.QueryRowContext(ctx, "SELECT id FROM devices WHERE user_id = ? AND install_id = ? AND id NOT IN (?, ?) "+
			"ORDER BY last_seen_at DESC, id LIMIT 1", d.UserID, installID, d.ID, devkind.WebDeviceOf(d.UserID)).Scan(&known); {
		case errors.Is(err, sql.ErrNoRows):
			return nil
		case err != nil:
			return err
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM devices WHERE id = ?", d.ID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE devices SET token_hash = ?, signed_out_at = NULL, last_seen_at = ?, "+
			"label = CASE WHEN ? != '' THEN ? ELSE label END, name = CASE WHEN name_reported = 1 OR ? = '' THEN name ELSE ? END "+
			"WHERE id = ?", th, a.Now().UnixMilli(), label, label, label, label, known); err != nil {
			return err
		}
		keep = known
		more, err := retireInstall(ctx, tx, d.UserID, installID, known)
		retired = append([]string{d.ID}, more...)
		return err
	})
	if err != nil || keep == "" {
		return d, err
	}
	o, err := a.Device(ctx, d.UserID, keep)
	if err != nil {
		return d, err
	}
	o.Retired = retired
	return o, nil
}

// WebKeep is how long an unused web page session stays valid (ADR-09).
const WebKeep = 30 * 24 * time.Hour

// Authenticate resolves a bearer token to its user and device; the device's LastSeenAt is the value before this call.
func (a *Auth) Authenticate(ctx context.Context, token string) (User, Device, error) {
	if token == "" {
		return User{}, Device{}, ErrBadCredentials
	}
	row := a.St.R.QueryRowContext(ctx, "SELECT u.id, u.name, u.is_admin, u.created_at, d.id, d.name, d.platform, d.app, d.app_version, "+
		"d.created_at, d.last_seen_at, d.label, d.install_id, d.model, d.other_install_id, d.name_reported, d.kind_reported, d.app_name, d.can_play "+
		"FROM devices d JOIN users u ON u.id = d.user_id WHERE d.token_hash = ?", hashToken(token))
	var u User
	var d Device
	if err := row.Scan(&u.ID, &u.Name, &u.IsAdmin, &u.CreatedAt, &d.ID, &d.Name, &d.Platform, &d.App, &d.AppVersion, &d.CreatedAt,
		&d.LastSeenAt, &d.Label, &d.InstallID, &d.Model, &d.OtherInstall, &d.NameReported, &d.KindReported, &d.AppName, &d.CanPlay); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return User{}, Device{}, ErrBadCredentials
		}
		return User{}, Device{}, err
	}
	now := a.Now().UnixMilli()
	if devkind.IsWeb(d.ID) && now-d.LastSeenAt > WebKeep.Milliseconds() { // whichever way the token comes in
		if err := a.Logout(ctx, d.ID); err != nil {
			return User{}, Device{}, err
		}
		return User{}, Device{}, ErrBadCredentials
	}
	// lastSeenAt to the minute is enough; the first use is always recorded, so lastSeenAt == createdAt means "never used"
	// for an issued token (the admin page's Devices).
	if now-d.LastSeenAt > 60_000 || (d.LastSeenAt == d.CreatedAt && now > d.LastSeenAt) {
		a.St.W.ExecContext(ctx, "UPDATE devices SET last_seen_at = ? WHERE id = ?", now, d.ID)
	}
	d.UserID = u.ID
	return u, d, nil
}

// Logout revokes the device's token; the device record stays (contract §3.1).
func (a *Auth) Logout(ctx context.Context, deviceID string) error {
	_, err := a.St.W.ExecContext(ctx, "UPDATE devices SET token_hash = NULL, signed_out_at = ? WHERE id = ?",
		a.Now().UnixMilli(), deviceID)
	return err
}

// User returns a user by id.
func (a *Auth) User(ctx context.Context, id string) (User, error) {
	return scanUser(a.St.R.QueryRowContext(ctx, "SELECT "+userCols+" FROM users WHERE id = ?", id))
}

// Users lists the users (there is one).
func (a *Auth) Users(ctx context.Context) ([]User, error) {
	rows, err := a.St.R.QueryContext(ctx, "SELECT "+userCols+" FROM users ORDER BY id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []User
	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

const deviceCols = "id, user_id, name, platform, app, app_version, created_at, last_seen_at, label, install_id, model, " +
	"other_install_id, name_reported, kind_reported, app_name, can_play"

func scanDevice(row interface{ Scan(...any) error }) (Device, error) {
	var d Device
	err := row.Scan(&d.ID, &d.UserID, &d.Name, &d.Platform, &d.App, &d.AppVersion, &d.CreatedAt, &d.LastSeenAt, &d.Label,
		&d.InstallID, &d.Model, &d.OtherInstall, &d.NameReported, &d.KindReported, &d.AppName, &d.CanPlay)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrNotFound
	}
	return d, err
}

// Device returns one of the user's devices.
func (a *Auth) Device(ctx context.Context, userID, id string) (Device, error) {
	return scanDevice(a.St.R.QueryRowContext(ctx, "SELECT "+deviceCols+" FROM devices WHERE id = ? AND user_id = ?", id, userID))
}

// Devices lists the user's devices.
func (a *Auth) Devices(ctx context.Context, userID string) ([]Device, error) {
	rows, err := a.St.R.QueryContext(ctx, "SELECT "+deviceCols+" FROM devices WHERE user_id = ? ORDER BY created_at, id", userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Device{}
	for rows.Next() {
		d, err := scanDevice(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// RenameDevice sets a device's display name.
// CleanDeviceName trims a device name, folds its white space and keeps at most 100 characters.
func CleanDeviceName(name string) string {
	name = strings.Join(strings.Fields(name), " ")
	if r := []rune(name); len(r) > 100 {
		name = strings.TrimSpace(string(r[:100]))
	}
	return name
}

// Report is what a device reports about itself on every request (Segno-Device header, contract §2.2).
type Report struct {
	InstallID, Name, Platform, Model, App, AppName, AppVersion, Kind string
	Player                                                           string // "1" or "0"; "" = not reported
}

// ReportChange records r for device d when it differs from what is stored, and says whether something the live view
// shows changed (name, platform, kind, app name, player). A different installId than the stored one is kept as OtherInstall (warned on
// the Devices page); the first one is kept.
func (a *Auth) ReportChange(ctx context.Context, d Device, r Report) (shown bool, otherInstall bool, err error) {
	r.Name = CleanDeviceName(r.Name)
	set := []string{}
	args := []any{}
	add := func(col string, v any) { set = append(set, col+" = ?"); args = append(args, v) }
	if r.Name != "" && (r.Name != d.Name || !d.NameReported) {
		add("name", r.Name)
		add("name_reported", 1)
		shown = shown || r.Name != d.Name
	}
	if r.Platform != "" && r.Platform != d.Platform {
		add("platform", r.Platform)
		shown = true
	}
	if r.Model != "" && r.Model != d.Model {
		add("model", r.Model)
	}
	// The kind: the latest report counts (a phone in the car reports car, then phone again).
	if k := devkind.Norm(r.Kind); k != "" && k != d.KindReported {
		add("kind_reported", k)
		shown = true
	}
	if r.Player != "" && (r.Player == "1") != d.CanPlay {
		add("can_play", r.Player == "1")
		shown = true
	}
	if r.App != "" && r.App != d.App {
		add("app", r.App)
	}
	if r.AppVersion != "" && r.AppVersion != d.AppVersion {
		add("app_version", r.AppVersion)
	}
	if r.AppName != "" && r.AppName != d.AppName {
		add("app_name", r.AppName)
		shown = true
	}
	if r.InstallID != "" {
		switch {
		case d.InstallID == "":
			add("install_id", r.InstallID)
		case r.InstallID != d.InstallID && r.InstallID != d.OtherInstall:
			add("other_install_id", r.InstallID)
			add("other_install_at", a.Now().UnixMilli())
			otherInstall = true
		}
	}
	if len(set) == 0 {
		return false, otherInstall, nil
	}
	args = append(args, d.ID)
	_, err = a.St.W.ExecContext(ctx, "UPDATE devices SET "+strings.Join(set, ", ")+" WHERE id = ?", args...)
	return shown, otherInstall, err
}

// DeviceOwner is the user a device belongs to.
func (a *Auth) DeviceOwner(ctx context.Context, id string) (string, error) {
	var u string
	err := a.St.R.QueryRowContext(ctx, "SELECT user_id FROM devices WHERE id = ?", id).Scan(&u)
	return u, err
}

// SetLabel sets the admin's label of any user's device (the web page's Devices page); a device that never reported a
// name shows it.
func (a *Auth) SetLabel(ctx context.Context, id, label string) error {
	label = CleanDeviceName(label)
	res, err := a.St.W.ExecContext(ctx, "UPDATE devices SET label = ?, name = CASE WHEN name_reported = 1 THEN name ELSE ? END "+
		"WHERE id = ?", label, label, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// IssuedDevice is a device in `segno token list` and the admin page's Devices: any user's, with the user's name and whether it holds a token.
type IssuedDevice struct {
	Device
	UserName  string
	UserAdmin bool
	Active    bool
}

// IssueToken creates a new device of the named user (empty: the first admin) and returns its token, without a password
// login: `segno token create`, for a client that has its server URL and token built in. The token is
// the same kind as a login's (256 bits, hashed, no expiry, sent as Authorization: Bearer): the device is listed on the
// Devices page and revoked there, by `segno token revoke`, logout or a password change. The device id is a random UUID; platform,
// app and version stay empty until the app's first request reports them in Segno-Device (§7.9.17).
func (a *Auth) IssueToken(ctx context.Context, userName, name string) (string, Device, error) {
	name = CleanDeviceName(name)
	if name == "" {
		return "", Device{}, errors.New("device name is empty")
	}
	q, arg := "SELECT id FROM users WHERE name = ?", any(userName)
	if userName == "" {
		q, arg = "SELECT id FROM users WHERE is_admin = 1 ORDER BY id = 'u_1' DESC, created_at LIMIT ?", 1
	}
	var userID string
	if err := a.St.R.QueryRowContext(ctx, q, arg).Scan(&userID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", Device{}, ErrNotFound
		}
		return "", Device{}, err
	}
	var b [16]byte
	rand.Read(b[:])
	b[6], b[8] = b[6]&0x0f|0x40, b[8]&0x3f|0x80
	h := hex.EncodeToString(b[:])
	id := h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
	token, th := newToken()
	now := a.Now().UnixMilli()
	// The name is the label until the device reports its own (Segno-Device).
	_, err := a.St.W.ExecContext(ctx, "INSERT INTO devices(id, user_id, name, label, token_hash, created_at, last_seen_at) "+
		"VALUES(?, ?, ?, ?, ?, ?, ?)", id, userID, name, name, th, now, now)
	if err != nil {
		return "", Device{}, err
	}
	d, err := a.Device(ctx, userID, id)
	return token, d, err
}

// AllDevices lists the devices of user ("" = every user's), web page sessions left out, last used first.
func (a *Auth) AllDevices(ctx context.Context, user string) ([]IssuedDevice, error) {
	rows, err := a.St.R.QueryContext(ctx, "SELECT d.id, d.user_id, d.name, d.platform, d.app, d.app_version, d.created_at, "+
		"d.last_seen_at, d.label, d.install_id, d.model, d.other_install_id, d.name_reported, d.kind_reported, d.app_name, d.can_play, u.name, u.is_admin, d.token_hash IS NOT NULL FROM devices d JOIN users u ON u.id = d.user_id "+
		"WHERE "+devkind.NotWebSQL("d.id")+" AND (? = '' OR d.user_id = ?) ORDER BY d.last_seen_at DESC, d.id", user, user)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []IssuedDevice
	for rows.Next() {
		var d IssuedDevice
		if err := rows.Scan(&d.ID, &d.UserID, &d.Name, &d.Platform, &d.App, &d.AppVersion, &d.CreatedAt, &d.LastSeenAt,
			&d.Label, &d.InstallID, &d.Model, &d.OtherInstall, &d.NameReported, &d.KindReported, &d.AppName, &d.CanPlay, &d.UserName, &d.UserAdmin, &d.Active); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// Device retention (BP-AUTH-10): a device unused for SignOutAfter is signed out; a signed-out device is deleted
// SignedOutKept after its sign-out. The web page's own device is left to its own rule (ADR-09).
const (
	SignOutAfter  = 365 * 24 * time.Hour
	SignedOutKept = 30 * 24 * time.Hour
)

// PruneDevices applies the device retention (the daily job) and returns how many devices it signed out and deleted.
func (a *Auth) PruneDevices(ctx context.Context) (signedOut, deleted int64, err error) {
	now := a.Now().UnixMilli()
	err = a.St.Write(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, "UPDATE devices SET token_hash = NULL, signed_out_at = ? WHERE token_hash IS NOT NULL "+
			"AND "+devkind.NotWebSQL("id")+" AND last_seen_at < ?", now, now-SignOutAfter.Milliseconds())
		if err != nil {
			return err
		}
		signedOut, _ = res.RowsAffected()
		res, err = tx.ExecContext(ctx, "DELETE FROM devices WHERE token_hash IS NULL AND "+devkind.NotWebSQL("id")+" AND signed_out_at < ?",
			now-SignedOutKept.Milliseconds())
		if err != nil {
			return err
		}
		deleted, _ = res.RowsAffected()
		return nil
	})
	return signedOut, deleted, err
}

// RevokeDevice removes any user's device and with it its token (`segno token revoke`, the admin page).
func (a *Auth) RevokeDevice(ctx context.Context, id string) error {
	res, err := a.St.W.ExecContext(ctx, "DELETE FROM devices WHERE id = ?", id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}
