// Ported from chiaki-ng lib/src/takion.c (AGPL-3.0).

package takion

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"sync"
	"sync/atomic"
	"time"
)

const (
	dataReorderQueueSizeExp  = 4 // 16 entries
	videoReorderQueueSizeExp = 6 // 64 entries
	avReorderTimeout         = 16 * time.Millisecond
	postponedPacketsMax      = 32
	handshakeTimeout         = 5 * time.Second
	handshakeTries           = 3
	receiveBufferSize        = 1500
)

// dataEntry is a received DATA chunk waiting in the reorder queue.
type dataEntry struct {
	packet  []byte // the whole datagram, for the MAC check once the console's GKCrypt is known
	payload []byte // the chunk payload inside packet: sequence number, channel, zero, data type, data
}

// connHandler takes what the receive goroutine gets out of the connection. Every call comes from that goroutine.
type connHandler interface {
	takionData(dataType DataType, data []byte)
	takionAV(p *AVPacket)
}

// conn is one Takion connection (chiaki ChiakiTakion) with encryption enabled, as the stream connection uses it:
// until the console's GKCrypt is set, MACs are not checked and AV packets wait (up to 32).
type conn struct {
	log *slog.Logger
	udp *net.UDPConn
	h   connHandler
	v12 bool

	tagLocal  uint32
	tagRemote uint32 // set by the handshake, read-only after it

	seqMu       sync.Mutex
	seqNumLocal uint32

	cryptMu     sync.Mutex // chiaki's gkcrypt_local_mutex: the local GKCrypt and the key position
	cryptLocal  *gkCrypt
	keyPosLocal uint64

	sendBuf *sendBuffer

	// owned by the receive goroutine
	cryptRemote    *gkCrypt
	cryptAvailable bool
	keyState       keyState
	dataQueue      *reorderQueue[dataEntry]
	videoQueue     *reorderQueue[AVPacket]
	headWaitStart  time.Time // zero while the head of the video queue is not missing
	headWaitSeq    uint64
	postponed      [][]byte

	lastRecv   atomic.Int64  // when the last datagram came, in Unix nanoseconds
	macDropped atomic.Uint64 // packets dropped for a wrong MAC

	closing   atomic.Bool
	closeOnce sync.Once
	done      chan struct{}
	err       error // why the receive loop ended; read after done
}

func newConn(log *slog.Logger, udp *net.UDPConn, h connHandler, version int) (*conn, error) {
	var tag [4]byte
	if _, err := rand.Read(tag[:]); err != nil {
		return nil, fmt.Errorf("takion: random tag: %w", err)
	}
	c := &conn{
		log:      log,
		udp:      udp,
		h:        h,
		v12:      version >= 12,
		tagLocal: binary.BigEndian.Uint32(tag[:]),
		done:     make(chan struct{}),
	}
	c.seqNumLocal = c.tagLocal
	c.lastRecv.Store(time.Now().UnixNano())
	return c, nil
}

// connect runs the handshake and starts the receive goroutine (takion_handshake, takion_thread_func). When it fails,
// the socket is closed and close is a no-op.
func (c *conn) connect(ctx context.Context) error {
	seqNumRemote, err := c.handshake(ctx)
	if err != nil {
		c.closeSocket()
		close(c.done)
		return err
	}
	c.dataQueue = newReorderQueue32[dataEntry](dataReorderQueueSizeExp, seqNumRemote)
	c.dataQueue.onDrop = func(seqNum uint64, _ dataEntry) {
		c.log.Debug("takion: dropping data", "seq_num", seqNum)
	}
	c.sendBuf = newSendBuffer(c.log, c.writeRaw)
	go c.receiveLoop()
	return nil
}

// deadlines makes reads during the handshake end when ctx does: a read deadline set under mu can not overwrite the
// one cancellation sets, and a cancellation after finish changes nothing.
type deadlines struct {
	udp      *net.UDPConn
	mu       sync.Mutex
	canceled bool
	finished bool
}

func (d *deadlines) cancel() {
	d.mu.Lock()
	if !d.finished {
		d.canceled = true
		_ = d.udp.SetReadDeadline(time.Unix(1, 0))
	}
	d.mu.Unlock()
}

func (d *deadlines) finish() {
	d.mu.Lock()
	d.finished = true
	_ = d.udp.SetReadDeadline(time.Time{})
	d.mu.Unlock()
}

func (d *deadlines) read(ctx context.Context, buf []byte, timeout time.Duration) (int, error) {
	d.mu.Lock()
	if d.canceled {
		d.mu.Unlock()
		return 0, ctx.Err()
	}
	_ = d.udp.SetReadDeadline(time.Now().Add(timeout))
	d.mu.Unlock()
	n, err := d.udp.Read(buf)
	if err != nil && ctx.Err() != nil {
		return 0, ctx.Err()
	}
	return n, err
}

