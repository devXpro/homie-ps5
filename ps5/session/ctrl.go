// Ported from chiaki-ng lib/src/ctrl.c (AGPL-3.0).

package session

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/devXpro/homie-ps5/ps5/rpcrypt"
)

// Ctrl message types (chiaki-ng CtrlMessageType).
const (
	msgDisplayA                 uint16 = 0x1
	msgLoginPinReq              uint16 = 0x4
	msgLogin                    uint16 = 0x5
	msgKeyboardEnable           uint16 = 0xd
	msgDualSenseConnect         uint16 = 0x11 // sent by ctrl_enable_features without a name
	msgEnableDualSenseFeatures  uint16 = 0x13
	msgGoHome                   uint16 = 0x14
	msgDisplayB                 uint16 = 0x16
	msgKeyboardEnableToggle     uint16 = 0x20
	msgKeyboardOpen             uint16 = 0x21
	msgKeyboardCloseRemote      uint16 = 0x22
	msgKeyboardTextChangeReq    uint16 = 0x23
	msgKeyboardTextChangeRes    uint16 = 0x24
	msgKeyboardCloseReq         uint16 = 0x25
	msgSessionID                uint16 = 0x33
	msgSwitchToStreamConnection uint16 = 0x34
	msgMicToggle                uint16 = 0x36
	msgGotoBed                  uint16 = 0x50
	msgHeartbeatReq             uint16 = 0xfe
	msgHeartbeatRep             uint16 = 0x1fe
	msgDisplayDevices           uint16 = 0x910
	msgLoginPinRep              uint16 = 0x8004
)

const (
	// headerSize is the size of a ctrl message header: payload size (uint32), type (uint16), zero (uint16).
	headerSize = 8
	// maxPayload bounds a received message. chiaki-ng's receive buffer is 512 bytes and a longer message ends its
	// ctrl channel; a keyboard holding a long text should not end the session here.
	maxPayload = 64 << 10
	// didSize is the size of the device ID, RP-Did (CHIAKI_RP_DID_SIZE).
	didSize = 32
	// Payload layouts of the keyboard messages (CtrlKeyboardOpenMessage, CtrlKeyboardTextRequestMessage,
	// CtrlKeyboardTextResponseMessage).
	keyboardOpenSize       = 0x20 // 0x1c unknown bytes, then the text length
	textChangeRequestSize  = 0x24 // counter, text length, 0x18 unknown bytes, text length again
	textChangeResponseSize = 0x28 // counter, unknown, text length, unknown, 0x10 unknown bytes, unknown, text length
)

// The fixed payloads of ctrl.c.
var (
	goHomePayload        = []byte{0x00, 0xff, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0} // ctrl_message_go_home
	keyboardAccept       = []byte{0x00, 0x00, 0x00, 0x00}                               // chiaki_ctrl_keyboard_accept
	keyboardReject       = []byte{0x00, 0x00, 0x00, 0x01}                               // chiaki_ctrl_keyboard_reject
	dualSenseFeatures    = []byte{0x00, 0x40, 0x00}                                     // ctrl_enable_features
	dualSenseConnect     = []byte{0xa0, 0xab, 0x51, 0xbd, 0xd1, 0x7e, 0x00, 0x00, 0xff, 0xff, 0xff, 0xff, 0xff, 0x00, 0x00, 0x00}
	keyboardSignature    = []byte{0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x05, 0xae, 0, 0, 0, 0, 0, 0, 0, 0} // "TODO: Signature ?!" in ctrl.c
	keyboardEnableToggle = []byte{0x01}
	// micUnmuted is ctrl_message_toggle_microphone(ctrl, false): {0, 1, 1, 89}.
	micUnmuted     = []byte{0x00, 0x01, 0x01, 89}
	displayDevices = []byte{0x00, 0x00, 0x00, 0x00}
)

// didPrefix and didSuffix frame the 16 random bytes of the device ID (chiaki_session_init; pyremoteplay _gen_did).
var (
	didPrefix = []byte{0x00, 0x18, 0x00, 0x00, 0x00, 0x07, 0x00, 0x40, 0x00, 0x80}
	didSuffix = []byte{0x00, 0x00, 0x00, 0x00, 0x00, 0x00}
)

