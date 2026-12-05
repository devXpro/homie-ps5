package video

import (
	"bytes"
	"log/slog"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/devXpro/homie-ps5/ps5/takion"
)

type recFrame struct {
	index   uint16
	profile int
	data    []byte
	result  flushResult
}

// recorder keeps what a receiver hands on.
type recorder struct {
	frames  []recFrame
	corrupt []frameRange
	failed  int
	stats   [][2]uint64
}

func newTestReceiver(profiles int) (*receiver, *recorder) {
	rec := &recorder{}
	r := newReceiver(slog.New(slog.DiscardHandler), profiles)
	r.frameStats = func(received, lost uint64) { rec.stats = append(rec.stats, [2]uint64{received, lost}) }
	r.corrupt = func(start, end uint16) { rec.corrupt = append(rec.corrupt, frameRange{start, end}) }
	r.failed = func() { rec.failed++ }
	r.frame = func(index uint16, profile int, data []byte, result flushResult) {
		rec.frames = append(rec.frames, recFrame{index, profile, bytes.Clone(data), result})
	}
	return r, rec
}

func pushAll(r *receiver, pkts []takion.AVPacket) {
	for i := range pkts {
		r.push(&pkts[i])
	}
}

func (rec *recorder) indexes() []uint16 {
	var idx []uint16
	for _, f := range rec.frames {
		idx = append(idx, f.index)
	}
	return idx
}

// TestReceiverRealStream feeds the 24 packets of chiaki-ng's recorded stream: frame 1 (an IDR frame, one source unit
// and one FEC unit), frame 2 (17 source units and one FEC unit) and the first 4 of the 6 units of frame 3.
func TestReceiverRealStream(t *testing.T) {
	pkts := realPackets(t)
	frames := framesOf(pkts)
	r, rec := newTestReceiver(1)
	pushAll(r, pkts)
	if got := rec.indexes(); !slices.Equal(got, []uint16{1, 2}) {
		t.Fatalf("frames %v, want 1 and 2", got)
	}
	if !bytes.Equal(rec.frames[0].data, sourceFrame(frames[1])) || len(rec.frames[0].data) != 103 ||
		!bytes.HasPrefix(rec.frames[0].data, []byte{0, 0, 0, 1, 0x65}) {
		t.Fatalf("frame 1: %x", rec.frames[0].data)
	}
	if !bytes.Equal(rec.frames[1].data, sourceFrame(frames[2])) || rec.frames[1].result != flushSuccess {
		t.Fatal("frame 2 differs")
	}
	if len(rec.corrupt) != 0 || rec.failed != 0 {
		t.Fatalf("corrupt %v, failed %d", rec.corrupt, rec.failed)
	}

	// a packet of frame 4 ends frame 3, which misses a source unit and its only FEC unit
	r.push(&takion.AVPacket{Video: true, FrameIndex: 4, UnitsTotal: 2, UnitsFEC: 1, Data: []byte{0, 0, 0, 0, 1, 0x41}})
	if got := rec.indexes(); !slices.Equal(got, []uint16{1, 2, 4}) {
		t.Fatalf("frames %v, want 1, 2 and 4", got)
	}
	// chiaki-ng reports frame 3 twice: when FEC fails and when frame 4 starts after it
	if !slices.Equal(rec.corrupt, []frameRange{{3, 3}, {3, 3}}) || rec.failed != 1 {
		t.Fatalf("corrupt %v, failed %d", rec.corrupt, rec.failed)
	}
	if !slices.Equal(rec.stats, [][2]uint64{{2, 0}, {18, 0}, {4, 2}}) {
		t.Fatalf("stats %v", rec.stats)
	}
}

// TestReceiverRealFEC restores each lost source unit of the recorded frames from the console's own FEC unit.
func TestReceiverRealFEC(t *testing.T) {
	frames := framesOf(realPackets(t))
	for _, index := range []uint16{1, 2} {
		pkts := frames[index]
		want := sourceFrame(pkts)
		k := int(pkts[0].UnitsTotal - pkts[0].UnitsFEC)
		for drop := range k {
			r, rec := newTestReceiver(1)
			for i := range pkts {
				if i != drop {
					r.push(&pkts[i])
				}
			}
			if len(rec.frames) != 1 || !bytes.Equal(rec.frames[0].data, want) || rec.frames[0].result != flushFECSuccess {
				t.Fatalf("frame %d without unit %d: not restored", index, drop)
			}
		}
	}
}

