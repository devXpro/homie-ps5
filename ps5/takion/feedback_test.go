// Ported from chiaki-ng test/feedback.c (AGPL-3.0).

package takion

import (
	"bytes"
	"log/slog"
	"testing"
	"time"

	"github.com/devXpro/homie-ps5/ps5"
)

// recordPackets runs recordState from prev to now on a fresh 16-event history and formats the history after every
// pushed event, like the format_packet callback of chiaki's test: each entry is one history packet, newest event
// first.
func recordPackets(prev, now ControllerState) ([][]byte, bool) {
	h := newHistoryBuffer(feedbackHistoryBufferSize)
	var packets [][]byte
	recorded := h.recordState(&prev, &now, func() { packets = append(packets, h.format()) })
	return packets, recorded
}

func checkPackets(t *testing.T, got [][]byte, want ...string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%d packets %x, want %d", len(got), got, len(want))
	}
	for i := range want {
		if w := mustHex(t, want[i]); !bytes.Equal(got[i], w) {
			t.Fatalf("packet %d: %x, want %x", i, got[i], w)
		}
	}
}

func TestFeedbackTouchpadClickReleaseBeforeTouchUp(t *testing.T) {
	// a tap releases click and finger in the same state change; a console seeing the finger lift while the click is
	// still down keeps the finger down
	prev := IdleControllerState()
	prev.StartTouch(100, 200)
	prev.Buttons |= MaskTouchpad
	packets, recorded := recordPackets(prev, IdleControllerState())
	if !recorded {
		t.Fatal("nothing recorded")
	}
	checkPackets(t, packets,
		"80 91",                // click up
		"c0 00 06 40 c8 80 91", // then touch up
	)
}

func TestFeedbackTouchpadTouchDownBeforeClickPress(t *testing.T) {
	now := IdleControllerState()
	now.StartTouch(100, 200)
	now.Buttons |= MaskTouchpad
	packets, _ := recordPackets(IdleControllerState(), now)
	checkPackets(t, packets,
		"d0 00 06 40 c8",       // touch down
		"80 b1 d0 00 06 40 c8", // then click press
	)
}

func TestFeedbackSimultaneousL2R2OnePacketEach(t *testing.T) {
	// the console applies only the newest event of a packet, so L2 sharing a packet with R2 got lost
	now := IdleControllerState()
	now.L2 = 0xff
	now.R2 = 0xff
	packets, _ := recordPackets(IdleControllerState(), now)
	checkPackets(t, packets,
		"80 86 ff",          // L2
		"80 87 ff 80 86 ff", // then R2
	)
}

func TestFeedbackNoChangeNoPacket(t *testing.T) {
	packets, recorded := recordPackets(IdleControllerState(), IdleControllerState())
	if recorded || len(packets) != 0 {
		t.Fatalf("recorded %v, packets %x", recorded, packets)
	}
}

func TestFeedbackOrder(t *testing.T) {
	// releases, touch changes, presses, then the triggers
	prev := IdleControllerState()
	prev.Buttons = MaskCircle
	prev.StartTouch(16, 1)
	prev.R2 = 0x40
	now := IdleControllerState()
	now.TouchIDNext = 1
	now.Touches[0] = Touch{ID: 0, X: 17, Y: 1} // the finger moved
	now.Buttons = MaskCross
	now.L2 = 0x80
	packets, _ := recordPackets(prev, now)
	checkPackets(t, packets,
		"80 89 00",
		"d0 00 01 10 01 80 89 00",
		"80 88 ff d0 00 01 10 01 80 89 00",
		"80 86 80 80 88 ff d0 00 01 10 01 80 89 00",
		"80 87 00 80 86 80 80 88 ff d0 00 01 10 01 80 89 00",
	)
}