// handshake runs INIT, INIT_ACK, COOKIE, COOKIE_ACK and returns the first sequence number to expect from the
// console, which chiaki-ng takes to be its tag (takion_handshake).
func (c *conn) handshake(ctx context.Context) (uint32, error) {
	// a receive buffer as large as the advertised window, like chiaki-ng
	if err := c.udp.SetReadBuffer(aRwnd); err != nil {
		return 0, fmt.Errorf("takion: set the receive buffer: %w", err)
	}
	d := &deadlines{udp: c.udp}
	stop := context.AfterFunc(ctx, d.cancel)
	defer stop()
	defer d.finish()

	var ack initPayload
	var err error
	for try := range handshakeTries {
		if try > 0 {
			c.log.Warn("takion: no INIT_ACK yet, sending INIT again", "attempt", try+1)
		}
		if _, werr := c.udp.Write(formatInit(c.tagLocal, c.seqNumLocal)); werr != nil {
			return 0, fmt.Errorf("takion: send INIT: %w", werr)
		}
		ack, err = c.recvInitAck(ctx, d)
		if err == nil || ctx.Err() != nil {
			break
		}
	}
	if err != nil {
		return 0, fmt.Errorf("takion: no INIT_ACK from the console: %w", err)
	}
	if ack.tag == 0 {
		return 0, errors.New("takion: the console's tag in INIT_ACK is 0")
	}
	if ack.outboundStreams == 0 || ack.inboundStreams == 0 ||
		ack.outboundStreams > inboundStreams || ack.inboundStreams < outboundStreams {
		return 0, fmt.Errorf("takion: INIT_ACK streams out of range (outbound %d, inbound %d)",
			ack.outboundStreams, ack.inboundStreams)
	}
	c.tagRemote = ack.tag

	for try := range handshakeTries {
		if try > 0 {
			c.log.Warn("takion: no COOKIE_ACK yet, sending COOKIE again", "attempt", try+1)
		}
		if _, werr := c.udp.Write(formatCookie(c.tagRemote, ack.cookie[:])); werr != nil {
			return 0, fmt.Errorf("takion: send COOKIE: %w", werr)
		}
		err = c.recvCookieAck(ctx, d)
		if err == nil || ctx.Err() != nil {
			break
		}
	}
	if err != nil {
		return 0, fmt.Errorf("takion: no COOKIE_ACK from the console: %w", err)
	}
	c.log.Debug("takion: connected")
	return c.tagRemote, nil
}

// recvInitAck reads one datagram into a buffer of exactly the INIT_ACK size, as chiaki-ng does.
func (c *conn) recvInitAck(ctx context.Context, d *deadlines) (initPayload, error) {
	buf := make([]byte, initAckPacketSize)
	n, err := d.read(ctx, buf, handshakeTimeout)
	if err != nil {
		return initPayload{}, err
	}
	return parseInitAck(buf[:n], c.tagLocal, &c.keyState)
}

// recvCookieAck reads the COOKIE_ACK, skipping one late INIT_ACK (takion_recv_message_cookie_ack).
func (c *conn) recvCookieAck(ctx context.Context, d *deadlines) error {
	buf := make([]byte, cookieAckPacketSize)
	n, err := d.read(ctx, buf, handshakeTimeout)
	if err != nil {
		return err
	}
	if n > 0xd && buf[0xd] == chunkTypeInitAck {
		c.log.Debug("takion: a second INIT_ACK, reading on for the COOKIE_ACK")
		if n, err = d.read(ctx, buf, handshakeTimeout); err != nil {
			return err
		}
	}
	return parseCookieAck(buf[:n], c.tagLocal, &c.keyState)
}

// close stops the receive goroutine and closes the socket.
func (c *conn) close() {
	c.closing.Store(true)
	c.closeSocket()
	<-c.done
}

func (c *conn) closeSocket() {
	c.closeOnce.Do(func() { _ = c.udp.Close() })
}

// setCrypt sets both GKCrypts once BANG is in. Only the receive goroutine may call it
// (chiaki_takion_set_crypt).
func (c *conn) setCrypt(local, remote *gkCrypt) {
	c.cryptMu.Lock()
	c.cryptLocal = local
	c.cryptMu.Unlock()
	c.cryptRemote = remote
}