func TestReceiverOutOfOrder(t *testing.T) {
	frames := framesOf(realPackets(t))
	pkts := slices.Clone(frames[2])
	want := sourceFrame(pkts)
	slices.Reverse(pkts) // the FEC unit first
	r, rec := newTestReceiver(1)
	pushAll(r, pkts)
	if len(rec.frames) != 1 || !bytes.Equal(rec.frames[0].data, want) {
		t.Fatal("reversed frame differs")
	}

	rng := rand.New(rand.NewPCG(3, 4)) //nolint:gosec // G404: seeded, so that a failure can be replayed
	for range 50 {
		rng.Shuffle(len(pkts), func(i, j int) { pkts[i], pkts[j] = pkts[j], pkts[i] })
		r, rec := newTestReceiver(1)
		pushAll(r, pkts)
		if len(rec.frames) != 1 || !bytes.Equal(rec.frames[0].data, want) {
			t.Fatal("shuffled frame differs")
		}
	}
}

func TestReceiverSyntheticFEC(t *testing.T) {
	_, frame := fixture(t, "testsrc.264", codecH264)
	pkts := framePackets(frame, 7, 0, 300, 3) // 10 source units, 3 FEC units
	if len(pkts) != 13 {
		t.Fatalf("%d units", len(pkts))
	}
	rng := rand.New(rand.NewPCG(5, 6)) //nolint:gosec // G404: seeded, so that a failure can be replayed
	for range 100 {
		lost := rng.Perm(len(pkts))[:3]
		var got []takion.AVPacket
		for i := range pkts {
			if !slices.Contains(lost, i) {
				got = append(got, pkts[i])
			}
		}
		rng.Shuffle(len(got), func(i, j int) { got[i], got[j] = got[j], got[i] })
		r, rec := newTestReceiver(1)
		pushAll(r, got)
		if len(rec.frames) != 1 || !bytes.Equal(rec.frames[0].data, frame) {
			t.Fatalf("units %v lost: frame not restored", lost)
		}
	}
}

func TestReceiverGapsAndOldFrames(t *testing.T) {
	frame := []byte{0, 0, 0, 1, 0x41, 0x9a, 0x01, 0x02}
	r, rec := newTestReceiver(1)
	pushAll(r, framePackets(frame, 500, 0, 6, 1)) // the first frame seen is the start: nothing before it is lost
	pushAll(r, framePackets(frame, 501, 10, 6, 1))
	pushAll(r, framePackets(frame, 504, 20, 6, 1))
	pushAll(r, framePackets(frame, 503, 30, 6, 1)) // old
	pushAll(r, framePackets(frame, 505, 40, 6, 1))
	if got := rec.indexes(); !slices.Equal(got, []uint16{500, 501, 504, 505}) {
		t.Fatalf("frames %v", got)
	}
	if !slices.Equal(rec.corrupt, []frameRange{{502, 503}}) || rec.failed != 0 {
		t.Fatalf("corrupt %v, failed %d", rec.corrupt, rec.failed)
	}
}

func TestReceiverWrap(t *testing.T) {
	frame := []byte{0, 0, 0, 1, 0x41, 0x9a}
	r, rec := newTestReceiver(1)
	for _, i := range []uint16{65534, 65535, 0, 1} {
		pushAll(r, framePackets(frame, i, i*4, 4, 1))
	}
	if got := rec.indexes(); !slices.Equal(got, []uint16{65534, 65535, 0, 1}) || len(rec.corrupt) != 0 {
		t.Fatalf("frames %v, corrupt %v", got, rec.corrupt)
	}
}

