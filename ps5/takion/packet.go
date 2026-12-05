// Ported from chiaki-ng lib/src/takion.c (AGPL-3.0).

package takion

import (
	"encoding/binary"
	"errors"
	"fmt"
)

// Takion packet base types: the low nibble of the first byte of a datagram.
const (
	packetTypeControl         = 0
	packetTypeFeedbackHistory = 1
	packetTypeVideo           = 2
	packetTypeAudio           = 3
	packetTypeHandshake       = 4
	packetTypeCongestion      = 5
	packetTypeFeedbackState   = 6
	packetTypeClientInfo      = 8
	packetBaseTypeMask        = 0xf
)

// Chunk types of control packets, like SCTP (RFC 4960).
const (
	chunkTypeData      = 0
	chunkTypeInit      = 1
	chunkTypeInitAck   = 2
	chunkTypeDataAck   = 3
	chunkTypeCookie    = 0xa
	chunkTypeCookieAck = 0xb
)

// DataType is the type byte of a data chunk's payload.
type DataType uint8

// Data types the console sends (chiaki ChiakiTakionMessageDataType).
const (
	DataTypeProtobuf       DataType = 0
	DataTypeRumble         DataType = 7
	DataTypePadInfo        DataType = 9
	DataTypeTriggerEffects DataType = 11
)

const (
	messageHeaderSize = 0x10 // tag, gmac, key_pos, chunk type, chunk flags, payload size
	cookieSize        = 0x20

	aRwnd           = 0x19000 // advertised receiver window credit
	outboundStreams = 0x64
	inboundStreams  = 0x64

	congestionPacketSize = 0xf
	feedbackHeaderSize   = 0xc

	initPacketSize      = 1 + messageHeaderSize + 0x10
	initAckPacketSize   = 1 + messageHeaderSize + 0x10 + cookieSize
	cookiePacketSize    = 1 + messageHeaderSize + cookieSize
	cookieAckPacketSize = 1 + messageHeaderSize
	dataAckPacketSize   = 1 + messageHeaderSize + 0xc
	dataHeaderSize      = 9 // seq num, channel, zero, data type
	dataContHeaderSize  = 8 // seq num, channel, zero
)

// macOffset returns where the 4-byte GMAC sits in a packet of the base type, or -1.
func macOffset(baseType byte) int {
	switch baseType {
	case packetTypeControl:
		return 5
	case packetTypeVideo, packetTypeAudio:
		return 0xa
	case packetTypeCongestion:
		return 7
	default:
		return -1
	}
}

// keyPosOffset returns where the 4-byte key_pos sits in a packet of the base type, or -1.
func keyPosOffset(baseType byte) int {
	switch baseType {
	case packetTypeControl:
		return 0x9
	case packetTypeVideo, packetTypeAudio:
		return 0xe
	case packetTypeCongestion:
		return 0xb
	default:
		return -1
	}
}

var (
	errShortPacket   = errors.New("takion: packet too short")
	errUnknownPacket = errors.New("takion: packet type has no MAC")
)

// packetMAC computes the GMAC of a whole packet and writes it into its MAC field (chiaki_takion_packet_mac).
// The MAC field is zero while it is computed; control and congestion packets also zero their key_pos. Without a
// crypt the MAC field is just zeroed. It returns the new MAC and the one that was in the packet before.
func packetMAC(crypt *gkCrypt, buf []byte, keyPos uint64) (mac, old [gkGMACSize]byte, err error) {
	if len(buf) < 1 {
		return mac, old, errShortPacket
	}
	baseType := buf[0] & packetBaseTypeMask
	macOff, keyOff := macOffset(baseType), keyPosOffset(baseType)
	if macOff < 0 || keyOff < 0 {
		return mac, old, errUnknownPacket
	}
	if len(buf) < macOff+gkGMACSize || len(buf) < keyOff+4 {
		return mac, old, errShortPacket
	}
	copy(old[:], buf[macOff:])
	clear(buf[macOff : macOff+gkGMACSize])
	if crypt == nil {
		return mac, old, nil
	}
	zeroKeyPos := baseType == packetTypeControl || baseType == packetTypeCongestion
	var keyPosTmp [4]byte
	if zeroKeyPos {
		copy(keyPosTmp[:], buf[keyOff:])
		clear(buf[keyOff : keyOff+4])
	}
	mac, err = crypt.gmac(keyPos, buf)
	if zeroKeyPos {
		copy(buf[keyOff:], keyPosTmp[:])
	}
	if err != nil {
		return mac, old, err
	}
	copy(buf[macOff:], mac[:])
	return mac, old, nil
}

