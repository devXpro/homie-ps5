// Ported from chiaki-ng test/takion.c (AGPL-3.0); the handshake and data ack vectors come from pyremoteplay
// tests/test_stream_packets.py and tests/test_crypt.py.

package takion

import (
	"bytes"
	"errors"
	"reflect"
	"testing"
)

// pyremoteplay test_parse_init_ack: the console's tag, a_rwnd and streams, and its cookie.
const (
	pyInitAck = "00 00000001 00000000 00000000 02 00 0034 15cf154f 00019000 0064 0064 15cf154f" +
		" ea54000000000001 15cf154f00019000 15cf154f00000000 0000000026a31205"
	pyCookie    = "ea54000000000001 15cf154f00019000 15cf154f00000000 0000000026a31205"
	pyCookieAck = "00 00000001 00000000 00000000 0b 00 0004"
)

func TestFormatInit(t *testing.T) {
	// pyremoteplay test_init: tag and initial sequence number 1
	want := mustHex(t, "00 00000000 00000000 00000000 01 00 0014 00000001 00019000 0064 0064 00000001")
	if got := formatInit(1, 1); !bytes.Equal(got, want) {
		t.Fatalf("INIT %x, want %x", got, want)
	}
}

func TestParseInitAck(t *testing.T) {
	var ks keyState
	p, err := parseInitAck(mustHex(t, pyInitAck), 1, &ks)
	if err != nil {
		t.Fatal(err)
	}
	if p.tag != 0x15cf154f || p.initialSeqNum != 0x15cf154f || p.aRwnd != 102400 ||
		p.outboundStreams != 100 || p.inboundStreams != 100 {
		t.Fatalf("INIT_ACK %+v", p)
	}
	if !bytes.Equal(p.cookie[:], mustHex(t, pyCookie)) {
		t.Fatalf("cookie %x", p.cookie)
	}

	// someone else's tag
	if _, err := parseInitAck(mustHex(t, pyInitAck), 2, &ks); err == nil {
		t.Fatal("INIT_ACK for another tag accepted")
	}
	// one byte short, one byte too many
	buf := mustHex(t, pyInitAck)
	if _, err := parseInitAck(buf[:len(buf)-1], 1, &ks); err == nil {
		t.Fatal("short INIT_ACK accepted")
	}
	if _, err := parseInitAck(append(bytes.Clone(buf), 0), 1, &ks); err == nil {
		t.Fatal("INIT_ACK with a size mismatch accepted")
	}
	// the right size with another chunk type
	other := bytes.Clone(buf)
	other[0xd] = chunkTypeCookieAck
	if _, err := parseInitAck(other, 1, &ks); err == nil {
		t.Fatal("COOKIE_ACK chunk accepted as INIT_ACK")
	}
}

func TestFormatCookie(t *testing.T) {
	// pyremoteplay test_cookie
	want := mustHex(t, "00 15cf154f 00000000 00000000 0a 00 0024 "+pyCookie)
	if got := formatCookie(0x15cf154f, mustHex(t, pyCookie)); !bytes.Equal(got, want) {
		t.Fatalf("COOKIE %x, want %x", got, want)
	}
}

func TestParseCookieAck(t *testing.T) {
	var ks keyState
	if err := parseCookieAck(mustHex(t, pyCookieAck), 1, &ks); err != nil {
		t.Fatal(err)
	}
	if err := parseCookieAck(mustHex(t, pyCookieAck), 7, &ks); err == nil {
		t.Fatal("COOKIE_ACK for another tag accepted")
	}
	if err := parseCookieAck(mustHex(t, pyInitAck), 1, &ks); err == nil {
		t.Fatal("INIT_ACK accepted as COOKIE_ACK")
	}
	if err := parseCookieAck(mustHex(t, "00 00000001 00000000"), 1, &ks); err == nil {
		t.Fatal("short COOKIE_ACK accepted")
	}
	video := mustHex(t, pyCookieAck)
	video[0] = packetTypeVideo
	if err := parseCookieAck(video, 1, &ks); err == nil {
		t.Fatal("a video packet accepted as COOKIE_ACK")
	}
}

