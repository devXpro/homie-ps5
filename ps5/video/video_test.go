package video

import (
	"bytes"
	"context"
	"errors"
	"image/jpeg"
	"log/slog"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/devXpro/homie-ps5/ps5"
	"github.com/devXpro/homie-ps5/ps5/takion"
)

// fakeSource plays the stream for Capture: it records what Capture asks for and, on each IDR request, sends the
// packets the test wants from a goroutine of its own, as the stream's receive goroutine does.
type fakeSource struct {
	info   takion.StreamInfo
	idrErr error
	// onIDR returns the packets to send after the n-th IDR request (from 1).
	onIDR func(n int) []takion.AVPacket
	// inline sends them before RequestIDR returns, instead of from a goroutine.
	inline bool

	mu      sync.Mutex
	handler func(*takion.AVPacket)
	last    func(*takion.AVPacket) // the last handler set, kept after its removal
	sets    []bool                 // per SetAVHandler call: a handler (true) or nil (false)
	idrs    int
	corrupt []frameRange
	stats   [][2]uint64
	wg      sync.WaitGroup
}

func newFake(t *testing.T, headers ...[]byte) *fakeSource {
	f := &fakeSource{}
	for _, h := range headers {
		f.info.Resolutions = append(f.info.Resolutions, takion.Resolution{Width: 640, Height: 360, Header: h})
	}
	t.Cleanup(f.wg.Wait)
	return f
}

func (f *fakeSource) SetAVHandler(h func(*takion.AVPacket)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.handler = h
	if h != nil {
		f.last = h
	}
	f.sets = append(f.sets, h != nil)
}

func (f *fakeSource) RequestIDR() error {
	f.mu.Lock()
	if f.idrErr != nil {
		f.mu.Unlock()
		return f.idrErr
	}
	f.idrs++
	n := f.idrs
	f.mu.Unlock()
	if f.onIDR != nil {
		if pkts := f.onIDR(n); len(pkts) > 0 && f.inline {
			f.send(pkts)
		} else if len(pkts) > 0 {
			f.wg.Add(1)
			go func() {
				defer f.wg.Done()
				f.send(pkts)
			}()
		}
	}
	return nil
}

func (f *fakeSource) ReportCorruptFrame(start, end uint16) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.corrupt = append(f.corrupt, frameRange{start, end})
	return nil
}

func (f *fakeSource) ReportFrameStats(received, lost uint64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stats = append(f.stats, [2]uint64{received, lost})
}

func (f *fakeSource) Info() takion.StreamInfo { return f.info }

// send hands packets to the current handler. Data is only valid during the call, as with takion: it is scribbled
// over afterwards.
func (f *fakeSource) send(pkts []takion.AVPacket) {
	for _, p := range pkts {
		f.mu.Lock()
		h := f.handler
		f.mu.Unlock()
		if h == nil {
			return
		}
		data := bytes.Clone(p.Data)
		p.Data = data
		h(&p)
		for i := range data {
			data[i] = 0xee
		}
	}
}

// state returns what the fake recorded, after its goroutines are done.
func (f *fakeSource) state() (sets []bool, idrs int, corrupt []frameRange, stats [][2]uint64) {
	f.wg.Wait()
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.sets), f.idrs, slices.Clone(f.corrupt), slices.Clone(f.stats)
}

var (
	discard = slog.New(slog.DiscardHandler)
	pFrame  = []byte{0, 0, 0, 1, 0x41, 0x9a, 0x02, 0x03} // one P slice
)

