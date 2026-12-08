// Ported from chiaki-ng lib/src/streamconnection.c (AGPL-3.0).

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
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/devXpro/homie-ps5/ps5"
	"github.com/devXpro/homie-ps5/ps5/takion/pb"
)

// Defaults of Config and Tap.
const (
	DefaultWidth       = 1280
	DefaultHeight      = 720
	DefaultMaxFPS      = 30
	DefaultBitrateKbps = 5000
	DefaultTapHold     = 100 * time.Millisecond
)

const (
	expectTimeout     = 5 * time.Second // EXPECT_TIMEOUT_MS
	heartbeatInterval = time.Second

	// Without Senkusha chiaki-ng streams with these fallback values (session.c).
	fallbackMTU    = 1454
	fallbackRTTms  = 1
	bigMTUOverhead = 50 // what stream_connection_send_big takes off the MTU for the network

	// Data channels chiaki-ng sends on.
	channelControl    = 1 // BIG, heartbeat, disconnect, controller connection, microphone stream info
	channelVideo      = 2 // corrupt frame reports and IDR requests
	channelStreamInfo = 9 // STREAMINFOACK

	ecdhPubKeyMax    = 128 // chiaki-ng's decode buffers for BANG
	ecdhSigMax       = 32
	audioHeaderSize  = 14 // CHIAKI_AUDIO_HEADER_SIZE
	videoProfilesMax = 8  // CHIAKI_VIDEO_PROFILES_MAX
	audioCodec       = 5  // the only audio codec chiaki-ng's audio receiver takes
)

// micAudioHeader is what chiaki-ng announces for the microphone: chiaki_audio_header_set(16, 1, 48000, 480) stored by
// chiaki_audio_header_save, which writes the bits before the channels, so the console reads 1 channel of 16 bits at
// 48 kHz with 480-sample frames.
var micAudioHeader = []byte{0x01, 0x10, 0x00, 0x00, 0xbb, 0x80, 0x00, 0x00, 0x01, 0xe0, 0x00, 0x00, 0x00, 0x01}

// ErrClosed is what a Stream returns once Close was called.
var ErrClosed = errors.New("takion: stream closed")

// DisconnectError is how a stream ends when the console disconnects it.
type DisconnectError struct {
	Reason string // as the console sent it
}

func (e *DisconnectError) Error() string {
	return fmt.Sprintf("takion: the console ended the stream (%q); start a new session to stream again", e.Reason)
}

// Config is what Dial needs. Addr, SessionID and Encrypt come from session init.
type Config struct {
	// Addr is the console's host or host:port; the port defaults to StreamPort.
	Addr string
	// SessionID is the session ID the ctrl channel of session init received.
	SessionID string
	// Encrypt is the session init cipher: chiaki-ng's chiaki_rpcrypt_encrypt after chiaki_rpcrypt_init_auth with
	// the console's nonce and the registration key, here the Encrypt method of rpcrypt.NewAuthCipher(rpcrypt.PS5,
	// nonce, morning). It encrypts plaintext at the counter and returns as many bytes; Dial calls it once.
	Encrypt func(counter uint64, plaintext []byte) []byte
	// HandshakeKey is the 16-byte key of this stream. Nil makes a random one, as chiaki-ng does for every stream.
	HandshakeKey []byte
	// Width, Height, MaxFPS and BitrateKbps are the video the launch spec asks for (H.264, SDR). Zero picks
	// DefaultWidth, DefaultHeight, DefaultMaxFPS and DefaultBitrateKbps.
	Width, Height, MaxFPS, BitrateKbps int
	// DualShock4 announces a DualShock 4 instead of a DualSense.
	DualShock4 bool
	// Logger takes the logs; nil means slog.Default(). Keys, the launch spec and the session ID are never logged.
	Logger *slog.Logger
}

func (c *Config) check() error {
	switch {
	case c.Addr == "":
		return errors.New("takion: Config.Addr is empty: pass the console's address")
	case c.SessionID == "":
		return errors.New("takion: Config.SessionID is empty: pass the session ID from session init")
	case c.Encrypt == nil:
		return errors.New("takion: Config.Encrypt is nil: pass the Encrypt method of the session init cipher")
	case c.HandshakeKey != nil && len(c.HandshakeKey) != HandshakeKeySize:
		return fmt.Errorf("takion: Config.HandshakeKey must be %d bytes, or nil for a random one", HandshakeKeySize)
	case c.Width < 0 || c.Height < 0 || c.MaxFPS < 0 || c.BitrateKbps < 0:
		return errors.New("takion: Config video values must not be negative; 0 picks the default")
	}
	return nil
}

