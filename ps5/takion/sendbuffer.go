// Ported from chiaki-ng lib/src/takionsendbuffer.c (AGPL-3.0).

package takion

import (
	"errors"
	"log/slog"
	"sync"
	"time"
)

const (
	sendBufferSize     = 1024 // CHIAKI_TAKION_SEND_BUFFER_SIZE
	dataResendTimeout  = 200 * time.Millisecond
	dataResendWakeup   = dataResendTimeout / 2
	dataResendTriesMax = 25
)

var (
	errDisconnected     = errors.New("takion: the connection is closed")
	errSendBufferFull   = errors.New("takion: send buffer overflow")
	errSendBufferDupSeq = errors.New("takion: sequence number already in the send buffer")
)

type sentPacket struct {
	seqNum   uint32
	tries    int
	lastSend time.Time
	buf      []byte
}

// sendBuffer keeps the DATA packets the console has not acknowledged yet and sends them again every 200 ms, up to 25
// times (chiaki ChiakiTakionSendBuffer).
type sendBuffer struct {
	log  *slog.Logger
	send func([]byte) error // sends a datagram as it is
	now  func() time.Time

	mu      sync.Mutex
	packets []sentPacket
	stopped bool

	wake chan struct{}
	stop chan struct{}
	done chan struct{}
}

func newSendBuffer(log *slog.Logger, send func([]byte) error) *sendBuffer {
	b := &sendBuffer{
		log:     log,
		send:    send,
		now:     time.Now,
		packets: make([]sentPacket, 0, sendBufferSize),
		wake:    make(chan struct{}, 1),
		stop:    make(chan struct{}),
		done:    make(chan struct{}),
	}
	go b.run()
	return b
}

// close stops the resend goroutine. Pushes after it fail with errDisconnected.
func (b *sendBuffer) close() {
	b.mu.Lock()
	if b.stopped {
		b.mu.Unlock()
		<-b.done
		return
	}
	b.stopped = true
	b.packets = nil
	b.mu.Unlock()
	close(b.stop)
	<-b.done
}

// push takes a packet that has just been sent (chiaki_takion_send_buffer_push).
func (b *sendBuffer) push(seqNum uint32, buf []byte) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.stopped {
		return errDisconnected
	}
	if len(b.packets) >= sendBufferSize {
		b.log.Error("takion: send buffer overflow")
		return errSendBufferFull
	}
	for i := range b.packets {
		if b.packets[i].seqNum == seqNum {
			return errSendBufferDupSeq
		}
	}
	b.packets = append(b.packets, sentPacket{seqNum: seqNum, lastSend: b.now(), buf: buf})
	if len(b.packets) == 1 {
		// the resend goroutine sleeps without a timeout while the buffer is empty
		select {
		case b.wake <- struct{}{}:
		default:
		}
	}
	return nil
}

// ack drops every packet up to and including seqNum and returns their numbers (chiaki_takion_send_buffer_ack).
func (b *sendBuffer) ack(seqNum uint32) []uint32 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.ackLocked(seqNum)
}

func (b *sendBuffer) ackLocked(seqNum uint32) []uint32 {
	var acked []uint32
	kept := b.packets[:0]
	for _, p := range b.packets {
		if p.seqNum == seqNum || seqNum32Lt(p.seqNum, seqNum) {
			acked = append(acked, p.seqNum)
			continue
		}
		kept = append(kept, p)
	}
	clear(b.packets[len(kept):])
	b.packets = kept
	return acked
}

func (b *sendBuffer) count() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.packets)
}

func (b *sendBuffer) run() {
	defer close(b.done)
	timer := time.NewTimer(dataResendWakeup)
	defer timer.Stop()
	for {
		if b.count() > 0 {
			timer.Reset(dataResendWakeup)
			select {
			case <-b.stop:
				return
			case <-timer.C:
			}
		} else {
			select {
			case <-b.stop:
				return
			case <-b.wake:
			}
		}
		b.resend()
	}
}

// resend sends again what waited longer than 200 ms and gives up on a packet after 25 tries. Giving up acknowledges
// it like the console would, which also drops every older packet: that is what chiaki-ng does.
func (b *sendBuffer) resend() {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.now()
	for i := 0; i < len(b.packets); i++ {
		p := &b.packets[i]
		if now.Sub(p.lastSend) <= dataResendTimeout {
			continue
		}
		if p.tries >= dataResendTriesMax {
			b.log.Info("takion: giving up on a data packet", "seq_num", p.seqNum, "tries", dataResendTriesMax)
			b.ackLocked(p.seqNum)
			// chiaki-ng steps back one index after the removal (none at index 0) before the loop moves on
			if i > 0 {
				i--
			}
			continue
		}
		b.log.Debug("takion: resending a data packet", "seq_num", p.seqNum, "tries", p.tries)
		p.lastSend = now
		if err := b.send(p.buf); err != nil {
			b.log.Debug("takion: resend failed", "err", err)
		}
		p.tries++
	}
}