func TestCaptureKeyframe(t *testing.T) {
	header, idr := fixture(t, "testsrc.264", codecH264)
	f := newFake(t, header)
	f.onIDR = func(int) []takion.AVPacket {
		return slices.Concat(
			[]takion.AVPacket{{FrameIndex: 99, UnitsTotal: 1, Data: []byte{1, 2, 3}}}, // audio
			framePackets(pFrame, 100, 0, 200, 1),
			framePackets(idr, 101, 2, 300, 2),
			framePackets(pFrame, 102, 15, 200, 1),
		)
	}
	kf, err := captureKeyframe(t.Context(), discard, f, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if kf.index != 101 || kf.codec != codecH264 || !bytes.Equal(kf.stream, slices.Concat(header, idr)) {
		t.Fatalf("keyframe %d %v, %d bytes", kf.index, kf.codec, len(kf.stream))
	}
	sets, idrs, corrupt, stats := f.state()
	if !slices.Equal(sets, []bool{true, false}) || idrs != 1 || len(corrupt) != 0 {
		t.Fatalf("handler %v, IDR requests %d, corrupt %v", sets, idrs, corrupt)
	}
	// The stream counts the units for the congestion reports itself; a report from here would count them twice.
	if len(stats) != 0 {
		t.Fatalf("frame stats %v", stats)
	}
}

// TestCaptureKeyframeAtDeadline: a keyframe that is there when ctx ends is taken, not dropped for the deadline.
func TestCaptureKeyframeAtDeadline(t *testing.T) {
	header, idr := fixture(t, "testsrc.264", codecH264)
	for range 10 { // without the fix, select picks the deadline half of the time
		f := newFake(t, header)
		f.inline = true
		f.onIDR = func(int) []takion.AVPacket { return framePackets(idr, 1, 0, 300, 1) }
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if _, err := captureKeyframe(ctx, discard, f, time.Minute); err != nil {
			t.Fatalf("keyframe there at the deadline: %v", err)
		}
	}
}

func TestCaptureKeyframeFEC(t *testing.T) {
	header, idr := fixture(t, "testsrc.265", codecHEVC)
	f := newFake(t, header)
	rng := rand.New(rand.NewPCG(7, 8)) //nolint:gosec // G404: seeded, so that a failure can be replayed
	f.onIDR = func(int) []takion.AVPacket {
		pkts := framePackets(idr, 40, 0, 300, 3)
		lost := rng.Perm(len(pkts))[:3]
		var got []takion.AVPacket
		for i, p := range pkts {
			if !slices.Contains(lost, i) {
				got = append(got, p)
			}
		}
		rng.Shuffle(len(got), func(i, j int) { got[i], got[j] = got[j], got[i] })
		return got
	}
	kf, err := captureKeyframe(t.Context(), discard, f, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if kf.codec != codecHEVC || !bytes.Equal(kf.stream, slices.Concat(header, idr)) {
		t.Fatal("HEVC keyframe not restored")
	}
	if _, idrs, corrupt, _ := f.state(); idrs != 1 || len(corrupt) != 0 {
		t.Fatalf("IDR requests %d, corrupt %v", idrs, corrupt)
	}
}

// TestCaptureKeyframeRetry loses more units of the first IDR frame than FEC can restore: the frame is reported as
// corrupt and the keyframe asked for again.
func TestCaptureKeyframeRetry(t *testing.T) {
	header, idr := fixture(t, "testsrc.264", codecH264)
	f := newFake(t, header)
	f.onIDR = func(n int) []takion.AVPacket {
		if n > 1 {
			return framePackets(idr, 103, 40, 300, 1)
		}
		broken := framePackets(idr, 101, 10, 300, 1)
		broken = slices.Delete(broken, 2, 4)
		return slices.Concat(framePackets(pFrame, 100, 0, 200, 1), broken, framePackets(pFrame, 102, 30, 200, 1))
	}
	kf, err := captureKeyframe(t.Context(), discard, f, 50*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	if kf.index != 103 || !bytes.Equal(kf.stream, slices.Concat(header, idr)) {
		t.Fatalf("keyframe %d", kf.index)
	}
	sets, idrs, corrupt, _ := f.state()
	// chiaki-ng reports the lost frame when FEC fails and again when the next frame starts
	if !slices.Equal(sets, []bool{true, false}) || idrs < 2 || !slices.Equal(corrupt, []frameRange{{101, 101}, {101, 101}}) {
		t.Fatalf("handler %v, IDR requests %d, corrupt %v", sets, idrs, corrupt)
	}
}

func TestCaptureKeyframeTimeout(t *testing.T) {
	header, _ := fixture(t, "testsrc.264", codecH264)
	f := newFake(t, header)
	f.onIDR = func(int) []takion.AVPacket { return framePackets(pFrame, 5, 0, 200, 1) } // never a keyframe
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	_, err := captureKeyframe(ctx, discard, f, 50*time.Millisecond)
	var ue *ps5.UserError
	if !errors.As(err, &ue) || ue.Msg != msgNoPicture {
		t.Fatalf("error %v", err)
	}
	if sets, idrs, _, _ := f.state(); !slices.Equal(sets, []bool{true, false}) || idrs < 3 {
		t.Fatalf("handler %v, IDR requests %d", sets, idrs)
	}
}

func TestCaptureKeyframeErrors(t *testing.T) {
	header, _ := fixture(t, "testsrc.264", codecH264)
	f := newFake(t, header)
	f.idrErr = takion.ErrClosed
	if _, err := captureKeyframe(t.Context(), discard, f, time.Minute); !errors.Is(err, takion.ErrClosed) {
		t.Fatalf("error %v", err)
	}
	if sets, _, _, _ := f.state(); !slices.Equal(sets, []bool{true, false}) {
		t.Fatalf("handler %v", sets)
	}

	f = newFake(t) // no resolution in STREAMINFO
	if _, err := captureKeyframe(t.Context(), discard, f, time.Minute); err == nil {
		t.Fatal("no error without a video stream")
	}
	if sets, idrs, _, _ := f.state(); len(sets) != 0 || idrs != 0 {
		t.Fatalf("handler %v, IDR requests %d", sets, idrs)
	}
}

// TestCaptureKeyframeAdaptiveStream takes the codec header of the adaptive stream the frame belongs to.
func TestCaptureKeyframeAdaptiveStream(t *testing.T) {
	h264, _ := fixture(t, "testsrc.264", codecH264)
	hevc, idr := fixture(t, "testsrc.265", codecHEVC)
	f := newFake(t, h264, hevc)
	f.onIDR = func(int) []takion.AVPacket {
		pkts := framePackets(idr, 9, 0, 500, 1)
		for i := range pkts {
			pkts[i].AdaptiveStreamIndex = 1
		}
		return pkts
	}
	kf, err := captureKeyframe(t.Context(), discard, f, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if kf.codec != codecHEVC || !bytes.Equal(kf.stream, slices.Concat(hevc, idr)) {
		t.Fatalf("keyframe %v, %d bytes", kf.codec, len(kf.stream))
	}
}

// TestCaptureHandlerAfterReturn calls the handler Capture installed after Capture returned, from several goroutines,
// as a packet that was on its way when the handler was removed would.
func TestCaptureHandlerAfterReturn(t *testing.T) {
	header, idr := fixture(t, "testsrc.264", codecH264)
	for _, found := range []bool{true, false} {
		f := newFake(t, header)
		if found {
			f.onIDR = func(int) []takion.AVPacket { return framePackets(idr, 1, 0, 300, 1) }
		}
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		_, err := captureKeyframe(ctx, discard, f, time.Minute)
		cancel()
		if found != (err == nil) {
			t.Fatalf("keyframe expected %v, error %v", found, err)
		}
		f.state()
		stale := f.last
		var wg sync.WaitGroup
		for g := range 4 {
			wg.Go(func() {
				for i := range 50 {
					for _, p := range framePackets(idr, u16(10+g*50+i), 0, 300, 1) {
						stale(&p)
					}
				}
			})
		}
		wg.Wait()
	}
}

func TestCaptureMissingFFmpeg(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	header, _ := fixture(t, "testsrc.264", codecH264)
	f := newFake(t, header)
	_, err := Capture(t.Context(), f)
	var ue *ps5.UserError
	if !errors.As(err, &ue) || ue.Msg != msgNoFFmpeg {
		t.Fatalf("error %v", err)
	}
	if sets, idrs, _, _ := f.state(); len(sets) != 0 || idrs != 0 {
		t.Fatalf("handler %v, IDR requests %d: the stream was touched", sets, idrs)
	}
}

// fakeFFmpeg puts a shell script named ffmpeg first on PATH.
func fakeFFmpeg(t *testing.T, script string) {
	t.Helper()
	dir := t.TempDir()
	script = "#!/bin/sh\n" + script + "\n"
	if err := os.WriteFile(filepath.Join(dir, "ffmpeg"), []byte(script), 0o700); err != nil { //nolint:gosec // G306: it must run
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func TestCaptureBrokenFFmpeg(t *testing.T) {
	header, idr := fixture(t, "testsrc.264", codecH264)
	cases := []struct {
		name, script string
		check        func(err error) bool
	}{
		{"no JPEG", "cat >/dev/null; printf 'not a picture'", func(err error) bool {
			return err != nil && bytes.Contains([]byte(err.Error()), []byte("no JPEG"))
		}},
		{"fails", "cat >/dev/null; echo 'Invalid data found' >&2; exit 1", func(err error) bool {
			return err != nil && bytes.Contains([]byte(err.Error()), []byte("Invalid data found"))
		}},
		{"too slow", "exec sleep 10", func(err error) bool {
			var ue *ps5.UserError
			return errors.As(err, &ue) && ue.Msg == msgSlowDecode
		}},
	}
	old := decodeTimeout
	decodeTimeout = 500 * time.Millisecond
	t.Cleanup(func() { decodeTimeout = old })
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fakeFFmpeg(t, c.script)
			f := newFake(t, header)
			f.onIDR = func(int) []takion.AVPacket { return framePackets(idr, 1, 0, 300, 1) }
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			start := time.Now()
			_, err := Capture(ctx, f)
			if !c.check(err) {
				t.Fatalf("error %v", err)
			}
			if time.Since(start) > 4*time.Second {
				t.Fatal("ffmpeg outlived its time")
			}
		})
	}
}

// TestCaptureLateKeyframe: a keyframe that comes just before ctx's deadline still gets ffmpeg's own time.
func TestCaptureLateKeyframe(t *testing.T) {
	fakeFFmpeg(t, `cat >/dev/null; sleep 0.5; printf '\377\330 a JPEG'`)
	header, idr := fixture(t, "testsrc.264", codecH264)
	f := newFake(t, header)
	f.onIDR = func(n int) []takion.AVPacket {
		if n < 2 {
			return nil // the keyframe comes on the request after idrRetryInterval
		}
		return framePackets(idr, 1, 0, 300, 1)
	}
	ctx, cancel := context.WithTimeout(t.Context(), idrRetryInterval+300*time.Millisecond)
	defer cancel()
	if img, err := Capture(ctx, f); err != nil || !bytes.HasPrefix(img, []byte{0xff, 0xd8}) {
		t.Fatalf("Capture: %q %v", img, err)
	}
}

// realFFmpeg returns the ffmpeg on PATH or skips the test.
func realFFmpeg(t *testing.T) string {
	t.Helper()
	p, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg is not on PATH")
	}
	return p
}

func checkJPEG(t *testing.T, img []byte, width, height int) {
	t.Helper()
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(img))
	if err != nil {
		t.Fatalf("not a JPEG: %v", err)
	}
	if cfg.Width != width || cfg.Height != height {
		t.Fatalf("JPEG %dx%d, want %dx%d", cfg.Width, cfg.Height, width, height)
	}
}

func TestCaptureFixtures(t *testing.T) {
	realFFmpeg(t)
	for _, c := range []struct {
		file  string
		codec codec
	}{{"testsrc.264", codecH264}, {"testsrc.265", codecHEVC}} {
		t.Run(c.file, func(t *testing.T) {
			header, idr := fixture(t, c.file, c.codec)
			f := newFake(t, header)
			f.onIDR = func(int) []takion.AVPacket {
				pkts := framePackets(idr, 1000, 0, 500, 2)
				return slices.Delete(pkts, 1, 2) // one unit lost
			}
			img, err := Capture(t.Context(), f)
			if err != nil {
				t.Fatal(err)
			}
			checkJPEG(t, img, 640, 360) // not scaled up
		})
	}
}

// encodeFrame has ffmpeg make one H.264 keyframe of its busier test pattern at 5 Mbps, or skips the test.
func encodeFrame(t *testing.T, ffmpeg, size string) []byte {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), ffmpeg, "-hide_banner", "-loglevel", "error", //nolint:gosec // G204: test, fixed arguments
		"-f", "lavfi", "-i", "testsrc2=size="+size+":rate=30", "-frames:v", "1",
		"-c:v", "libx264", "-b:v", "5M", "-pix_fmt", "yuv420p", "-bsf:v", "filter_units=remove_types=6",
		"-f", "h264", "pipe:1")
	var out, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &stderr
	if err := cmd.Run(); err != nil || out.Len() == 0 {
		t.Skipf("ffmpeg cannot make an H.264 test frame (%v): %s", err, stderr.String())
	}
	return out.Bytes()
}

