// Ported from chiaki-ng lib/src/packetstats.c and lib/src/congestioncontrol.c (AGPL-3.0).

package takion

import (
	"sync"
	"time"
)

const congestionInterval = 200 * time.Millisecond

// packetLossMax caps the loss the congestion reports admit: chiaki-ng's default setting, 0.05 as a float widened to
// a double.
var packetLossMax = float64(float32(0.05))

// packetStats counts what arrived for the congestion reports (chiaki ChiakiPacketStats): generations (video frames,
// where the number of expected units is known) and sequence numbers (audio frames).
type packetStats struct {
	mu          sync.Mutex
	genReceived uint64
	genLost     uint64
	seqMin      uint16 // the maximum at the last reset
	seqMax      uint16
	seqReceived uint64
}

func (s *packetStats) pushGeneration(received, lost uint64) {
	s.mu.Lock()
	s.genReceived += received
	s.genLost += lost
	s.mu.Unlock()
}

func (s *packetStats) pushSeq(seqNum uint16) {
	s.mu.Lock()
	s.seqReceived++
	if seqNum16Gt(seqNum, s.seqMax) {
		s.seqMax = seqNum
	}
	s.mu.Unlock()
}

// get returns the counts since the last reset and starts a new interval (chiaki_packet_stats_get with reset).
func (s *packetStats) get() (received, lost uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	received, lost = s.genReceived, s.genLost
	// C promotes both to int: the difference goes negative, and so wraps, when the maximum went backwards
	seqDiff := uint64(int64(s.seqMax) - int64(s.seqMin)) //nolint:gosec // G115: wraps on purpose, as in chiaki-ng
	seqLost := seqDiff - s.seqReceived
	if s.seqReceived > seqDiff {
		seqLost = seqDiff // sic, chiaki-ng
	}
	received += s.seqReceived
	lost += seqLost

	s.genReceived, s.genLost = 0, 0
	s.seqMin = s.seqMax
	s.seqReceived = 0
	return received, lost
}

// congestionReport turns the counts of an interval into the packet the client sends, with the loss capped at
// packetLossMax (congestion_control_thread_func).
func congestionReport(received, lost uint64) congestionPacket {
	total := received + lost
	var loss float64
	if total > 0 {
		loss = float64(lost) / float64(total)
	}
	if loss > packetLossMax {
		lost = uint64(float64(total) * packetLossMax)
		received = total - lost
	}
	return congestionPacket{received: uint16(received & 0xffff), lost: uint16(lost & 0xffff)}
}