func TestFormatDataAck(t *testing.T) {
	// pyremoteplay test_data_ack, with the MAC it puts in by hand
	got := formatDataAck(0x15cf154f, 0, 0x15cf1550)
	copy(got[5:], mustHex(t, "a013adbd"))
	want := mustHex(t, "00 15cf154f a013adbd 00000000 03 00 0010 15cf1550 00019000 0000 0000")
	if !bytes.Equal(got, want) {
		t.Fatalf("DATA_ACK %x, want %x", got, want)
	}
	// the acks of a recorded session (pyremoteplay test_gmac): the console's first two data chunks
	if got := formatDataAck(0x10b4b308, 0, 0x10b4b308); !bytes.Equal(got, pyLocalData1) {
		t.Fatalf("DATA_ACK %x, want %x", got, pyLocalData1)
	}
	if got := formatDataAck(0x10b4b308, 0, 0x10b4b309); !bytes.Equal(got, pyLocalData3) {
		t.Fatalf("DATA_ACK %x, want %x", got, pyLocalData3)
	}
}

func TestFormatData(t *testing.T) {
	// the STREAMINFOACK of the recorded session: channel 9, flags 1, protobuf 08 0e
	got := formatData(0x10b4b308, 0, 1, 0x1172f4b3, 9, []byte{0x08, 0x0e}, false)
	if !bytes.Equal(got, pyLocalData2) {
		t.Fatalf("DATA %x, want %x", got, pyLocalData2)
	}
	// the console's STREAMINFO has the same layout: header, sequence number, channel, zero, data type, protobuf
	got = formatData(0x1172f4b2, 0, 1, 0x10b4b309, 9, pyRemoteData1[26:], false)
	if !bytes.Equal(got, pyRemoteData1) {
		t.Fatalf("DATA %x, want %x", got, pyRemoteData1)
	}
	// a continuation chunk has no data type byte
	got = formatData(0x01020304, 0x1234, 0, 7, 1, []byte{0xaa, 0xbb}, true)
	want := mustHex(t, "00 01020304 00000000 00001234 00 00 000e 00000007 0001 0000 aabb")
	if !bytes.Equal(got, want) {
		t.Fatalf("DATA cont %x, want %x", got, want)
	}
}

func TestParseMessage(t *testing.T) {
	var ks keyState
	m, err := parseMessage(pyRemoteData1[1:], 0x1172f4b2, &ks)
	if err != nil {
		t.Fatal(err)
	}
	if m.chunkType != chunkTypeData || m.chunkFlags != 1 || !bytes.Equal(m.payload, pyRemoteData1[17:]) {
		t.Fatalf("message %+v", m)
	}
	if _, err := parseMessage(pyRemoteData1[1:], 0x1172f4b3, &ks); err == nil {
		t.Fatal("message for another tag accepted")
	}
	if _, err := parseMessage(pyRemoteData1[1:len(pyRemoteData1)-1], 0x1172f4b2, &ks); err == nil {
		t.Fatal("message with a size mismatch accepted")
	}
	if _, err := parseMessage(pyRemoteData1[1:0x10], 0x1172f4b2, &ks); !errors.Is(err, errShortPacket) {
		t.Fatalf("short message: %v", err)
	}
	// a chunk without payload, like COOKIE_ACK
	m, err = parseMessage(mustHex(t, pyCookieAck)[1:], 1, &ks)
	if err != nil || m.payload != nil || m.chunkType != chunkTypeCookieAck {
		t.Fatalf("COOKIE_ACK %+v, %v", m, err)
	}
}

