package session

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/devXpro/homie-ps5/ps5"
	"github.com/devXpro/homie-ps5/ps5/takion"
)

// Press confirmation. A PS5 ignores a press now and then when presses come fast (live: about one in 40 at a 200 ms
// pace, none at 350 ms), most likely while the focus of the previous press still animates. A fixed 350 ms pause
// after every press is safe but slow, and still cannot tell a lost press.
//
// So a step without a fixed pause watches the video stream instead of decoding it: a static screen streams small
// frames, and a press that does something re-encodes part of the picture, which makes a frame clearly larger than
// the frames before the press. Press then waits for the picture to settle and goes on. When no such frame comes in
// time the step is pressed once more, only if the step allows it (Step.Retry) and the stream has proven it shows
// presses (a press of this session was confirmed within TrustWindow), so that a screen where presses show nothing (a
// streaming app's black picture, a menu at its edge) never gets a press twice. Without a signal the step falls back to
// the fixed pause.
//
// The thresholds are not measured on a console: they are deliberately conservative, every adaptive step logs at DEBUG
// what it saw (baseline, peak, verdict), and all of them live in Pacing.

// Pacing is every knob of the press pacing, in one place. The zero value of a field takes its DefaultPacing value.
type Pacing struct {
	// Fallback is the pause after an adaptive step when the stream gives no signal (no frames, a screen too busy to
	// tell, or nothing changed): the pace that lost no press live.
	Fallback time.Duration
	// SignalTimeout is how long after the release a change on screen may take to show before the press counts as
	// lost (or as one that changed nothing).
	SignalTimeout time.Duration
	// MinGap is the least pause after the release of a confirmed press.
	MinGap time.Duration
	// Settle bounds the wait for the picture to calm down after the change, counted from the change.
	Settle time.Duration
	// QuietFrames is how many frames in a row below the threshold count as settled.
	QuietFrames int
	// BaselineFrames frames right before a press, all within BaselineWindow, are the static picture a change is
	// judged against; fewer means no signal. Settling waits for QuietFrames, so keep BaselineFrames <= QuietFrames:
	// then the frames of the previous press are never in the baseline of the next.
	BaselineWindow time.Duration
	BaselineFrames int
	// QuietBytes is the largest frame of a picture still called static; a busier baseline means no signal.
	QuietBytes int
	// ChangeBytes and ChangeRatio make the threshold of a change: a frame at least ChangeBytes above the largest
	// baseline frame and at least ChangeRatio times its size.
	ChangeBytes int
	ChangeRatio float64
	// TrustWindow is how recent a confirmed press must be for a press without a signal to count as lost.
	TrustWindow time.Duration
}

// DefaultPacing is the pacing of a session whose Options set none.
func DefaultPacing() Pacing {
	return Pacing{
		Fallback:       350 * time.Millisecond,
		SignalTimeout:  300 * time.Millisecond,
		MinGap:         200 * time.Millisecond,
		Settle:         400 * time.Millisecond,
		QuietFrames:    2,
		BaselineWindow: 500 * time.Millisecond,
		BaselineFrames: 2,
		QuietBytes:     4000,
		ChangeBytes:    800,
		ChangeRatio:    2,
		TrustWindow:    15 * time.Second,
	}
}

func (p Pacing) withDefaults() Pacing {
	d := DefaultPacing()
	set := func(v *time.Duration, def time.Duration) {
		if *v <= 0 {
			*v = def
		}
	}
	set(&p.Fallback, d.Fallback)
	set(&p.SignalTimeout, d.SignalTimeout)
	set(&p.MinGap, d.MinGap)
	set(&p.Settle, d.Settle)
	set(&p.BaselineWindow, d.BaselineWindow)
	set(&p.TrustWindow, d.TrustWindow)
	for _, f := range []struct{ v, def *int }{
		{&p.QuietFrames, &d.QuietFrames}, {&p.BaselineFrames, &d.BaselineFrames},
		{&p.QuietBytes, &d.QuietBytes}, {&p.ChangeBytes, &d.ChangeBytes},
	} {
		if *f.v <= 0 {
			*f.v = *f.def
		}
	}
	if p.ChangeRatio <= 1 {
		p.ChangeRatio = d.ChangeRatio
	}
	return p
}

// frameSample is one video frame as the meter saw it arrive.
type frameSample struct {
	at    time.Time
	bytes int
}

// meterSize is how many recent frames the meter keeps: more than a second at 60 fps, which covers a baseline window,
// a hold and a signal timeout.
const meterSize = 128

// frameMeter keeps the sizes of the latest video frames and wakes waiters on each new one. It is safe for concurrent
// use: add runs on the stream's receive goroutine.
type frameMeter struct {
	now func() time.Time

	mu      sync.Mutex
	ring    [meterSize]frameSample
	n, next int
	changed chan struct{} // closed and replaced on every frame
}

func newFrameMeter(now func() time.Time) *frameMeter {
	return &frameMeter{now: now, changed: make(chan struct{})}
}

// observe is the stream's frame observer.
func (m *frameMeter) observe(f takion.FrameStart) { m.add(f.Bytes) }

func (m *frameMeter) add(bytes int) {
	m.mu.Lock()
	m.ring[m.next] = frameSample{at: m.now(), bytes: bytes}
	m.next = (m.next + 1) % meterSize
	m.n = min(m.n+1, meterSize)
	close(m.changed)
	m.changed = make(chan struct{})
	m.mu.Unlock()
}

