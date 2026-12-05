// Ported from chiaki-ng lib/src/videoreceiver.c (AGPL-3.0).

// Package video takes a picture from the Remote Play video stream of a PS5: it puts video frames together from the
// stream's packets (with FEC, as chiaki-ng's video receiver and frame processor do), waits for a keyframe and has
// ffmpeg turn it into a JPEG.
//
// Only one keyframe is needed, so nothing here keeps a decoder running: Capture asks the console for an IDR frame,
// takes the first frame that decodes on its own, puts the stream's codec header (SPS and PPS, from STREAMINFO) in
// front of it and pipes it through the ffmpeg found on PATH. The P-frames around it are put together, so that lost
// frames are reported to the console as chiaki-ng does, and then dropped.
package video

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os/exec"
	"sync"
	"time"

	"github.com/devXpro/homie-ps5/ps5"
	"github.com/devXpro/homie-ps5/ps5/takion"
)

// Source is the part of a stream Capture needs; *takion.Stream has it.
type Source interface {
	SetAVHandler(func(*takion.AVPacket))
	RequestIDR() error
	ReportCorruptFrame(start, end uint16) error
	Info() takion.StreamInfo
}

var _ Source = (*takion.Stream)(nil)

// idrRetryInterval is how often the keyframe is asked for again while none comes (chiaki-ng
// VIDEO_IDR_RETRY_INTERVAL_MS); a frame lost for good asks at once if the last request is at least this old.
const idrRetryInterval = time.Second

// decodeTimeout bounds ffmpeg, from the moment the keyframe is there; a var so that tests can shorten it.
var decodeTimeout = 10 * time.Second

// Messages for the person.
const (
	msgNoFFmpeg = "Screenshots need ffmpeg on the home computer: install it with brew install ffmpeg or " +
		"apt install ffmpeg."
	msgNoPicture = "The console sent no picture in time: streaming apps like Netflix send none over Remote Play " +
		"by Sony's design, otherwise try again."
	msgSlowDecode = "The picture took too long to decode; try again."
)

// Capture installs an AV handler on src, asks for a keyframe, assembles the next complete video frame that can be
// decoded on its own (an IDR, prefixed with the stream's codec header from Info), decodes it with ffmpeg and returns
// a JPEG (~1280x720, quality tuned for ~50-150 KB). It removes its handler (SetAVHandler(nil)) before returning.
//
// ffmpeg is looked up on PATH first; without it Capture returns a *ps5.UserError and does not touch src. When ctx ends
// before a keyframe comes, the error is a *ps5.UserError too. ctx's deadline bounds only the wait for the keyframe:
// ffmpeg then has decodeTimeout of its own, so that a keyframe that came late still gets decoded (a cancel of ctx
// still stops it). The handler runs on the stream's goroutine and only collects; RequestIDR and ReportCorruptFrame
// are called from Capture's goroutine. One Capture at a time per stream: a second one would take the handler away
// from the first.
func Capture(ctx context.Context, src Source) ([]byte, error) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		return nil, &ps5.UserError{Msg: msgNoFFmpeg}
	}
	log := slog.Default()
	kf, err := captureKeyframe(ctx, log, src, idrRetryInterval)
	if err != nil {
		return nil, err
	}
	dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), decodeTimeout)
	defer cancel()
	stop := context.AfterFunc(ctx, func() {
		if errors.Is(ctx.Err(), context.Canceled) {
			cancel()
		}
	})
	defer stop()
	img, err := decodeJPEG(dctx, log, ffmpeg, kf.codec, kf.stream)
	if errors.Is(err, context.DeadlineExceeded) {
		return nil, &ps5.UserError{Msg: msgSlowDecode}
	}
	return img, err
}

// keyframe is a frame that decodes on its own, ready for ffmpeg.
type keyframe struct {
	index  uint16
	codec  codec
	stream []byte // the codec header, then the frame: Annex-B
}