// readKeyPos returns the 64-bit key_pos of a received packet without committing it
// (chiaki_takion_packet_read_key_pos).
func readKeyPos(buf []byte, ks *keyState) (uint64, error) {
	if len(buf) < 1 {
		return 0, errShortPacket
	}
	off := keyPosOffset(buf[0] & packetBaseTypeMask)
	if off < 0 {
		return 0, errUnknownPacket
	}
	if len(buf) < off+4 {
		return 0, errShortPacket
	}
	return ks.requestPos(binary.BigEndian.Uint32(buf[off:]), false), nil
}

// writeMessageHeader writes the 16-byte header of a control packet after its type byte
// (takion_write_message_header). payloadDataSize excludes the chunk type, flags and size fields.
func writeMessageHeader(buf []byte, tag uint32, keyPos uint64, chunkType, chunkFlags byte, payloadDataSize int) {
	binary.BigEndian.PutUint32(buf[0:], tag)
	clear(buf[4:8]) // gmac
	binary.BigEndian.PutUint32(buf[8:], uint32(keyPos&0xffffffff))
	buf[0xc] = chunkType
	buf[0xd] = chunkFlags
	binary.BigEndian.PutUint16(buf[0xe:], uint16((payloadDataSize+4)&0xffff))
}

// message is a parsed control packet (TakionMessage).
type message struct {
	tag        uint32
	keyPos     uint64
	chunkType  byte
	chunkFlags byte
	payload    []byte
}

// parseMessage parses a control packet without its type byte (takion_parse_message). It checks the tag against
// tagLocal and the size field against the datagram.
func parseMessage(buf []byte, tagLocal uint32, ks *keyState) (message, error) {
	var m message
	if len(buf) < messageHeaderSize {
		return m, errShortPacket
	}
	m.tag = binary.BigEndian.Uint32(buf)
	m.keyPos = ks.requestPos(binary.BigEndian.Uint32(buf[8:]), true)
	m.chunkType = buf[0xc]
	m.chunkFlags = buf[0xd]
	size := int(binary.BigEndian.Uint16(buf[0xe:]))
	if m.tag != tagLocal {
		return m, fmt.Errorf("takion: message tag %#x is not ours", m.tag)
	}
	if len(buf) != size+0xc {
		return m, errors.New("takion: message payload size mismatch")
	}
	if size-4 > 0 {
		m.payload = buf[messageHeaderSize:]
	}
	return m, nil
}

// initPayload is the payload of INIT and the start of INIT_ACK.
type initPayload struct {
	tag             uint32
	aRwnd           uint32
	outboundStreams uint16
	inboundStreams  uint16
	initialSeqNum   uint32
	cookie          [cookieSize]byte // INIT_ACK only
}

// formatInit builds the INIT packet (takion_send_message_init). It is sent before the remote tag is known.
func formatInit(tagLocal, initialSeqNum uint32) []byte {
	buf := make([]byte, initPacketSize)
	buf[0] = packetTypeControl
	writeMessageHeader(buf[1:], 0, 0, chunkTypeInit, 0, 0x10)
	pl := buf[1+messageHeaderSize:]
	binary.BigEndian.PutUint32(pl[0:], tagLocal)
	binary.BigEndian.PutUint32(pl[4:], aRwnd)
	binary.BigEndian.PutUint16(pl[8:], outboundStreams)
	binary.BigEndian.PutUint16(pl[0xa:], inboundStreams)
	binary.BigEndian.PutUint32(pl[0xc:], initialSeqNum)
	return buf
}

// parseInitAck checks and parses an INIT_ACK datagram (takion_recv_message_init_ack).
func parseInitAck(buf []byte, tagLocal uint32, ks *keyState) (initPayload, error) {
	var p initPayload
	if len(buf) < initAckPacketSize {
		return p, fmt.Errorf("takion: got %d bytes while expecting INIT_ACK of %d", len(buf), initAckPacketSize)
	}
	if buf[0] != packetTypeControl {
		return p, fmt.Errorf("takion: got packet type %#x while expecting INIT_ACK", buf[0])
	}
	m, err := parseMessage(buf[1:], tagLocal, ks)
	if err != nil {
		return p, err
	}
	if m.chunkType != chunkTypeInitAck || m.chunkFlags != 0 {
		return p, fmt.Errorf("takion: got chunk (%#x, %#x) while expecting INIT_ACK", m.chunkType, m.chunkFlags)
	}
	if len(m.payload) != 0x10+cookieSize {
		return p, errors.New("takion: INIT_ACK payload has the wrong size")
	}
	pl := m.payload
	p.tag = binary.BigEndian.Uint32(pl[0:])
	p.aRwnd = binary.BigEndian.Uint32(pl[4:])
	p.outboundStreams = binary.BigEndian.Uint16(pl[8:])
	p.inboundStreams = binary.BigEndian.Uint16(pl[0xa:])
	p.initialSeqNum = binary.BigEndian.Uint32(pl[0xc:])
	copy(p.cookie[:], pl[0x10:])
	return p, nil
}

