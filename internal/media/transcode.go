package media

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The transcode cache (ADR-07, BP-TX-04/05/07, contract §6.3/6.4).
//
// A key names one exact output: hash(contentHash, format, bitrate, offsetMs, encoder settings version). A running
// transcode is a job: ffmpeg writes only to transcodes/<key>.<n>.part, at full speed; readers tail that growing file
// from byte 0 (the first requester included), so a slow reader never slows ffmpeg. When ffmpeg exits cleanly the part
// file is renamed to transcodes/<key>.opus (readers keep their open file), the job ends, and later requests get the
// complete file. Single-flight: at most one job per key.
//
// Slots: 2 for stream jobs (and offsetMs streams), 1 for download preparation (FIFO queue). A stream request that
// finds both stream slots busy cancels a stream job nobody reads any more, else waits up to StreamWait, then gets
// ErrBusy (503). The cache is trimmed to its size limit after every completed job, least recently used first (opening
// a complete file touches its mtime); a file that is being served is never removed.

// StreamSlots is the number of stream transcodes at once (ADR-07).
const StreamSlots = 2

// StreamWait is how long a stream request waits for a slot (a variable for tests).
var StreamWait = 10 * time.Second

// ErrBusy: no stream slot within StreamWait (503 + Retry-After).
var ErrBusy = errors.New("transcoder busy")

// Job kinds.
const (
	kindStream = iota
	kindDownload
)

// Source is what a transcode needs about the original.
type Source struct {
	Key        string
	Job        OpusJob // Input, format details, bitrate, tags; OffsetMs must be 0 for cached jobs
	DurationMs int64   // of the output
}

type tjob struct {
	key, part string
	kind      int
	cancel    context.CancelFunc
	cancelled bool
	readers   int
	started   time.Time
	estBytes  int64
	done      chan struct{}
	err       error
}

// Transcoder owns transcodes/ in the data directory.
type Transcoder struct {
	FFmpeg     string
	Dir        string
	Settings   string // encoder settings version, part of every key
	LimitBytes int64
	Log        *slog.Logger
	// OnDone, when set, runs after every transcode job ends (err nil = the complete file is in place); push uses it
	// for media.ready. It must not block.
	OnDone func(key string, err error)

	mu         sync.Mutex
	jobs       map[string]*tjob // running, by key
	serving    map[string]int   // complete files open for reading
	streamBusy int
	slotFreed  chan struct{} // closed and replaced whenever a stream slot frees
	seq        int
	dlQueue    chan Source
	dlPending  map[string]bool
}

// NewTranscoder prepares dir (removing leftover part files; clearing the cache when the encoder settings changed) and
// starts the download-preparation worker, which stops with ctx.
func NewTranscoder(ctx context.Context, ffmpeg, dir, settings, storedSettings string, limitBytes int64, log *slog.Logger) (*Transcoder, error) {
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".part") || settings != storedSettings && strings.HasSuffix(e.Name(), ".opus") {
			os.Remove(filepath.Join(dir, e.Name()))
		}
	}
	t := &Transcoder{FFmpeg: ffmpeg, Dir: dir, Settings: settings, LimitBytes: limitBytes, Log: log,
		jobs: map[string]*tjob{}, serving: map[string]int{}, slotFreed: make(chan struct{}),
		dlQueue: make(chan Source, 10000), dlPending: map[string]bool{}}
	go t.downloadWorker(ctx)
	return t, nil
}

// Key is the transcode key (contract §6.2 Segno-Transcode-Key). The tags written into the file (from the catalog,
// sidecar included) are part of it too, so a corrected artist name never resumes a download into other bytes.
func (t *Transcoder) Key(contentHash string, bitrate int, offsetMs int64, title, artist, album string) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s\x00opus\x00%d\x00%d\x00%s\x00%s\x00%s\x00%s", contentHash, bitrate, offsetMs,
		t.Settings, title, artist, album)))
	return hex.EncodeToString(sum[:16])
}

func (t *Transcoder) final(key string) string { return filepath.Join(t.Dir, key+".opus") }

