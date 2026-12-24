package media

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

// OpusJob describes one transcode of an original to Ogg Opus (BP-TX-01).
type OpusJob struct {
	Input                string
	SampleRate           int   // of the original
	Channels             int   // of the original
	Samples              int64 // per channel, of the original (FLAC STREAMINFO); 0 = unknown, no exact length forced
	Bitrate              int   // bits per second
	OffsetMs             int64 // start position (contract §6.1 offsetMs); 0 = from the start
	Title, Artist, Album string
}

// OpusSamples is the exact Opus length for gapless playback (ADR-07): ceil(samples × 48000 / rate).
func OpusSamples(samples int64, rate int) int64 {
	return (samples*48000 + int64(rate) - 1) / int64(rate)
}

// OpusArgs returns the ffmpeg arguments for the job, writing Ogg Opus to out ("-" or "pipe:1" for stdout).
// apad + atrim force the exact sample count after resampling to 48 kHz, so the encoder's end trim (the final granule
// position) lands on ceil(n × 48000 / rate) and gapless albums line up sample-exact (ADR-07).
func OpusArgs(j OpusJob, out string) []string {
	filter := "aresample=48000"
	if j.Samples > 0 {
		end := OpusSamples(j.Samples, j.SampleRate) - j.OffsetMs*48
		filter += fmt.Sprintf(",apad,atrim=end_sample=%d", max(end, 1))
	}
	args := []string{"-nostdin", "-v", "error", "-y"}
	if j.OffsetMs > 0 {
		args = append(args, "-ss", fmt.Sprintf("%d.%03d", j.OffsetMs/1000, j.OffsetMs%1000))
	}
	args = append(args, "-i", j.Input,
		"-map", "0:a:0", "-map_metadata", "-1",
		"-metadata", "title="+j.Title, "-metadata", "artist="+j.Artist, "-metadata", "album="+j.Album,
		"-af", filter)
	if j.Channels > 2 {
		args = append(args, "-ac", "2")
	}
	return append(args,
		"-c:a", "libopus", "-b:a", fmt.Sprint(j.Bitrate), "-vbr", "on", "-application", "audio",
		// -flush_packets 1: ffmpeg otherwise buffers 256 KiB (about 15 s of audio) before its first write, which a
		// client tailing the .part file waited for (310-410 ms to the first byte). The bytes are
		// the same either way.
		"-compression_level", "10", "-bitexact", "-flush_packets", "1", "-f", "ogg", out)
}

// OggOpusLength reads an Ogg Opus stream and returns the playable sample count at 48 kHz: the last page's granule
// position minus the pre-skip from OpusHead (RFC 7845 §4). This is what a player's demuxer uses for the end trim.
func OggOpusLength(r io.Reader) (int64, error) {
	var preSkip int64 = -1
	var last int64 = -1
	var hdr [27]byte
	for {
		if _, err := io.ReadFull(r, hdr[:]); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return 0, err
		}
		if string(hdr[:4]) != "OggS" {
			return 0, errors.New("not an Ogg page")
		}
		granule := int64(binary.LittleEndian.Uint64(hdr[6:14]))
		segs := make([]byte, hdr[26])
		if _, err := io.ReadFull(r, segs); err != nil {
			return 0, err
		}
		n := 0
		for _, s := range segs {
			n += int(s)
		}
		body := make([]byte, n)
		if _, err := io.ReadFull(r, body); err != nil {
			return 0, err
		}
		if preSkip < 0 && len(body) >= 19 && string(body[:8]) == "OpusHead" {
			preSkip = int64(binary.LittleEndian.Uint16(body[10:12]))
		}
		if granule != -1 {
			last = granule
		}
	}
	if preSkip < 0 || last < 0 {
		return 0, errors.New("no OpusHead or no granule position")
	}
	return last - preSkip, nil
}