func (c *Config) setDefaults() {
	if c.Width == 0 {
		c.Width = DefaultWidth
	}
	if c.Height == 0 {
		c.Height = DefaultHeight
	}
	if c.MaxFPS == 0 {
		c.MaxFPS = DefaultMaxFPS
	}
	if c.BitrateKbps == 0 {
		c.BitrateKbps = DefaultBitrateKbps
	}
	if c.Logger == nil {
		c.Logger = slog.Default()
	}
}

// streamAddr adds StreamPort to an address without a port.
func streamAddr(addr string) string {
	if _, _, err := net.SplitHostPort(addr); err == nil {
		return addr
	}
	host := strings.TrimSuffix(strings.TrimPrefix(addr, "["), "]")
	return net.JoinHostPort(host, strconv.Itoa(StreamPort))
}

// StreamInfo is what the console announced in STREAMINFO.
type StreamInfo struct {
	// Resolutions are the video streams, indexed by AVPacket.AdaptiveStreamIndex; at most 8.
	Resolutions []Resolution
	Audio       AudioHeader
}

// Resolution is one video stream.
type Resolution struct {
	Width, Height int
	// Header is the codec header (for H.264 the SPS and PPS) that goes before the first frame.
	Header []byte
}

// AudioHeader describes the audio stream (chiaki ChiakiAudioHeader).
type AudioHeader struct {
	Channels, Bits  uint8
	Rate, FrameSize uint32
	Unknown         uint32
}

type streamState int

const (
	stateTakionConnect streamState = iota
	stateExpectBang
	stateExpectStreamInfo
	stateIdle
)

// Stream is a running stream connection (chiaki ChiakiStreamConnection). Its methods are safe for concurrent use.
type Stream struct {
	log          *slog.Logger
	cfg          Config
	handshakeKey []byte
	ecdh         *ecdh
	conn         *conn
	stats        packetStats
	feedback     *feedbackSender
	cryptRemote  *gkCrypt   // set and used by the receive goroutine
	video        videoUnits // used by the receive goroutine
	av           atomic.Pointer[func(p *AVPacket)]
	frames       atomic.Pointer[func(f FrameStart)]

	mu                 sync.Mutex // chiaki's state_mutex
	state              streamState
	stateFinished      bool
	stateErr           error // why the current state failed
	remoteDisconnected bool
	disconnectReason   string
	streamInfoEarly    []byte
	info               StreamInfo
	notify             chan struct{} // chiaki's state_cond

	congestionStop chan struct{}
	congestionDone chan struct{}

	stop     chan struct{}
	stopOnce sync.Once
	done     chan struct{}
	err      error // why the stream ended; read after done
}

// Dial opens the stream connection and runs it up to streaming: Takion handshake, BIG, BANG with the key exchange,
// STREAMINFO. It returns when the console streams, or with an error after at most about 15 s for the handshake and
// 5 s for each of BANG and STREAMINFO, or when ctx ends. ctx only bounds Dial; Close ends the stream.
func Dial(ctx context.Context, cfg Config) (*Stream, error) {
	if err := cfg.check(); err != nil {
		return nil, err
	}
	cfg.setDefaults()
	key := bytes.Clone(cfg.HandshakeKey)
	if key == nil {
		key = make([]byte, HandshakeKeySize)
		if _, err := rand.Read(key); err != nil {
			return nil, fmt.Errorf("takion: random handshake key: %w", err)
		}
	}
	e, err := newECDH()
	if err != nil {
		return nil, err
	}

	var d net.Dialer
	nc, err := d.DialContext(ctx, "udp", streamAddr(cfg.Addr))
	if err != nil {
		return nil, fmt.Errorf("takion: open the stream socket: %w", err)
	}
	udp, ok := nc.(*net.UDPConn)
	if !ok {
		_ = nc.Close()
		return nil, errors.New("takion: the stream socket is not UDP")
	}

	s := &Stream{
		log:          cfg.Logger,
		cfg:          cfg,
		handshakeKey: key,
		ecdh:         e,
		state:        stateTakionConnect,
		notify:       make(chan struct{}, 1),
		stop:         make(chan struct{}),
		done:         make(chan struct{}),
	}
	s.conn, err = newConn(s.log, udp, s, ProtocolVersionPS5)
	if err != nil {
		_ = udp.Close()
		return nil, err
	}
	s.log.Debug("takion: connecting", "addr", udp.RemoteAddr().String())
	if err := s.conn.connect(ctx); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("%w; check that the console is on and that session init just succeeded", err)
	}
	s.startCongestion()
	if err := s.start(ctx); err != nil {
		// chiaki-ng's disconnect label: DISCONNECT goes out even when BIG went unanswered
		s.sendDisconnect()
		s.stopCongestion()
		s.conn.close()
		return nil, err
	}
	go s.run()
	s.log.Debug("takion: streaming")
	return s, nil
}