// OpenComplete opens the complete transcode of key, if there is one; release must be called when done. It marks the
// file as recently used.
func (t *Transcoder) OpenComplete(key string) (f *os.File, release func(), ok bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	p := t.final(key)
	f, err := os.Open(p)
	if err != nil {
		return nil, nil, false
	}
	now := time.Now()
	os.Chtimes(p, now, now)
	t.serving[key]++
	var once sync.Once
	return f, func() {
		once.Do(func() {
			f.Close()
			t.mu.Lock()
			if t.serving[key]--; t.serving[key] <= 0 {
				delete(t.serving, key)
			}
			t.mu.Unlock()
		})
	}, true
}

// Running reports whether a job for key runs, and its progress (0..1) and expected seconds to completion.
func (t *Transcoder) Running(key string) (running bool, progress float64, eta int) {
	t.mu.Lock()
	j := t.jobs[key]
	t.mu.Unlock()
	if j == nil {
		return false, 0, 0
	}
	p, eta := j.progress()
	return true, p, eta
}

func (j *tjob) progress() (float64, int) {
	var size int64
	if fi, err := os.Stat(j.part); err == nil {
		size = fi.Size()
	}
	p := 0.0
	if j.estBytes > 0 {
		p = min(float64(size)/float64(j.estBytes), 0.99)
	}
	eta := 5
	if p > 0.01 {
		eta = int(time.Since(j.started).Seconds()*(1-p)/p) + 1
	}
	return p, eta
}

// Tail is a reader of a running job's growing part file.
type Tail struct {
	t    *Transcoder
	j    *tjob
	f    *os.File
	once sync.Once
}

// Stream returns a Tail over the job for src.Key, starting the job if none runs (taking a stream slot, waiting up to
// StreamWait). It returns (nil, nil) when the transcode is complete by now: the caller serves the complete file.
func (t *Transcoder) Stream(ctx context.Context, src Source) (*Tail, error) {
	if src.Job.OffsetMs != 0 {
		return nil, errors.New("offset transcodes are not cached")
	}
	t.mu.Lock()
	if tl := t.attach(src.Key); tl != nil {
		t.mu.Unlock()
		return tl, nil
	}
	t.mu.Unlock()
	if _, err := os.Stat(t.final(src.Key)); err == nil {
		return nil, nil
	}
	if err := t.acquireStream(ctx); err != nil {
		return nil, err
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	// Someone else may have started or finished this key while we waited for the slot.
	if tl := t.attach(src.Key); tl != nil {
		t.releaseStreamLocked()
		return tl, nil
	}
	if _, err := os.Stat(t.final(src.Key)); err == nil {
		t.releaseStreamLocked()
		return nil, nil
	}
	j, err := t.startLocked(src, kindStream)
	if err != nil {
		t.releaseStreamLocked()
		return nil, err
	}
	return t.attach(j.key), nil
}

// StartStream starts a stream job for src without a reader (a Range request on an uncached key, contract §6.3), if
// a slot is free right away.
func (t *Transcoder) StartStream(src Source) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.jobs[src.Key] != nil || t.streamBusy >= StreamSlots {
		return
	}
	if _, err := os.Stat(t.final(src.Key)); err == nil {
		return
	}
	t.streamBusy++
	if _, err := t.startLocked(src, kindStream); err != nil {
		t.releaseStreamLocked()
	}
}

// attach opens the part file of the running job for key; t.mu is held, so the job cannot finish (and its part file
// cannot be renamed) in between.
func (t *Transcoder) attach(key string) *Tail {
	j := t.jobs[key]
	if j == nil {
		return nil
	}
	f, err := os.Open(j.part)
	if err != nil {
		return nil
	}
	j.readers++
	return &Tail{t: t, j: j, f: f}
}

// Close detaches the reader.
func (tl *Tail) Close() {
	tl.once.Do(func() {
		tl.f.Close()
		tl.t.mu.Lock()
		tl.j.readers--
		tl.t.mu.Unlock()
	})
}

