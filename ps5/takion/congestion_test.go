// Ported from chiaki-ng lib/src/packetstats.c and lib/src/congestioncontrol.c (AGPL-3.0); chiaki-ng has no tests
// for them, so the expectations are worked out from its code.

package takion

import (
	"math"
	"testing"
)

func TestPacketStats(t *testing.T) {
	var s packetStats
	s.pushGeneration(10, 2)
	s.pushGeneration(5, 0)
	for _, n := range []uint16{1, 2, 5} {
		s.pushSeq(n)
	}
	// sequence numbers: 0 to 5 is 5 expected, 3 arrived, 2 lost
	if r, l := s.get(); r != 15+3 || l != 2+2 {
		t.Fatalf("received %d, lost %d", r, l)
	}
	// get starts a new interval from the highest sequence number
	if r, l := s.get(); r != 0 || l != 0 {
		t.Fatalf("after reset: received %d, lost %d", r, l)
	}
	s.pushSeq(4) // older than the maximum: counted, the maximum stays
	s.pushSeq(9)
	if r, l := s.get(); r != 2 || l != 2 {
		t.Fatalf("received %d, lost %d", r, l)
	}
	// more arrived than the span: chiaki-ng then reports the span as lost
	s.pushSeq(10)
	s.pushSeq(10)
	s.pushSeq(10)
	if r, l := s.get(); r != 3 || l != 1 {
		t.Fatalf("received %d, lost %d", r, l)
	}
}

func TestPacketStatsSeqWrap(t *testing.T) {
	// the maximum wraps past the minimum: C computes the difference in int, so it goes negative and wraps to 64 bits
	s := packetStats{seqMin: 0xfff0, seqMax: 0xfff0}
	s.pushSeq(0xfffe)
	s.pushSeq(2)
	r, l := s.get()
	if r != 2 || l != math.MaxUint64-65518+1-2 {
		t.Fatalf("received %d, lost %d", r, l)
	}
	// the report clamps such a loss to 5 %
	if p := congestionReport(r, l); p.lost == 0 || p.received == 0 {
		t.Fatalf("report %+v", p)
	}
}

func TestCongestionReport(t *testing.T) {
	cases := []struct {
		received, lost uint64
		want           congestionPacket
	}{
		{0, 0, congestionPacket{}},
		{95, 5, congestionPacket{received: 95, lost: 5}},     // exactly 5 % is below the float limit
		{90, 10, congestionPacket{received: 95, lost: 5}},    // 10 % is reported as 5 %
		{949, 51, congestionPacket{received: 950, lost: 50}}, // 5.1 %: 1000 * 0.05 truncates to 50
		{0, 7, congestionPacket{received: 7, lost: 0}},       // 7 * 0.05 truncates to 0
		{0x10005, 0, congestionPacket{received: 5}},          // the counts go out as 16 bits
	}
	for _, c := range cases {
		if got := congestionReport(c.received, c.lost); got != c.want {
			t.Fatalf("report(%d, %d) = %+v, want %+v", c.received, c.lost, got, c.want)
		}
	}
}