func TestPacketMAC(t *testing.T) {
	local := mustGKCrypt(t, gkIndexLocal, mustHex(t, pyHandshakeKey), mustHex(t, pySecret))
	// a control packet zeroes its key_pos field while the MAC is computed, then keeps it
	buf := bytes.Clone(pyLocalData2)
	copy(buf[9:], []byte{0, 0, 0, 29})
	copy(buf[5:], []byte{1, 2, 3, 4})
	mac, old, err := packetMAC(local, buf, 29)
	if err != nil {
		t.Fatal(err)
	}
	if want := mustHex(t, "05b7af62"); !bytes.Equal(mac[:], want) || !bytes.Equal(buf[5:9], want) {
		t.Fatalf("mac %x, in packet %x, want %x", mac, buf[5:9], want)
	}
	if old != [4]byte{1, 2, 3, 4} || !bytes.Equal(buf[9:13], []byte{0, 0, 0, 29}) {
		t.Fatalf("old mac %x, key_pos %x", old, buf[9:13])
	}

	// without a crypt the MAC field is only zeroed
	buf = bytes.Clone(pyLocalData2)
	copy(buf[5:], []byte{1, 2, 3, 4})
	mac, old, err = packetMAC(nil, buf, 0)
	if err != nil || mac != [4]byte{} || old != [4]byte{1, 2, 3, 4} || !bytes.Equal(buf, pyLocalData2) {
		t.Fatalf("no crypt: mac %x old %x %v, packet %x", mac, old, err, buf)
	}

	if _, _, err := packetMAC(local, []byte{packetTypeFeedbackState, 0, 0}, 0); !errors.Is(err, errUnknownPacket) {
		t.Fatalf("feedback packet: %v", err)
	}
	if _, _, err := packetMAC(local, []byte{packetTypeControl, 0, 0}, 0); !errors.Is(err, errShortPacket) {
		t.Fatalf("short packet: %v", err)
	}
	if _, _, err := packetMAC(local, nil, 0); !errors.Is(err, errShortPacket) {
		t.Fatalf("empty packet: %v", err)
	}
}

func TestReadKeyPos(t *testing.T) {
	var ks keyState
	ks.requestPos(0xfffff000, true)
	control := bytes.Clone(pyLocalData2)
	copy(control[9:], []byte{0, 0, 0x10, 0})
	if pos, err := readKeyPos(control, &ks); err != nil || pos != 0x100001000 {
		t.Fatalf("control key_pos %#x, %v", pos, err)
	}
	// reading does not commit: the state still expects positions near 0xfffff000
	if pos, err := readKeyPos(chiakiAVPacket, &ks); err != nil || pos != 0x10000e410 {
		t.Fatalf("video key_pos %#x, %v", pos, err)
	}
	if _, err := readKeyPos([]byte{packetTypeFeedbackHistory, 0}, &ks); !errors.Is(err, errUnknownPacket) {
		t.Fatalf("feedback packet: %v", err)
	}
	if _, err := readKeyPos(chiakiAVPacket[:0x11], &ks); !errors.Is(err, errShortPacket) {
		t.Fatalf("short packet: %v", err)
	}
}

func TestAVPacketParse(t *testing.T) {
	var ks keyState
	p, err := parseAVPacket(false, chiakiAVPacket, &ks)
	if err != nil {
		t.Fatal(err)
	}
	want := AVPacket{
		Video:       true,
		PacketIndex: 45,
		FrameIndex:  5,
		UnitIndex:   6,
		UnitsTotal:  8,
		UnitsFEC:    1,
		Codec:       3,
		WordAt0x18:  871, // chiaki's test leaves these two out; they are what its parser reads
		ByteAt0x2c:  0x29,
		KeyPos:      0xe410,
		Data:        chiakiAVPacket[0x15:],
	}
	checkAVPacket(t, p, want)
	if len(p.Data) != 0x99 || &p.Data[0] != &chiakiAVPacket[0x15] {
		t.Fatalf("data %d bytes, not aliasing the packet", len(p.Data))
	}
}

func TestAVPacketParseV12Video(t *testing.T) {
	// the start of pyremoteplay's test_parse_video packet: protocol 12, NALU info structs
	buf := mustHex(t, "12 0001 0001 00200801 06 789cefe8 000010c0 003c 00 00 0005 21"+
		"3646d244e7273c7fcafecf8f74b5b92adf6dd7970d8bac")
	var ks keyState
	p, err := parseAVPacket(true, buf, &ks)
	if err != nil {
		t.Fatal(err)
	}
	checkAVPacket(t, p, AVPacket{
		Video:               true,
		PacketIndex:         1,
		FrameIndex:          1,
		UnitIndex:           1,
		UnitsTotal:          3,
		UnitsFEC:            1,
		Codec:               6,
		UsesNALUInfoStructs: true,
		WordAt0x18:          0x3c,
		KeyPos:              4288,
		Data:                buf[24:],
	})
}