// Copy sends the growing file to w from byte 0 until the job ends, calling flush after each write. It returns the
// job's error if it failed (the response is then incomplete and must be aborted).
func (tl *Tail) Copy(ctx context.Context, w io.Writer, flush func()) error {
	buf := make([]byte, 64<<10)
	finished := false
	for {
		n, err := tl.f.Read(buf)
		if n > 0 {
			if _, err := w.Write(buf[:n]); err != nil {
				return err
			}
			flush()
			continue
		}
		if err != nil && !errors.Is(err, io.EOF) {
			return err
		}
		if finished {
			return nil
		}
		select {
		case <-tl.j.done:
			if tl.j.err != nil {
				return tl.j.err
			}
			finished = true // read what is left, then stop
		case <-time.After(50 * time.Millisecond):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// Progress of the tailed job.
func (tl *Tail) Progress() (float64, int) { return tl.j.progress() }

// acquireStream takes a stream slot (ADR-07).
func (t *Transcoder) acquireStream(ctx context.Context) error {
	deadline := time.NewTimer(StreamWait)
	defer deadline.Stop()
	for {
		t.mu.Lock()
		if t.streamBusy < StreamSlots {
			t.streamBusy++
			t.mu.Unlock()
			return nil
		}
		// Cancel a stream job that nobody reads any more; its slot frees when ffmpeg has exited.
		for _, j := range t.jobs {
			if j.kind == kindStream && j.readers == 0 && !j.cancelled {
				j.cancelled = true
				delete(t.jobs, j.key) // no new reader may attach to a job that is going away
				j.cancel()
				break
			}
		}
		ch := t.slotFreed
		t.mu.Unlock()
		select {
		case <-ch:
		case <-deadline.C:
			return ErrBusy
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (t *Transcoder) releaseStreamLocked() {
	t.streamBusy--
	close(t.slotFreed)
	t.slotFreed = make(chan struct{})
}

// startLocked starts ffmpeg for src; t.mu is held and the caller holds the slot, which the job releases when it ends.
func (t *Transcoder) startLocked(src Source, kind int) (*tjob, error) {
	t.seq++
	// ADR-02: child processes have timeouts; a hung ffmpeg must not hold a slot (or the download queue) for good.
	ctx, cancel := context.WithTimeout(context.Background(), max(10*time.Minute, 2*time.Duration(src.DurationMs)*time.Millisecond))
	j := &tjob{key: src.Key, kind: kind, cancel: cancel, started: time.Now(), done: make(chan struct{}),
		part:     filepath.Join(t.Dir, fmt.Sprintf("%s.%d.part", src.Key, t.seq)),
		estBytes: int64(src.Job.Bitrate) / 8 * src.DurationMs / 1000}
	os.MkdirAll(t.Dir, 0o750)                                               // cache/ may be deleted at any time (ADR-03)
	f, err := os.OpenFile(j.part, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o640) // exists before any reader opens it
	if err != nil {
		cancel()
		return nil, err
	}
	f.Close()
	args := append([]string{"-n", "10", t.FFmpeg}, OpusArgs(src.Job, j.part)...)
	cmd := exec.CommandContext(ctx, "nice", args...)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		cancel()
		os.Remove(j.part)
		return nil, err
	}
	t.jobs[j.key] = j
	go func() {
		err := cmd.Wait()
		if err != nil && ctx.Err() == nil {
			err = fmt.Errorf("ffmpeg: %v: %s", err, strings.TrimSpace(stderr.String()))
		} else if ctx.Err() != nil {
			err = context.Canceled
		}
		cancel()
		t.mu.Lock()
		if err == nil {
			err = syncFile(j.part) // a power cut must not leave a short file that is served as complete
		}
		if err == nil {
			err = os.Rename(j.part, t.final(j.key))
		}
		if err != nil {
			os.Remove(j.part)
		}
		if t.jobs[j.key] == j {
			delete(t.jobs, j.key)
		}
		j.err = err
		close(j.done)
		if kind == kindStream {
			t.releaseStreamLocked()
		}
		t.mu.Unlock()
		if err != nil && !errors.Is(err, context.Canceled) && t.Log != nil {
			t.Log.Error("transcode", "key", j.key, "err", err)
		}
		if err == nil {
			t.trim()
		}
		if t.OnDone != nil {
			t.OnDone(j.key, err)
		}
	}()
	return j, nil
}

// Prepare queues the download preparation of src (BP-TX-07) unless it runs, is queued or is complete. It returns the
// progress of a running job.
func (t *Transcoder) Prepare(src Source) (progress float64, eta int) {
	if running, p, eta := t.Running(src.Key); running {
		return p, eta
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.dlPending[src.Key] {
		return 0, 10
	}
	select {
	case t.dlQueue <- src:
		t.dlPending[src.Key] = true
	default: // queue full: the client retries
	}
	return 0, 10
}

// downloadWorker prepares queued downloads one at a time, in order (1 slot, FIFO).
func (t *Transcoder) downloadWorker(ctx context.Context) {
	for {
		var src Source
		select {
		case <-ctx.Done():
			return
		case src = <-t.dlQueue:
		}
		t.mu.Lock()
		delete(t.dlPending, src.Key)
		var j *tjob
		if t.jobs[src.Key] == nil {
			if _, err := os.Stat(t.final(src.Key)); err != nil {
				j, _ = t.startLocked(src, kindDownload)
			}
		} else {
			j = t.jobs[src.Key] // a stream job: wait for it, so the queue keeps one transcode per slot
		}
		t.mu.Unlock()
		if j != nil {
			select {
			case <-j.done:
			case <-ctx.Done():
				return
			}
		}
	}
}

// OffsetStream runs ffmpeg for an offsetMs transcode and returns its stdout (not cached, BP-TX-03). It takes a stream
// slot for as long as the reader is open; closing the reader stops ffmpeg.
func (t *Transcoder) OffsetStream(ctx context.Context, job OpusJob) (io.ReadCloser, error) {
	if err := t.acquireStream(ctx); err != nil {
		return nil, err
	}
	release := func() {
		t.mu.Lock()
		t.releaseStreamLocked()
		t.mu.Unlock()
	}
	cctx, cancel := context.WithCancel(ctx)
	cmd := exec.CommandContext(cctx, "nice", append([]string{"-n", "10", t.FFmpeg}, OpusArgs(job, "pipe:1")...)...)
	stderr := &strings.Builder{}
	cmd.Stderr = stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		release()
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		cancel()
		release()
		return nil, err
	}
	o := &offsetReader{out: out}
	o.wait = func() error {
		o.waitOnce.Do(func() {
			if err := cmd.Wait(); err != nil && cctx.Err() == nil {
				o.waitErr = fmt.Errorf("ffmpeg: %v: %s", err, strings.TrimSpace(stderr.String()))
			}
		})
		return o.waitErr
	}
	o.close = func() {
		cancel()
		o.wait()
		release()
	}
	return o, nil
}

// offsetReader is ffmpeg's stdout. At EOF it waits for ffmpeg and turns a failed run into a read error, so the
// handler aborts the response instead of ending a short stream cleanly.
type offsetReader struct {
	out      io.ReadCloser
	wait     func() error
	waitOnce sync.Once
	waitErr  error
	once     sync.Once
	close    func()
}

func (o *offsetReader) Read(b []byte) (int, error) {
	n, err := o.out.Read(b)
	if errors.Is(err, io.EOF) {
		if werr := o.wait(); werr != nil {
			return n, werr
		}
	}
	return n, err
}

func (o *offsetReader) Close() error {
	o.once.Do(o.close)
	return o.waitErr
}

func syncFile(p string) error {
	f, err := os.OpenFile(p, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// Size returns the size of the complete transcode of key, if there is one.
func (t *Transcoder) Size(key string) (int64, bool) {
	fi, err := os.Stat(t.final(key))
	if err != nil {
		return 0, false
	}
	return fi.Size(), true
}

// trim removes the least recently used complete transcodes until the cache fits LimitBytes (BP-TX-05).
func (t *Transcoder) trim() {
	t.mu.Lock()
	defer t.mu.Unlock()
	entries, err := os.ReadDir(t.Dir)
	if err != nil {
		return
	}
	type file struct {
		key   string
		size  int64
		mtime time.Time
	}
	var files []file
	var total int64
	for _, e := range entries {
		key, ok := strings.CutSuffix(e.Name(), ".opus")
		if !ok {
			continue
		}
		fi, err := e.Info()
		if err != nil {
			continue
		}
		files = append(files, file{key, fi.Size(), fi.ModTime()})
		total += fi.Size()
	}
	sort.Slice(files, func(i, j int) bool { return files[i].mtime.Before(files[j].mtime) })
	for _, f := range files {
		if total <= t.LimitBytes {
			break
		}
		if t.serving[f.key] > 0 {
			continue
		}
		if os.Remove(t.final(f.key)) == nil {
			total -= f.size
		}
	}
}

// EncoderSettings returns the encoder-settings version (ADR-07, BP-TX-01): the hash of transcoding a small generated
// sample with the real arguments, so any change in ffmpeg, libopus or the arguments gives new keys.
func EncoderSettings(ctx context.Context, ffmpeg, tmpDir string) (string, error) {
	dir, err := os.MkdirTemp(tmpDir, "settings-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	const rate, n = 44100, 4410
	wav := filepath.Join(dir, "in.wav")
	if err := os.WriteFile(wav, sampleWAV(rate, n), 0o640); err != nil {
		return "", err
	}
	out := filepath.Join(dir, "out.opus")
	args := OpusArgs(OpusJob{Input: wav, SampleRate: rate, Channels: 2, Samples: n, Bitrate: 128000,
		Title: "t", Artist: "a", Album: "b"}, out)
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if b, err := exec.CommandContext(ctx, ffmpeg, args...).CombinedOutput(); err != nil {
		return "", fmt.Errorf("encoder check: %v: %s", err, b)
	}
	data, err := os.ReadFile(out)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(append([]byte(argsRevision), data...))
	return hex.EncodeToString(sum[:8]), nil
}

// argsRevision changes the settings version (and so clears the cache) when the arguments change for sources the
// sample file does not cover: "2" = MP4 sources trimmed to their gapless length (MP4Samples).
const argsRevision = "2"

// sampleWAV is n frames of a deterministic stereo 16-bit signal.
func sampleWAV(rate, n int) []byte {
	data := make([]byte, n*4)
	for i := 0; i < n; i++ {
		v := int16((i*7919)%20000 - 10000)
		binary.LittleEndian.PutUint16(data[i*4:], uint16(v))
		binary.LittleEndian.PutUint16(data[i*4+2:], uint16(-v))
	}
	h := make([]byte, 44)
	copy(h, "RIFF")
	binary.LittleEndian.PutUint32(h[4:], uint32(36+len(data)))
	copy(h[8:], "WAVEfmt ")
	binary.LittleEndian.PutUint32(h[16:], 16)
	binary.LittleEndian.PutUint16(h[20:], 1)
	binary.LittleEndian.PutUint16(h[22:], 2)
	binary.LittleEndian.PutUint32(h[24:], uint32(rate))
	binary.LittleEndian.PutUint32(h[28:], uint32(rate*4))
	binary.LittleEndian.PutUint16(h[32:], 4)
	binary.LittleEndian.PutUint16(h[34:], 16)
	copy(h[36:], "data")
	binary.LittleEndian.PutUint32(h[40:], uint32(len(data)))
	return append(h, data...)
}

// Bitrates offered and the default (contract §6.1).
var (
	OpusBitrates   = []int{64000, 96000, 128000, 160000, 192000}
	DefaultBitrate = 128000
)

// PickBitrate rounds a requested maxBitrate down to an offered one (the lowest when below all); "" = the default.
func PickBitrate(v string) (int, error) {
	if v == "" {
		return DefaultBitrate, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n <= 0 {
		return 0, errors.New("maxBitrate must be a positive number")
	}
	pick := OpusBitrates[0]
	for _, b := range OpusBitrates {
		if b <= n {
			pick = b
		}
	}
	return pick, nil
}
