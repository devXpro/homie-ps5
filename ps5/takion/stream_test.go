// Ported from chiaki-ng lib/src/streamconnection.c (AGPL-3.0): the expected messages are worked out from what it
// sends, field for field, and from takion.proto; the fake console plays the other side of it.

package takion

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/devXpro/homie-ps5/ps5"
	"github.com/devXpro/homie-ps5/ps5/takion/pb"
)

const testSessionID = "TESTSESSION0123456789ABCDEFGHIJ"

func marshal(t *testing.T, msg *pb.TakionMessage) []byte {
	t.Helper()
	b, err := proto.Marshal(msg)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestMessageBytes(t *testing.T) {
	disconnect := append(mustHex(t, "0808 5216 0a14"), "Client Disconnecting"...)
	cases := []struct {
		name string
		msg  *pb.TakionMessage
		want []byte
	}{
		{"heartbeat", heartbeatMessage(), mustHex(t, "0803")},
		{"STREAMINFOACK", streamInfoAckMessage(), mustHex(t, "080e")},
		{"IDR request", idrRequestMessage(), mustHex(t, "0819")},
		{"disconnect", disconnectMessage(), disconnect},
		// type 21, field 22 (b2 01): connected (field 2) true, controller type (field 3) DUALSENSE 6 or DUALSHOCK4 2
		{"DualSense", controllerConnectionMessage(false), mustHex(t, "0815 b20104 1001 1806")},
		{"DualShock 4", controllerConnectionMessage(true), mustHex(t, "0815 b20104 1001 1802")},
		// type 13, field 15 (7a), audio header (field 2): bits 16 first, then 1 channel, 48000 Hz, 480 samples, 1
		{"microphone", micStreamInfoMessage(), mustHex(t, "080d 7a10 120e 0110 0000bb80 000001e0 00000001")},
		{"corrupt frame", corruptFrameMessage(1, 2), mustHex(t, "0805 3204 0801 1002")},
	}
	for _, c := range cases {
		if got := marshal(t, c.msg); !bytes.Equal(got, c.want) {
			t.Fatalf("%s: %x, want %x", c.name, got, c.want)
		}
	}

	// BIG: type 0, field 2; version 12, session ID, launch spec, four zero bytes, public key, signature
	pub, sig := bytes.Repeat([]byte{4}, 65), bytes.Repeat([]byte{5}, 32)
	got := marshal(t, bigMessage("ab", "cd", pub, sig))
	inner := mustHex(t, "080c 1202 6162 1a02 6364 2204 00000000 2a41")
	inner = append(append(append(inner, pub...), 0x32, 0x20), sig...)
	want := append([]byte{0x08, 0x00, 0x12, 0x75}, inner...) // 117 bytes inside
	if !bytes.Equal(got, want) {
		t.Fatalf("BIG %x, want %x", got, want)
	}
}

type sentChunk struct {
	flags byte
	n     int
	cont  bool
}

func TestSplitBig(t *testing.T) {
	// mtu 1454 less 50: a DATA chunk takes 1404-26 = 1378 bytes, a continuation 1404-25 = 1379
	cases := []struct {
		size int
		want []sentChunk
	}{
		{100, []sentChunk{{1, 100, false}}},
		{1378, []sentChunk{{1, 1378, false}}},
		{1379, []sentChunk{{0, 1378, false}, {1, 1, true}}},
		{1378 + 1379 + 5, []sentChunk{{0, 1378, false}, {0, 1379, true}, {1, 5, true}}},
		// the rest fits exactly into a continuation: chiaki-ng never sends the chunk with flags 1
		{1378 + 1379, []sentChunk{{0, 1378, false}, {0, 1379, true}}},
	}
	for _, c := range cases {
		buf := make([]byte, c.size)
		for i := range buf {
			buf[i] = byte(i & 0xff)
		}
		var got []sentChunk
		var joined []byte
		err := splitBig(buf, fallbackMTU, func(flags byte, data []byte, cont bool) error {
			got = append(got, sentChunk{flags, len(data), cont})
			joined = append(joined, data...)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if fmt.Sprint(got) != fmt.Sprint(c.want) || !bytes.Equal(joined, buf) {
			t.Fatalf("%d bytes: chunks %v, want %v", c.size, got, c.want)
		}
	}

	// every chunk is sent, and the last error counts
	calls := 0
	err := splitBig(make([]byte, 1379), fallbackMTU, func(byte, []byte, bool) error {
		calls++
		if calls == 1 {
			return errors.New("first failed")
		}
		return nil
	})
	if err != nil || calls != 2 {
		t.Fatalf("calls %d, err %v", calls, err)
	}
}

func TestStreamAddr(t *testing.T) {
	cases := map[string]string{
		"192.0.2.10":       "192.0.2.10:9296",
		"192.0.2.10:1234":  "192.0.2.10:1234",
		"ps5.example":      "ps5.example:9296",
		"2001:db8::1":      "[2001:db8::1]:9296",
		"[2001:db8::1]":    "[2001:db8::1]:9296",
		"[2001:db8::1]:99": "[2001:db8::1]:99",
	}
	for in, want := range cases {
		if got := streamAddr(in); got != want {
			t.Fatalf("streamAddr(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestConfigCheck(t *testing.T) {
	good := Config{Addr: "192.0.2.10", SessionID: testSessionID, Encrypt: xorCipher}
	if err := good.check(); err != nil {
		t.Fatal(err)
	}
	bad := []func(c *Config){
		func(c *Config) { c.Addr = "" },
		func(c *Config) { c.SessionID = "" },
		func(c *Config) { c.Encrypt = nil },
		func(c *Config) { c.HandshakeKey = make([]byte, 15) },
		func(c *Config) { c.Width = -1 },
		func(c *Config) { c.BitrateKbps = -1 },
	}
	for i, change := range bad {
		c := good
		change(&c)
		if err := c.check(); err == nil {
			t.Fatalf("case %d accepted", i)
		}
	}
	c := good
	c.setDefaults()
	if c.Width != 1280 || c.Height != 720 || c.MaxFPS != 30 || c.BitrateKbps != 5000 || c.Logger == nil {
		t.Fatalf("defaults %+v", c)
	}
}

func TestParseStreamInfoRecorded(t *testing.T) {
	// the console's STREAMINFO of pyremoteplay's recorded session
	msg, err := decodeMessage(pyRemoteData1[26:])
	if err != nil {
		t.Fatal(err)
	}
	info, err := parseStreamInfo(slog.New(slog.DiscardHandler), msg.GetStreamInfoPayload())
	if err != nil {
		t.Fatal(err)
	}
	if len(info.Resolutions) != 1 {
		t.Fatalf("%d resolutions", len(info.Resolutions))
	}
	r := info.Resolutions[0]
	if r.Width != 1280 || r.Height != 720 || len(r.Header) != 40 || !bytes.HasPrefix(r.Header, []byte{0, 0, 0, 1, 0x67}) {
		t.Fatalf("resolution %dx%d, header %x", r.Width, r.Height, r.Header)
	}
	if info.Audio != (AudioHeader{Channels: 2, Bits: 16, Rate: 48000, FrameSize: 480, Unknown: 1}) {
		t.Fatalf("audio %+v", info.Audio)
	}
}

func TestParseStreamInfoLimits(t *testing.T) {
	audio := mustHex(t, "0210 0000bb80 000001e0 00000001")
	si := &pb.StreamInfoPayload{AudioHeader: audio}
	// a resolution without a video header is skipped, and so is every one after the eighth
	si.Resolution = append(si.Resolution, &pb.ResolutionPayload{Width: proto.Uint32(1), Height: proto.Uint32(1)})
	for i := range uint32(10) {
		si.Resolution = append(si.Resolution, &pb.ResolutionPayload{
			Width: proto.Uint32(100 + i), Height: proto.Uint32(1), VideoHeader: []byte{1},
		})
	}
	info, err := parseStreamInfo(slog.New(slog.DiscardHandler), si)
	if err != nil {
		t.Fatal(err)
	}
	if len(info.Resolutions) != 8 || info.Resolutions[0].Width != 100 || info.Resolutions[7].Width != 107 {
		t.Fatalf("resolutions %+v", info.Resolutions)
	}
	si.AudioHeader = audio[:13]
	if _, err := parseStreamInfo(slog.New(slog.DiscardHandler), si); err == nil {
		t.Fatal("13-byte audio header accepted")
	}
}

func TestDecodeMessage(t *testing.T) {
	if _, err := decodeMessage(mustHex(t, "0803")); err != nil {
		t.Fatal(err)
	}
	// required fields of nested messages are not checked, the type is
	partial, err := proto.MarshalOptions{AllowPartial: true}.Marshal(&pb.TakionMessage{
		Type: pb.TakionMessage_DISCONNECT.Enum(), DisconnectPayload: &pb.DisconnectPayload{},
	})
	if err != nil {
		t.Fatal(err)
	}
	if msg, err := decodeMessage(partial); err != nil || msg.GetDisconnectPayload().GetReason() != "" {
		t.Fatalf("disconnect without a reason: %v", err)
	}
	if _, err := decodeMessage(mustHex(t, "5200")); err == nil {
		t.Fatal("message without a type accepted")
	}
	if _, err := decodeMessage(mustHex(t, "08")); err == nil {
		t.Fatal("truncated message accepted")
	}
}

// bareStream is a Stream for the message handlers that fail before anything is sent.
func bareStream(state streamState) *Stream {
	return &Stream{log: slog.New(slog.DiscardHandler), state: state, notify: make(chan struct{}, 1)}
}

func bangMessage(accepted, versionOK bool, pub, sig []byte) *pb.TakionMessage {
	return &pb.TakionMessage{
		Type: pb.TakionMessage_BANG.Enum(),
		BangPayload: &pb.BangPayload{
			ServerVersion:        proto.Uint32(ProtocolVersionPS5),
			Token:                proto.Uint32(0),
			EncryptedKeyAccepted: proto.Bool(accepted),
			VersionAccepted:      proto.Bool(versionOK),
			SessionKey:           proto.String("console-session"),
			EcdhPubKey:           pub,
			EcdhSig:              sig,
		},
	}
}

func TestHandleBangRejections(t *testing.T) {
	pub, sig := bytes.Repeat([]byte{4}, 65), bytes.Repeat([]byte{5}, 32)
	failing := map[string]*pb.TakionMessage{
		"version":       bangMessage(true, false, pub, sig),
		"encrypted key": bangMessage(false, true, pub, sig),
		"no key":        bangMessage(true, true, nil, sig),
		"no signature":  bangMessage(true, true, pub, nil),
	}
	for name, msg := range failing {
		s := bareStream(stateExpectBang)
		s.handleBangLocked(marshal(t, msg))
		if s.stateErr == nil || s.stateFinished {
			t.Fatalf("%s: err %v, finished %v", name, s.stateErr, s.stateFinished)
		}
	}
	// beyond chiaki-ng's decode buffers: not decodable, ignored
	ignored := map[string]*pb.TakionMessage{
		"long key":       bangMessage(true, true, make([]byte, 129), sig),
		"long signature": bangMessage(true, true, pub, make([]byte, 33)),
		"heartbeat":      heartbeatMessage(),
	}
	for name, msg := range ignored {
		s := bareStream(stateExpectBang)
		s.handleBangLocked(marshal(t, msg))
		if s.stateErr != nil || s.stateFinished || s.remoteDisconnected {
			t.Fatalf("%s: err %v", name, s.stateErr)
		}
	}
	// a STREAMINFO before BANG is kept, only the first
	s := bareStream(stateExpectBang)
	s.handleBangLocked(pyRemoteData1[26:])
	s.handleBangLocked(marshal(t, micStreamInfoMessage()))
	if !bytes.Equal(s.streamInfoEarly, pyRemoteData1[26:]) {
		t.Fatal("early STREAMINFO not kept")
	}
	// DISCONNECT ends it
	s = bareStream(stateExpectBang)
	s.handleBangLocked(marshal(t, disconnectMessage()))
	if !s.remoteDisconnected || s.disconnectReason != "Client Disconnecting" {
		t.Fatal("DISCONNECT not taken")
	}
}

func TestHandleStreamInfoRejections(t *testing.T) {
	si := func(audio []byte) []byte {
		return marshal(t, &pb.TakionMessage{
			Type:              pb.TakionMessage_STREAMINFO.Enum(),
			StreamInfoPayload: &pb.StreamInfoPayload{AudioHeader: audio},
		})
	}
	// longer than chiaki-ng's buffer: not decodable, ignored
	s := bareStream(stateExpectStreamInfo)
	s.handleStreamInfoLocked(si(make([]byte, 15)))
	if s.stateErr != nil || s.stateFinished {
		t.Fatal("15-byte audio header not ignored")
	}
	// shorter: the state fails
	s.handleStreamInfoLocked(si(make([]byte, 13)))
	if s.stateErr == nil {
		t.Fatal("13-byte audio header accepted")
	}
	s = bareStream(stateExpectStreamInfo)
	s.handleStreamInfoLocked(marshal(t, &pb.TakionMessage{
		Type:              pb.TakionMessage_DISCONNECT.Enum(),
		DisconnectPayload: &pb.DisconnectPayload{Reason: proto.String("Server shutting down")},
	}))
	if !s.remoteDisconnected || s.disconnectReason != "Server shutting down" {
		t.Fatal("DISCONNECT not taken")
	}
}

func TestDisconnectError(t *testing.T) {
	var err error = &DisconnectError{Reason: "Server shutting down"}
	if !strings.Contains(err.Error(), "Server shutting down") || !strings.Contains(err.Error(), "start a new session") {
		t.Fatal(err)
	}
}

// consoleMsg is a protobuf message the client sent, as the fake console got it.
type consoleMsg struct {
	seq     uint32
	channel uint16
	flags   byte
	macOK   bool // a valid GMAC of the client's GKCrypt; false before the key exchange
	raw     []byte
	msg     *pb.TakionMessage
}

// consoleFeedback is a feedback packet, decrypted.
type consoleFeedback struct {
	seq     uint16
	count   byte
	payload []byte
}

// fakeConsole is the console side of a stream connection on 127.0.0.1: it answers the handshake, reassembles BIG,
// takes the handshake key out of the launch spec as a console does, makes the GKCrypts and checks every MAC.
type fakeConsole struct {
	udp  *net.UDPConn
	tag  uint32 // the console's tag and first data sequence number
	ecdh *ecdh

	mu         sync.Mutex
	peer       *net.UDPAddr
	clientTag  uint32
	hk         []byte
	launchSpec string
	seq        uint32
	keyPos     uint64
	cryptSend  *gkCrypt // index 3, what the client decrypts with
	cryptRecv  *gkCrypt // index 2, what the client encrypts with
	silent     bool     // drops everything, as if the console were gone
	splitParts int      // DATA chunks that were part of a split message

	big        chan *pb.BigPayload
	msgs       chan consoleMsg
	acks       chan uint32
	history    chan consoleFeedback
	states     chan consoleFeedback
	congestion chan []byte
	problems   chan string
	done       chan struct{}
}

var testCookie = bytes.Repeat([]byte{0xc0, 0x0c, 0x1e}, 11)[:cookieSize]

func newFakeConsole(t *testing.T) *fakeConsole {
	t.Helper()
	udp, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	e, err := newECDHFromKey(ecdhLocalPrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	fc := &fakeConsole{
		udp:        udp,
		tag:        0x1337,
		seq:        0x1337,
		ecdh:       e,
		big:        make(chan *pb.BigPayload, 4),
		msgs:       make(chan consoleMsg, 256),
		acks:       make(chan uint32, 256),
		history:    make(chan consoleFeedback, 256),
		states:     make(chan consoleFeedback, 256),
		congestion: make(chan []byte, 256),
		problems:   make(chan string, 64),
		done:       make(chan struct{}),
	}
	go fc.run()
	t.Cleanup(func() {
		_ = udp.Close()
		<-fc.done
		select {
		case p := <-fc.problems:
			t.Errorf("fake console: %s", p)
		default:
		}
	})
	return fc
}

func (fc *fakeConsole) addr() string { return fc.udp.LocalAddr().String() }

func (fc *fakeConsole) problem(format string, args ...any) {
	select {
	case fc.problems <- fmt.Sprintf(format, args...):
	default:
	}
}

func push[T any](ch chan T, v T) {
	select {
	case ch <- v:
	default:
	}
}

func (fc *fakeConsole) run() {
	defer close(fc.done)
	buf := make([]byte, 2048)
	var pending []byte // a split message
	seen := map[uint32]bool{}
	for {
		n, addr, err := fc.udp.ReadFromUDP(buf)
		if err != nil {
			return
		}
		fc.mu.Lock()
		silent := fc.silent
		fc.mu.Unlock()
		if n == 0 || silent {
			continue
		}
		p := bytes.Clone(buf[:n])
		switch p[0] & packetBaseTypeMask {
		case packetTypeControl:
			fc.handleControl(p, addr, &pending, seen)
		case packetTypeFeedbackHistory:
			fc.handleFeedback(p, fc.history)
		case packetTypeFeedbackState:
			fc.handleFeedback(p, fc.states)
		case packetTypeCongestion:
			if len(p) != congestionPacketSize {
				fc.problem("congestion packet of %d bytes", len(p))
				continue
			}
			if fc.checkMAC(p, uint64(binary.BigEndian.Uint32(p[0xb:]))) {
				push(fc.congestion, p)
			}
		default:
			fc.problem("packet of type %#x", p[0])
		}
	}
}

// checkMAC reports whether a control or congestion packet has a valid GMAC of the client's GKCrypt; a MAC sent before
// the key exchange is zero and does not count.
func (fc *fakeConsole) checkMAC(p []byte, keyPos uint64) bool {
	fc.mu.Lock()
	recv := fc.cryptRecv
	fc.mu.Unlock()
	if recv == nil {
		return false
	}
	mac, old, err := packetMAC(recv, bytes.Clone(p), keyPos)
	if err != nil {
		fc.problem("mac: %v", err)
		return false
	}
	if old == [4]byte{} {
		return false
	}
	if mac != old {
		fc.problem("packet type %#x with a wrong MAC", p[0])
		return false
	}
	return true
}

func (fc *fakeConsole) handleControl(p []byte, addr *net.UDPAddr, pending *[]byte, seen map[uint32]bool) {
	if len(p) < 1+messageHeaderSize {
		fc.problem("short control packet")
		return
	}
	switch p[0xd] {
	case chunkTypeInit:
		fc.mu.Lock()
		fc.peer = addr
		fc.clientTag = binary.BigEndian.Uint32(p[1+messageHeaderSize:])
		if init := binary.BigEndian.Uint32(p[1+messageHeaderSize+0xc:]); init != fc.clientTag {
			fc.problem("INIT with initial sequence number %#x and tag %#x", init, fc.clientTag)
		}
		buf := make([]byte, initAckPacketSize)
		writeMessageHeader(buf[1:], fc.clientTag, 0, chunkTypeInitAck, 0, 0x10+cookieSize)
		pl := buf[1+messageHeaderSize:]
		binary.BigEndian.PutUint32(pl[0:], fc.tag)
		binary.BigEndian.PutUint32(pl[4:], aRwnd)
		binary.BigEndian.PutUint16(pl[8:], 100)
		binary.BigEndian.PutUint16(pl[0xa:], 100)
		binary.BigEndian.PutUint32(pl[0xc:], fc.tag)
		copy(pl[0x10:], testCookie)
		fc.mu.Unlock()
		fc.write(buf)
	case chunkTypeCookie:
		if binary.BigEndian.Uint32(p[1:]) != fc.tag || !bytes.Equal(p[1+messageHeaderSize:], testCookie) {
			fc.problem("COOKIE %x", p)
		}
		buf := make([]byte, cookieAckPacketSize)
		fc.mu.Lock()
		writeMessageHeader(buf[1:], fc.clientTag, 0, chunkTypeCookieAck, 0, 0)
		fc.mu.Unlock()
		fc.write(buf)
	case chunkTypeData:
		macOK := fc.checkMAC(p, uint64(binary.BigEndian.Uint32(p[9:])))
		if binary.BigEndian.Uint32(p[1:]) != fc.tag {
			fc.problem("DATA for tag %#x", binary.BigEndian.Uint32(p[1:]))
		}
		pl := p[1+messageHeaderSize:]
		seq, channel, flags := binary.BigEndian.Uint32(pl), binary.BigEndian.Uint16(pl[4:]), p[0xe]
		fc.sendAck(seq)
		if seen[seq] {
			return // a resend
		}
		seen[seq] = true
		if flags == 0 || *pending != nil {
			// a split message: the first chunk carries the data type byte, the continuations do not
			fc.mu.Lock()
			fc.splitParts++
			fc.mu.Unlock()
			if *pending == nil {
				*pending = bytes.Clone(pl[dataHeaderSize:])
			} else {
				*pending = append(*pending, pl[dataContHeaderSize:]...)
			}
			if flags == 0 {
				return
			}
			data := *pending
			*pending = nil
			fc.deliver(consoleMsg{seq: seq, channel: channel, flags: flags, macOK: macOK, raw: data})
			return
		}
		fc.deliver(consoleMsg{seq: seq, channel: channel, flags: flags, macOK: macOK, raw: bytes.Clone(pl[dataHeaderSize:])})
	case chunkTypeDataAck:
		if fc.checkMAC(p, uint64(binary.BigEndian.Uint32(p[9:]))) {
			push(fc.acks, binary.BigEndian.Uint32(p[1+messageHeaderSize:]))
		} else {
			push(fc.acks, 0)
		}
	default:
		fc.problem("chunk type %#x", p[0xd])
	}
}

func (fc *fakeConsole) deliver(m consoleMsg) {
	m.msg = &pb.TakionMessage{}
	if err := (proto.UnmarshalOptions{AllowPartial: true}).Unmarshal(m.raw, m.msg); err != nil {
		fc.problem("undecodable message %x: %v", m.raw, err)
		return
	}
	if m.msg.GetType() != pb.TakionMessage_BIG {
		push(fc.msgs, m)
		return
	}
	// the console's side of BIG: the handshake key from the launch spec, then the key exchange
	big := m.msg.GetBigPayload()
	raw, err := base64.StdEncoding.DecodeString(big.GetLaunchSpec())
	if err != nil {
		fc.problem("launch spec: %v", err)
		return
	}
	plain := xorCipher(0, raw)
	if len(plain) == 0 || plain[len(plain)-1] != 0 {
		fc.problem("launch spec without its NUL")
		return
	}
	var spec struct {
		HandshakeKey string `json:"handshakeKey"`
	}
	if err := json.Unmarshal(plain[:len(plain)-1], &spec); err != nil {
		fc.problem("launch spec JSON: %v", err)
		return
	}
	hk, err := base64.StdEncoding.DecodeString(spec.HandshakeKey)
	if err != nil || len(hk) != HandshakeKeySize {
		fc.problem("handshake key %q", spec.HandshakeKey)
		return
	}
	if !ecdhVerify(hk, big.GetEcdhPubKey(), big.GetEcdhSig()) {
		fc.problem("the client's key signature does not verify")
	}
	secret, err := fc.ecdh.secret(big.GetEcdhPubKey())
	if err != nil {
		fc.problem("ECDH: %v", err)
		return
	}
	send, err1 := newGKCrypt(gkIndexRemote, hk, secret)
	recv, err2 := newGKCrypt(gkIndexLocal, hk, secret)
	if err1 != nil || err2 != nil {
		fc.problem("gkcrypt: %v %v", err1, err2)
		return
	}
	fc.mu.Lock()
	fc.hk, fc.launchSpec = hk, string(plain[:len(plain)-1])
	fc.cryptSend, fc.cryptRecv = send, recv
	fc.mu.Unlock()
	push(fc.big, big)
}

func (fc *fakeConsole) handleFeedback(p []byte, ch chan consoleFeedback) {
	fc.mu.Lock()
	recv := fc.cryptRecv
	fc.mu.Unlock()
	if recv == nil || len(p) < feedbackHeaderSize {
		fc.problem("feedback packet before the key exchange")
		return
	}
	keyPos := uint64(binary.BigEndian.Uint32(p[4:]))
	c := bytes.Clone(p)
	clear(c[8:12])
	mac, err := recv.gmac(keyPos, c)
	if err != nil || !bytes.Equal(mac[:], p[8:12]) {
		fc.problem("feedback packet with a wrong MAC")
		return
	}
	payload := c[feedbackHeaderSize:]
	recv.decrypt(keyPos+gkBlockSize, payload)
	push(ch, consoleFeedback{seq: binary.BigEndian.Uint16(p[1:]), count: p[3], payload: payload})
}

func (fc *fakeConsole) write(buf []byte) {
	fc.mu.Lock()
	peer := fc.peer
	fc.mu.Unlock()
	if _, err := fc.udp.WriteToUDP(buf, peer); err != nil && !errors.Is(err, net.ErrClosed) {
		fc.problem("write: %v", err)
	}
}

// nextKeyPosLocked hands out the console's key stream positions; any increasing values do.
func (fc *fakeConsole) nextKeyPosLocked(size int) uint64 {
	pos := fc.keyPos
	fc.keyPos += uint64(size&0xffff) + gkBlockSize
	return pos
}

func (fc *fakeConsole) macLocked(buf []byte, keyPos uint64) {
	if fc.cryptSend == nil {
		return
	}
	if _, _, err := packetMAC(fc.cryptSend, buf, keyPos); err != nil {
		fc.problem("mac: %v", err)
	}
}

func (fc *fakeConsole) sendAck(seq uint32) {
	fc.mu.Lock()
	keyPos := fc.nextKeyPosLocked(dataAckPacketSize)
	buf := formatDataAck(fc.clientTag, keyPos, seq)
	fc.macLocked(buf, keyPos)
	fc.mu.Unlock()
	fc.write(buf)
}

// sendRaw sends a protobuf message as the console's next DATA chunk.
func (fc *fakeConsole) sendRaw(data []byte) {
	fc.mu.Lock()
	seq := fc.seq
	fc.seq++
	keyPos := fc.nextKeyPosLocked(len(data))
	buf := formatData(fc.clientTag, keyPos, 1, seq, channelControl, data, false)
	fc.macLocked(buf, keyPos)
	fc.mu.Unlock()
	fc.write(buf)
}

func (fc *fakeConsole) send(t *testing.T, msg *pb.TakionMessage) { fc.sendRaw(marshal(t, msg)) }

// sendAV sends a protocol 12 video packet (one unit, no NALU info structs) or audio packet (codec 5, one source
// unit), its payload encrypted.
func (fc *fakeConsole) sendAV(video bool, index uint16, payload []byte) {
	fc.mu.Lock()
	defer fc.mu.Unlock()
	keyPos := fc.nextKeyPosLocked(len(payload))
	header := 0x14 // type, 0x11 bytes, one unknown byte, the haptics marker
	if video {
		header = 0x15 // type, 0x11 bytes, word at 0x18, adaptive stream index
	}
	buf := make([]byte, header+len(payload))
	binary.BigEndian.PutUint16(buf[1:], index)
	binary.BigEndian.PutUint16(buf[3:], index) // frame index
	if video {
		buf[0] = packetTypeVideo
		buf[9] = 6
	} else {
		buf[0] = packetTypeAudio
		// unit 0 of 1; unit size, then 0 FEC and 1 source unit
		binary.BigEndian.PutUint32(buf[5:], uint32(len(payload)&0xff)<<8|0x01)
		buf[9] = audioCodec
		buf[0x13] = 0x01 // not haptics
	}
	binary.BigEndian.PutUint32(buf[0xe:], uint32(keyPos&0xffffffff))
	copy(buf[header:], payload)
	fc.cryptSend.encrypt(keyPos+gkBlockSize, buf[header:])
	fc.macLocked(buf, keyPos)
	peer := fc.peer
	if _, err := fc.udp.WriteToUDP(buf, peer); err != nil {
		fc.problem("write: %v", err)
	}
}

func (fc *fakeConsole) setSilent() {
	fc.mu.Lock()
	fc.silent = true
	fc.mu.Unlock()
}

func (fc *fakeConsole) handshakeKey() []byte {
	fc.mu.Lock()
	defer fc.mu.Unlock()
	return fc.hk
}

func waitFor[T any](t *testing.T, ch chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(3 * time.Second):
		t.Fatalf("no %s", what)
		panic("unreachable")
	}
}

// waitMsg returns the next message of the type, skipping others.
func (fc *fakeConsole) waitMsg(t *testing.T, typ pb.TakionMessage_PayloadType) consoleMsg {
	t.Helper()
	deadline := time.After(3 * time.Second)
	for {
		select {
		case m := <-fc.msgs:
			if m.msg.GetType() == typ {
				return m
			}
		case <-deadline:
			t.Fatalf("no %v from the client", typ)
		}
	}
}

func (fc *fakeConsole) bang(t *testing.T, accepted bool) *pb.TakionMessage {
	t.Helper()
	hk := fc.handshakeKey()
	pub, sig := fc.ecdh.publicKey(hk)
	return bangMessage(accepted, true, pub, sig)
}

// dial runs Dial against the fake console; console plays the console's part once BIG is in.
func dial(t *testing.T, fc *fakeConsole, cfg Config, console func(big *pb.BigPayload)) (*Stream, error) {
	t.Helper()
	cfg.Addr = fc.addr()
	if cfg.SessionID == "" {
		cfg.SessionID = testSessionID
	}
	if cfg.Encrypt == nil {
		cfg.Encrypt = xorCipher
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.DiscardHandler)
	}
	type result struct {
		s   *Stream
		err error
	}
	res := make(chan result, 1)
	go func() {
		s, err := Dial(context.Background(), cfg)
		res <- result{s, err}
	}()
	console(waitFor(t, fc.big, "BIG"))
	var r result
	select {
	case r = <-res:
	case <-time.After(expectTimeout + 3*time.Second):
		t.Fatal("Dial did not return")
	}
	if r.s != nil {
		t.Cleanup(func() { _ = r.s.Close() })
	}
	return r.s, r.err
}

// streaming is the console's part of a normal start: BANG, then the recorded STREAMINFO.
func streaming(t *testing.T, fc *fakeConsole) func(*pb.BigPayload) {
	return func(*pb.BigPayload) {
		fc.send(t, fc.bang(t, true))
		fc.sendRaw(pyRemoteData1[26:])
	}
}

// lockedBuffer collects log output from several goroutines.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestStreamFakeConsole(t *testing.T) {
	fc := newFakeConsole(t)
	logs := &lockedBuffer{}
	hk := mustHex(t, testHandshakeKeyHx)
	cfg := Config{
		HandshakeKey: hk,
		Logger:       slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
	}
	var big *pb.BigPayload
	s, err := dial(t, fc, cfg, func(b *pb.BigPayload) {
		big = b
		streaming(t, fc)(b)
	})
	if err != nil {
		t.Fatal(err)
	}

	// BIG: protocol 12, the session ID, four zero bytes for the encrypted key, the launch spec as chiaki-ng writes it
	if big.GetClientVersion() != 12 || big.GetSessionKey() != testSessionID ||
		!bytes.Equal(big.GetEncryptedKey(), []byte{0, 0, 0, 0}) ||
		len(big.GetEcdhPubKey()) != 65 || len(big.GetEcdhSig()) != 32 {
		t.Fatalf("BIG %v", big)
	}
	if !bytes.Equal(fc.handshakeKey(), hk) {
		t.Fatal("the launch spec carries another handshake key")
	}
	fc.mu.Lock()
	parts := fc.splitParts
	fc.mu.Unlock()
	if parts != 0 {
		t.Fatalf("a BIG with a %d-byte session ID came in %d parts", len(testSessionID), parts)
	}
	wantSpec := fmt.Sprintf(chiakiLaunchSpecFmt, 1280, 720, 30, 5000, 1454, 1,
		chiakiExtraPS5, chiakiExtraAVC, chiakiExtraSDR, base64.StdEncoding.EncodeToString(hk))
	fc.mu.Lock()
	spec := fc.launchSpec
	fc.mu.Unlock()
	if spec != wantSpec {
		t.Fatalf("launch spec\n%s\nwant\n%s", spec, wantSpec)
	}

	// the answer to STREAMINFO, in chiaki-ng's order
	for _, want := range []struct {
		channel uint16
		raw     []byte
	}{
		{channelStreamInfo, mustHex(t, "080e")},
		{channelControl, mustHex(t, "0815 b20104 1001 1806")},
		{channelControl, mustHex(t, "080d 7a10 120e 0110 0000bb80 000001e0 00000001")},
	} {
		m := waitFor(t, fc.msgs, "answer to STREAMINFO")
		if m.channel != want.channel || m.flags != 1 || !m.macOK || !bytes.Equal(m.raw, want.raw) {
			t.Fatalf("got channel %d flags %d mac %v %x, want channel %d %x",
				m.channel, m.flags, m.macOK, m.raw, want.channel, want.raw)
		}
	}
	// the client acknowledged BANG and STREAMINFO with valid MACs
	for want := fc.tag; want <= fc.tag+1; {
		ack := waitFor(t, fc.acks, "data ack")
		if ack == want {
			want++
		}
	}

	info := s.Info()
	if len(info.Resolutions) != 1 || info.Resolutions[0].Width != 1280 || info.Audio.Rate != 48000 {
		t.Fatalf("info %+v", info)
	}

	// video and audio come to the handler decrypted
	type avGot struct {
		video bool
		index uint16
		data  []byte
	}
	av := make(chan avGot, 8)
	s.SetAVHandler(func(p *AVPacket) { av <- avGot{p.Video, p.PacketIndex, bytes.Clone(p.Data)} })
	videoData := []byte("video payload from the console, 40 bytes")
	audioData := bytes.Repeat([]byte{0xa5}, 20)
	fc.sendAV(true, 0, videoData)
	fc.sendAV(false, 7, audioData)
	for _, want := range []avGot{{true, 0, videoData}, {false, 7, audioData}} {
		got := waitFor(t, av, "AV packet")
		if got.video != want.video || got.index != want.index || !bytes.Equal(got.data, want.data) {
			t.Fatalf("AV %+v, want %+v", got, want)
		}
	}

	// a tap: press and release as history events, numbered from 0
	if err := s.Tap(context.Background(), ps5.ButtonCross, 60*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	first := waitFor(t, fc.history, "press")
	if first.seq != 0 || first.count != 0 || !bytes.Equal(first.payload, mustHex(t, "8088ff")) {
		t.Fatalf("press %+v", first)
	}
	for {
		h := waitFor(t, fc.history, "release")
		if h.seq == 0 {
			if !bytes.Equal(h.payload, first.payload) {
				t.Fatalf("repeat of the press %+v", h)
			}
			continue // a tail repeat of the press during the hold
		}
		if h.seq != 1 || h.count != 1 || !bytes.Equal(h.payload, mustHex(t, "808800 8088ff")) {
			t.Fatalf("release %+v", h)
		}
		break
	}
	if st := s.ControllerState(); st.Buttons != 0 {
		t.Fatalf("buttons %#x after the tap", st.Buttons)
	}

	// a stick goes out as feedback state, protocol 12 layout
	st := s.ControllerState()
	st.LeftX = 0x1234
	if err := s.SetControllerState(st); err != nil {
		t.Fatal(err)
	}
	for {
		fs := waitFor(t, fc.states, "feedback state")
		if len(fs.payload) != feedbackStateSizeV12 || fs.payload[0] != 0xa0 || fs.payload[0x1b] != 1 {
			t.Fatalf("feedback state %x", fs.payload)
		}
		if binary.BigEndian.Uint16(fs.payload[0x11:]) == 0x1234 {
			break
		}
	}

	// IDR request and corrupt frame report on the video channel
	if err := s.RequestIDR(); err != nil {
		t.Fatal(err)
	}
	if m := fc.waitMsg(t, pb.TakionMessage_IDRREQUEST); m.channel != channelVideo || !m.macOK {
		t.Fatalf("IDR request %+v", m)
	}
	if err := s.ReportCorruptFrame(1, 2); err != nil {
		t.Fatal(err)
	}
	if m := fc.waitMsg(t, pb.TakionMessage_CORRUPTFRAME); m.channel != channelVideo ||
		!bytes.Equal(m.raw, mustHex(t, "0805 3204 0801 1002")) {
		t.Fatalf("corrupt frame %+v", m)
	}

	// heartbeat, congestion reports
	if m := fc.waitMsg(t, pb.TakionMessage_HEARTBEAT); m.channel != channelControl || !m.macOK {
		t.Fatalf("heartbeat %+v", m)
	}
	waitFor(t, fc.congestion, "congestion report")

	// Close says goodbye
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	m := fc.waitMsg(t, pb.TakionMessage_DISCONNECT)
	if m.channel != channelControl || m.msg.GetDisconnectPayload().GetReason() != "Client Disconnecting" {
		t.Fatalf("disconnect %+v", m)
	}
	if !errors.Is(s.Err(), ErrClosed) {
		t.Fatalf("Err %v", s.Err())
	}
	select {
	case <-s.Done():
	default:
		t.Fatal("Done not closed")
	}
	if err := s.Tap(context.Background(), ps5.ButtonCross, 0); !errors.Is(err, ErrClosed) {
		t.Fatalf("Tap after Close: %v", err)
	}
	if err := s.RequestIDR(); !errors.Is(err, ErrClosed) {
		t.Fatalf("RequestIDR after Close: %v", err)
	}

	// no secret in the logs, even at debug level
	out := logs.String()
	for _, secret := range []string{
		testSessionID, big.GetLaunchSpec(), base64.StdEncoding.EncodeToString(hk), testHandshakeKeyHx,
		fmt.Sprintf("%x", big.GetEcdhPubKey()),
	} {
		if strings.Contains(out, secret) {
			t.Fatalf("the logs contain a secret: %s", out)
		}
	}
}

func TestStreamRemoteDisconnect(t *testing.T) {
	fc := newFakeConsole(t)
	// a session ID of chiaki-ng's longest (79 bytes with the NUL) makes BIG too large for one datagram
	longID := strings.Repeat("S", 78)
	s, err := dial(t, fc, Config{SessionID: longID, DualShock4: true}, func(big *pb.BigPayload) {
		fc.mu.Lock()
		parts := fc.splitParts
		fc.mu.Unlock()
		if parts != 2 || big.GetSessionKey() != longID {
			t.Fatalf("BIG in %d parts, session ID %q", parts, big.GetSessionKey())
		}
		// the STREAMINFO before BANG is kept and answered after it
		fc.sendRaw(pyRemoteData1[26:])
		fc.send(t, fc.bang(t, true))
	})
	if err != nil {
		t.Fatal(err)
	}
	if m := fc.waitMsg(t, pb.TakionMessage_CONTROLLERCONNECTION); !bytes.Equal(m.raw, mustHex(t, "0815 b20104 1001 1802")) {
		t.Fatalf("DualShock 4 %x", m.raw)
	}
	fc.send(t, &pb.TakionMessage{
		Type:              pb.TakionMessage_DISCONNECT.Enum(),
		DisconnectPayload: &pb.DisconnectPayload{Reason: proto.String("Server shutting down")},
	})
	waitFor(t, func() chan struct{} {
		ch := make(chan struct{}, 1)
		go func() { <-s.Done(); ch <- struct{}{} }()
		return ch
	}(), "end of the stream")
	var de *DisconnectError
	if !errors.As(s.Err(), &de) || de.Reason != "Server shutting down" {
		t.Fatalf("Err %v", s.Err())
	}
	fc.waitMsg(t, pb.TakionMessage_DISCONNECT)
	if err := s.SetControllerState(IdleControllerState()); !errors.As(err, &de) {
		t.Fatalf("SetControllerState after the end: %v", err)
	}
}

func TestDialBangRejected(t *testing.T) {
	fc := newFakeConsole(t)
	start := time.Now()
	_, err := dial(t, fc, Config{}, func(*pb.BigPayload) { fc.send(t, fc.bang(t, false)) })
	if err == nil || !strings.Contains(err.Error(), "encrypted key not accepted") {
		t.Fatalf("Dial: %v", err)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("Dial took %v", d)
	}
	// chiaki-ng sends DISCONNECT on the way out
	if m := fc.waitMsg(t, pb.TakionMessage_DISCONNECT); m.channel != channelControl {
		t.Fatalf("disconnect %+v", m)
	}
}

func TestDialDisconnectInsteadOfBang(t *testing.T) {
	fc := newFakeConsole(t)
	_, err := dial(t, fc, Config{}, func(*pb.BigPayload) {
		fc.send(t, &pb.TakionMessage{
			Type:              pb.TakionMessage_DISCONNECT.Enum(),
			DisconnectPayload: &pb.DisconnectPayload{Reason: proto.String("Remote Play is in use")},
		})
	})
	var de *DisconnectError
	if !errors.As(err, &de) || de.Reason != "Remote Play is in use" {
		t.Fatalf("Dial: %v", err)
	}
}

func TestDialConsoleGone(t *testing.T) {
	// the console takes BIG and then goes away: its port answers with ICMP port unreachable, which ends the
	// connection; without that, the 5 s wait for BANG ends Dial
	fc := newFakeConsole(t)
	start := time.Now()
	_, err := dial(t, fc, Config{}, func(*pb.BigPayload) {
		fc.setSilent()
		_ = fc.udp.Close()
	})
	if err == nil {
		t.Fatal("Dial succeeded")
	}
	if d := time.Since(start); d > expectTimeout+time.Second {
		t.Fatalf("Dial took %v", d)
	}
	t.Logf("Dial: %v", err)
}

func TestDialHandshakeCanceled(t *testing.T) {
	// a console that never answers: ctx bounds the handshake
	udp, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = udp.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err = Dial(ctx, Config{
		Addr:      udp.LocalAddr().String(),
		SessionID: testSessionID,
		Encrypt:   xorCipher,
		Logger:    slog.New(slog.DiscardHandler),
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Dial: %v", err)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("Dial took %v", d)
	}
}

// sendBadMAC sends data as sendRaw does, with its MAC spoiled.
func (fc *fakeConsole) sendBadMAC(data []byte) {
	fc.mu.Lock()
	seq := fc.seq
	fc.seq++
	keyPos := fc.nextKeyPosLocked(len(data))
	buf := formatData(fc.clientTag, keyPos, 1, seq, channelControl, data, false)
	fc.macLocked(buf, keyPos)
	fc.mu.Unlock()
	buf[5] ^= 0xff // the first byte of the GMAC
	fc.write(buf)
}

// TestDialWrongMAC: a STREAMINFO with a wrong MAC is dropped; the timeout counts the drops and the log warns once.
func TestDialWrongMAC(t *testing.T) {
	fc := newFakeConsole(t)
	logs := &lockedBuffer{}
	cfg := Config{HandshakeKey: mustHex(t, testHandshakeKeyHx), Logger: slog.New(slog.NewTextHandler(logs, nil))}
	_, err := dial(t, fc, cfg, func(*pb.BigPayload) {
		fc.send(t, fc.bang(t, true))
		fc.sendBadMAC(pyRemoteData1[26:])
		fc.sendBadMAC(pyRemoteData1[26:])
	})
	if err == nil || !strings.Contains(err.Error(), "no STREAMINFO") ||
		!strings.Contains(err.Error(), "2 packets were dropped for a wrong MAC") {
		t.Fatalf("Dial: %v", err)
	}
	if n := strings.Count(logs.String(), "level=WARN msg=\"takion: dropping packets with a wrong MAC\""); n != 1 {
		t.Errorf("%d warnings:\n%s", n, logs)
	}
}

// TestCongestionCountsVideo: the congestion reports count the video units while no AV handler is set.
func TestCongestionCountsVideo(t *testing.T) {
	fc := newFakeConsole(t)
	s, err := dial(t, fc, Config{HandshakeKey: mustHex(t, testHandshakeKeyHx)}, streaming(t, fc))
	if err != nil {
		t.Fatal(err)
	}
	before := s.LastReceived()
	time.Sleep(10 * time.Millisecond)
	for i := range uint16(4) {
		fc.sendAV(true, i, []byte("one unit"))
	}
	received := 0
	deadline := time.After(3 * time.Second)
	for received < 3 { // frames 0 to 2, each counted when the next one starts
		select {
		case p := <-fc.congestion:
			received += int(binary.BigEndian.Uint16(p[3:]))
		case <-deadline:
			t.Fatalf("the congestion reports counted %d video units, want 3", received)
		}
	}
	if !s.LastReceived().After(before) {
		t.Errorf("LastReceived %v did not move from %v", s.LastReceived(), before)
	}
}

// TestFrameObserver: every new video frame is reported once, by its first packet, without an AV handler; audio and
// further packets of the same frame are not.
func TestFrameObserver(t *testing.T) {
	fc := newFakeConsole(t)
	s, err := dial(t, fc, Config{HandshakeKey: mustHex(t, testHandshakeKeyHx)}, streaming(t, fc))
	if err != nil {
		t.Fatal(err)
	}
	got := make(chan FrameStart, 16)
	s.SetFrameObserver(func(f FrameStart) { got <- f })
	fc.sendAV(true, 0, []byte("unit"))
	fc.sendAV(true, 0, []byte("unit")) // the same frame again
	fc.sendAV(false, 1, []byte("audio"))
	fc.sendAV(true, 1, []byte("a bigger unit"))
	want := []FrameStart{{Index: 0, Units: 1, Bytes: 4}, {Index: 1, Units: 1, Bytes: 13}}
	for _, w := range want {
		select {
		case f := <-got:
			if f != w {
				t.Errorf("frame %+v, want %+v", f, w)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("no frame %d", w.Index)
		}
	}
	s.SetFrameObserver(nil)
	fc.sendAV(true, 2, []byte("unit"))
	select {
	case f := <-got:
		t.Errorf("a frame after the observer was removed: %+v", f)
	case <-time.After(100 * time.Millisecond):
	}
	if f := frameStart(&AVPacket{Video: true, UnitsTotal: 7, UnitsFEC: 2, Data: make([]byte, 100)}); f.Units != 5 || f.Bytes != 500 {
		t.Errorf("frameStart = %+v, want 5 units of 500 bytes", f)
	}
}

func TestDialBadConfig(t *testing.T) {
	if _, err := Dial(context.Background(), Config{Addr: "192.0.2.10"}); err == nil {
		t.Fatal("Dial without a session ID")
	}
}
