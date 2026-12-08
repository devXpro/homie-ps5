package session

import (
	"context"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/devXpro/homie-ps5/ps5"
	"github.com/devXpro/homie-ps5/ps5/takion"
)

// fakeAV plays the video side of a console for the pacer: a frame every frameEvery, small while the picture is
// static, and a few large ones shortly after a press that arrives. lose makes the next presses vanish, as the
// console's UI drops them during an animation; black makes every press show nothing, as a streaming app's picture.
type fakeAV struct {
	meter *frameMeter

	mu      sync.Mutex
	static  int // bytes of a static frame
	pending int // large frames still to send
	lose    int
	black   bool
	off     bool // sends no frames at all
	taps    []ps5.Button
}

const (
	frameEvery  = 5 * time.Millisecond
	fakeLatency = 20 * time.Millisecond
	bigFrame    = 6000
)

func newFakeAV(t *testing.T) *fakeAV {
	f := &fakeAV{meter: newFrameMeter(time.Now), static: 300}
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		tick := time.NewTicker(frameEvery)
		defer tick.Stop()
		for {
			select {
			case <-stop:
				return
			case <-tick.C:
			}
			f.mu.Lock()
			bytes, off := f.static, f.off
			if f.pending > 0 {
				bytes = bigFrame
				f.pending--
			}
			f.mu.Unlock()
			if !off {
				f.meter.observe(takion.FrameStart{Units: 1, Bytes: bytes})
			}
		}
	}()
	t.Cleanup(func() {
		close(stop)
		<-done
	})
	return f
}

func (f *fakeAV) tap(ctx context.Context, b ps5.Button, hold time.Duration) error {
	f.mu.Lock()
	f.taps = append(f.taps, b)
	lost := f.lose > 0 || f.black
	if f.lose > 0 {
		f.lose--
	}
	f.mu.Unlock()
	if !lost {
		time.AfterFunc(fakeLatency, func() {
			f.mu.Lock()
			f.pending = 3
			f.mu.Unlock()
		})
	}
	return pause(ctx, max(hold, time.Millisecond))
}

func (f *fakeAV) set(fn func(f *fakeAV)) {
	f.mu.Lock()
	fn(f)
	f.mu.Unlock()
}

func (f *fakeAV) tapped() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.taps)
}