// start runs BIG, BANG and STREAMINFO (chiaki_stream_connection_run up to STATE_IDLE).
func (s *Stream) start(ctx context.Context) error {
	s.mu.Lock()
	s.state, s.stateFinished, s.stateErr = stateExpectBang, false, nil
	s.mu.Unlock()
	if err := s.sendBig(); err != nil {
		return err
	}
	if err := s.waitState(ctx, "BANG"); err != nil {
		return err
	}

	s.mu.Lock()
	s.state, s.stateFinished, s.stateErr = stateExpectStreamInfo, false, nil
	if early := s.streamInfoEarly; early != nil {
		s.streamInfoEarly = nil
		s.handleStreamInfoLocked(early)
	}
	s.mu.Unlock()
	if err := s.waitState(ctx, "STREAMINFO"); err != nil {
		return err
	}

	s.feedback = newFeedbackSender(s.log, s.conn)
	s.feedback.start()
	s.mu.Lock()
	s.state, s.stateFinished, s.stateErr = stateIdle, false, nil
	s.mu.Unlock()
	return nil
}

// waitState waits until the current state finishes, fails or the console disconnects, for at most expectTimeout
// (chiaki_cond_timedwait_pred with state_finished_cond_check). Unlike chiaki-ng it also returns as soon as the
// state fails or the connection breaks.
func (s *Stream) waitState(ctx context.Context, what string) error {
	timer := time.NewTimer(expectTimeout)
	defer timer.Stop()
	for {
		s.mu.Lock()
		finished, stateErr := s.stateFinished, s.stateErr
		disconnected, reason := s.remoteDisconnected, s.disconnectReason
		s.mu.Unlock()
		switch {
		case disconnected:
			return &DisconnectError{Reason: reason}
		case finished:
			return nil
		case stateErr != nil:
			return stateErr
		}
		select {
		case <-s.notify:
		case <-timer.C:
			if n := s.conn.macDropped.Load(); n > 0 {
				return fmt.Errorf("takion: no %s from the console within %v (%d packets were dropped for a wrong MAC); "+
					"start a new session and try again", what, expectTimeout, n)
			}
			return fmt.Errorf("takion: no %s from the console within %v; start a new session and try again", what, expectTimeout)
		case <-ctx.Done():
			return ctx.Err()
		case <-s.conn.done:
			return s.connLost()
		}
	}
}

func (s *Stream) signal() {
	select {
	case s.notify <- struct{}{}:
	default:
	}
}

func (s *Stream) connLost() error {
	if s.conn.err != nil {
		return fmt.Errorf("takion: the stream connection to the console broke (%w); start a new session", s.conn.err)
	}
	return errors.New("takion: the stream connection to the console broke; start a new session")
}

// run sends the heartbeat until the stream ends, then takes it down (the IDLE loop and the disconnect label of
// chiaki_stream_connection_run).
func (s *Stream) run() {
	ticker := time.NewTicker(heartbeatInterval)
	defer ticker.Stop()
	var cause error
	for cause == nil {
		select {
		case <-s.stop:
			cause = ErrClosed
		case <-s.conn.done:
			cause = s.connLost()
		case <-s.notify:
			s.mu.Lock()
			if s.remoteDisconnected {
				cause = &DisconnectError{Reason: s.disconnectReason}
			}
			s.mu.Unlock()
		case <-ticker.C:
			if err := s.sendProto(channelControl, heartbeatMessage()); err != nil {
				s.log.Debug("takion: sending a heartbeat failed", "err", err)
			}
		}
	}
	s.feedback.stop()
	s.sendDisconnect()
	s.stopCongestion()
	s.conn.close()
	s.err = cause
	s.log.Debug("takion: stream ended", "err", cause)
	close(s.done)
}

// Close sends DISCONNECT, stops the stream and waits until it is down. It may be called more than once; it must
// not be called from the AV handler.
func (s *Stream) Close() error {
	s.stopOnce.Do(func() { close(s.stop) })
	<-s.done
	return nil
}

