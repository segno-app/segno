package catalog

import "testing"

// BP-OBJ-01: the album's audio format label.
func TestAudioFormat(t *testing.T) {
	flac := func(depth, rate int) fileFormat { return fileFormat{"flac", "flac", depth, rate, 30_000_000, 240_000} }
	mp3 := func(kbps int64) fileFormat {
		return fileFormat{"mp3", "mp3", 0, 44100, kbps * 240_000 / 8, 240_000} // bytes = kbit/s × ms / 8
	}
	for _, c := range []struct {
		files []fileFormat
		want  string
	}{
		{nil, ""},
		{[]fileFormat{flac(16, 44100), flac(16, 44100)}, "FLAC 16/44.1"},
		{[]fileFormat{flac(24, 96000)}, "FLAC 24/96"},
		{[]fileFormat{flac(24, 192000), flac(24, 192000), flac(16, 44100)}, "FLAC 24/192, mixed"},
		{[]fileFormat{mp3(320), mp3(330)}, "MP3 320"},
		{[]fileFormat{{"mp3", "mp3", 0, 44100, 319 * 1000 / 8, 1000}}, "MP3 320"}, // a duration rounded up a little // embedded art adds bytes: still 320
		{[]fileFormat{mp3(245), mp3(250)}, "MP3 248"},                             // VBR: the album's mean
		{[]fileFormat{mp3(320), flac(16, 44100), flac(16, 44100)}, "FLAC 16/44.1, mixed"},
		{[]fileFormat{{"pcm", "wav", 16, 44100, 1, 1}}, "WAV 16/44.1"},
		{[]fileFormat{{"pcm", "aif", 24, 48000, 1, 1}}, "AIFF 24/48"},
		{[]fileFormat{{"aac", "m4a", 0, 44100, 256 * 1000 / 8, 1000}}, "AAC 256"},
		{[]fileFormat{{"alac", "m4a", 16, 44100, 1, 1}}, "ALAC 16/44.1"},
		{[]fileFormat{{"pcm", "aif", 16, 44100, 1, 1}, {"pcm", "aiff", 16, 44100, 1, 1}}, "AIFF 16/44.1"}, // one format
		{[]fileFormat{{"", "", 0, 0, 1000, 1000}}, ""},                                                    // no codec
		{[]fileFormat{{"", "", 0, 0, 1000, 1000}, flac(16, 44100)}, "FLAC 16/44.1"},
	} {
		if got := audioFormat(c.files); got != c.want {
			t.Errorf("%v: %q, want %q", c.files, got, c.want)
		}
	}
}