// newDID returns a fresh device ID: the prefix, 16 random bytes, six zeros.
func newDID() ([didSize]byte, error) {
	var did [didSize]byte
	copy(did[:], didPrefix)
	if _, err := rand.Read(did[len(didPrefix) : didSize-len(didSuffix)]); err != nil {
		return did, fmt.Errorf("session: random device ID: %w", err)
	}
	return did, nil
}

// ctrlRequest builds the ctrl request of ctrl_connect, byte for byte: RP-Auth (the 16-byte registration key),
// RP-Did, RP-OSType (with its NUL), RP-StartBitrate (four zeros) and RP-StreamingType (1, H.264, little endian) are
// encrypted with the session cipher at local counters 0 to 4 and base64-encoded. It returns the next local counter.
func ctrlRequest(host string, port int, c *rpcrypt.Cipher, registKey [rpcrypt.KeySize]byte, did [didSize]byte) ([]byte, uint64) {
	var counter uint64
	enc := func(plain []byte) string {
		s := base64.StdEncoding.EncodeToString(c.Encrypt(counter, plain))
		counter++
		return s
	}
	auth := enc(registKey[:])
	didB64 := enc(did[:])
	osTypeB64 := enc(append([]byte(osType), 0))
	bitrate := enc([]byte{0, 0, 0, 0})
	streamingType := enc([]byte{1, 0, 0, 0}) // CHIAKI_CODEC_H264; the stream asks for "avc" too
	return fmt.Appendf(nil, "GET %s HTTP/1.1\r\n"+
		"Host: %s:%d\r\n"+
		"User-Agent: %s\r\n"+
		"Connection: keep-alive\r\n"+
		"Content-Length: 0\r\n"+
		"RP-Auth: %s\r\n"+
		"RP-Version: %s\r\n"+
		"RP-Did: %s\r\n"+
		"RP-ControllerType: 3\r\n"+
		"RP-ClientType: 11\r\n"+
		"RP-OSType: %s\r\n"+
		"RP-ConPath: 1\r\n"+
		"RP-PadProcNo: 3\r\n"+
		"RP-StartBitrate: %s\r\n"+
		"RP-StreamingType: %s\r\n"+
		"\r\n", ctrlPath, host, port, userAgent, auth, rpVersion, didB64, osTypeB64, bitrate, streamingType), counter
}

// ctrl is the ctrl channel once its request was answered: framing, encryption and the receive loop.
type ctrl struct {
	log     *slog.Logger
	conn    net.Conn
	cipher  *rpcrypt.Cipher
	timeout time.Duration // bounds one send (CTRL_EXPECT_TIMEOUT)

	wmu         sync.Mutex // one message at a time, so that the local counter follows the byte stream
	local       uint64     // the next local counter
	textCounter uint32     // keyboard_text_counter

	remote uint64 // the next remote counter; the receive loop's

	// onMessage runs on the receive loop for every message; an error ends the channel with it.
	onMessage func(typ uint16, payload []byte) error

	closeOnce sync.Once
	closing   chan struct{} // closed by close: the end of the receive loop is ours
	done      chan struct{} // closed when the receive loop ends
	err       error         // why it ended; read after done
}

func newCtrl(log *slog.Logger, conn net.Conn, c *rpcrypt.Cipher, timeout time.Duration, local, remote uint64) *ctrl {
	return &ctrl{
		log: log, conn: conn, cipher: c, timeout: timeout, local: local, remote: remote,
		closing: make(chan struct{}), done: make(chan struct{}),
	}
}

// message frames one ctrl message (ctrl_message_send): the header, then the payload encrypted at counter. A message
// without payload carries none and uses no counter.
func message(c *rpcrypt.Cipher, counter uint64, typ uint16, payload []byte) []byte {
	msg := make([]byte, headerSize+len(payload))
	binary.BigEndian.PutUint32(msg, uint32(len(payload))) //nolint:gosec // G115: far below 4 GiB (a mask overflows int on 32-bit)
	binary.BigEndian.PutUint16(msg[4:], typ)
	if len(payload) > 0 {
		copy(msg[headerSize:], c.Encrypt(counter, payload))
	}
	return msg
}

