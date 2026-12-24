package catalog

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"
)

// Album.audioFormat (BP-OBJ-01, for the apps' info popover): "FLAC 16/44.1", "FLAC 24/96", "MP3 320",
// from the file facts the scan stored (codec, bit depth, sample rate, size and duration). A mixed album shows the most
// common format, by song count, with ", mixed".

// fileFormat is one song's file facts.
type fileFormat struct {
	codec, suffix         string
	bitDepth, sampleRate  int
	sizeBytes, durationMs int64
}

var lossless = map[string]bool{"flac": true, "alac": true, "pcm": true, "wavpack": true, "ape": true}

// codecNames are the display names of the contract's codec names; pcm takes its container's (WAV, AIFF).
var codecNames = map[string]string{"flac": "FLAC", "alac": "ALAC", "wavpack": "WavPack", "ape": "APE", "mp3": "MP3",
	"aac": "AAC", "opus": "Opus", "vorbis": "Vorbis"}

// cbrRates are the usual constant bitrates (kbit/s); a lossy album from 1 % below to 8 % above one is labelled with
// it, since the stored bitrate is file size over duration: tags and embedded pictures only add bytes.
var cbrRates = []int{320, 256, 224, 192, 160, 128, 96, 64}

// key is the format a song counts towards: lossless by its display name, depth and rate; lossy by name alone
// (bitrates vary per file with VBR, so the label takes the album's mean). By name, so .aif and .aiff are one format
// (BP-OBJ-01).
func (f fileFormat) key() string {
	if lossless[f.codec] {
		return f.name() + "/" + strconv.Itoa(f.bitDepth) + "/" + strconv.Itoa(f.sampleRate)
	}
	return f.name()
}

func (f fileFormat) name() string {
	if n := codecNames[f.codec]; n != "" {
		return n
	}
	if f.suffix == "aif" {
		return "AIFF"
	}
	if f.codec == "pcm" && f.suffix != "" {
		return strings.ToUpper(f.suffix)
	}
	return strings.ToUpper(f.codec)
}

// kHz is 44100 → "44.1", 96000 → "96".
func kHz(rate int) string {
	return strconv.FormatFloat(float64(rate)/1000, 'f', -1, 64)
}

// audioFormat is the label of an album's live songs ("" for none).
func audioFormat(files []fileFormat) string {
	if len(files) == 0 {
		return ""
	}
	groups := map[string][]fileFormat{}
	for _, f := range files {
		if f.name() != "" { // a file without a codec does not count
			groups[f.key()] = append(groups[f.key()], f)
		}
	}
	if len(groups) == 0 {
		return ""
	}
	keys := make([]string, 0, len(groups))
	for k := range groups {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { // most songs first, then the key (stable output)
		if len(groups[keys[i]]) != len(groups[keys[j]]) {
			return len(groups[keys[i]]) > len(groups[keys[j]])
		}
		return keys[i] < keys[j]
	})
	g := groups[keys[0]]
	f := g[0]
	label := f.name()
	switch {
	case lossless[f.codec] && f.bitDepth > 0 && f.sampleRate > 0:
		label += " " + strconv.Itoa(f.bitDepth) + "/" + kHz(f.sampleRate)
	case lossless[f.codec] && f.sampleRate > 0:
		label += " " + kHz(f.sampleRate) + " kHz"
	case !lossless[f.codec]:
		var size, ms int64
		for _, x := range g {
			size, ms = size+x.sizeBytes, ms+x.durationMs
		}
		if ms > 0 {
			kbps := int((size*8 + ms/2) / ms) // bytes·8/ms = kbit/s, rounded
			for _, r := range cbrRates {
				if kbps >= r*99/100 && kbps <= r*108/100 { // a duration rounded up a little gives 319
					kbps = r
					break
				}
			}
			label += " " + strconv.Itoa(kbps)
		}
	}
	if len(keys) > 1 {
		label += ", mixed"
	}
	return label
}

// audioFormats loads the label of each album in ids (live songs only; hidden songs are removed).
func audioFormats(ctx context.Context, db q, ids []string) (map[string]string, error) {
	rows, err := db.QueryContext(ctx, "SELECT album_id, coalesce(json_extract(doc, '$.file.codec'), ''), "+
		"coalesce(json_extract(doc, '$.file.suffix'), ''), coalesce(json_extract(doc, '$.file.bitDepth'), 0), "+
		"coalesce(json_extract(doc, '$.file.sampleRate'), 0), size_bytes, duration_ms FROM songs "+
		"WHERE removed_at IS NULL AND album_id IN (SELECT value FROM json_each(?))", idsJSON(ids))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	byAlbum := map[string][]fileFormat{}
	for rows.Next() {
		var a string
		var f fileFormat
		if err := rows.Scan(&a, &f.codec, &f.suffix, &f.bitDepth, &f.sampleRate, &f.sizeBytes, &f.durationMs); err != nil {
			return nil, fmt.Errorf("audio formats: %w", err)
		}
		byAlbum[a] = append(byAlbum[a], f)
	}
	out := make(map[string]string, len(byAlbum))
	for a, fs := range byAlbum {
		out[a] = audioFormat(fs)
	}
	return out, rows.Err()
}
