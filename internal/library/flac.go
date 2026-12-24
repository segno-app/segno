package library

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
)

// StreamInfo is the part of a FLAC STREAMINFO block the server needs: the exact sample count for gapless (ADR-04).
type StreamInfo struct {
	SampleRate    int
	Channels      int
	BitsPerSample int
	TotalSamples  int64 // per channel; 0 = unknown
}

// ReadStreamInfo reads the STREAMINFO block at the start of a FLAC file.
func ReadStreamInfo(path string) (StreamInfo, error) {
	f, err := os.Open(path)
	if err != nil {
		return StreamInfo{}, err
	}
	defer f.Close()
	var hdr [4 + 4 + 34]byte // "fLaC", block header, STREAMINFO body
	if _, err := io.ReadFull(f, hdr[:]); err != nil {
		return StreamInfo{}, fmt.Errorf("%s: %w", path, err)
	}
	if string(hdr[:3]) == "ID3" {
		// Some taggers put an ID3v2 tag before "fLaC": 10-byte header, syncsafe size in bytes 6..9, optional footer.
		size := int64(hdr[6])<<21 | int64(hdr[7])<<14 | int64(hdr[8])<<7 | int64(hdr[9])
		if hdr[5]&0x10 != 0 {
			size += 10
		}
		if _, err := f.Seek(10+size, io.SeekStart); err != nil {
			return StreamInfo{}, err
		}
		if _, err := io.ReadFull(f, hdr[:]); err != nil {
			return StreamInfo{}, fmt.Errorf("%s: %w", path, err)
		}
	}
	if string(hdr[:4]) != "fLaC" {
		return StreamInfo{}, errors.New("not a FLAC file")
	}
	if hdr[4]&0x7f != 0 {
		return StreamInfo{}, errors.New("first metadata block is not STREAMINFO")
	}
	b := hdr[8:]
	// Bytes 10..17: 20 bits sample rate, 3 bits channels-1, 5 bits bps-1, 36 bits total samples.
	v := binary.BigEndian.Uint64(b[10:18])
	return StreamInfo{
		SampleRate:    int(v >> 44),
		Channels:      int(v>>41&0x7) + 1,
		BitsPerSample: int(v>>36&0x1f) + 1,
		TotalSamples:  int64(v & (1<<36 - 1)),
	}, nil
}