func pause(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// testPacing is fast, with wide margins for a loaded test machine.
var testPacing = Pacing{
	Fallback:       250 * time.Millisecond,
	SignalTimeout:  150 * time.Millisecond,
	MinGap:         10 * time.Millisecond,
	Settle:         100 * time.Millisecond,
	QuietFrames:    2,
	BaselineWindow: 100 * time.Millisecond,
	BaselineFrames: 2,
	QuietBytes:     4000,
	ChangeBytes:    800,
	ChangeRatio:    2,
	TrustWindow:    5 * time.Second,
}

func newTestPacer(av *fakeAV) *pacer {
	return &pacer{cfg: testPacing.withDefaults(), meter: av.meter, log: slog.New(slog.NewTextHandler(io.Discard, nil)), now: time.Now}
}

// press runs one adaptive step and returns how long it took.
func press(t *testing.T, p *pacer, av *fakeAV, retry bool) time.Duration {
	t.Helper()
	begin := time.Now()
	if err := p.step(t.Context(), Step{Button: ps5.ButtonRight, Hold: time.Millisecond, Retry: retry}, av.tap, pause); err != nil {
		t.Fatal(err)
	}
	return time.Since(begin)
}

func warmUp() { time.Sleep(150 * time.Millisecond) } // a baseline of static frames

func TestPacingConfirmed(t *testing.T) {
	av := newFakeAV(t)
	p := newTestPacer(av)
	warmUp()
	took := press(t, p, av, true)
	if av.tapped() != 1 {
		t.Errorf("%d taps, want 1", av.tapped())
	}
	if !p.trusted(time.Now()) {
		t.Error("a confirmed press does not make the stream trusted")
	}
	if took >= testPacing.Fallback {
		t.Errorf("a confirmed press took %v, not faster than the fallback %v", took, testPacing.Fallback)
	}
	// Back to back, as on a keyboard: the change of one press is not in the baseline of the next, so each is
	// confirmed once and none is pressed again.
	begin := time.Now()
	for range 5 {
		press(t, p, av, true)
	}
	if av.tapped() != 6 {
		t.Errorf("%d taps, want 6", av.tapped())
	}
	if took := time.Since(begin); took >= 5*testPacing.Fallback {
		t.Errorf("five confirmed presses took %v, not faster than the fallback", took)
	}
}

func TestPacingLostPressIsRepeated(t *testing.T) {
	av := newFakeAV(t)
	p := newTestPacer(av)
	warmUp()
	press(t, p, av, true) // confirmed: the stream is trusted now
	av.set(func(f *fakeAV) { f.lose = 1 })
	time.Sleep(50 * time.Millisecond)
	press(t, p, av, true)
	if av.tapped() != 3 {
		t.Errorf("%d taps, want 3: the lost press once more", av.tapped())
	}
	// Lost twice: pressed twice, then on, no third time.
	av.set(func(f *fakeAV) { f.lose = 2 })
	time.Sleep(50 * time.Millisecond)
	press(t, p, av, true)
	if av.tapped() != 5 {
		t.Errorf("%d taps, want 5: one repeat only", av.tapped())
	}
}

func TestPacingNoRepeat(t *testing.T) {
	for name, tc := range map[string]struct {
		trust bool // a confirmed press first
		retry bool
		setup func(f *fakeAV)
	}{
		"step without Retry":      {trust: true, retry: false, setup: func(f *fakeAV) { f.lose = 1 }},
		"stream not trusted yet":  {trust: false, retry: true, setup: func(f *fakeAV) { f.lose = 1 }},
		"black picture":           {trust: false, retry: true, setup: func(f *fakeAV) { f.black = true }},
		"no frames":               {trust: true, retry: true, setup: func(f *fakeAV) { f.off = true; f.lose = 1 }},
		"picture too busy to say": {trust: true, retry: true, setup: func(f *fakeAV) { f.static = 9000; f.lose = 1 }},
	} {
		t.Run(name, func(t *testing.T) {
			av := newFakeAV(t)
			p := newTestPacer(av)
			warmUp()
			if tc.trust {
				press(t, p, av, true)
			}
			before := av.tapped()
			av.set(tc.setup)
			time.Sleep(testPacing.BaselineWindow + 50*time.Millisecond) // the baseline of the new picture
			took := press(t, p, av, tc.retry)
			if n := av.tapped() - before; n != 1 {
				t.Errorf("%d taps, want 1", n)
			}
			if took < testPacing.Fallback {
				t.Errorf("took %v: an unconfirmed press must wait the fallback %v", took, testPacing.Fallback)
			}
		})
	}
}

func TestPacingDefaults(t *testing.T) {
	d := DefaultPacing()
	if got := (Pacing{}).withDefaults(); got != d {
		t.Errorf("zero Pacing = %+v, want %+v", got, d)
	}
	if d.Fallback != DefaultWait {
		t.Errorf("the fallback %v is not DefaultWait %v", d.Fallback, DefaultWait)
	}
	custom := Pacing{Fallback: time.Second, ChangeRatio: 3}.withDefaults()
	if custom.Fallback != time.Second || custom.ChangeRatio != 3 || custom.SignalTimeout != d.SignalTimeout {
		t.Errorf("custom = %+v", custom)
	}
}

func TestFrameMeter(t *testing.T) {
	m := newFrameMeter(time.Now)
	start := time.Now()
	for i := range meterSize + 10 {
		m.add(i)
	}
	frames, next := m.since(start.Add(-time.Second))
	if len(frames) != meterSize || frames[0].bytes != 10 || frames[len(frames)-1].bytes != meterSize+9 {
		t.Fatalf("%d frames from %d to %d", len(frames), frames[0].bytes, frames[len(frames)-1].bytes)
	}
	go m.add(1)
	select {
	case <-next:
	case <-time.After(3 * time.Second):
		t.Fatal("no wake-up on a new frame")
	}
}