// captureKeyframe waits for a keyframe on src, asking for one at the start and again every retry while none comes.
func captureKeyframe(ctx context.Context, log *slog.Logger, src Source, retry time.Duration) (keyframe, error) {
	info := src.Info()
	if len(info.Resolutions) == 0 {
		return keyframe{}, errors.New("video: the console announced no video stream")
	}
	c := newCapture(log, info) // the congestion reports count the units in package takion, so no frameStats here
	src.SetAVHandler(c.handle)
	defer src.SetAVHandler(nil)

	idr := time.NewTimer(retry)
	defer idr.Stop()
	var last time.Time
	requestIDR := func() error {
		if err := src.RequestIDR(); err != nil {
			return fmt.Errorf("video: ask the console for a keyframe: %w", err)
		}
		last = time.Now()
		idr.Reset(retry)
		return nil
	}
	if err := requestIDR(); err != nil {
		return keyframe{}, err
	}
	log.Debug("video: asked for a keyframe")

	for {
		select {
		case <-ctx.Done():
			// a keyframe that came at the same moment is still taken
			if _, _, kf := c.take(); kf != nil {
				return *kf, nil
			}
			log.Debug("video: no keyframe before the deadline", "packets", c.packets())
			return keyframe{}, &ps5.UserError{Msg: msgNoPicture}
		case <-idr.C:
			log.Debug("video: no keyframe yet, asking again", "packets", c.packets())
			if err := requestIDR(); err != nil {
				return keyframe{}, err
			}
			continue
		case <-c.notify:
		}
		corrupt, lost, kf := c.take()
		for _, r := range corrupt {
			if err := src.ReportCorruptFrame(r.start, r.end); err != nil {
				log.Debug("video: cannot report corrupt frames", "from", r.start, "to", r.end, "err", err)
			}
		}
		if kf != nil {
			return *kf, nil
		}
		if lost && time.Since(last) >= retry {
			log.Debug("video: frame lost, asking for a keyframe again")
			if err := requestIDR(); err != nil {
				return keyframe{}, err
			}
		}
	}
}

// frameRange is a run of frames to report as corrupt, start to end inclusive.
type frameRange struct{ start, end uint16 }

// capture is the state shared by the AV handler (the stream's goroutine) and captureKeyframe.
type capture struct {
	log     *slog.Logger
	headers [][]byte
	codecs  []codec
	notify  chan struct{} // a token when there is something to take

	mu      sync.Mutex
	recv    *receiver
	count   int          // video packets seen
	corrupt []frameRange // not reported yet
	lost    bool         // a frame could not be restored since the last take
	result  *keyframe
}

func newCapture(log *slog.Logger, info takion.StreamInfo) *capture {
	c := &capture{log: log, notify: make(chan struct{}, 1)}
	for i, r := range info.Resolutions {
		cd, ok := detectCodec(r.Header)
		if !ok {
			log.Debug("video: codec header without H.264 or HEVC parameter sets, taking H.264", "profile", i)
		}
		c.headers = append(c.headers, r.Header)
		c.codecs = append(c.codecs, cd)
	}
	c.recv = newReceiver(log, len(info.Resolutions))
	c.recv.corrupt = func(start, end uint16) { c.corrupt = append(c.corrupt, frameRange{start, end}) }
	c.recv.failed = func() { c.lost = true }
	c.recv.frame = c.frame
	return c
}

// handle is the AV handler. It runs on the stream's goroutine and may still run once after Capture returned.
func (c *capture) handle(p *takion.AVPacket) {
	if !p.Video {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.result != nil {
		return
	}
	c.count++
	c.recv.push(p)
	if len(c.corrupt) > 0 || c.lost || c.result != nil {
		select {
		case c.notify <- struct{}{}:
		default:
		}
	}
}

// frame takes a complete frame from the receiver (under mu) and keeps it if it is a keyframe.
func (c *capture) frame(index uint16, profile int, data []byte, result flushResult) {
	cd := c.codecs[profile]
	if !isKeyframe(cd, data) {
		return
	}
	stream := make([]byte, 0, len(c.headers[profile])+len(data))
	stream = append(append(stream, c.headers[profile]...), data...)
	c.result = &keyframe{index: index, codec: cd, stream: stream}
	c.log.Debug("video: keyframe", "frame", index, "codec", cd, "bytes", len(data),
		"fec", result == flushFECSuccess, "adaptive_stream", profile)
}

// take returns what the handler collected since the last take.
func (c *capture) take() (corrupt []frameRange, lost bool, kf *keyframe) {
	c.mu.Lock()
	defer c.mu.Unlock()
	corrupt, lost, kf = c.corrupt, c.lost, c.result
	c.corrupt, c.lost = nil, false
	return corrupt, lost, kf
}

func (c *capture) packets() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.count
}