func TestAVPacketParseAudio(t *testing.T) {
	// built from the layout of av_packet_parse: type, packet and frame index, unit index and total, the unit size
	// and source/FEC units, codec, 4 unknown bytes, key_pos, one unknown byte, then (protocol 12) the haptics marker
	header := "0102 0304 02027812 05 00000000 00000100 00"
	audio := AVPacket{
		PacketIndex: 0x0102,
		FrameIndex:  0x0304,
		UnitIndex:   2,
		UnitsTotal:  3,
		UnitsFEC:    0x7812,
		Codec:       5,
		KeyPos:      0x100,
	}

	var ks keyState
	buf := mustHex(t, "03 "+header+" deadbeef")
	p, err := parseAVPacket(false, buf, &ks)
	if err != nil {
		t.Fatal(err)
	}
	want := audio
	want.Data = buf[19:]
	checkAVPacket(t, p, want)
	if p.AudioUnitSize() != 0x78 || p.AudioSourceUnits() != 2 || p.AudioFECUnits() != 1 {
		t.Fatalf("units: size %d, source %d, fec %d", p.AudioUnitSize(), p.AudioSourceUnits(), p.AudioFECUnits())
	}

	// protocol 12 with NALU info structs and haptics
	buf = mustHex(t, "13 "+header+" 000000 02 deadbeef")
	p, err = parseAVPacket(true, buf, &ks)
	if err != nil {
		t.Fatal(err)
	}
	want = audio
	want.UsesNALUInfoStructs = true
	want.Haptics = true
	want.Data = buf[23:]
	checkAVPacket(t, p, want)

	// protocol 12 sound
	buf = mustHex(t, "03 "+header+" 01 deadbeef")
	p, err = parseAVPacket(true, buf, &ks)
	if err != nil {
		t.Fatal(err)
	}
	want = audio
	want.Data = buf[20:]
	checkAVPacket(t, p, want)
}

func TestAVPacketParseShort(t *testing.T) {
	var ks keyState
	cases := []struct {
		name string
		v12  bool
		buf  []byte
	}{
		{"empty", false, nil},
		{"video header", false, chiakiAVPacket[:1+v9AVHeaderSizeVideo]},
		// enough for the header check, too short for the NALU info structs and the haptics byte; chiaki-ng's size
		// would wrap around here
		{"audio NALU", true, mustHex(t, "13 0102 0304 02027812 05 00000000 00000100 00 0000")},
		{"audio haptics", true, mustHex(t, "13 0102 0304 02027812 05 00000000 00000100 00 000000")},
	}
	for _, c := range cases {
		if _, err := parseAVPacket(c.v12, c.buf, &ks); err == nil {
			t.Fatalf("%s: parsed", c.name)
		}
	}
	if _, err := parseAVPacket(false, pyLocalData1, &ks); err == nil {
		t.Fatal("a control packet parsed as AV")
	}
}

func checkAVPacket(t *testing.T, got, want AVPacket) {
	t.Helper()
	gotData, wantData := got.Data, want.Data
	got.Data, want.Data = nil, nil
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("packet\n%+v, want\n%+v", got, want)
	}
	if !bytes.Equal(gotData, wantData) {
		t.Fatalf("data %x, want %x", gotData, wantData)
	}
}

func TestFormatFeedback(t *testing.T) {
	got := formatFeedback(packetTypeFeedbackHistory, 0x1234, 2, []byte{0x80, 0x88, 0xff})
	want := mustHex(t, "01 1234 02 00000000 00000000 8088ff")
	if !bytes.Equal(got, want) {
		t.Fatalf("feedback %x, want %x", got, want)
	}
}