// Done is closed when the stream has ended.
func (s *Stream) Done() <-chan struct{} { return s.done }

// Err says why the stream ended: ErrClosed after Close, a *DisconnectError when the console ended it, another error
// when the connection broke. It is nil while the stream runs.
func (s *Stream) Err() error {
	select {
	case <-s.done:
		return s.err
	default:
		return nil
	}
}

// LastReceived is when the last datagram came from the console. A console that went away without a word (unplugged,
// off the network) only shows by its silence: it sends something many times a second while it streams.
func (s *Stream) LastReceived() time.Time {
	return time.Unix(0, s.conn.lastRecv.Load())
}

func (s *Stream) alive() error {
	select {
	case <-s.done:
		return s.err
	case <-s.stop:
		return ErrClosed
	default:
		return nil
	}
}

// Info returns what the console announced in STREAMINFO. The slices are shared: do not change them.
func (s *Stream) Info() StreamInfo {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.info
}

// SetAVHandler sets the function that gets the video and audio packets, their payload decrypted. It runs on the
// receive goroutine: it must return quickly and must not call Close; p and p.Data are valid only during the call.
// Packets that come while no handler is set are dropped, so set it right after Dial; nil removes it.
func (s *Stream) SetAVHandler(h func(p *AVPacket)) {
	if h == nil {
		s.av.Store(nil)
		return
	}
	s.av.Store(&h)
}

// FrameStart describes a video frame by the first packet of it that arrived, before anything is decrypted or put
// together. A static screen streams small frames; a change on screen (a focus that moves) makes larger ones, which is
// what a caller can watch without decoding the video.
type FrameStart struct {
	Index uint16
	// Units is the number of source units of the frame (FEC units not counted), at least 1.
	Units int
	// Bytes is Units times the size of the packet's unit: the encoded size of the frame, give or take the padding of
	// its last unit.
	Bytes int
}

// SetFrameObserver sets the function that hears of every new video frame, whether or not an AV handler is set. It
// runs on the receive goroutine and must return quickly; nil removes it.
func (s *Stream) SetFrameObserver(fn func(f FrameStart)) {
	if fn == nil {
		s.frames.Store(nil)
		return
	}
	s.frames.Store(&fn)
}

// ControllerState returns the controller state the stream sends now.
func (s *Stream) ControllerState() ControllerState { return s.feedback.controllerState() }

// SetControllerState sets the whole controller state (chiaki_session_set_controller_state). Button and touch
// changes go to the console as feedback history events, sticks and motion as feedback state.
func (s *Stream) SetControllerState(st ControllerState) error {
	if err := s.alive(); err != nil {
		return err
	}
	s.feedback.setControllerState(st)
	return nil
}