func TestButtonEvents(t *testing.T) {
	// chiaki_feedback_history_event_set_button: d-pad, face buttons, shoulders and triggers carry the state as a third
	// byte; the others have a code for pressed and one for released
	cases := map[ps5.Button][2]string{
		ps5.ButtonUp:       {"80 80 ff", "80 80 00"},
		ps5.ButtonDown:     {"80 81 ff", "80 81 00"},
		ps5.ButtonLeft:     {"80 82 ff", "80 82 00"},
		ps5.ButtonRight:    {"80 83 ff", "80 83 00"},
		ps5.ButtonCross:    {"80 88 ff", "80 88 00"},
		ps5.ButtonCircle:   {"80 89 ff", "80 89 00"},
		ps5.ButtonSquare:   {"80 8a ff", "80 8a 00"},
		ps5.ButtonTriangle: {"80 8b ff", "80 8b 00"},
		ps5.ButtonL1:       {"80 84 ff", "80 84 00"},
		ps5.ButtonR1:       {"80 85 ff", "80 85 00"},
		ps5.ButtonL2:       {"80 86 ff", "80 86 00"},
		ps5.ButtonR2:       {"80 87 ff", "80 87 00"},
		ps5.ButtonL3:       {"80 af", "80 8f"},
		ps5.ButtonR3:       {"80 b0", "80 90"},
		ps5.ButtonOptions:  {"80 ac", "80 8c"},
		ps5.ButtonCreate:   {"80 ad", "80 8d"},
		ps5.ButtonPS:       {"80 ae", "80 8e"},
		ps5.ButtonTouchpad: {"80 b1", "80 91"},
	}
	if len(cases) != len(ps5.Buttons) {
		t.Fatalf("%d cases for %d buttons", len(cases), len(ps5.Buttons))
	}
	for _, b := range ps5.Buttons {
		want, ok := cases[b]
		if !ok {
			t.Fatalf("no case for %q", b)
		}
		mask, ok := ButtonMask(b)
		if !ok {
			t.Fatalf("no mask for %q", b)
		}
		for i, state := range []uint8{0xff, 0} {
			e, err := buttonEvent(mask, state)
			if err != nil {
				t.Fatalf("%q: %v", b, err)
			}
			if w := mustHex(t, want[i]); !bytes.Equal(e.bytes(), w) {
				t.Fatalf("%q state %#x: %x, want %x", b, state, e.bytes(), w)
			}
		}
	}
	if e, err := buttonEvent(MaskL2, 0x42); err != nil || !bytes.Equal(e.bytes(), []byte{0x80, 0x86, 0x42}) {
		t.Fatalf("half-pressed L2: %x, %v", e.bytes(), err)
	}
	if _, err := buttonEvent(1<<18, 0xff); err == nil {
		t.Fatal("unknown button accepted")
	}
	if _, ok := ButtonMask("select"); ok {
		t.Fatal("a mask for a button the PS5 does not have")
	}
}

func TestPressRelease(t *testing.T) {
	s := IdleControllerState()
	for _, b := range ps5.Buttons {
		if err := s.Press(b); err != nil {
			t.Fatal(err)
		}
	}
	if s.Buttons != 0xffff || s.L2 != 0xff || s.R2 != 0xff {
		t.Fatalf("all pressed: buttons %#x, l2 %#x, r2 %#x", s.Buttons, s.L2, s.R2)
	}
	for _, b := range ps5.Buttons {
		if err := s.Release(b); err != nil {
			t.Fatal(err)
		}
	}
	idle := IdleControllerState()
	if !s.Equal(&idle) {
		t.Fatalf("all released: %+v", s)
	}
	if err := s.Press("select"); err == nil {
		t.Fatal("pressed a button the PS5 does not have")
	}
}

func TestTouchEvent(t *testing.T) {
	cases := []struct {
		down bool
		id   int8
		x, y uint16
		want string
	}{
		{true, 0, 100, 200, "d0 00 06 40 c8"},
		{false, 0, 100, 200, "c0 00 06 40 c8"},
		{true, 5, 1919, 941, "d0 05 77 f3 ad"},
		{false, 0x7f, 0, 0, "c0 7f 00 00 00"},
	}
	for _, c := range cases {
		e := touchEvent(c.down, c.id, c.x, c.y)
		if w := mustHex(t, c.want); !bytes.Equal(e.bytes(), w) {
			t.Fatalf("%+v: %x, want %x", c, e.bytes(), w)
		}
	}
}

