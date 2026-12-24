package media

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"time"
)

// "Find artwork" on the album and artist pages: every provider of the kind, main and fallback, is
// asked in the background; each answer is kept as a candidate under artwork/candidates/<kind>-<id>/ with a manifest,
// the page shows them with source, size and score, and the one the admin picks is stored like an upload (it wins and no
// automatic lookup replaces it). Candidates are removed after a pick, a cancel, or a day.

// FoundCandidate is one provider's answer in a search.
type FoundCandidate struct {
	Provider    string  `json:"provider"`
	Fallback    bool    `json:"fallback"`
	Status      string  `json:"status"` // found, placeholder, none, error
	Error       string  `json:"error,omitempty"`
	File        string  `json:"file,omitempty"`
	Width       int     `json:"width,omitempty"`
	Height      int     `json:"height,omitempty"`
	Eff         float64 `json:"eff,omitempty"`
	Halftone    float64 `json:"halftone,omitempty"`
	Border      string  `json:"border,omitempty"` // sides with a scan border (BP-COV-06)
	Score       float64 `json:"score,omitempty"`
	Recommended bool    `json:"recommended,omitempty"`
}

// Search is a running or finished search.
type Search struct {
	Kind       string           `json:"kind"`
	ID         string           `json:"id"`
	Started    time.Time        `json:"started"`
	Done       bool             `json:"done"`
	Total      int              `json:"total"`
	Candidates []FoundCandidate `json:"candidates"`
}

var searchID = regexp.MustCompile(`^(album|artist)$`)

// SearchDir is where a search keeps its candidates.
func (w *Artwork) SearchDir(kind, id string) (string, error) {
	if !searchID.MatchString(kind) || id == "" || filepath.Base(id) != id || id[0] == '.' {
		return "", errors.New("bad artwork search")
	}
	return filepath.Join(w.DataDir, "artwork", "candidates", kind+"-"+id), nil
}

// Find starts a search (a running one for the same item is replaced).
func (w *Artwork) Find(ctx context.Context, kind, id string) error {
	dir, err := w.SearchDir(kind, id)
	if err != nil {
		return err
	}
	var req ArtRequest
	if kind == "album" {
		var ok bool
		if req, ok, err = w.albumRequest(ctx, id); err == nil && !ok {
			err = errors.New("the album's folder is missing")
		}
	} else {
		req, err = w.artistRequest(ctx, id)
	}
	if err != nil {
		return err
	}
	list := w.Providers.of(kind)
	if len(list) == 0 {
		return errors.New("no " + kind + " artwork provider is configured")
	}
	w.EndSearch(kind, id) // a running search for the same item stops
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return err
	}
	s := &Search{Kind: kind, ID: id, Started: w.Now(), Total: len(list)}
	w.saveSearch(dir, s)
	bg, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Duration(len(list)+1)*ProviderTimeout)
	w.mu.Lock()
	if w.searches == nil {
		w.searches = map[string]context.CancelFunc{}
	}
	w.searches[dir] = cancel
	w.mu.Unlock()
	go func() {
		defer cancel()
		for _, pr := range list {
			if bg.Err() != nil {
				return // cancelled: picked, cancelled or replaced
			}
			fc := FoundCandidate{Provider: pr.Name, Fallback: pr.Fallback}
			c, err := w.run(bg, pr, req, 0)
			if bg.Err() == nil {
				w.noteProvider(kind, pr.Name, err) // a search also answers for the provider's health
			}
			switch {
			case err != nil:
				fc.Status, fc.Error = "error", err.Error()
			case c == nil:
				fc.Status = "none"
			default:
				fc.Status, fc.Width, fc.Height = "found", c.cover.Width, c.cover.Height
				fc.File = fmt.Sprintf("%d.%s", len(s.Candidates), c.cover.Ext)
				if err := os.WriteFile(filepath.Join(dir, fc.File), c.data, 0o640); err != nil {
					fc.Status, fc.Error, fc.File = "error", err.Error(), ""
					break
				}
				fc.Score = ArtQuality{W: c.cover.Width, H: c.cover.Height}.Score()
				big := c.cover.Width*c.cover.Height > 40_000_000 || max(c.cover.Width, c.cover.Height) > 3*min(c.cover.Width, c.cover.Height)
				if w.Magick != "" && !big {
					if q, err := w.assess(bg, c.data); err == nil {
						if kind != "artist" {
							q.Placeholder = false // calibrated for artist images only
						} else {
							q.Border = "" // calibrated for album covers only (BP-COV-06)
						}
						fc.Eff, fc.Halftone, fc.Border, fc.Score = q.Eff, q.Halftone, q.Border, q.Score()
						if q.Placeholder {
							fc.Status = "placeholder"
						}
					}
				}
			}
			if bg.Err() != nil {
				return
			}
			s.Candidates = append(s.Candidates, fc)
			w.saveSearch(dir, s)
		}
		// The one the automatic pipeline would take: the best main, else the best fallback.
		best := -1
		for _, fallback := range []bool{false, true} {
			for i, fc := range s.Candidates {
				if fc.Status == "found" && fc.Fallback == fallback && (best < 0 || better(fc, s.Candidates[best])) {
					best = i
				}
			}
			if best >= 0 {
				break
			}
		}
		if best >= 0 {
			s.Candidates[best].Recommended = true
		}
		s.Done = true
		w.saveSearch(dir, s)
	}()
	return nil
}