// Tap presses a button, holds it and releases it; hold <= 0 means DefaultTapHold. Other buttons keep their state, so
// taps may run concurrently. Once pressed, the button is released even when ctx ends or the stream stops during the
// hold; Tap returns that error then. It returns when the release is queued, which the sender sends at once.
func (s *Stream) Tap(ctx context.Context, b ps5.Button, hold time.Duration) error {
	if _, ok := ButtonMask(b); !ok {
		return fmt.Errorf("takion: %q is not a controller button; use one of ps5.Buttons", b)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := s.alive(); err != nil {
		return err
	}
	if hold <= 0 {
		hold = DefaultTapHold
	}
	s.feedback.update(func(st *ControllerState) { _ = st.Press(b) })
	timer := time.NewTimer(hold)
	defer timer.Stop()
	var err error
	select {
	case <-timer.C:
	case <-ctx.Done():
		err = ctx.Err()
	case <-s.stop:
		err = ErrClosed
	case <-s.done:
		err = s.err
	}
	s.feedback.update(func(st *ControllerState) { _ = st.Release(b) })
	return err
}

// RequestIDR asks the console for a key frame (stream_connection_send_idr_request).
func (s *Stream) RequestIDR() error {
	if err := s.alive(); err != nil {
		return err
	}
	return s.sendProto(channelVideo, idrRequestMessage())
}

// ReportCorruptFrame tells the console that the frames from start to end could not be decoded
// (stream_connection_send_corrupt_frame).
func (s *Stream) ReportCorruptFrame(start, end uint16) error {
	if err := s.alive(); err != nil {
		return err
	}
	return s.sendProto(channelVideo, corruptFrameMessage(start, end))
}

// videoUnits counts the units of the video frame being received, for the congestion reports. chiaki-ng's video
// receiver pushes the counts of a frame when the next one starts (chiaki_frame_processor_report_packet_stats); this
// does the same whether or not anything takes the video.
type videoUnits struct {
	started  bool
	frame    uint16
	received uint64
	total    uint64
}

// push counts p. When p starts a new frame it returns the counts of the frame before; packets of older frames are
// not counted, as chiaki-ng drops them.
func (v *videoUnits) push(p *AVPacket) (received, lost uint64, done bool) {
	switch {
	case !v.started || seqNum16Gt(p.FrameIndex, v.frame):
		if v.started {
			received, lost, done = v.received, 0, true
			if v.total > v.received {
				lost = v.total - v.received
			}
		}
		v.started, v.frame, v.received, v.total = true, p.FrameIndex, 0, uint64(p.UnitsTotal)
	case p.FrameIndex != v.frame:
		return 0, 0, false
	}
	v.received++
	return received, lost, done
}

// takionData takes a data message from the receive goroutine (stream_connection_takion_data).
func (s *Stream) takionData(dataType DataType, data []byte) {
	if dataType != DataTypeProtobuf {
		return // rumble, pad info and trigger effects: nothing for a controller without a body
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	switch s.state {
	case stateExpectBang:
		s.handleBangLocked(data)
	case stateExpectStreamInfo:
		s.handleStreamInfoLocked(data)
	default:
		s.handleIdleLocked(data)
	}
}

// takionAV takes a video or audio packet from the receive goroutine (stream_connection_takion_av).
func (s *Stream) takionAV(p *AVPacket) {
	if p.Video {
		newFrame := !s.video.started || seqNum16Gt(p.FrameIndex, s.video.frame)
		if received, lost, done := s.video.push(p); done {
			s.stats.pushGeneration(received, lost)
		}
		if o := s.frames.Load(); o != nil && newFrame {
			(*o)(frameStart(p))
		}
	} else if !p.Haptics && audioUnitsOK(p) {
		s.stats.pushSeq(p.FrameIndex)
	}
	h := s.av.Load()
	if h == nil || s.cryptRemote == nil {
		return
	}
	s.cryptRemote.decrypt(p.KeyPos+gkBlockSize, p.Data)
	(*h)(p)
}

func frameStart(p *AVPacket) FrameStart {
	units := 1
	if p.UnitsTotal > p.UnitsFEC {
		units = int(p.UnitsTotal - p.UnitsFEC)
	}
	return FrameStart{Index: p.FrameIndex, Units: units, Bytes: units * len(p.Data)}
}

// audioUnitsOK holds the checks chiaki_audio_receiver_av_packet makes before it counts a packet for the
// congestion reports.
func audioUnitsOK(p *AVPacket) bool {
	return p.Codec == audioCodec && len(p.Data) > 0 &&
		p.AudioSourceUnits()+p.AudioFECUnits() == int(p.UnitsTotal) &&
		len(p.Data) == p.AudioUnitSize()*int(p.UnitsTotal)
}

// decodeMessage decodes a TakionMessage. Required fields are not checked except the type: protobuf-go checks them
// in every nested message, chiaki-ng's nanopb only in what it decodes.
func decodeMessage(buf []byte) (*pb.TakionMessage, error) {
	msg := &pb.TakionMessage{}
	if err := (proto.UnmarshalOptions{AllowPartial: true}).Unmarshal(buf, msg); err != nil {
		return nil, err
	}
	if msg.Type == nil {
		return nil, errors.New("takion: message without a type")
	}
	return msg, nil
}

// handleBangLocked handles a message while BANG is expected (stream_connection_takion_data_expect_bang).
func (s *Stream) handleBangLocked(buf []byte) {
	msg, err := decodeMessage(buf)
	if err == nil {
		err = checkBang(msg.GetBangPayload())
	}
	if err != nil {
		s.log.Warn("takion: undecodable message while waiting for BANG", "err", err)
		return
	}
	bang := msg.GetBangPayload()
	if msg.GetType() != pb.TakionMessage_BANG || bang == nil {
		switch msg.GetType() {
		case pb.TakionMessage_DISCONNECT:
			s.handleDisconnectLocked(msg)
			return
		case pb.TakionMessage_STREAMINFO:
			if s.streamInfoEarly == nil {
				s.log.Debug("takion: STREAMINFO before BANG, keeping it")
				s.streamInfoEarly = bytes.Clone(buf)
				return
			}
		}
		s.log.Warn("takion: expected BANG, got another message", "type", msg.GetType().String())
		return
	}
	if err := s.acceptBang(bang); err != nil {
		s.stateErr = err
	} else {
		s.stateFinished = true
	}
	s.signal()
}

// checkBang applies the limits of chiaki-ng's decode buffers: a longer key or signature fails the decode.
func checkBang(bang *pb.BangPayload) error {
	if n := len(bang.GetEcdhPubKey()); n > ecdhPubKeyMax {
		return fmt.Errorf("takion: BANG with an ECDH key of %d bytes", n)
	}
	if n := len(bang.GetEcdhSig()); n > ecdhSigMax {
		return fmt.Errorf("takion: BANG with an ECDH signature of %d bytes", n)
	}
	return nil
}

// acceptBang checks BANG, derives the ECDH secret and turns on encryption (the end of
// stream_connection_takion_data_expect_bang and stream_connection_init_crypt).
func (s *Stream) acceptBang(bang *pb.BangPayload) error {
	if !bang.GetVersionAccepted() {
		return fmt.Errorf("takion: the console did not accept protocol version %d", ProtocolVersionPS5)
	}
	if !bang.GetEncryptedKeyAccepted() {
		return errors.New("takion: the console did not accept the stream request (BANG: encrypted key not accepted); " +
			"start a new session and check the registration key")
	}
	pub, sig := bang.GetEcdhPubKey(), bang.GetEcdhSig()
	if len(pub) == 0 {
		return errors.New("takion: BANG without the console's ECDH key")
	}
	if len(sig) == 0 {
		return errors.New("takion: BANG without the console's ECDH signature")
	}
	if !ecdhVerify(s.handshakeKey, pub, sig) {
		// chiaki-ng never checks the signature; pyremoteplay refuses the stream
		s.log.Warn("takion: the console's ECDH key signature does not match the handshake key")
	}
	secret, err := s.ecdh.secret(pub)
	if err != nil {
		return err
	}
	local, err := newGKCrypt(gkIndexLocal, s.handshakeKey, secret)
	if err != nil {
		return err
	}
	remote, err := newGKCrypt(gkIndexRemote, s.handshakeKey, secret)
	if err != nil {
		return err
	}
	s.conn.setCrypt(local, remote)
	s.cryptRemote = remote
	return nil
}

// handleStreamInfoLocked handles a message while STREAMINFO is expected
// (stream_connection_takion_data_expect_streaminfo).
func (s *Stream) handleStreamInfoLocked(buf []byte) {
	msg, err := decodeMessage(buf)
	if err == nil {
		if n := len(msg.GetStreamInfoPayload().GetAudioHeader()); n > audioHeaderSize {
			err = fmt.Errorf("takion: STREAMINFO with an audio header of %d bytes", n)
		}
	}
	if err != nil {
		s.log.Warn("takion: undecodable message while waiting for STREAMINFO", "err", err)
		return
	}
	si := msg.GetStreamInfoPayload()
	if msg.GetType() != pb.TakionMessage_STREAMINFO || si == nil {
		if msg.GetType() == pb.TakionMessage_DISCONNECT {
			s.handleDisconnectLocked(msg)
			return
		}
		s.log.Warn("takion: expected STREAMINFO, got another message", "type", msg.GetType().String())
		return
	}
	if err := s.acceptStreamInfo(si); err != nil {
		s.stateErr = err
	} else {
		s.stateFinished = true
	}
	s.signal()
}

// acceptStreamInfo keeps the stream info and answers it: STREAMINFOACK, the controller, the microphone.
func (s *Stream) acceptStreamInfo(si *pb.StreamInfoPayload) error {
	info, err := parseStreamInfo(s.log, si)
	if err != nil {
		return err
	}
	s.info = info
	if err := s.sendProto(channelStreamInfo, streamInfoAckMessage()); err != nil {
		s.log.Debug("takion: sending STREAMINFOACK failed", "err", err) // chiaki-ng goes on
	}
	if err := s.sendProto(channelControl, controllerConnectionMessage(s.cfg.DualShock4)); err != nil {
		return fmt.Errorf("takion: announce the controller: %w", err)
	}
	if err := s.sendProto(channelControl, micStreamInfoMessage()); err != nil {
		return fmt.Errorf("takion: send the microphone stream info: %w", err)
	}
	return nil
}

// parseStreamInfo reads the audio header and the resolutions. A resolution without a video header is skipped, and
// so is every one after the eighth (pb_decode_resolution).
func parseStreamInfo(log *slog.Logger, si *pb.StreamInfoPayload) (StreamInfo, error) {
	var info StreamInfo
	ah := si.GetAudioHeader()
	if len(ah) != audioHeaderSize {
		return info, fmt.Errorf("takion: STREAMINFO with an audio header of %d bytes, not %d", len(ah), audioHeaderSize)
	}
	info.Audio = AudioHeader{
		Channels:  ah[0],
		Bits:      ah[1],
		Rate:      binary.BigEndian.Uint32(ah[2:]),
		FrameSize: binary.BigEndian.Uint32(ah[6:]),
		Unknown:   binary.BigEndian.Uint32(ah[0xa:]),
	}
	for _, r := range si.GetResolution() {
		if r.VideoHeader == nil {
			log.Warn("takion: STREAMINFO resolution without a video header, skipped")
			continue
		}
		if len(info.Resolutions) >= videoProfilesMax {
			log.Warn("takion: more than 8 resolutions in STREAMINFO, skipped")
			continue
		}
		info.Resolutions = append(info.Resolutions, Resolution{
			Width:  int(r.GetWidth()),
			Height: int(r.GetHeight()),
			Header: bytes.Clone(r.GetVideoHeader()),
		})
	}
	return info, nil
}

// handleIdleLocked handles a message once the stream runs (stream_connection_takion_data_idle).
func (s *Stream) handleIdleLocked(buf []byte) {
	msg, err := decodeMessage(buf)
	if err != nil {
		s.log.Debug("takion: undecodable message", "err", err)
		return
	}
	switch msg.GetType() {
	case pb.TakionMessage_DISCONNECT:
		s.handleDisconnectLocked(msg)
	case pb.TakionMessage_CONNECTIONQUALITY:
		q := msg.GetConnectionQualityPayload()
		s.log.Debug("takion: connection quality", "target_bitrate", q.GetTargetBitrate(),
			"upstream_bitrate", q.GetUpstreamBitrate(), "upstream_loss", q.GetUpstreamLoss(),
			"rtt", q.GetRtt(), "loss", q.GetLoss())
	case pb.TakionMessage_CORRUPTFRAME:
		c := msg.GetCorruptPayload()
		s.log.Debug("takion: the console reports corrupt frames", "start", c.GetStart(), "end", c.GetEnd())
	}
}

// handleDisconnectLocked takes the console's DISCONNECT (stream_connection_takion_data_handle_disconnect).
func (s *Stream) handleDisconnectLocked(msg *pb.TakionMessage) {
	reason := msg.GetDisconnectPayload().GetReason()
	s.log.Info("takion: the console disconnected", "reason", reason)
	s.remoteDisconnected = true
	s.disconnectReason = reason
	s.signal()
}

// sendProto sends a protobuf message in one DATA chunk with flags 1.
func (s *Stream) sendProto(channel uint16, msg *pb.TakionMessage) error {
	buf, err := proto.Marshal(msg)
	if err != nil {
		return fmt.Errorf("takion: encode %v: %w", msg.GetType(), err)
	}
	return s.conn.sendData(1, channel, buf, false)
}

func (s *Stream) sendDisconnect() {
	if err := s.sendProto(channelControl, disconnectMessage()); err != nil {
		s.log.Debug("takion: sending DISCONNECT failed", "err", err)
	}
}

// sendBig sends BIG: the launch spec, the session ID and the client's ECDH key (stream_connection_send_big).
func (s *Stream) sendBig() error {
	spec := launchSpec{
		mtu:          fallbackMTU,
		rtt:          fallbackRTTms,
		handshakeKey: s.handshakeKey,
		width:        s.cfg.Width,
		height:       s.cfg.Height,
		maxFPS:       s.cfg.MaxFPS,
		bitrateKbps:  s.cfg.BitrateKbps,
	}
	enc, err := encryptLaunchSpec(spec.format(), s.cfg.Encrypt)
	if err != nil {
		return err
	}
	pub, sig := s.ecdh.publicKey(s.handshakeKey)
	buf, err := proto.Marshal(bigMessage(s.cfg.SessionID, enc, pub, sig))
	if err != nil {
		return fmt.Errorf("takion: encode BIG: %w", err)
	}
	return splitBig(buf, fallbackMTU, func(flags byte, data []byte, cont bool) error {
		return s.conn.sendData(flags, channelControl, data, cont)
	})
}

// splitBig sends a message too large for one datagram the way stream_connection_send_big does: the first chunk as
// DATA, the next ones as DATA continuations without the data type byte, all with flags 0, then the rest with flags
// 1. mtu is the smaller of the two directions' MTUs. Every chunk is sent even when one fails; the last error counts,
// as in chiaki-ng.
func splitBig(buf []byte, mtu int, send func(flags byte, data []byte, cont bool) error) error {
	mtu -= bigMTUOverhead
	total, pos := len(buf), 0
	first := true
	var err error
	// the second condition implies the first; it is chiaki-ng's
	for mtu < total+26 || (mtu < total+25 && !first) {
		n := mtu - 25
		if first {
			n = mtu - 26
		}
		err = send(0, buf[pos:pos+n], !first)
		first = false
		pos += n
		total -= n
	}
	if total > 0 {
		err = send(1, buf[pos:], !first)
	}
	return err
}

// startCongestion starts the congestion reports (chiaki_congestion_control_start).
func (s *Stream) startCongestion() {
	s.congestionStop = make(chan struct{})
	s.congestionDone = make(chan struct{})
	go s.runCongestion()
}

func (s *Stream) stopCongestion() {
	close(s.congestionStop)
	<-s.congestionDone
}

// runCongestion reports every 200 ms what arrived (congestion_control_thread_func).
func (s *Stream) runCongestion() {
	defer close(s.congestionDone)
	ticker := time.NewTicker(congestionInterval)
	defer ticker.Stop()
	for {
		select {
		case <-s.congestionStop:
			return
		case <-ticker.C:
			received, lost := s.stats.get()
			if err := s.conn.sendCongestion(congestionReport(received, lost)); err != nil {
				s.log.Debug("takion: sending a congestion report failed", "err", err)
			}
		}
	}
}

// The messages chiaki-ng sends, field for field. protobuf-go writes fields in number order, as nanopb does, so the
// bytes are the same.

func bigMessage(sessionID, launchSpec string, pub, sig []byte) *pb.TakionMessage {
	return &pb.TakionMessage{
		Type: pb.TakionMessage_BIG.Enum(),
		BigPayload: &pb.BigPayload{
			ClientVersion: proto.Uint32(ProtocolVersionPS5),
			SessionKey:    proto.String(sessionID),
			LaunchSpec:    proto.String(launchSpec),
			EncryptedKey:  []byte{0, 0, 0, 0},
			EcdhPubKey:    pub,
			EcdhSig:       sig,
		},
	}
}

func heartbeatMessage() *pb.TakionMessage {
	return &pb.TakionMessage{Type: pb.TakionMessage_HEARTBEAT.Enum()}
}

func streamInfoAckMessage() *pb.TakionMessage {
	return &pb.TakionMessage{Type: pb.TakionMessage_STREAMINFOACK.Enum()}
}

func controllerConnectionMessage(dualShock4 bool) *pb.TakionMessage {
	controller := pb.ControllerConnectionPayload_DUALSENSE
	if dualShock4 {
		controller = pb.ControllerConnectionPayload_DUALSHOCK4
	}
	return &pb.TakionMessage{
		Type: pb.TakionMessage_CONTROLLERCONNECTION.Enum(),
		ControllerConnectionPayload: &pb.ControllerConnectionPayload{
			Connected:      proto.Bool(true),
			ControllerType: controller.Enum(),
		},
	}
}

func micStreamInfoMessage() *pb.TakionMessage {
	return &pb.TakionMessage{
		Type:              pb.TakionMessage_STREAMINFO.Enum(),
		StreamInfoPayload: &pb.StreamInfoPayload{AudioHeader: bytes.Clone(micAudioHeader)},
	}
}

func disconnectMessage() *pb.TakionMessage {
	return &pb.TakionMessage{
		Type:              pb.TakionMessage_DISCONNECT.Enum(),
		DisconnectPayload: &pb.DisconnectPayload{Reason: proto.String("Client Disconnecting")},
	}
}

func corruptFrameMessage(start, end uint16) *pb.TakionMessage {
	return &pb.TakionMessage{
		Type:           pb.TakionMessage_CORRUPTFRAME.Enum(),
		CorruptPayload: &pb.CorruptFramePayload{Start: proto.Uint32(uint32(start)), End: proto.Uint32(uint32(end))},
	}
}

func idrRequestMessage() *pb.TakionMessage {
	return &pb.TakionMessage{Type: pb.TakionMessage_IDRREQUEST.Enum()}
}