func TestTouchSlots(t *testing.T) {
	s := IdleControllerState()
	a := s.StartTouch(1, 2)
	b := s.StartTouch(3, 4)
	if a != 0 || b != 1 || s.StartTouch(5, 6) != -1 {
		t.Fatalf("ids %d %d", a, b)
	}
	s.SetTouchPos(1, 7, 8)
	if s.Touches[1] != (Touch{X: 7, Y: 8, ID: 1}) {
		t.Fatalf("moved touch %+v", s.Touches[1])
	}
	s.StopTouch(0)
	if s.Touches[0].ID != -1 {
		t.Fatal("touch not stopped")
	}
	// the free slot takes the next ID, not the freed one
	if c := s.StartTouch(9, 9); c != 2 || s.Touches[0].ID != 2 {
		t.Fatalf("reused slot got id %d", c)
	}
}

func TestHistoryBufferRing(t *testing.T) {
	h := newHistoryBuffer(4)
	for i := range uint8(6) {
		e, _ := buttonEvent(MaskCross, i)
		h.push(e)
	}
	// newest first, the two oldest gone
	want := mustHex(t, "80 88 05 80 88 04 80 88 03 80 88 02")
	if h.len != 4 || !bytes.Equal(h.format(), want) {
		t.Fatalf("len %d, %x, want %x", h.len, h.format(), want)
	}
}

func TestFeedbackStateIdle(t *testing.T) {
	s := IdleControllerState()
	v9 := make([]byte, feedbackStateSizeV9)
	formatFeedbackStateV9(v9, &s)
	want := mustHex(t, "a0 ff7f ff7f ff7f ff7f 9999 ff7f fef7ef1f 0000 0000 0000 0000")
	if !bytes.Equal(v9, want) {
		t.Fatalf("v9 %x, want %x", v9, want)
	}
	v12 := make([]byte, feedbackStateSizeV12)
	formatFeedbackStateV12(v12, &s)
	if !bytes.Equal(v12, append(want, 0, 0, 1)) {
		t.Fatalf("v12 %x", v12)
	}
}

func TestFeedbackStateValues(t *testing.T) {
	s := IdleControllerState()
	s.LeftX, s.LeftY, s.RightX, s.RightY = 0x1234, -1, -32768, 0x7fff
	s.GyroX, s.GyroY = 30, -30
	s.AccelX, s.AccelY, s.AccelZ = 5, -5, 1
	s.OrientX, s.OrientY, s.OrientZ, s.OrientW = 0.5, 0.5, 0.5, 0.5
	buf := make([]byte, feedbackStateSizeV12)
	formatFeedbackStateV12(buf, &s)
	// gyro and accelerometer little-endian; the quaternion: largest is x (the first of equals), positive, then
	// (0.5+sqrt(1/2)) * 511/(2*sqrt(1/2)) = 436 for each of y, z, w; the sticks big-endian
	want := mustHex(t, "a0 ffff 0000 ff7f ffff 0000 9999 a04d9b36 1234 ffff 8000 7fff 000001")
	if !bytes.Equal(buf, want) {
		t.Fatalf("%x, want %x", buf, want)
	}
	if q := compressQuat([4]float32{0, 0, -1, 0}); q != 0x1feff7fd {
		t.Fatalf("compressQuat(-z) = %#x", q)
	}
}

// fakeFeedbackTransport records what the feedback sender sends.
type fakeFeedbackTransport struct {
	states  chan sentState
	history chan sentHistory
}

type sentState struct {
	seqNum uint16
	state  ControllerState
}

type sentHistory struct {
	seqNum     uint16
	eventCount uint8
	payload    []byte
}

func newFakeFeedbackTransport() *fakeFeedbackTransport {
	return &fakeFeedbackTransport{states: make(chan sentState, 256), history: make(chan sentHistory, 256)}
}

func (f *fakeFeedbackTransport) sendFeedbackState(seqNum uint16, s *ControllerState) error {
	select {
	case f.states <- sentState{seqNum, *s}:
	default:
	}
	return nil
}

func (f *fakeFeedbackTransport) sendFeedbackHistory(seqNum uint16, eventCount uint8, payload []byte) error {
	select {
	case f.history <- sentHistory{seqNum, eventCount, bytes.Clone(payload)}:
	default:
	}
	return nil
}