func (w *Artwork) saveSearch(dir string, s *Search) {
	b, _ := json.Marshal(s)
	tmp := filepath.Join(dir, "search.json.part")
	if os.WriteFile(tmp, b, 0o640) == nil {
		os.Rename(tmp, filepath.Join(dir, "search.json"))
	}
}

// LoadSearch reads a search; nil without one. Candidates are sorted best first once it is done.
func (w *Artwork) LoadSearch(kind, id string) (*Search, error) {
	dir, err := w.SearchDir(kind, id)
	if err != nil {
		return nil, err
	}
	b, err := os.ReadFile(filepath.Join(dir, "search.json"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var s Search
	if err := json.Unmarshal(b, &s); err != nil {
		return nil, err
	}
	sort.SliceStable(s.Candidates, func(i, j int) bool {
		a, b := s.Candidates[i], s.Candidates[j]
		if (a.Status == "found") != (b.Status == "found") {
			return a.Status == "found"
		}
		return a.Score > b.Score
	})
	return &s, nil
}

// CandidatePath is a candidate's file (for the page to show it).
func (w *Artwork) CandidatePath(kind, id, file string) (string, error) {
	dir, err := w.SearchDir(kind, id)
	if err != nil || file == "" || filepath.Base(file) != file || file[0] == '.' || file == "search.json" {
		return "", errors.New("no such candidate")
	}
	return filepath.Join(dir, file), nil
}

// Pick stores a candidate as the item's upload (it wins, no lookup replaces it) and ends the search.
func (w *Artwork) Pick(ctx context.Context, kind, id, file string) error {
	p, err := w.CandidatePath(kind, id, file)
	if err != nil {
		return err
	}
	data, err := os.ReadFile(p)
	if err != nil {
		return errors.New("no such candidate")
	}
	if err := w.SetUpload(ctx, kind, id, data); err != nil {
		return err
	}
	return w.EndSearch(kind, id)
}

// EndSearch stops a search and removes its candidates.
func (w *Artwork) EndSearch(kind, id string) error {
	dir, err := w.SearchDir(kind, id)
	if err != nil {
		return err
	}
	w.mu.Lock()
	if cancel := w.searches[dir]; cancel != nil {
		cancel()
		delete(w.searches, dir)
	}
	w.mu.Unlock()
	return os.RemoveAll(dir)
}

// PruneSearches removes every search (at start: a search does not survive a restart).
func (w *Artwork) PruneSearches() {
	os.RemoveAll(filepath.Join(w.DataDir, "artwork", "candidates"))
}

// better is the pipeline's rule (ask): the higher score, on a tie the larger short edge.
func better(a, b FoundCandidate) bool {
	if a.Score != b.Score {
		return a.Score > b.Score
	}
	return min(a.Width, a.Height) > min(b.Width, b.Height)
}