func TestReceiverBadPackets(t *testing.T) {
	frame := []byte{0, 0, 0, 1, 0x41, 0x9a, 0x01, 0x02}
	r, rec := newTestReceiver(2)

	// audio and an adaptive stream STREAMINFO did not announce are ignored
	r.push(&takion.AVPacket{FrameIndex: 1, UnitsTotal: 1, Data: []byte{1, 2, 3}})
	bad := framePackets(frame, 1, 0, 6, 1)
	for i := range bad {
		bad[i].AdaptiveStreamIndex = 2
	}
	pushAll(r, bad)
	if len(rec.frames) != 0 || r.started {
		t.Fatalf("ignored packets made frames %v", rec.indexes())
	}

	// a frame with more FEC units than units cannot start; the next frame reports it
	pushAll(r, framePackets(frame, 1, 0, 6, 1))
	pushAll(r, []takion.AVPacket{{Video: true, FrameIndex: 2, UnitsTotal: 1, UnitsFEC: 2, Data: []byte{0, 0, 1}}})
	pkts := framePackets(frame, 3, 0, 6, 1)
	for i := range pkts {
		pkts[i].AdaptiveStreamIndex = 1
	}
	pushAll(r, pkts)
	if got := rec.indexes(); !slices.Equal(got, []uint16{1, 3}) || rec.frames[1].profile != 1 {
		t.Fatalf("frames %v", rec.frames)
	}
	if !slices.Equal(rec.corrupt, []frameRange{{2, 2}}) {
		t.Fatalf("corrupt %v", rec.corrupt)
	}

	// duplicates and units bigger than the frame's unit size are refused
	pkts = framePackets(frame, 4, 0, 6, 1) // 2 source units and 1 FEC unit
	r.push(&pkts[0])
	r.push(&pkts[0])
	big := pkts[1]
	big.Data = append(slices.Clone(big.Data), 0, 0, 0)
	r.push(&big)
	if len(rec.frames) != 2 || r.fp.sourceReceived != 1 {
		t.Fatalf("frames %v, %d source units", rec.indexes(), r.fp.sourceReceived)
	}
	r.push(&pkts[2])
	if len(rec.frames) != 3 || !bytes.Equal(rec.frames[2].data, frame) || rec.frames[2].result != flushFECSuccess {
		t.Fatal("frame 4 not restored from its FEC unit")
	}
}

func TestFrameProcessorBadPadding(t *testing.T) {
	// unit 1 claims more padding than its unit has: after FEC its size cannot be restored
	units := [][]byte{
		{0, 0, 0, 0, 1, 0x65, 1, 2},
		{0xff, 0xff, 3, 4, 5, 6, 7, 8},
		make([]byte, 8),
	}
	fecEncode(units, 2, 1)
	r, rec := newTestReceiver(1)
	r.push(&takion.AVPacket{Video: true, FrameIndex: 9, UnitIndex: 0, UnitsTotal: 3, UnitsFEC: 1, Data: units[0]})
	r.push(&takion.AVPacket{Video: true, FrameIndex: 9, UnitIndex: 2, UnitsTotal: 3, UnitsFEC: 1, Data: units[2]})
	if len(rec.frames) != 0 || rec.failed != 1 || !slices.Equal(rec.corrupt, []frameRange{{9, 9}}) {
		t.Fatalf("frames %v, failed %d, corrupt %v", rec.indexes(), rec.failed, rec.corrupt)
	}

	// a source unit too short for its padding size spoils the frame too
	r, rec = newTestReceiver(1)
	r.push(&takion.AVPacket{Video: true, FrameIndex: 1, UnitIndex: 0, UnitsTotal: 3, UnitsFEC: 1, Data: []byte{0, 0, 9, 9}})
	r.push(&takion.AVPacket{Video: true, FrameIndex: 1, UnitIndex: 1, UnitsTotal: 3, UnitsFEC: 1, Data: []byte{0}})
	if len(rec.frames) != 0 || rec.failed != 1 {
		t.Fatalf("frames %v, failed %d", rec.indexes(), rec.failed)
	}
}

func TestSeqNum16(t *testing.T) {
	cases := []struct {
		a, b   uint16
		lt, gt bool
	}{
		{1, 2, true, false},
		{2, 1, false, true},
		{1, 1, false, false},
		{65535, 0, true, false},
		{0, 65535, false, true},
		{0, 32767, true, false},
		{0, 32769, false, true},
	}
	for _, c := range cases {
		if seqNum16Lt(c.a, c.b) != c.lt || seqNum16Gt(c.a, c.b) != c.gt {
			t.Fatalf("%d vs %d: lt %v gt %v", c.a, c.b, seqNum16Lt(c.a, c.b), seqNum16Gt(c.a, c.b))
		}
	}
}