func (f *fakeFeedbackTransport) nextHistory(t *testing.T) sentHistory {
	t.Helper()
	select {
	case h := <-f.history:
		return h
	case <-time.After(2 * time.Second):
		t.Fatal("no history packet")
		return sentHistory{}
	}
}

func (f *fakeFeedbackTransport) nextState(t *testing.T) sentState {
	t.Helper()
	select {
	case s := <-f.states:
		return s
	case <-time.After(2 * time.Second):
		t.Fatal("no feedback state")
		return sentState{}
	}
}

func checkHistory(t *testing.T, got sentHistory, seqNum uint16, eventCount uint8, payload string) {
	t.Helper()
	if w := mustHex(t, payload); got.seqNum != seqNum || got.eventCount != eventCount || !bytes.Equal(got.payload, w) {
		t.Fatalf("history seq %d count %d %x, want seq %d count %d %x",
			got.seqNum, got.eventCount, got.payload, seqNum, eventCount, w)
	}
}

func TestFeedbackSenderHistory(t *testing.T) {
	tr := newFakeFeedbackTransport()
	f := newFeedbackSender(slog.New(slog.DiscardHandler), tr)
	f.start()
	defer f.stop()

	f.update(func(s *ControllerState) { _ = s.Press(ps5.ButtonCross) })
	f.update(func(s *ControllerState) { _ = s.Release(ps5.ButtonCross) })
	f.update(func(*ControllerState) {}) // no change, no event

	// one packet per event, numbered by its newest event, earlier events repeated
	checkHistory(t, tr.nextHistory(t), 0, 1, "80 88 ff")
	checkHistory(t, tr.nextHistory(t), 1, 2, "80 88 00 80 88 ff")
	// then the tail: the newest packet again, unchanged, four times
	for range feedbackHistoryTail {
		checkHistory(t, tr.nextHistory(t), 1, 2, "80 88 00 80 88 ff")
	}
	select {
	case h := <-tr.history:
		t.Fatalf("a fifth repeat: %+v", h)
	case <-time.After(300 * time.Millisecond):
	}

	// buttons alone do not send a state; the 200 ms timer does, numbered from 0
	s := tr.nextState(t)
	if s.seqNum != 0 || s.state.Buttons != 0 {
		t.Fatalf("state %+v", s)
	}
}

func TestFeedbackSenderStickSendsState(t *testing.T) {
	tr := newFakeFeedbackTransport()
	f := newFeedbackSender(slog.New(slog.DiscardHandler), tr)
	f.start()
	defer f.stop()

	st := IdleControllerState()
	st.LeftX = 0x1000
	start := time.Now()
	f.setControllerState(st)
	s := tr.nextState(t)
	if s.state.LeftX != 0x1000 {
		t.Fatalf("state %+v", s)
	}
	if d := time.Since(start); d > 150*time.Millisecond {
		t.Logf("the stick change took %v to go out", d) // only informative: a loaded test machine may be slow
	}
	if got := f.controllerState(); got.LeftX != 0x1000 {
		t.Fatalf("controllerState %+v", got)
	}
	select {
	case h := <-tr.history:
		t.Fatalf("a stick made a history packet: %+v", h)
	default:
	}
}

func TestFeedbackSenderTrimsHistory(t *testing.T) {
	tr := newFakeFeedbackTransport()
	f := newFeedbackSender(slog.New(slog.DiscardHandler), tr)
	// not started: the packets stay queued
	for i := range uint8(10) {
		f.update(func(s *ControllerState) { s.L2 = i + 1 })
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.queue) != 10 {
		t.Fatalf("%d packets queued", len(f.queue))
	}
	// the ninth packet repeats the eight events before it, the tenth again only eight
	if p := f.queue[8]; p.seqNum != 8 || p.eventCount != 9 || len(p.payload) != 9*3 {
		t.Fatalf("ninth packet %+v", p)
	}
	if p := f.queue[9]; p.seqNum != 9 || p.eventCount != 9 || p.payload[2] != 10 || p.payload[len(p.payload)-1] != 2 {
		t.Fatalf("tenth packet %+v", p)
	}
}