// send sends one message.
func (c *ctrl) send(typ uint16, payload []byte) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	return c.sendLocked(typ, payload)
}

func (c *ctrl) sendLocked(typ uint16, payload []byte) error {
	msg := message(c.cipher, c.local, typ, payload)
	if len(payload) > 0 {
		c.local++
	}
	if err := c.conn.SetWriteDeadline(time.Now().Add(c.timeout)); err != nil {
		return fmt.Errorf("session: ctrl: %w", err)
	}
	if _, err := c.conn.Write(msg); err != nil {
		return fmt.Errorf("session: ctrl: send message %#x: %w", typ, err)
	}
	c.log.Debug("ctrl: sent", "type", fmt.Sprintf("%#x", typ), "size", len(payload))
	return nil
}

// sendText sends TEXT_CHANGE_REQ with the next keyboard text counter (chiaki_ctrl_keyboard_set_text).
func (c *ctrl) sendText(text string) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	c.textCounter++
	return c.sendLocked(msgKeyboardTextChangeReq, textChangeRequest(c.textCounter, text))
}

// textChangeRequest is the TEXT_CHANGE_REQ payload: counter, length, 0x18 zero bytes, length, the UTF-8 text.
func textChangeRequest(counter uint32, text string) []byte {
	b := make([]byte, textChangeRequestSize+len(text))
	n := uint32(len(text)) //nolint:gosec // G115: far below 4 GiB (a mask overflows int on 32-bit)
	binary.BigEndian.PutUint32(b[0:], counter)
	binary.BigEndian.PutUint32(b[4:], n)
	binary.BigEndian.PutUint32(b[0x20:], n)
	copy(b[textChangeRequestSize:], text)
	return b
}

// start runs the receive loop on what came after the answer header and what comes next.
func (c *ctrl) start(rest []byte) {
	go c.receive(rest)
}

// receive reads messages until the connection ends (the receive part of ctrl_thread_func). Every message with a
// payload is decrypted at the next remote counter, whatever its type.
func (c *ctrl) receive(buf []byte) {
	defer close(c.done)
	chunk := make([]byte, 4096)
	for {
		for len(buf) >= headerSize {
			size := binary.BigEndian.Uint32(buf)
			if size > maxPayload {
				c.err = fmt.Errorf("session: ctrl: the console sent a message of %d bytes", size)
				return
			}
			end := headerSize + int(size)
			if len(buf) < end {
				break
			}
			typ := binary.BigEndian.Uint16(buf[4:])
			payload := buf[headerSize:end]
			if size > 0 {
				payload = c.cipher.Decrypt(c.remote, payload)
				c.remote++
			}
			c.log.Debug("ctrl: received", "type", fmt.Sprintf("%#x", typ), "size", size)
			if err := c.onMessage(typ, payload); err != nil {
				c.err = err
				return
			}
			buf = buf[end:]
		}
		if err := c.conn.SetReadDeadline(time.Time{}); err != nil {
			c.err = c.readError(err)
			return
		}
		n, err := c.conn.Read(chunk)
		buf = append(buf, chunk[:n]...)
		if err != nil {
			c.err = c.readError(err)
			return
		}
	}
}

func (c *ctrl) readError(err error) error {
	select {
	case <-c.closing:
		return ErrClosed
	default:
	}
	if errors.Is(err, io.EOF) {
		return errCtrlClosed
	}
	return fmt.Errorf("session: ctrl: %w", err)
}

// errCtrlClosed is how the ctrl channel ends when the console closes it.
var errCtrlClosed = errors.New("session: ctrl: the console closed the connection")

// close ends the connection and waits for the receive loop.
func (c *ctrl) close() {
	c.closeOnce.Do(func() {
		close(c.closing)
		_ = c.conn.Close()
	})
	<-c.done
}

// isDigits reports whether s is a non-empty run of ASCII digits.
func isDigits(s string) bool {
	return s != "" && strings.Trim(s, "0123456789") == ""
}

// sleep waits d, or until ctx ends.
func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
