package media

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"

	"segno/internal/library"
	"segno/internal/store"
)

// Stored artwork quality: every served image gets its ArtQuality score and parts in covers, for the
// "Low quality" artwork view. A provider's image is stored with the measurement made while choosing it; everything
// else (uploads, images without a score) is scored by the artwork worker when it has nothing else to do.

// ScoreVersion is covers.score_for of a measured score; a changed scoring bumps it and everything is scored again.
// Without ImageMagick only the nominal score (size and aspect) is stored, as ScoreVersion+"n", and measured once
// ImageMagick is there.
const ScoreVersion = "1"

// HalftoneScan is the halftone value from which an image counts as a printed scan (the Score factor 0.65).
const HalftoneScan = 3.2

// BorderFactor is the Score factor for a scan border (BP-COV-06; both factors apply to
// a bordered print scan): a clean candidate of the same album wins (Devin Townsend "Physicist": iTunes 1500 px with a
// border 300 → 180, below tracker 736 px 238, where 0.8 would give 240; Steve Vai "Alien Love Secrets": local 208 with
// slivers → 125, below tracker 182). It counts only where candidates are ranked (no rescan); stored scores leave
// it out.
const BorderFactor = 0.6

// ScoreCap is the effective short edge (px) above which a larger image scores no higher.
const ScoreCap = 2000

func (w *Artwork) scoreFor() string {
	if w.Magick == "" {
		return ScoreVersion + "n"
	}
	return ScoreVersion
}

// storeQuality writes an image's score and parts; measured = q came from ImageMagick (else only the size counts).
func storeQuality(tx *store.Tx, id string, q ArtQuality, measured bool, version string) error {
	q.Border = "" // the border factor only ranks candidates (BP-COV-06): stored scores stay comparable
	var eff, jq, ht any
	if measured {
		eff, ht = q.Eff, q.Halftone
		if q.JPEGQ > 0 {
			jq = q.JPEGQ
		}
	}
	_, err := tx.Exec("UPDATE covers SET score = ?, eff = ?, jpeg_q = ?, halftone = ?, score_for = ? WHERE id = ?",
		q.Score(), eff, jq, ht, version, id)
	return err
}

// servedUnscored is one cover shown by an album or artist without a score of the current version (newest first).
const servedUnscored = "SELECT c.id, c.ext, c.width, c.height FROM covers c WHERE (c.score_for IS NULL OR c.score_for != ?1) AND (" +
	"EXISTS (SELECT 1 FROM albums a WHERE " + library.AlbumCover + " = c.id AND a.removed_at IS NULL) OR " +
	"EXISTS (SELECT 1 FROM artists ar WHERE " + library.ArtistCover + " = c.id AND ar.removed_at IS NULL)) " +
	"ORDER BY c.created_at DESC, c.id LIMIT 1"

// ScoreOnce scores one served image that has no score yet and reports whether it found one. An image that cannot be
// measured keeps its nominal score (size and aspect), so it is not tried again.
func (w *Artwork) ScoreOnce(ctx context.Context) (bool, error) {
	ver := w.scoreFor()
	var id, ext string
	var wd, ht int
	err := w.St.R.QueryRowContext(ctx, servedUnscored, ver).Scan(&id, &ext, &wd, &ht)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	q, measured := ArtQuality{W: wd, H: ht}, false
	big := wd*ht > 40_000_000 || max(wd, ht) > 3*min(wd, ht) // as for candidates: not measured
	if w.Magick != "" && !big {
		data, err := os.ReadFile(library.CoverPath(w.DataDir, id, ext))
		if err == nil {
			var m ArtQuality
			if m, err = w.assess(ctx, data); err == nil {
				m.Placeholder = false // stored images were chosen already; the test is for candidates
				q, measured = m, true
			}
		}
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		if err != nil && w.Log != nil {
			w.Log.Warn("artwork score", "cover", id, "err", err)
		}
	}
	return true, w.St.WriteSeq(ctx, func(tx *store.Tx) error { return storeQuality(tx, id, q, measured, ver) })
}

// QualityReasons are the reason tags of a stored image, shown with its score on the album and artist pages.
func QualityReasons(w, h int, eff sql.NullFloat64, jpegQ sql.NullInt64, halftone sql.NullFloat64) []string {
	if w <= 0 || h <= 0 {
		return nil
	}
	short, long := min(w, h), max(w, h)
	var out []string
	if short < 500 {
		out = append(out, "small")
	}
	if float64(long-short)/float64(long) > 0.02 {
		out = append(out, "not square")
	}
	if eff.Valid && eff.Float64 < 0.75*float64(min(short, ScoreCap)) {
		out = append(out, fmt.Sprintf("upscaled (≈%d px)", int(eff.Float64)))
	}
	if halftone.Valid && halftone.Float64 >= HalftoneScan {
		out = append(out, "scan")
	}
	if jpegQ.Valid && jpegQ.Int64 > 0 && jpegQ.Int64 < 80 {
		out = append(out, fmt.Sprintf("JPEG q%d", jpegQ.Int64))
	}
	return out
}