func (c *conn) receiveLoop() {
	defer close(c.done)
	buf := make([]byte, receiveBufferSize)
	for {
		if !c.cryptAvailable && c.cryptRemote != nil {
			c.cryptAvailable = true
			c.recheckQueuedMACs()
		}
		if len(c.postponed) > 0 && c.cryptRemote != nil {
			c.log.Debug("takion: handling postponed packets", "count", len(c.postponed))
			packets := c.postponed
			c.postponed = nil
			for _, p := range packets {
				c.handlePacket(p)
			}
		}

		var deadline time.Time
		if !c.headWaitStart.IsZero() {
			remaining := avReorderTimeout - time.Since(c.headWaitStart)
			if remaining <= 0 {
				c.flushVideoQueue()
				continue
			}
			deadline = time.Now().Add(remaining)
		}
		_ = c.udp.SetReadDeadline(deadline)
		n, err := c.udp.Read(buf)
		if err != nil {
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() && !c.closing.Load() {
				c.flushVideoQueue()
				continue
			}
			if !c.closing.Load() {
				c.err = err
				c.log.Debug("takion: receive failed", "err", err)
			}
			break
		}
		c.lastRecv.Store(time.Now().UnixNano())
		if n == 0 {
			continue // chiaki-ng ends the connection on an empty datagram; nothing sends one on purpose
		}
		c.handlePacket(bytes.Clone(buf[:n]))
	}

	c.sendBuf.close()
	if c.videoQueue != nil {
		c.videoQueue.close()
	}
	c.dataQueue.close()
	c.closeSocket()
}

// handlePacket checks the MAC and dispatches by base type (takion_handle_packet). buf is owned from here on.
func (c *conn) handlePacket(buf []byte) {
	baseType := buf[0] & packetBaseTypeMask
	if err := c.checkMAC(buf); err != nil {
		c.log.Debug("takion: dropping a packet", "type", baseType, "err", err)
		return
	}
	switch baseType {
	case packetTypeControl:
		c.handleMessage(buf)
	case packetTypeVideo, packetTypeAudio:
		if c.cryptRemote == nil {
			c.postpone(buf)
			return
		}
		c.handleAV(buf)
	default:
		c.log.Debug("takion: packet of unknown type", "type", baseType)
	}
}

// checkMAC verifies the GMAC of a received packet once the console's GKCrypt is known and then commits its key_pos
// (takion_handle_packet_mac).
func (c *conn) checkMAC(buf []byte) error {
	if c.cryptRemote == nil {
		return nil
	}
	keyPos, err := readKeyPos(buf, &c.keyState)
	if err != nil {
		return err
	}
	mac, old, err := packetMAC(c.cryptRemote, buf, keyPos)
	if err != nil {
		return err
	}
	if mac != old {
		// chiaki-ng logs each at ERROR; one warning per connection is enough to see that the keys disagree
		if c.macDropped.Add(1) == 1 {
			c.log.Warn("takion: dropping packets with a wrong MAC", "type", buf[0]&packetBaseTypeMask,
				"key_pos", keyPos)
		}
		return errMACMismatch
	}
	c.keyState.commit(keyPos)
	return nil
}

// recheckQueuedMACs checks the data packets that came before the console's GKCrypt (the receive loop of
// takion_thread_func).
func (c *conn) recheckQueuedMACs() {
	q := c.dataQueue
	for i := uint64(0); i < q.count; i++ {
		_, e, ok := q.peek(i)
		if !ok || len(e.packet) == 0 {
			continue
		}
		if err := c.checkMAC(e.packet); err != nil {
			c.log.Warn("takion: a queued data packet has an invalid MAC")
			q.dropAt(i)
		}
	}
}

func (c *conn) postpone(buf []byte) {
	if len(c.postponed) >= postponedPacketsMax {
		c.log.Debug("takion: no room to postpone a packet")
		return
	}
	c.postponed = append(c.postponed, buf)
}

func (c *conn) handleMessage(buf []byte) {
	m, err := parseMessage(buf[1:], c.tagLocal, &c.keyState)
	if err != nil {
		c.log.Debug("takion: dropping a message", "err", err)
		return
	}
	switch m.chunkType {
	case chunkTypeData:
		c.handleData(buf, m.chunkFlags, m.payload)
	case chunkTypeDataAck:
		c.handleDataAck(m.payload)
	default:
		c.log.Debug("takion: message with unknown chunk type", "chunk_type", m.chunkType)
	}
}

// handleData queues a DATA chunk and hands on whatever is in order (takion_handle_packet_message_data).
func (c *conn) handleData(packet []byte, flags byte, payload []byte) {
	if flags != 1 {
		c.log.Debug("takion: data with unexpected chunk flags", "flags", flags)
	}
	if len(payload) < dataHeaderSize {
		c.log.Debug("takion: data shorter than its header")
		return
	}
	seqNum := binary.BigEndian.Uint32(payload)
	c.dataQueue.push(uint64(seqNum), dataEntry{packet: packet, payload: payload})
	c.flushDataQueue()
}