// formatCookie builds the COOKIE packet that echoes the console's cookie (takion_send_message_cookie).
func formatCookie(tagRemote uint32, cookie []byte) []byte {
	buf := make([]byte, cookiePacketSize)
	buf[0] = packetTypeControl
	writeMessageHeader(buf[1:], tagRemote, 0, chunkTypeCookie, 0, cookieSize)
	copy(buf[1+messageHeaderSize:], cookie)
	return buf
}

// parseCookieAck checks a COOKIE_ACK datagram (takion_recv_message_cookie_ack).
func parseCookieAck(buf []byte, tagLocal uint32, ks *keyState) error {
	if len(buf) < cookieAckPacketSize {
		return fmt.Errorf("takion: got %d bytes while expecting COOKIE_ACK of %d", len(buf), cookieAckPacketSize)
	}
	if buf[0] != packetTypeControl {
		return fmt.Errorf("takion: got packet type %#x while expecting COOKIE_ACK", buf[0])
	}
	m, err := parseMessage(buf[1:], tagLocal, ks)
	if err != nil {
		return err
	}
	if m.chunkType != chunkTypeCookieAck || m.chunkFlags != 0 {
		return fmt.Errorf("takion: got chunk (%#x, %#x) while expecting COOKIE_ACK", m.chunkType, m.chunkFlags)
	}
	return nil
}

// formatData builds a DATA packet without its MAC (chiaki_takion_send_message_data). cont leaves out the data
// type byte, as chiaki_takion_send_message_data_cont does for the continuation chunks of a split message.
func formatData(tagRemote uint32, keyPos uint64, chunkFlags byte, seqNum uint32, channel uint16, data []byte, cont bool) []byte {
	hdr := dataHeaderSize
	if cont {
		hdr = dataContHeaderSize
	}
	buf := make([]byte, 1+messageHeaderSize+hdr+len(data))
	buf[0] = packetTypeControl
	writeMessageHeader(buf[1:], tagRemote, keyPos, chunkTypeData, chunkFlags, hdr+len(data))
	pl := buf[1+messageHeaderSize:]
	binary.BigEndian.PutUint32(pl[0:], seqNum)
	binary.BigEndian.PutUint16(pl[4:], channel)
	// pl[6:8] zero, pl[8] data type 0 (protobuf) unless cont
	copy(pl[hdr:], data)
	return buf
}

// formatDataAck builds a DATA_ACK packet without its MAC (chiaki_takion_send_message_data_ack).
func formatDataAck(tagRemote uint32, keyPos uint64, seqNum uint32) []byte {
	buf := make([]byte, dataAckPacketSize)
	buf[0] = packetTypeControl
	writeMessageHeader(buf[1:], tagRemote, keyPos, chunkTypeDataAck, 0, 0xc)
	pl := buf[1+messageHeaderSize:]
	binary.BigEndian.PutUint32(pl[0:], seqNum)
	binary.BigEndian.PutUint32(pl[4:], aRwnd)
	// gap ack blocks and duplicate TSNs: 0
	return buf
}

// congestionPacket reports what arrived in the last interval (chiaki ChiakiTakionCongestionPacket).
type congestionPacket struct {
	word0    uint16
	received uint16
	lost     uint16
}

// formatCongestion builds a congestion packet without its MAC (chiaki_takion_format_congestion).
func formatCongestion(p congestionPacket, keyPos uint64) []byte {
	buf := make([]byte, congestionPacketSize)
	buf[0] = packetTypeCongestion
	binary.BigEndian.PutUint16(buf[1:], p.word0)
	binary.BigEndian.PutUint16(buf[3:], p.received)
	binary.BigEndian.PutUint16(buf[5:], p.lost)
	// buf[7:0xb] gmac
	binary.BigEndian.PutUint32(buf[0xb:], uint32(keyPos&0xffffffff))
	return buf
}

// formatFeedback builds a feedback state or history packet before encryption: type, sequence number, the
// number of entries less one, then key_pos and gmac (zero for now), then the payload
// (chiaki_takion_send_feedback_state, chiaki_takion_send_feedback_history).
func formatFeedback(packetType byte, seqNum uint16, countLessOne byte, payload []byte) []byte {
	buf := make([]byte, feedbackHeaderSize+len(payload))
	buf[0] = packetType
	binary.BigEndian.PutUint16(buf[1:], seqNum)
	buf[3] = countLessOne
	copy(buf[feedbackHeaderSize:], payload)
	return buf
}

