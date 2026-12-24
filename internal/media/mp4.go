package media

import (
	"encoding/binary"
	"errors"
	"io"
	"math"
	"os"
	"strconv"
	"strings"
)

// MP4Samples returns the gapless length of an MP4/M4A audio file in samples at rate, or 0 when the file does not say.
//
// ffmpeg (7.1) trims an AAC file's encoder delay at the start (edit list media_time, or iTunSMPB) but not the padding at
// the end, so an AAC song decodes up to 1024 samples too long and the Opus output is 4–11 ms longer than the source.
// With this length OpusArgs' atrim cuts the end where the encoder's padding starts. Sources, in order:
//   - iTunSMPB (iTunes, fdkaac, …): the third number is the original length in samples;
//   - the sound track's edit list: one edit with media_time ≥ 0, its duration in the movie timescale (ffmpeg's muxer
//     writes milliseconds, so this can be up to half a millisecond off).
//
// A result that does not fit the track's own duration (mdhd, which includes delay and padding) is dropped.
func MP4Samples(path string, rate int) (int64, error) {
	if rate <= 0 {
		return 0, errors.New("no sample rate")
	}
	f, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return 0, err
	}
	moov, err := findTopBox(f, fi.Size(), "moov")
	if err != nil {
		return 0, err
	}
	m := parseMoov(moov)
	if m.trackSeconds <= 0 {
		return 0, errors.New("no sound track")
	}
	var n int64
	switch {
	case m.smpbLength > 0:
		n = m.smpbLength
	case m.movieScale > 0 && m.editDuration > 0:
		n = int64(math.Round(float64(m.editDuration) * float64(rate) / float64(m.movieScale)))
	default:
		return 0, nil
	}
	if s := float64(n) / float64(rate); s > m.trackSeconds+0.001 || s < m.trackSeconds-0.5 {
		return 0, nil // HE-AAC rate mismatch or a broken edit: keep the old behaviour (no end trim)
	}
	return n, nil
}

// findTopBox reads the payload of the first top-level box of type typ (moov is a few hundred KiB at most).
func findTopBox(r io.ReaderAt, size int64, typ string) ([]byte, error) {
	var h [16]byte
	for off := int64(0); off+8 <= size; {
		if _, err := r.ReadAt(h[:8], off); err != nil {
			return nil, err
		}
		bs, hl := int64(binary.BigEndian.Uint32(h[:4])), int64(8)
		switch bs {
		case 0:
			bs = size - off
		case 1:
			if _, err := r.ReadAt(h[8:16], off+8); err != nil {
				return nil, err
			}
			bs, hl = int64(binary.BigEndian.Uint64(h[8:16])), 16
		}
		if bs < hl || off+bs > size {
			return nil, errors.New("bad MP4 box")
		}
		if string(h[4:8]) == typ {
			if bs-hl > 64<<20 {
				return nil, errors.New("MP4 box too large")
			}
			b := make([]byte, bs-hl)
			_, err := r.ReadAt(b, off+hl)
			return b, err
		}
		off += bs
	}
	return nil, errors.New("no " + typ + " box")
}

// boxes calls fn for each child box in b.
func boxes(b []byte, fn func(typ string, payload []byte)) {
	for len(b) >= 8 {
		bs, hl := uint64(binary.BigEndian.Uint32(b[:4])), uint64(8)
		if bs == 1 && len(b) >= 16 {
			bs, hl = binary.BigEndian.Uint64(b[8:16]), 16
		} else if bs == 0 {
			bs = uint64(len(b))
		}
		if bs < hl || bs > uint64(len(b)) {
			return
		}
		fn(string(b[4:8]), b[hl:bs])
		b = b[bs:]
	}
}

func child(b []byte, typ string) []byte {
	var out []byte
	boxes(b, func(t string, p []byte) {
		if out == nil && t == typ {
			out = p
		}
	})
	return out
}

type moovInfo struct {
	movieScale   uint32
	editDuration uint64 // movie timescale; 0 = no single usable edit
	trackSeconds float64
	smpbLength   int64
}

func parseMoov(moov []byte) moovInfo {
	var m moovInfo
	m.movieScale, _ = timescaleDuration(child(moov, "mvhd"))
	boxes(moov, func(t string, trak []byte) {
		if t != "trak" || m.trackSeconds > 0 {
			return
		}
		mdia := child(trak, "mdia")
		if hdlr := child(mdia, "hdlr"); len(hdlr) < 12 || string(hdlr[8:12]) != "soun" {
			return
		}
		scale, dur := timescaleDuration(child(mdia, "mdhd"))
		if scale == 0 {
			return
		}
		m.trackSeconds = float64(dur) / float64(scale)
		m.editDuration = singleEdit(child(child(trak, "edts"), "elst"))
	})
	m.smpbLength = itunSMPB(child(child(moov, "udta"), "meta"))
	return m
}

// timescaleDuration reads the timescale and duration of an mvhd or mdhd payload.
func timescaleDuration(b []byte) (uint32, uint64) {
	if len(b) >= 20 && b[0] == 0 {
		return binary.BigEndian.Uint32(b[12:16]), uint64(binary.BigEndian.Uint32(b[16:20]))
	}
	if len(b) >= 32 && b[0] == 1 {
		return binary.BigEndian.Uint32(b[20:24]), binary.BigEndian.Uint64(b[24:32])
	}
	return 0, 0
}

// singleEdit returns the duration of the only edit with media_time ≥ 0 (empty edits are skipped), else 0.
func singleEdit(b []byte) uint64 {
	if len(b) < 8 {
		return 0
	}
	v, n := b[0], int(binary.BigEndian.Uint32(b[4:8]))
	b = b[8:]
	size := 12
	if v == 1 {
		size = 20
	}
	var dur uint64
	found := 0
	for i := 0; i < n && len(b) >= size; i, b = i+1, b[size:] {
		var d uint64
		var mt int64
		if v == 1 {
			d, mt = binary.BigEndian.Uint64(b[:8]), int64(binary.BigEndian.Uint64(b[8:16]))
		} else {
			d, mt = uint64(binary.BigEndian.Uint32(b[:4])), int64(int32(binary.BigEndian.Uint32(b[4:8])))
		}
		if mt >= 0 {
			dur = d
			found++
		}
	}
	if found != 1 {
		return 0
	}
	return dur
}

// itunSMPB returns the original length from the iTunSMPB freeform tag in a udta/meta payload, else 0.
func itunSMPB(meta []byte) int64 {
	if len(meta) < 4 {
		return 0
	}
	// meta is a full box in ISO files (4 bytes version/flags before the children), a plain one in QuickTime files.
	if len(meta) >= 12 && string(meta[4:8]) != "hdlr" && string(meta[8:12]) == "hdlr" {
		meta = meta[4:]
	}
	var n int64
	boxes(child(meta, "ilst"), func(t string, p []byte) {
		if t != "----" || n > 0 {
			return
		}
		var name, data string
		boxes(p, func(t string, q []byte) {
			switch {
			case t == "name" && len(q) >= 4:
				name = string(q[4:])
			case t == "data" && len(q) >= 8:
				data = string(q[8:])
			}
		})
		if name != "iTunSMPB" {
			return
		}
		if fs := strings.Fields(data); len(fs) >= 4 {
			if v, err := strconv.ParseInt(fs[3], 16, 64); err == nil && v > 0 {
				n = v
			}
		}
	})
	return n
}