// flushDataQueue hands on the data in order and acknowledges the last of it (takion_flush_data_queue). Nothing is
// acknowledged when nothing came out, also not a repeat of data already handed on: chiaki-ng does the same.
func (c *conn) flushDataQueue() {
	var last uint64
	ack := false
	for {
		seqNum, e, ok := c.dataQueue.pull()
		if !ok {
			break
		}
		last, ack = seqNum, true
		if len(e.payload) < dataHeaderSize {
			continue
		}
		if zero := binary.BigEndian.Uint16(e.payload[6:]); zero != 0 {
			c.log.Debug("takion: data with a nonzero word at 6", "value", zero)
		}
		switch dt := DataType(e.payload[8]); dt {
		case DataTypeProtobuf, DataTypeRumble, DataTypeTriggerEffects, DataTypePadInfo:
			c.h.takionData(dt, e.payload[dataHeaderSize:])
		default:
			c.log.Debug("takion: data of unknown type", "type", dt)
		}
	}
	if ack {
		if err := c.sendDataAck(uint32(last & 0xffffffff)); err != nil {
			c.log.Debug("takion: sending a data ack failed", "err", err)
		}
	}
}

// handleDataAck drops what the console acknowledged from the send buffer (takion_handle_packet_message_data_ack).
func (c *conn) handleDataAck(payload []byte) {
	if len(payload) != 0xc {
		c.log.Debug("takion: data ack of the wrong size", "size", len(payload))
		return
	}
	cumulative := binary.BigEndian.Uint32(payload)
	gapAckBlocks := binary.BigEndian.Uint16(payload[8:])
	dupTSNs := binary.BigEndian.Uint16(payload[0xa:])
	if len(payload) != int(gapAckBlocks)*4+0xc {
		c.log.Debug("takion: data ack with gap ack blocks", "count", gapAckBlocks)
		return
	}
	if dupTSNs != 0 {
		c.log.Debug("takion: data ack with duplicate TSNs", "count", dupTSNs)
	}
	c.sendBuf.ack(cumulative)
}

// handleAV parses a video or audio packet; audio goes on at once, video through the reorder queue
// (takion_handle_packet_av).
func (c *conn) handleAV(buf []byte) {
	p, err := parseAVPacket(c.v12, buf, &c.keyState)
	if err != nil {
		c.log.Debug("takion: dropping an AV packet", "err", err)
		return
	}
	if !p.Video {
		c.h.takionAV(&p)
		return
	}
	if c.videoQueue == nil {
		begin := p.PacketIndex
		if p.UnitIndex > 0 {
			begin = p.PacketIndex - p.UnitIndex
		}
		c.videoQueue = newReorderQueue16[AVPacket](videoReorderQueueSizeExp, begin)
		c.videoQueue.strategy = dropBegin
		c.videoQueue.onDrop = func(seqNum uint64, _ AVPacket) {
			c.log.Debug("takion: dropping a video packet", "index", seqNum)
		}
		c.headWaitStart = time.Time{}
		c.headWaitSeq = uint64(begin)
	}
	c.videoQueue.push(uint64(p.PacketIndex), p)
	c.flushVideoQueue()
}

// flushVideoQueue hands on the video packets in order. A missing packet at the head is waited for up to 16 ms, then
// skipped together with every missing one before the next packet that is there (takion_av_queue_flush_with_timeout).
func (c *conn) flushVideoQueue() {
	q := c.videoQueue
	if q == nil {
		return
	}
	now := time.Now()
	for progress := true; progress; {
		progress = false
		for {
			_, p, ok := q.pull()
			if !ok {
				break
			}
			progress = true
			c.h.takionAV(&p)
		}
		if progress {
			c.headWaitStart = time.Time{}
		}
		if q.count == 0 {
			break
		}
		if !c.headWaitStart.IsZero() && q.begin != c.headWaitSeq {
			if q.gt(q.begin, c.headWaitSeq) {
				// the missing head moved on within one loss burst: same time budget, new head
				c.headWaitSeq = q.begin
			} else {
				c.headWaitStart = now
				c.headWaitSeq = q.begin
				break
			}
		}
		if c.headWaitStart.IsZero() {
			c.headWaitStart = now
			c.headWaitSeq = q.begin
			break
		}
		if now.Sub(c.headWaitStart) <= avReorderTimeout {
			break
		}
		var skipped uint64
		for skipped < q.count {
			if _, _, ok := q.peek(skipped); ok {
				break
			}
			skipped++
		}
		if skipped >= q.count {
			break
		}
		c.log.Debug("takion: video reorder timeout, skipping missing packets", "count", skipped)
		q.skip(skipped)
		c.headWaitStart = time.Time{}
		progress = true
	}
}