// since returns the frames that arrived after t, oldest first, and a channel closed on the next frame.
func (m *frameMeter) since(t time.Time) ([]frameSample, <-chan struct{}) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []frameSample
	for i := range m.n {
		f := m.ring[(m.next-m.n+i+meterSize)%meterSize]
		if f.at.After(t) {
			out = append(out, f)
		}
	}
	return out, m.changed
}

// pacer runs the adaptive steps of one session.
type pacer struct {
	cfg   Pacing
	meter *frameMeter
	log   *slog.Logger
	now   func() time.Time

	mu        sync.Mutex
	confirmed time.Time // the last confirmed press
}

// verdict is what the stream said about one press.
type verdict int

const (
	noSignal  verdict = iota // nothing to judge by: the stream sent too few frames or a busy picture
	changed                  // a frame above the threshold came
	unchanged                // the picture stayed static
)

func (v verdict) String() string {
	return [...]string{"no signal", "changed", "unchanged"}[v]
}

// tapFunc presses and releases a button; pauseFunc waits, or fails when ctx or the session ends.
type (
	tapFunc   func(ctx context.Context, b ps5.Button, hold time.Duration) error
	pauseFunc func(ctx context.Context, d time.Duration) error
)

// step runs one adaptive step: tap, watch the stream, settle; or tap again once and fall back to the fixed pause.
func (p *pacer) step(ctx context.Context, st Step, tap tapFunc, pause pauseFunc) error {
	for attempt := 1; ; attempt++ {
		pressed := p.now()
		threshold, ok := p.baseline(pressed)
		if err := tap(ctx, st.Button, st.Hold); err != nil {
			return err
		}
		released := p.now()
		if !ok {
			p.log.DebugContext(ctx, "session: press paced by the fixed pause", "button", st.Button, "why", "no baseline")
			return pause(ctx, p.cfg.Fallback)
		}
		v, at, peak, err := p.watch(ctx, pressed, released.Add(p.cfg.SignalTimeout), threshold)
		if err != nil {
			return err
		}
		p.log.DebugContext(ctx, "session: press", "button", st.Button, "attempt", attempt, "verdict", v,
			"threshold_bytes", threshold, "peak_bytes", peak, "after", at.Sub(pressed))
		if v == changed {
			p.mu.Lock()
			p.confirmed = released
			p.mu.Unlock()
			return p.settle(ctx, at, released, threshold, pause)
		}
		if st.Retry && attempt == 1 && v == unchanged && p.trusted(pressed) {
			p.log.DebugContext(ctx, "session: the press did not show, pressing it again", "button", st.Button)
			continue
		}
		return pause(ctx, max(p.cfg.Fallback-p.now().Sub(released), 0))
	}
}

// baseline returns the threshold of a change for a press at t, from the last BaselineFrames frames before it; ok is
// false when they are too few or the picture is too busy to tell a change.
func (p *pacer) baseline(t time.Time) (threshold int, ok bool) {
	frames, _ := p.meter.since(t.Add(-p.cfg.BaselineWindow))
	for len(frames) > 0 && frames[len(frames)-1].at.After(t) {
		frames = frames[:len(frames)-1]
	}
	if len(frames) < p.cfg.BaselineFrames {
		return 0, false
	}
	largest := 0
	for _, f := range frames[len(frames)-p.cfg.BaselineFrames:] {
		largest = max(largest, f.bytes)
	}
	if largest > p.cfg.QuietBytes {
		return 0, false
	}
	return max(largest+p.cfg.ChangeBytes, int(float64(largest)*p.cfg.ChangeRatio)), true
}

// watch waits until a frame after pressed reaches threshold, or until deadline. at is when that frame came; peak is
// the largest frame seen. A watch that saw no frame at all says noSignal.
func (p *pacer) watch(ctx context.Context, pressed, deadline time.Time, threshold int) (v verdict, at time.Time, peak int, err error) {
	timer := time.NewTimer(max(deadline.Sub(p.now()), 0))
	defer timer.Stop()
	for {
		frames, next := p.meter.since(pressed)
		for _, f := range frames {
			peak = max(peak, f.bytes)
			if f.bytes >= threshold {
				return changed, f.at, peak, nil
			}
		}
		select {
		case <-next:
		case <-timer.C:
			frames, _ = p.meter.since(pressed)
			for _, f := range frames {
				peak = max(peak, f.bytes)
				if f.bytes >= threshold {
					return changed, f.at, peak, nil
				}
			}
			if len(frames) == 0 {
				return noSignal, time.Time{}, peak, nil
			}
			return unchanged, time.Time{}, peak, nil
		case <-ctx.Done():
			return noSignal, time.Time{}, peak, ctx.Err()
		}
	}
}

// settle waits until QuietFrames frames in a row after the change are below threshold, at most Settle after the
// change, and at least MinGap after the release.
func (p *pacer) settle(ctx context.Context, change, released time.Time, threshold int, pause pauseFunc) error {
	limit := time.NewTimer(max(change.Add(p.cfg.Settle).Sub(p.now()), 0))
	defer limit.Stop()
wait:
	for {
		frames, next := p.meter.since(change)
		quiet := 0
		for _, f := range frames {
			if f.bytes < threshold {
				quiet++
			} else {
				quiet = 0
			}
		}
		if quiet >= p.cfg.QuietFrames {
			break
		}
		select {
		case <-next:
		case <-limit.C:
			break wait
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return pause(ctx, max(p.cfg.MinGap-p.now().Sub(released), 0))
}

// trusted reports whether a press of this session showed on the stream recently enough to believe the stream now.
func (p *pacer) trusted(t time.Time) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return !p.confirmed.IsZero() && t.Sub(p.confirmed) <= p.cfg.TrustWindow
}
