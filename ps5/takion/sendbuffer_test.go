// Ported from chiaki-ng test/takion.c, test_takion_send_buffer (AGPL-3.0).

package takion

import (
	"errors"
	"log/slog"
	"math/rand/v2"
	"slices"
	"sync"
	"testing"
	"time"
)

// testSendBuffer is a send buffer without its resend goroutine, on a clock the test moves.
type testSendBuffer struct {
	*sendBuffer
	clock time.Time
	sent  []uint32 // the first data byte of every resent packet, to tell them apart
}

func newTestSendBuffer() *testSendBuffer {
	tb := &testSendBuffer{clock: time.Unix(1700000000, 0)}
	tb.sendBuffer = &sendBuffer{
		log: slog.New(slog.DiscardHandler),
		send: func(buf []byte) error {
			tb.sent = append(tb.sent, uint32(buf[0]))
			return nil
		},
		now: func() time.Time { return tb.clock },
	}
	return tb
}

func (tb *testSendBuffer) seqNums() []uint32 {
	var s []uint32
	for _, p := range tb.packets {
		s = append(s, p.seqNum)
	}
	return s
}

// simulateAck drops what an ack of ackNum drops, as seqnums_ack of chiaki's test.
func simulateAck(nums []uint32, ackNum uint32) []uint32 {
	return slices.DeleteFunc(nums, func(n uint32) bool { return n == ackNum || seqNum32Lt(n, ackNum) })
}

func TestSendBufferAck(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 2)) //nolint:gosec // G404: seeded, so that a failure can be replayed
	tb := newTestSendBuffer()

	// unique random sequence numbers, one more than fits
	seen := map[uint32]bool{}
	var nums []uint32
	for len(nums) < sendBufferSize+1 {
		n := rng.Uint32()
		if !seen[n] {
			seen[n] = true
			nums = append(nums, n)
		}
	}
	for _, n := range nums[:sendBufferSize] {
		if err := tb.push(n, []byte{0}); err != nil {
			t.Fatal(err)
		}
	}
	if err := tb.push(nums[sendBufferSize], []byte{0}); !errors.Is(err, errSendBufferFull) {
		t.Fatalf("push into a full buffer: %v", err)
	}
	nums = nums[:sendBufferSize]

	for len(nums) > 0 {
		ackNum := nums[len(nums)-1]
		switch d := rng.Uint32N(32) + 1; rng.IntN(3) {
		case 0:
			ackNum -= d
		case 2:
			ackNum += d
		}
		tb.ack(ackNum)
		nums = simulateAck(nums, ackNum)
		got := tb.seqNums()
		if len(got) != len(nums) {
			t.Fatalf("after ack %#x: %d packets, want %d", ackNum, len(got), len(nums))
		}
		for _, n := range nums {
			if !slices.Contains(got, n) {
				t.Fatalf("after ack %#x: %#x missing", ackNum, n)
			}
		}
	}
}

func TestSendBufferAckReturnsAcked(t *testing.T) {
	tb := newTestSendBuffer()
	for _, n := range []uint32{7, 5, 0xfffffffe, 6} {
		if err := tb.push(n, []byte{0}); err != nil {
			t.Fatal(err)
		}
	}
	if err := tb.push(5, []byte{5}); !errors.Is(err, errSendBufferDupSeq) {
		t.Fatalf("duplicate push: %v", err)
	}
	// 0xfffffffe is before 5 across the wrap
	if acked := tb.ack(5); !slices.Equal(acked, []uint32{5, 0xfffffffe}) {
		t.Fatalf("acked %#x", acked)
	}
	if got := tb.seqNums(); !slices.Equal(got, []uint32{7, 6}) {
		t.Fatalf("left %v", got)
	}
	if acked := tb.ack(1); acked != nil || tb.count() != 2 {
		t.Fatalf("an old ack dropped %v", acked)
	}
}

func TestSendBufferResend(t *testing.T) {
	tb := newTestSendBuffer()
	if err := tb.push(10, []byte{10}); err != nil {
		t.Fatal(err)
	}
	// exactly 200 ms is not late yet
	tb.clock = tb.clock.Add(dataResendTimeout)
	tb.resend()
	if len(tb.sent) != 0 {
		t.Fatal("resent at 200 ms")
	}
	// 25 resends, each 201 ms after the previous send
	for i := 1; i <= dataResendTriesMax; i++ {
		tb.clock = tb.clock.Add(time.Millisecond)
		tb.resend()
		if len(tb.sent) != i || tb.packets[0].tries != i {
			t.Fatalf("round %d: %d resends, tries %d", i, len(tb.sent), tb.packets[0].tries)
		}
		tb.clock = tb.clock.Add(dataResendTimeout)
	}
	// the 26th time it gives up, as if the console had acknowledged it
	tb.clock = tb.clock.Add(time.Millisecond)
	tb.resend()
	if len(tb.sent) != dataResendTriesMax || tb.count() != 0 {
		t.Fatalf("after giving up: %d resends, %d packets", len(tb.sent), tb.count())
	}
}

func TestSendBufferGiveUpSkipsNext(t *testing.T) {
	// chiaki-ng's loop: giving up on a packet acknowledges every older one too, and the packet that moves into the
	// freed index is not looked at in the same round
	tb := newTestSendBuffer()
	for _, n := range []byte{1, 2, 3} {
		if err := tb.push(uint32(n), []byte{n}); err != nil {
			t.Fatal(err)
		}
	}
	tb.clock = tb.clock.Add(dataResendTimeout + time.Millisecond)
	tb.packets[0].lastSend = tb.clock // 1 is not due
	tb.packets[1].tries = dataResendTriesMax
	tb.resend()
	if got := tb.seqNums(); !slices.Equal(got, []uint32{3}) || len(tb.sent) != 0 {
		t.Fatalf("left %v, resent %v", got, tb.sent)
	}
	tb.resend()
	if !slices.Equal(tb.sent, []uint32{3}) {
		t.Fatalf("next round resent %v", tb.sent)
	}
}

func TestSendBufferRun(t *testing.T) {
	var mu sync.Mutex
	sends := make(chan struct{}, 8)
	var sent [][]byte
	b := newSendBuffer(slog.New(slog.DiscardHandler), func(buf []byte) error {
		mu.Lock()
		sent = append(sent, buf)
		mu.Unlock()
		select {
		case sends <- struct{}{}:
		default:
		}
		return nil
	})
	if err := b.push(1, []byte{0xaa}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-sends:
	case <-time.After(2 * time.Second):
		t.Fatal("no resend")
	}
	b.ack(1)
	b.close()
	b.close() // a second close returns at once
	if err := b.push(2, []byte{0xbb}); !errors.Is(err, errDisconnected) {
		t.Fatalf("push after close: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(sent) == 0 || sent[0][0] != 0xaa {
		t.Fatalf("sent %x", sent)
	}
}