func (c *conn) writeRaw(buf []byte) error {
	_, err := c.udp.Write(buf)
	return err
}

// advanceKeyPosLocked reserves key stream for a packet (chiaki_takion_crypt_advance_key_pos): the size is padded by
// its own remainder modulo 16, which is chiaki-ng's arithmetic, not a round-up. Without a local GKCrypt the
// position is 0. c.cryptMu must be held.
func (c *conn) advanceKeyPosLocked(size int) uint64 {
	if c.cryptLocal == nil || size < 0 {
		return 0
	}
	n := uint64(size)
	n += n % gkBlockSize
	pos := c.keyPosLocal
	c.keyPosLocal += n
	return pos
}

func (c *conn) advanceKeyPos(size int) uint64 {
	c.cryptMu.Lock()
	defer c.cryptMu.Unlock()
	return c.advanceKeyPosLocked(size)
}

// send writes the MAC into a control or congestion packet and sends it (chiaki_takion_send).
func (c *conn) send(buf []byte, keyPos uint64) error {
	c.cryptMu.Lock()
	_, _, err := packetMAC(c.cryptLocal, buf, keyPos)
	c.cryptMu.Unlock()
	if err != nil {
		return err
	}
	return c.writeRaw(buf)
}

// sendData sends one DATA chunk and keeps it for resending until the console acknowledges it
// (chiaki_takion_send_message_data, and _data_cont when cont is set).
func (c *conn) sendData(flags byte, channel uint16, data []byte, cont bool) error {
	keyPos := c.advanceKeyPos(len(data))
	c.seqMu.Lock()
	seqNum := c.seqNumLocal
	c.seqNumLocal++
	c.seqMu.Unlock()
	buf := formatData(c.tagRemote, keyPos, flags, seqNum, channel, data, cont)
	if err := c.send(buf, keyPos); err != nil {
		return fmt.Errorf("takion: send data: %w", err)
	}
	return c.sendBuf.push(seqNum, buf)
}

func (c *conn) sendDataAck(seqNum uint32) error {
	keyPos := c.advanceKeyPos(dataAckPacketSize)
	return c.send(formatDataAck(c.tagRemote, keyPos, seqNum), keyPos)
}

func (c *conn) sendCongestion(p congestionPacket) error {
	keyPos := c.advanceKeyPos(congestionPacketSize)
	return c.send(formatCongestion(p, keyPos), keyPos)
}

// sendFeedback encrypts the payload of a feedback packet, sets its key_pos and GMAC and sends it
// (takion_send_feedback_packet).
func (c *conn) sendFeedback(buf []byte) error {
	c.cryptMu.Lock()
	defer c.cryptMu.Unlock()
	if c.cryptLocal == nil {
		return errors.New("takion: feedback before the key exchange")
	}
	payload := buf[feedbackHeaderSize:]
	keyPos := c.advanceKeyPosLocked(len(payload) + gkBlockSize)
	c.cryptLocal.encrypt(keyPos+gkBlockSize, payload)
	binary.BigEndian.PutUint32(buf[4:], uint32(keyPos&0xffffffff))
	mac, err := c.cryptLocal.gmac(keyPos, buf)
	if err != nil {
		return err
	}
	copy(buf[8:], mac[:])
	_ = c.writeRaw(buf) // chiaki-ng ignores a failed send here
	return nil
}

func (c *conn) sendFeedbackState(seqNum uint16, s *ControllerState) error {
	var payload []byte
	if c.v12 {
		payload = make([]byte, feedbackStateSizeV12)
		formatFeedbackStateV12(payload, s)
	} else {
		payload = make([]byte, feedbackStateSizeV9)
		formatFeedbackStateV9(payload, s)
	}
	return c.sendFeedback(formatFeedback(packetTypeFeedbackState, seqNum, 0, payload))
}

// sendFeedbackHistory sends history events. The count byte is the number of events less one: the console adds one
// back (chiaki_takion_send_feedback_history).
func (c *conn) sendFeedbackHistory(seqNum uint16, eventCount uint8, payload []byte) error {
	var countLessOne uint8
	if eventCount > 0 {
		countLessOne = eventCount - 1
	}
	return c.sendFeedback(formatFeedback(packetTypeFeedbackHistory, seqNum, countLessOne, payload))
}