func TestCaptureGenerated(t *testing.T) {
	ffmpeg := realFFmpeg(t)
	for _, size := range []string{"1280x720", "1920x1080"} {
		t.Run(size, func(t *testing.T) {
			header, idr := splitHeader(t, encodeFrame(t, ffmpeg, size), codecH264)
			f := newFake(t, header)
			f.onIDR = func(int) []takion.AVPacket {
				pkts := framePackets(idr, 77, 0, 1400, 8) // units as big as the console's
				var got []takion.AVPacket
				for i, p := range pkts {
					if i%9 != 3 { // a few lost, FEC restores them
						got = append(got, p)
					}
				}
				return got
			}
			img, err := Capture(t.Context(), f)
			if err != nil {
				t.Fatal(err)
			}
			checkJPEG(t, img, 1280, 720)
			if len(img) < 10<<10 || len(img) > 400<<10 {
				t.Fatalf("JPEG of %d KB", len(img)>>10)
			}
			t.Logf("%s keyframe %d KB in %d units, JPEG %d KB", size, len(idr)>>10, len(idr)/1398+1, len(img)>>10)
		})
	}
}

// TestDecodeJPEGIntraFrame decodes a keyframe that is no IDR but a frame of I slices only (open GOP), which ffmpeg
// holds back without -flags2 +showall.
func TestDecodeJPEGIntraFrame(t *testing.T) {
	ffmpeg := realFFmpeg(t)
	cmd := exec.CommandContext(t.Context(), ffmpeg, "-hide_banner", "-loglevel", "error", //nolint:gosec // G204: test, fixed arguments
		"-f", "lavfi", "-i", "testsrc2=size=640x360:rate=30", "-frames:v", "6",
		"-c:v", "libx264", "-x264-params", "keyint=3:min-keyint=3:open-gop=1:bframes=1:scenecut=0",
		"-pix_fmt", "yuv420p", "-bsf:v", "filter_units=remove_types=6", "-f", "h264", "pipe:1")
	var out, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &stderr
	if err := cmd.Run(); err != nil {
		t.Skipf("ffmpeg cannot make an open-GOP H.264 stream (%v): %s", err, stderr.String())
	}
	header, _ := splitHeader(t, out.Bytes(), codecH264)
	var frame []byte
	for _, nal := range nalUnits(out.Bytes()) {
		if len(nal) > 1 && nal[0]&0x1f == h264NALSlice && h264IntraSlice(nal[1:]) {
			frame = slices.Concat([]byte{0, 0, 0, 1}, nal)
			break
		}
	}
	if frame == nil || !isKeyframe(codecH264, frame) {
		t.Skip("the encoder made no I frame that is not an IDR")
	}
	img, err := decodeJPEG(t.Context(), discard, ffmpeg, codecH264, slices.Concat(header, frame))
	if err != nil {
		t.Fatal(err)
	}
	checkJPEG(t, img, 640, 360)
}

func TestDecodeJPEGNoPicture(t *testing.T) {
	ffmpeg := realFFmpeg(t)
	header, _ := fixture(t, "testsrc.264", codecH264)
	if _, err := decodeJPEG(t.Context(), discard, ffmpeg, codecH264, slices.Concat(header, pFrame)); err == nil {
		t.Fatal("a P-frame alone decoded")
	}
}
