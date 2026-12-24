package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"strconv"
)

// Tx is a write transaction that hands out change-feed sequence numbers (ADR-05): every row written gets its own
// number from the one global counter, so a feed cursor is a plain number. MarkContent bumps the generation at commit.
type Tx struct {
	*sql.Tx
	seq     int64
	start   int64
	content bool
}

// NextSeq returns a new change sequence number.
func (t *Tx) NextSeq() int64 {
	t.seq++
	return t.seq
}

// MarkContent records that this transaction changes content the user sees, so generation moves (BP-SCAN-03).
func (t *Tx) MarkContent() { t.content = true }

// WriteSeq runs fn in a write transaction with sequence numbers and commits if fn returns nil.
// After a commit that handed out sequence numbers it calls OnCommit (push: library.changed).
func (s *Store) WriteSeq(ctx context.Context, fn func(*Tx) error) error {
	moved := false
	err := s.Write(ctx, func(sqlTx *sql.Tx) error {
		var err error
		moved, err = WithSeq(sqlTx, fn)
		return err
	})
	if err == nil && moved && s.OnCommit != nil {
		s.OnCommit()
	}
	return err
}

// WithSeq runs fn with sequence numbers inside sqlTx, a write transaction opened by Write (a caller that needs the
// feed's numbers inside a larger write, BP-CONN-28's resume log in the daily prune). moved: numbers were handed out;
// calling OnCommit after the commit is the caller's.
func WithSeq(sqlTx *sql.Tx, fn func(*Tx) error) (moved bool, err error) {
	t := &Tx{Tx: sqlTx}
	if t.seq, err = metaInt(sqlTx, "seq"); err != nil {
		return false, err
	}
	t.start = t.seq
	if err := fn(t); err != nil {
		return false, err
	}
	if t.seq != t.start {
		if err := setMeta(sqlTx, "seq", strconv.FormatInt(t.seq, 10)); err != nil {
			return false, err
		}
	}
	if t.content {
		if _, err := sqlTx.Exec("UPDATE meta SET value = CAST(value AS INTEGER) + 1 WHERE key = 'generation'"); err != nil {
			return false, err
		}
	}
	return t.seq != t.start, nil
}

type queryer interface {
	QueryRow(query string, args ...any) *sql.Row
}

func metaInt(q queryer, key string) (int64, error) {
	var v string
	if err := q.QueryRow("SELECT value FROM meta WHERE key = ?", key).Scan(&v); err != nil {
		return 0, err
	}
	return strconv.ParseInt(v, 10, 64)
}

func setMeta(tx *sql.Tx, key, value string) error {
	_, err := tx.Exec("INSERT INTO meta(key, value) VALUES(?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value",
		key, value)
	return err
}

// FeedState is what the change feed needs from meta in one consistent read.
type FeedState struct {
	Head, Generation, PrunedThrough int64
	Epoch                           string
}

// ReadFeedState reads the feed counters with q (a *sql.Tx for a consistent snapshot, or the read pool).
func ReadFeedState(q interface {
	Query(query string, args ...any) (*sql.Rows, error)
}) (FeedState, error) {
	rows, err := q.Query("SELECT key, value FROM meta WHERE key IN ('seq', 'generation', 'pruned_through_seq', 'feed_epoch')")
	if err != nil {
		return FeedState{}, err
	}
	defer rows.Close()
	var f FeedState
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return f, err
		}
		n, _ := strconv.ParseInt(v, 10, 64)
		switch k {
		case "seq":
			f.Head = n
		case "generation":
			f.Generation = n
		case "pruned_through_seq":
			f.PrunedThrough = n
		case "feed_epoch":
			f.Epoch = v
		}
	}
	return f, rows.Err()
}

// SetPrunedThrough raises pruned_through_seq to seq (never lowers it).
func SetPrunedThrough(tx *sql.Tx, seq int64) error {
	_, err := tx.Exec("UPDATE meta SET value = CAST(max(CAST(value AS INTEGER), ?) AS TEXT) WHERE key = 'pruned_through_seq'", seq)
	return err
}

// NewEpoch returns a fresh random feed epoch.
func NewEpoch() string {
	var b [8]byte
	rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// Meta reads a meta value ("" when unset).
func (s *Store) Meta(ctx context.Context, key string) (string, error) {
	var v string
	err := s.R.QueryRowContext(ctx, "SELECT value FROM meta WHERE key = ?", key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return v, err
}

// SetMeta writes a meta value.
func (s *Store) SetMeta(ctx context.Context, key, value string) error {
	_, err := s.W.ExecContext(ctx, "INSERT INTO meta(key, value) VALUES(?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value",
		key, value)
	return err
}