// AV header sizes after the type byte (takion.h).
const (
	v9AVHeaderSizeVideo  = 0x17
	v9AVHeaderSizeAudio  = 0x12
	v12AVHeaderSizeVideo = 0x17
	v12AVHeaderSizeAudio = 0x13
)

// AVPacket is one video or audio packet of the stream, as chiaki's ChiakiTakionAVPacket. Stream hands it to the
// handler of Stream.SetAVHandler with Data already decrypted.
type AVPacket struct {
	Video   bool // false: audio (or haptics)
	Haptics bool // audio packet that carries DualSense haptics (protocol 12)

	PacketIndex uint16 // running number of the packet in its stream
	FrameIndex  uint16
	UnitIndex   uint16 // index of the unit in its frame
	// UnitsTotal is the number of units in the frame, source plus FEC.
	UnitsTotal uint16
	// UnitsFEC is the number of FEC units of a video frame. For audio it is the raw low 16 bits: see
	// AudioUnitSize, AudioSourceUnits and AudioFECUnits.
	UnitsFEC uint16

	Codec               uint8
	UsesNALUInfoStructs bool
	WordAt0x18          uint16
	AdaptiveStreamIndex uint8 // index into StreamInfo.Resolutions
	ByteAt0x2c          uint8

	KeyPos uint64 // position of the payload in the console's key stream
	Data   []byte // the payload (decrypted when it comes from Stream)
}

// AudioUnitSize is the size of one audio unit.
func (p *AVPacket) AudioUnitSize() int { return int(p.UnitsFEC >> 8) }

// AudioSourceUnits is the number of source units in an audio packet.
func (p *AVPacket) AudioSourceUnits() int { return int(p.UnitsFEC & 0xf) }

// AudioFECUnits is the number of FEC units in an audio packet.
func (p *AVPacket) AudioFECUnits() int { return int(p.UnitsFEC>>4) & 0xf }

// parseAVPacket parses the header of a video or audio packet (chiaki av_packet_parse, the protocol 9 and 12
// layouts). Data aliases buf. ks is advanced: like chiaki, the key_pos is committed during parsing.
func parseAVPacket(v12 bool, buf []byte, ks *keyState) (AVPacket, error) {
	var p AVPacket
	if len(buf) < 1 {
		return p, errShortPacket
	}
	baseType := buf[0] & packetBaseTypeMask
	if baseType != packetTypeVideo && baseType != packetTypeAudio {
		return p, errors.New("takion: not an AV packet")
	}
	p.Video = baseType == packetTypeVideo
	p.UsesNALUInfoStructs = (buf[0]>>4)&1 != 0

	av := buf[1:]
	headerSize := v9AVHeaderSizeAudio
	switch {
	case v12 && p.Video:
		headerSize = v12AVHeaderSizeVideo
	case v12:
		headerSize = v12AVHeaderSizeAudio
	case p.Video:
		headerSize = v9AVHeaderSizeVideo
	}
	if len(av) < headerSize+1 {
		return p, errShortPacket
	}

	p.PacketIndex = binary.BigEndian.Uint16(av[0:])
	p.FrameIndex = binary.BigEndian.Uint16(av[2:])
	dword2 := binary.BigEndian.Uint32(av[4:])
	if p.Video {
		p.UnitIndex = uint16((dword2 >> 0x15) & 0x7ff)
		p.UnitsTotal = uint16(((dword2 >> 0xa) & 0x7ff) + 1)
		p.UnitsFEC = uint16(dword2 & 0x3ff)
	} else {
		p.UnitIndex = uint16((dword2 >> 0x18) & 0xff)
		p.UnitsTotal = uint16(((dword2 >> 0x10) & 0xff) + 1)
		p.UnitsFEC = uint16(dword2 & 0xffff)
	}
	p.Codec = av[8]
	p.KeyPos = ks.requestPos(binary.BigEndian.Uint32(av[0xd:]), true)

	av = av[0x11:]
	if p.Video {
		p.WordAt0x18 = binary.BigEndian.Uint16(av[0:])
		p.AdaptiveStreamIndex = av[2] >> 5
		av = av[3:]
		p.ByteAt0x2c = av[0]
	} else {
		av = av[1:]
	}
	if p.UsesNALUInfoStructs {
		if len(av) < 3 {
			return p, errShortPacket
		}
		av = av[3:]
	}
	if v12 && !p.Video {
		if len(av) < 1 {
			return p, errShortPacket
		}
		p.Haptics = av[0] == 0x02
		av = av[1:]
	}
	p.Data = av
	return p, nil
}
