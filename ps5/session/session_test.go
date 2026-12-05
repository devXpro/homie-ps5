// Ported from chiaki-ng lib/src/session.c and lib/src/ctrl.c (AGPL-3.0): the expected requests and messages are
// worked out from what those files send, field for field.

package session

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/devXpro/homie-ps5/ps5"
	"github.com/devXpro/homie-ps5/ps5/rpcrypt"
	"github.com/devXpro/homie-ps5/ps5/takion"
)

func TestRegistKeyHex(t *testing.T) {
	key, err := ps5.DecodeRegistKey(testCreds.RegistKey)
	if err != nil {
		t.Fatal(err)
	}
	// RP-Registkey is the hex of the key bytes up to the first zero: the RegistKey the console gave at registration.
	if got := registKeyHex(key); got != testCreds.RegistKey {
		t.Errorf("registKeyHex = %q", got)
	}
	full := [16]byte{}
	copy(full[:], "0123456789abcdef")
	if got := registKeyHex(full); got != "30313233343536373839616263646566" {
		t.Errorf("registKeyHex of 16 bytes = %q", got)
	}
}

func TestInitRequestBytes(t *testing.T) {
	got := initRequest("192.0.2.10", 9295, "3265626635333964")
	want := "GET /sie/ps5/rp/sess/init HTTP/1.1\r\n" +
		"Host: 192.0.2.10:9295\r\n" +
		"User-Agent: remoteplay Windows\r\n" +
		"Connection: close\r\n" +
		"Content-Length: 0\r\n" +
		"RP-Registkey: 3265626635333964\r\n" +
		"Rp-Version: 1.0\r\n" +
		"\r\n"
	if string(got) != want {
		t.Errorf("init request\n%q\nwant\n%q", got, want)
	}
}

// ctrlLine is one line of the expected ctrl request; enc >= 0 means the value is base64 of plain encrypted at that
// local counter.
type ctrlLine struct {
	text  string
	enc   int
	plain []byte
}

// checkCtrlRequest checks a ctrl request line by line, decrypting its encrypted values with the console's cipher.
func checkCtrlRequest(t *testing.T, raw []byte, port int, c *rpcrypt.Cipher) (did []byte) {
	t.Helper()
	registKey := append([]byte("2ebf539d"), make([]byte, 8)...)
	want := []ctrlLine{
		{text: "GET /sie/ps5/rp/sess/ctrl HTTP/1.1", enc: -1},
		{text: "Host: 127.0.0.1:" + strconv.Itoa(port), enc: -1},
		{text: "User-Agent: remoteplay Windows", enc: -1},
		{text: "Connection: keep-alive", enc: -1},
		{text: "Content-Length: 0", enc: -1},
		{text: "RP-Auth: ", enc: 0, plain: registKey},
		{text: "RP-Version: 1.0", enc: -1},
		{text: "RP-Did: ", enc: 1},
		{text: "RP-ControllerType: 3", enc: -1},
		{text: "RP-ClientType: 11", enc: -1},
		{text: "RP-OSType: ", enc: 2, plain: []byte("Win10.0.0\x00")},
		{text: "RP-ConPath: 1", enc: -1},
		{text: "RP-PadProcNo: 3", enc: -1},
		{text: "RP-StartBitrate: ", enc: 3, plain: []byte{0, 0, 0, 0}},
		{text: "RP-StreamingType: ", enc: 4, plain: []byte{1, 0, 0, 0}},
	}
	text, ok := strings.CutSuffix(string(raw), "\r\n\r\n")
	if !ok {
		t.Fatalf("ctrl request does not end with an empty line: %q", raw)
	}
	lines := strings.Split(text, "\r\n")
	if len(lines) != len(want) {
		t.Fatalf("ctrl request has %d lines, want %d:\n%s", len(lines), len(want), text)
	}
	for i, w := range want {
		if w.enc < 0 {
			if lines[i] != w.text {
				t.Errorf("line %d is %q, want %q", i, lines[i], w.text)
			}
			continue
		}
		value, ok := strings.CutPrefix(lines[i], w.text)
		if !ok {
			t.Fatalf("line %d is %q, want %q...", i, lines[i], w.text)
		}
		enc, err := base64.StdEncoding.DecodeString(value)
		if err != nil {
			t.Fatalf("line %d: %v", i, err)
		}
		plain := c.Decrypt(uint64(w.enc), enc)
		if w.plain == nil {
			did = plain
			continue
		}
		if !bytes.Equal(plain, w.plain) {
			t.Errorf("%s decrypts at counter %d to %x, want %x", strings.TrimSuffix(w.text, ": "), w.enc, plain, w.plain)
		}
	}
	if len(did) != 32 || !bytes.HasPrefix(did, []byte{0x00, 0x18, 0x00, 0x00, 0x00, 0x07, 0x00, 0x40, 0x00, 0x80}) ||
		!bytes.HasSuffix(did, make([]byte, 6)) || bytes.Equal(did[10:26], make([]byte, 16)) {
		t.Errorf("RP-Did %x", did)
	}
	return did
}

func TestCtrlRequestCounters(t *testing.T) {
	c, err := rpcrypt.NewAuthCipher(rpcrypt.PS5, bytes.Repeat([]byte{7}, 16), testCreds.RPKey)
	if err != nil {
		t.Fatal(err)
	}
	key, _ := ps5.DecodeRegistKey(testCreds.RegistKey)
	did, err := newDID()
	if err != nil {
		t.Fatal(err)
	}
	req, next := ctrlRequest("127.0.0.1", 9295, c, key, did)
	if next != 5 {
		t.Errorf("next local counter %d, want 5", next)
	}
	if got := checkCtrlRequest(t, req, 9295, c); !bytes.Equal(got, did[:]) {
		t.Errorf("RP-Did %x, want %x", got, did)
	}
	other, _ := newDID()
	if other == did {
		t.Error("two device IDs are the same")
	}
}

func TestMessageFraming(t *testing.T) {
	c, err := rpcrypt.NewAuthCipher(rpcrypt.PS5, bytes.Repeat([]byte{9}, 16), testCreds.RPKey)
	if err != nil {
		t.Fatal(err)
	}
	payload := []byte{0x00, 0xff, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0}
	got := message(c, 6, 0x14, payload)
	want := append([]byte{0, 0, 0, 0x10, 0x00, 0x14, 0, 0}, c.Encrypt(6, payload)...)
	if !bytes.Equal(got, want) {
		t.Errorf("GO_HOME %x, want %x", got, want)
	}
	if got := message(c, 6, 0x1fe, nil); !bytes.Equal(got, []byte{0, 0, 0, 0, 0x01, 0xfe, 0, 0}) {
		t.Errorf("HEARTBEAT_REP %x", got)
	}
	if got := message(c, 0, 0x910, []byte{0, 0, 0, 0})[:8]; !bytes.Equal(got, []byte{0, 0, 0, 4, 0x09, 0x10, 0, 0}) {
		t.Errorf("DISPLAY_DEVICES header %x", got)
	}
}

func TestTextChangeRequest(t *testing.T) {
	got := textChangeRequest(3, "Astro Bot")
	want := make([]byte, 0x24)
	copy(want, []byte{0, 0, 0, 3, 0, 0, 0, 9})
	copy(want[0x20:], []byte{0, 0, 0, 9})
	want = append(want, "Astro Bot"...)
	if !bytes.Equal(got, want) {
		t.Errorf("TEXT_CHANGE_REQ %x, want %x", got, want)
	}
	// The length counts UTF-8 bytes, as strlen does.
	if got := textChangeRequest(1, "Ż"); binary.BigEndian.Uint32(got[4:]) != 2 || len(got) != 0x26 {
		t.Errorf("UTF-8 text: %x", got)
	}
}

func TestParseReason(t *testing.T) {
	for _, c := range []struct {
		text string
		want uint32
	}{
		{"80108b10", 0x80108b10},
		{"0x80108B09", 0x80108b09},
		{" 80108b02 ", 0x80108b02},
		{"80108b15xyz", 0x80108b15},
		{"", 0},
		{"nothing", 0},
	} {
		if got := parseReason(c.text); got != c.want {
			t.Errorf("parseReason(%q) = %#x, want %#x", c.text, got, c.want)
		}
	}
}

func TestOptionsChecks(t *testing.T) {
	for _, c := range []struct {
		name  string
		creds func(*ps5.Credentials)
		opts  Options
		want  string
	}{
		{"regist key", func(c *ps5.Credentials) { c.RegistKey = "not hex" }, Options{}, "is damaged"},
		{"RP-Key", func(c *ps5.Credentials) { c.RPKey = c.RPKey[:8] }, Options{}, "no valid RP-Key"},
		{"passcode", func(*ps5.Credentials) {}, Options{LoginPasscode: "12a4"}, "digits only"},
	} {
		creds := testCreds
		creds.RPKey = append([]byte(nil), testCreds.RPKey...)
		c.creds(&creds)
		_, err := Open(t.Context(), "192.0.2.10", creds, c.opts)
		wantUserError(t, err, c.want)
	}
}

func TestOpenAndCommands(t *testing.T) {
	f := newFakePS5(t)
	d := &fakeDialer{}
	s, c := start(t, f, f.options(d))

	// Session init, byte for byte, then ctrl.
	inits, ctrls, cipher := f.requests()
	wantInit := "GET /sie/ps5/rp/sess/init HTTP/1.1\r\n" +
		"Host: 127.0.0.1:" + strconv.Itoa(f.port) + "\r\n" +
		"User-Agent: remoteplay Windows\r\n" +
		"Connection: close\r\n" +
		"Content-Length: 0\r\n" +
		"RP-Registkey: 3265626635333964\r\n" +
		"Rp-Version: 1.0\r\n" +
		"\r\n"
	if len(inits) != 1 || string(inits[0]) != wantInit {
		t.Fatalf("session init requests %q", inits)
	}
	if len(ctrls) != 1 {
		t.Fatalf("%d ctrl requests", len(ctrls))
	}
	checkCtrlRequest(t, ctrls[0], f.port, cipher)

	// The stream got the console's session ID, the address and the session cipher.
	st := d.last(t)
	if st.cfg.SessionID != testSessionID || st.cfg.Addr != "127.0.0.1:"+strconv.Itoa(testStreamPort) {
		t.Errorf("stream config: session ID %q, addr %q", st.cfg.SessionID, st.cfg.Addr)
	}
	zeros := make([]byte, 16)
	if !bytes.Equal(st.cfg.Encrypt(0, zeros), cipher.Encrypt(0, zeros)) || !bytes.Equal(st.cfg.Encrypt(7, zeros), cipher.Encrypt(7, zeros)) {
		t.Error("the stream's Encrypt is not the session cipher")
	}
	if st.cfg.HandshakeKey != nil || st.cfg.DualShock4 {
		t.Error("the stream config sets a handshake key or a DualShock 4")
	}
	if s.Stream() != nil {
		t.Error("Stream() is not nil with a test dialer")
	}

	// A heartbeat is answered at once.
	c.sync(t)

	// Buttons go to the stream.
	ctx := t.Context()
	if err := s.Tap(ctx, ps5.ButtonCross, 0); err != nil {
		t.Fatal(err)
	}
	begin := time.Now()
	if err := s.Press(ctx, []Step{
		{Button: ps5.ButtonUp, Wait: time.Millisecond},
		{Button: ps5.ButtonRight, Hold: 250 * time.Millisecond, Wait: time.Millisecond},
		{Button: ps5.ButtonCircle},
	}); err != nil {
		t.Fatal(err)
	}
	if time.Since(begin) < DefaultWait {
		t.Error("Press did not wait DefaultWait after a step without a wait")
	}
	want := []tapCall{{ps5.ButtonCross, 0}, {ps5.ButtonUp, 0}, {ps5.ButtonRight, 250 * time.Millisecond}, {ps5.ButtonCircle, 0}}
	if got := st.tapped(); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("taps %v, want %v", got, want)
	}
	c.quiet(t, 50*time.Millisecond) // buttons use the stream only

	// Without a keyboard, keyboard commands fail for the person; WaitKeyboard waits for ctx.
	if err := s.SetText(ctx, "Astro Bot"); !errors.Is(err, ErrNoKeyboard) {
		t.Errorf("SetText without a keyboard: %v", err)
	} else {
		wantUserError(t, err, "No on-screen keyboard is open")
	}
	if err := s.Submit(ctx); !errors.Is(err, ErrNoKeyboard) {
		t.Errorf("Submit without a keyboard: %v", err)
	}
	short, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	if err := s.WaitKeyboard(short); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("WaitKeyboard without a keyboard: %v", err)
	}
	cancel()
	// The first WaitKeyboard enabled the keyboard messages; no later call sends them again.
	c.expectAll(t, keyboardEnable)

	// The console opens its keyboard.
	waited := make(chan error, 1)
	go func() { waited <- s.WaitKeyboard(ctx) }()
	c.write(t, msgKeyboardOpen, make([]byte, 0x20))
	select {
	case err := <-waited:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("WaitKeyboard did not see KEYBOARD_OPEN")
	}
	if !s.KeyboardOpen() {
		t.Fatal("KeyboardOpen is false")
	}

	// SetText sends TEXT_CHANGE_REQ with counter 1 and returns on TEXT_CHANGE_RES.
	setText := make(chan error, 1)
	begin = time.Now()
	go func() { setText <- s.SetText(ctx, "Astro Bot") }()
	text := append(append(append([]byte{0, 0, 0, 1, 0, 0, 0, 9}, make([]byte, 0x18)...), 0, 0, 0, 9), "Astro Bot"...)
	c.expect(t, msgKeyboardTextChangeReq, text)
	res := make([]byte, 0x28+9)
	binary.BigEndian.PutUint32(res, 1)
	binary.BigEndian.PutUint32(res[8:], 9)
	c.write(t, msgKeyboardTextChangeRes, res)
	if err := <-setText; err != nil {
		t.Fatal(err)
	}
	if time.Since(begin) >= textEchoWait {
		t.Error("SetText waited for the echo it had")
	}
	// Without an echo it gives up waiting after textEchoWait, and the counter goes on.
	begin = time.Now()
	if err := s.SetText(ctx, "Astro"); err != nil {
		t.Fatal(err)
	}
	if time.Since(begin) < textEchoWait {
		t.Error("SetText did not wait for an echo")
	}
	c.expect(t, msgKeyboardTextChangeReq, append(append(append([]byte{0, 0, 0, 2, 0, 0, 0, 5}, make([]byte, 0x18)...), 0, 0, 0, 5), "Astro"...))

	// Submit accepts the text and closes the keyboard.
	if err := s.Submit(ctx); err != nil {
		t.Fatal(err)
	}
	c.expect(t, msgKeyboardCloseReq, []byte{0, 0, 0, 0})
	if s.KeyboardOpen() {
		t.Error("the keyboard is open after Submit")
	}

	// CancelKeyboard rejects; KEYBOARD_CLOSE_REMOTE closes it from the console's side.
	c.write(t, msgKeyboardOpen, make([]byte, 0x20))
	c.sync(t)
	if err := s.CancelKeyboard(ctx); err != nil {
		t.Fatal(err)
	}
	c.expect(t, msgKeyboardCloseReq, []byte{0, 0, 0, 1})
	c.write(t, msgKeyboardOpen, make([]byte, 0x20))
	c.write(t, msgKeyboardCloseRemote, nil)
	c.sync(t)
	if s.KeyboardOpen() {
		t.Error("the keyboard is open after KEYBOARD_CLOSE_REMOTE")
	}

	// Home sends GO_HOME and leaves no keyboard open.
	c.write(t, msgKeyboardOpen, make([]byte, 0x20))
	c.sync(t)
	if err := s.Home(ctx); err != nil {
		t.Fatal(err)
	}
	c.expect(t, msgGoHome, []byte{0x00, 0xff, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0})
	if s.KeyboardOpen() {
		t.Error("the keyboard is open after Home")
	}

	// Standby sends GOTO_BED without a payload; the console then closes ctrl and the session ends at once.
	standby := make(chan error, 1)
	begin = time.Now()
	go func() { standby <- s.Standby(ctx) }()
	c.expect(t, msgGotoBed, nil)
	_ = c.conn.Close()
	if err := <-standby; err != nil {
		t.Fatal(err)
	}
	if time.Since(begin) >= standbyGrace {
		t.Error("Standby waited out its grace although the console closed ctrl")
	}
	select {
	case <-s.Done():
	default:
		t.Fatal("the session runs after Standby")
	}
	if !st.closedByUs() {
		t.Error("the stream was not closed")
	}
	if err := s.Tap(ctx, ps5.ButtonCross, 0); err == nil {
		t.Error("Tap works after Standby")
	}
	if err := s.Home(ctx); err == nil {
		t.Error("Home works after Standby")
	}
}

func TestReopenUsesNewCipher(t *testing.T) {
	f := newFakePS5(t)
	d := &fakeDialer{}
	s, c := start(t, f, f.options(d))
	_, _, first := f.requests()
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	c.waitClosed(t)
	if !errors.Is(s.Err(), ErrClosed) {
		t.Errorf("Err after Close: %v", s.Err())
	}
	if err := s.Close(); err != nil {
		t.Errorf("second Close: %v", err)
	}

	s, c = start(t, f, f.options(d))
	_, ctrls, second := f.requests()
	zeros := make([]byte, 16)
	if bytes.Equal(first.Encrypt(0, zeros), second.Encrypt(0, zeros)) {
		t.Fatal("the fake console gave the same nonce twice")
	}
	if !bytes.Equal(d.last(t).cfg.Encrypt(0, zeros), second.Encrypt(0, zeros)) {
		t.Error("the second session does not use its own cipher")
	}
	did1, did2 := checkCtrlRequest(t, ctrls[0], f.port, first), checkCtrlRequest(t, ctrls[1], f.port, second)
	if bytes.Equal(did1, did2) {
		t.Error("both sessions sent the same RP-Did")
	}
	if err := s.Home(t.Context()); err != nil {
		t.Fatal(err)
	}
	c.expect(t, msgGoHome, []byte{0x00, 0xff, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0})
}

func TestSessionIDInTheAnswer(t *testing.T) {
	// The first message comes in the same segment as the answer header.
	f := newFakePS5(t)
	f.set(func(f *fakePS5) { f.idWithAnswer = testSessionID })
	d := &fakeDialer{}
	ch := openAsync(t.Context(), f.options(d))
	c := f.ctrl(t)
	c.expectFeatures(t)
	if _, err := waitOpen(t, ch); err != nil {
		t.Fatal(err)
	}
	if got := d.last(t).cfg.SessionID; got != testSessionID {
		t.Errorf("session ID %q", got)
	}
}

func TestRemoteCounterSkipsEveryPayload(t *testing.T) {
	// Messages the client ignores still use a counter; otherwise the session ID after them would not decrypt.
	f := newFakePS5(t)
	d := &fakeDialer{}
	ch := openAsync(t.Context(), f.options(d))
	c := f.ctrl(t)
	c.write(t, 0x9999, []byte("unknown"))
	c.write(t, msgDisplayA, []byte{0})
	c.write(t, msgSwitchToStreamConnection, []byte{1, 2, 3})
	c.write(t, msgKeyboardOpen, []byte{1}) // too short, ignored
	c.write(t, msgSessionID, append([]byte{0x4a}, testSessionID...))
	c.expectFeatures(t)
	s, err := waitOpen(t, ch)
	if err != nil {
		t.Fatal(err)
	}
	if got := d.last(t).cfg.SessionID; got != testSessionID {
		t.Errorf("session ID %q", got)
	}
	if s.KeyboardOpen() {
		t.Error("a short KEYBOARD_OPEN opened the keyboard")
	}
}

var fallbackID = regexp.MustCompile(`^[0-9]{1,15}[A-Za-z0-9+/]{64}$`)

func TestSessionIDFallback(t *testing.T) {
	for name, payload := range map[string][]byte{
		"empty":              {0x4a},
		"too short":          append([]byte{0x4a}, strings.Repeat("a", 23)...),
		"too long":           append([]byte{0x4a}, strings.Repeat("a", 79)...),
		"invalid characters": append([]byte{0x4a}, "Alice-Session-0123456789-abcdef"...),
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakePS5(t)
			d := &fakeDialer{}
			ch := openAsync(t.Context(), f.options(d))
			c := f.ctrl(t)
			c.write(t, msgSessionID, payload)
			c.expectFeatures(t)
			// Another session ID is ignored, but the features go out again, as in chiaki-ng.
			c.write(t, msgSessionID, append([]byte{0x4a}, testSessionID...))
			c.expectFeatures(t)
			if _, err := waitOpen(t, ch); err != nil {
				t.Fatal(err)
			}
			if got := d.last(t).cfg.SessionID; !fallbackID.MatchString(got) {
				t.Errorf("fallback session ID %q", got)
			}
		})
	}

	t.Run("longest and wrong marker", func(t *testing.T) {
		// 78 characters is the longest session ID; the marker byte is only warned about.
		f := newFakePS5(t)
		d := &fakeDialer{}
		ch := openAsync(t.Context(), f.options(d))
		c := f.ctrl(t)
		id := strings.Repeat("Z", 78)
		c.write(t, msgSessionID, append([]byte{0x00}, id...))
		c.expectFeatures(t)
		if _, err := waitOpen(t, ch); err != nil {
			t.Fatal(err)
		}
		if got := d.last(t).cfg.SessionID; got != id {
			t.Errorf("session ID %q", got)
		}
	})

	t.Run("none in time", func(t *testing.T) {
		f := newFakePS5(t)
		d := &fakeDialer{}
		opts := f.options(d)
		opts.SessionIDTimeout = 100 * time.Millisecond
		ch := openAsync(t.Context(), opts)
		c := f.ctrl(t)
		c.expectFeatures(t)
		if _, err := waitOpen(t, ch); err != nil {
			t.Fatal(err)
		}
		if got := d.last(t).cfg.SessionID; !fallbackID.MatchString(got) {
			t.Errorf("fallback session ID %q", got)
		}
	})
}

func TestServerType(t *testing.T) {
	answer := func(serverType string, counter uint64) func(*rpcrypt.Cipher) (string, uint64) {
		return func(*rpcrypt.Cipher) (string, uint64) {
			return "HTTP/1.1 200 OK\r\nContent-Length: 0\r\n" + serverType + "\r\n", counter
		}
	}
	for name, a := range map[string]func(*rpcrypt.Cipher) (string, uint64){
		// Without a valid RP-Server-Type the console's messages start at counter 0.
		"none":     answer("", 0),
		"8 bytes":  answer("RP-Server-Type: "+base64.StdEncoding.EncodeToString(make([]byte, 8))+"\r\n", 0),
		"unpadded": answer("RP-Server-Type: AgAAAAAAAAAAAAAAAAAAAA\r\n", 1), // 16 bytes without "=="
		"prohibit": func(c *rpcrypt.Cipher) (string, uint64) {
			h, n := defaultCtrlAnswer(c)
			return strings.Replace(h, "\r\n\r\n", "\r\nRP-Prohibit: 1\r\n\r\n", 1), n
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakePS5(t)
			f.set(func(f *fakePS5) { f.ctrlAnswer = a })
			d := &fakeDialer{}
			s, _ := start(t, f, f.options(d))
			if got := d.last(t).cfg.SessionID; got != testSessionID {
				t.Errorf("session ID %q", got)
			}
			if s.CantDisplay() != (name == "prohibit") {
				t.Errorf("CantDisplay %v", s.CantDisplay())
			}
		})
	}
	for name, header := range map[string]string{
		"not base64":    "RP-Server-Type: ***\r\n",
		"over 16 bytes": "RP-Server-Type: " + base64.StdEncoding.EncodeToString(make([]byte, 17)) + "\r\n",
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakePS5(t)
			f.set(func(f *fakePS5) { f.ctrlAnswer = answer(header, 0) })
			_, err := waitOpen(t, openAsync(t.Context(), f.options(&fakeDialer{})))
			if err == nil || !strings.Contains(err.Error(), "RP-Server-Type") {
				t.Errorf("Open: %v", err)
			}
		})
	}
}

func TestDisplayState(t *testing.T) {
	f := newFakePS5(t)
	s, c := start(t, f, f.options(&fakeDialer{}))
	step := func(typ uint16, payload []byte, want bool) {
		t.Helper()
		c.write(t, typ, payload)
		c.sync(t)
		if s.CantDisplay() != want {
			t.Fatalf("after %#x %x: CantDisplay %v", typ, payload, s.CantDisplay())
		}
	}
	step(msgDisplayB, []byte{0, 0}, false) // DISPLAYB alone means nothing
	step(msgDisplayA, []byte{1}, false)
	step(msgDisplayB, []byte{0, 0}, true) // protected content
	step(msgDisplayA, []byte{0}, true)    // DISPLAYB still says so
	step(msgDisplayB, []byte{1, 0xff}, true)
	step(msgDisplayA, []byte{0}, false)
	step(msgDisplayA, nil, false) // empty, ignored
}

func TestRefusals(t *testing.T) {
	for _, c := range []struct {
		name   string
		answer string
		want   []string
	}{
		{"in use", "HTTP/1.1 403 Forbidden\r\nRP-Application-Reason: 80108b10\r\n\r\n", []string{"in use by another device"}},
		{"registration", "HTTP/1.1 403 Forbidden\r\nRP-Application-Reason: 80108b09\r\n\r\n", []string{"register the console again", "Link Device"}},
		{"PSN ID", "HTTP/1.1 403 Forbidden\r\nRP-Application-Reason: 0x80108b02\r\n\r\n", []string{"register the console again"}},
		{"crash", "HTTP/1.1 403 Forbidden\r\nRP-Application-Reason: 80108b15\r\n\r\n", []string{"crashed", "restart the PS5"}},
		{"version", "HTTP/1.1 403 Forbidden\r\nRP-Application-Reason: 80108b11\r\nRP-Version: 2.0\r\n\r\n", []string{"version 1.0", `"2.0"`}},
		{"unknown with version", "HTTP/1.1 403 Forbidden\r\nRP-Application-Reason: 80108bff\r\nrp-version: 2.0\r\n\r\n", []string{"version 1.0"}},
		{"unknown", "HTTP/1.1 403 Forbidden\r\nRP-Application-Reason: 80108bff\r\nRP-Version: 1.0\r\n\r\n", []string{"reason 0x80108bff", "Wait ten seconds"}},
		{"other", "HTTP/1.1 403 Forbidden\r\nRP-Application-Reason: 80108b03\r\n\r\n", []string{"HTTP 403, reason 0x80108b03", "Enable Remote Play"}},
		{"no nonce", "HTTP/1.1 200 OK\r\nContent-Length: 0\r\n\r\n", []string{"HTTP 200, reason 0"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFakePS5(t)
			f.set(func(f *fakePS5) { f.initAnswer = c.answer })
			_, err := waitOpen(t, openAsync(t.Context(), f.options(&fakeDialer{})))
			wantUserError(t, err, c.want...)
			if !strings.Contains(userMsg(t, err), "127.0.0.1") {
				t.Errorf("%q does not name the console", userMsg(t, err))
			}
			if errors.Is(err, ErrRefused) || errors.Is(err, ErrNoAnswer) {
				t.Errorf("a refusal is ErrRefused or ErrNoAnswer: %v", err)
			}
			if busy := c.name == "in use" || c.name == "unknown"; errors.Is(err, ErrBusy) != busy {
				t.Errorf("ErrBusy in the chain: %v, want %v", errors.Is(err, ErrBusy), busy)
			}
			if _, ctrls, _ := f.requests(); len(ctrls) != 0 {
				t.Error("ctrl started after a refusal")
			}
		})
	}

	t.Run("bad nonce", func(t *testing.T) {
		f := newFakePS5(t)
		f.set(func(f *fakePS5) { f.initAnswer = "HTTP/1.1 200 OK\r\nRP-Nonce: AAAA\r\n\r\n" })
		_, err := waitOpen(t, openAsync(t.Context(), f.options(&fakeDialer{})))
		if err == nil || !strings.Contains(err.Error(), "nonce") {
			t.Errorf("Open: %v", err)
		}
	})

	t.Run("not HTTP", func(t *testing.T) {
		f := newFakePS5(t)
		f.set(func(f *fakePS5) { f.initAnswer = "RTSP/1.0 200 OK\r\n\r\n" })
		if _, err := waitOpen(t, openAsync(t.Context(), f.options(&fakeDialer{}))); err == nil {
			t.Error("Open took a non-HTTP answer")
		}
	})

	t.Run("ctrl in use", func(t *testing.T) {
		f := newFakePS5(t)
		f.set(func(f *fakePS5) {
			f.ctrlAnswer = func(*rpcrypt.Cipher) (string, uint64) {
				return "HTTP/1.1 403 Forbidden\r\nRP-Application-Reason: 80108b10\r\n\r\n", 0
			}
		})
		_, err := waitOpen(t, openAsync(t.Context(), f.options(&fakeDialer{})))
		wantUserError(t, err, "in use by another device")
	})
}

func TestNetworkErrors(t *testing.T) {
	t.Run("refused", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		port := ln.Addr().(*net.TCPAddr).Port
		_ = ln.Close()
		_, err = Open(t.Context(), "127.0.0.1", testCreds, Options{Port: port, Logger: discardLogger()})
		if !errors.Is(err, ErrRefused) {
			t.Errorf("Open: %v", err)
		}
		wantUserError(t, err, "refused Remote Play", "rest mode")
	})

	t.Run("silent", func(t *testing.T) {
		f := newFakePS5(t)
		f.set(func(f *fakePS5) { f.initAnswer = answerSilent })
		opts := f.options(&fakeDialer{})
		opts.Timeout = 100 * time.Millisecond
		_, err := waitOpen(t, openAsync(t.Context(), opts))
		if !errors.Is(err, ErrNoAnswer) {
			t.Errorf("Open: %v", err)
		}
		wantUserError(t, err, "did not answer")
	})

	t.Run("cut", func(t *testing.T) {
		f := newFakePS5(t)
		f.set(func(f *fakePS5) { f.initAnswer = answerCut })
		_, err := waitOpen(t, openAsync(t.Context(), f.options(&fakeDialer{})))
		wantUserError(t, err, "closed the Remote Play connection while it was starting")
	})

	t.Run("cancel", func(t *testing.T) {
		f := newFakePS5(t)
		f.set(func(f *fakePS5) { f.initAnswer = answerSilent })
		ctx, cancel := context.WithCancel(t.Context())
		ch := openAsync(ctx, f.options(&fakeDialer{}))
		time.Sleep(50 * time.Millisecond)
		cancel()
		if _, err := waitOpen(t, ch); !errors.Is(err, context.Canceled) {
			t.Errorf("Open: %v", err)
		}
	})
}

func TestCtrlRetry(t *testing.T) {
	// The first ctrl request gets no answer: the client connects again and sends the same request once more.
	f := newFakePS5(t)
	f.set(func(f *fakePS5) { f.silentCtrl = 1 })
	opts := f.options(&fakeDialer{})
	opts.Timeout = 300 * time.Millisecond
	start(t, f, opts)
	_, ctrls, _ := f.requests()
	if len(ctrls) != 2 || !bytes.Equal(ctrls[0], ctrls[1]) {
		t.Fatalf("%d ctrl requests, the same: %v", len(ctrls), len(ctrls) == 2 && bytes.Equal(ctrls[0], ctrls[1]))
	}

	// Twice without an answer is the end.
	f = newFakePS5(t)
	f.set(func(f *fakePS5) { f.silentCtrl = 2 })
	opts = f.options(&fakeDialer{})
	opts.Timeout = 100 * time.Millisecond
	_, err := waitOpen(t, openAsync(t.Context(), opts))
	if !errors.Is(err, ErrNoAnswer) {
		t.Errorf("Open: %v", err)
	}
}

func TestOpenCanceledWaitingForSessionID(t *testing.T) {
	f := newFakePS5(t)
	ctx, cancel := context.WithCancel(t.Context())
	ch := openAsync(ctx, f.options(&fakeDialer{}))
	c := f.ctrl(t)
	cancel()
	if _, err := waitOpen(t, ch); !errors.Is(err, context.Canceled) {
		t.Errorf("Open: %v", err)
	}
	c.waitClosed(t)
}

func TestConsoleClosesCtrlWhileStarting(t *testing.T) {
	f := newFakePS5(t)
	ch := openAsync(t.Context(), f.options(&fakeDialer{}))
	c := f.ctrl(t)
	_ = c.conn.Close()
	_, err := waitOpen(t, ch)
	wantUserError(t, err, "closed the Remote Play session while it was starting")
}

func TestLoginPasscode(t *testing.T) {
	t.Run("none set", func(t *testing.T) {
		f := newFakePS5(t)
		ch := openAsync(t.Context(), f.options(&fakeDialer{}))
		c := f.ctrl(t)
		c.write(t, msgLoginPinReq, nil)
		_, err := waitOpen(t, ch)
		wantUserError(t, err, "asks for the login passcode", "Login Passcode")
		c.waitClosed(t)
	})

	t.Run("accepted", func(t *testing.T) {
		f := newFakePS5(t)
		d := &fakeDialer{}
		opts := f.options(d)
		opts.LoginPasscode = "204816"
		ch := openAsync(t.Context(), opts)
		c := f.ctrl(t)
		c.write(t, msgLoginPinReq, nil)
		c.expect(t, msgLoginPinRep, []byte("204816")) // the digits as text, as chiaki-ng sends its PIN
		c.write(t, msgLogin, []byte{0})
		c.write(t, msgSessionID, append([]byte{0x4a}, testSessionID...))
		c.expectFeatures(t)
		if _, err := waitOpen(t, ch); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("wrong", func(t *testing.T) {
		f := newFakePS5(t)
		opts := f.options(&fakeDialer{})
		opts.LoginPasscode = "204816"
		ch := openAsync(t.Context(), opts)
		c := f.ctrl(t)
		c.write(t, msgLoginPinReq, nil)
		c.expect(t, msgLoginPinRep, []byte("204816"))
		c.write(t, msgLogin, []byte{1})
		_, err := waitOpen(t, ch)
		wantUserError(t, err, "did not accept the login passcode")
		if strings.Contains(err.Error(), "204816") {
			t.Error("the error holds the passcode")
		}
	})

	t.Run("in the middle", func(t *testing.T) {
		f := newFakePS5(t)
		d := &fakeDialer{}
		s, c := start(t, f, f.options(d))
		c.write(t, msgLoginPinReq, nil)
		select {
		case <-s.Done():
		case <-time.After(5 * time.Second):
			t.Fatal("the session goes on after a passcode request")
		}
		wantUserError(t, s.Err(), "in the middle of the Remote Play session")
		if err := s.Tap(t.Context(), ps5.ButtonCross, 0); err == nil {
			t.Error("Tap works after the end")
		}
		c.waitClosed(t)
		if !d.last(t).closedByUs() {
			t.Error("the stream was not closed")
		}
	})
}

func TestSessionEnds(t *testing.T) {
	t.Run("console closes ctrl", func(t *testing.T) {
		f := newFakePS5(t)
		d := &fakeDialer{}
		s, c := start(t, f, f.options(d))
		_ = c.conn.Close()
		select {
		case <-s.Done():
		case <-time.After(5 * time.Second):
			t.Fatal("the session goes on without ctrl")
		}
		wantUserError(t, s.Err(), "rest mode, or another device took Remote Play over")
		if !errors.Is(s.Err(), errCtrlClosed) {
			t.Errorf("Err: %v", s.Err())
		}
		if !d.last(t).closedByUs() {
			t.Error("the stream was not closed")
		}
		if err := s.WaitKeyboard(t.Context()); err == nil {
			t.Error("WaitKeyboard works after the end")
		}
	})

	t.Run("console ends the stream", func(t *testing.T) {
		f := newFakePS5(t)
		d := &fakeDialer{}
		s, c := start(t, f, f.options(d))
		// A command waiting on the session ends with it.
		waited := make(chan error, 1)
		go func() { waited <- s.WaitKeyboard(t.Context()) }()
		d.last(t).end(&takion.DisconnectError{Reason: "Server shutting down"}, false)
		select {
		case <-s.Done():
		case <-time.After(5 * time.Second):
			t.Fatal("the session goes on without the stream")
		}
		wantUserError(t, s.Err(), "going to rest mode")
		var de *takion.DisconnectError
		if !errors.As(s.Err(), &de) {
			t.Errorf("Err: %v", s.Err())
		}
		if err := <-waited; err == nil {
			t.Error("WaitKeyboard returned nil")
		}
		c.waitClosed(t)
	})

	t.Run("other disconnect", func(t *testing.T) {
		f := newFakePS5(t)
		d := &fakeDialer{}
		s, _ := start(t, f, f.options(d))
		d.last(t).end(&takion.DisconnectError{Reason: "Bye"}, false)
		<-s.Done()
		wantUserError(t, s.Err(), `("Bye")`)
	})

	t.Run("network", func(t *testing.T) {
		f := newFakePS5(t)
		d := &fakeDialer{}
		s, _ := start(t, f, f.options(d))
		d.last(t).end(errors.New("read udp: broken"), false)
		<-s.Done()
		wantUserError(t, s.Err(), "broke off")
	})

	t.Run("message too big", func(t *testing.T) {
		f := newFakePS5(t)
		s, c := start(t, f, f.options(&fakeDialer{}))
		_, _ = c.conn.Write([]byte{0x7f, 0, 0, 0, 0, 0x99, 0, 0})
		<-s.Done()
		userMsg(t, s.Err())
	})

	t.Run("console goes silent", func(t *testing.T) {
		oldTimeout, oldCheck := silenceTimeout, silenceCheck
		silenceTimeout, silenceCheck = 200*time.Millisecond, 20*time.Millisecond
		t.Cleanup(func() { silenceTimeout, silenceCheck = oldTimeout, oldCheck })
		f := newFakePS5(t)
		d := &fakeDialer{}
		s, c := start(t, f, f.options(d))
		time.Sleep(3 * silenceTimeout)
		if s.alive() != nil {
			t.Fatal("a console that sends was taken for gone")
		}
		// Unplugged: no FIN, no ICMP, only silence.
		d.last(t).silence()
		select {
		case <-s.Done():
		case <-time.After(5 * time.Second):
			t.Fatal("the session goes on with a silent console")
		}
		wantUserError(t, s.Err(), "stopped answering")
		if !errors.Is(s.Err(), errSilent) || !d.last(t).closedByUs() {
			t.Errorf("Err: %v, stream closed %v", s.Err(), d.last(t).closedByUs())
		}
		c.waitClosed(t)
	})
}

func TestStandbyEndsOnCtx(t *testing.T) {
	// A console that keeps the session after GOTO_BED: Standby closes it when its ctx ends.
	f := newFakePS5(t)
	d := &fakeDialer{}
	s, c := start(t, f, f.options(d))
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	begin := time.Now()
	if err := s.Standby(ctx); err != nil {
		t.Fatal(err)
	}
	if time.Since(begin) >= standbyGrace {
		t.Error("Standby ignored its ctx")
	}
	c.expect(t, msgGotoBed, nil)
	c.waitClosed(t)
	if !d.last(t).closedByUs() || !errors.Is(s.Err(), ErrClosed) {
		t.Errorf("after Standby: stream closed %v, Err %v", d.last(t).closedByUs(), s.Err())
	}
}

func TestStreamFails(t *testing.T) {
	t.Run("disconnect", func(t *testing.T) {
		f := newFakePS5(t)
		d := &fakeDialer{fail: &takion.DisconnectError{Reason: "Session ID mismatch"}}
		ch := openAsync(t.Context(), f.options(d))
		c := f.ctrl(t)
		c.write(t, msgSessionID, append([]byte{0x4a}, testSessionID...))
		_, err := waitOpen(t, ch)
		wantUserError(t, err, "ended the Remote Play stream as it started")
		c.waitClosed(t)
	})

	t.Run("no answer", func(t *testing.T) {
		f := newFakePS5(t)
		d := &fakeDialer{block: true}
		opts := f.options(d)
		opts.Timeout = 50 * time.Millisecond
		ch := openAsync(t.Context(), opts)
		c := f.ctrl(t)
		c.write(t, msgSessionID, append([]byte{0x4a}, testSessionID...))
		_, err := waitOpen(t, ch)
		if !errors.Is(err, ErrNoAnswer) {
			t.Errorf("Open: %v", err)
		}
		wantUserError(t, err, "UDP port "+strconv.Itoa(testStreamPort))
		c.waitClosed(t)
	})

	t.Run("other", func(t *testing.T) {
		f := newFakePS5(t)
		d := &fakeDialer{fail: errors.New("boom")}
		ch := openAsync(t.Context(), f.options(d))
		c := f.ctrl(t)
		c.write(t, msgSessionID, append([]byte{0x4a}, testSessionID...))
		if _, err := waitOpen(t, ch); err == nil || !strings.Contains(err.Error(), "boom") {
			t.Errorf("Open: %v", err)
		}
		c.waitClosed(t)
	})
}

func TestLogsHoldNoSecrets(t *testing.T) {
	var logs logBuffer
	f := newFakePS5(t)
	opts := f.options(&fakeDialer{})
	opts.Logger = slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	opts.LoginPasscode = "20481632"
	ch := openAsync(t.Context(), opts)
	c := f.ctrl(t)
	c.write(t, msgLoginPinReq, nil)
	c.expect(t, msgLoginPinRep, []byte("20481632"))
	c.write(t, msgLogin, []byte{0})
	c.write(t, msgSessionID, append([]byte{0x4a}, testSessionID...))
	c.expectFeatures(t)
	s, err := waitOpen(t, ch)
	if err != nil {
		t.Fatal(err)
	}
	c.write(t, msgKeyboardOpen, make([]byte, 0x20))
	c.sync(t)
	if err := s.SetText(t.Context(), "Secret Game Title"); err != nil {
		t.Fatal(err)
	}
	_ = s.Close()
	c.waitClosed(t)

	text := logs.String()
	noSecrets(t, text)
	f.mu.Lock()
	nonce := base64.StdEncoding.EncodeToString(f.nonce)
	f.mu.Unlock()
	for _, secret := range []string{"20481632", "Secret Game Title", nonce} {
		if strings.Contains(text, secret) {
			t.Errorf("the logs hold %q", secret)
		}
	}
	for _, step := range []string{"session: init request sent", "session: ctrl answer", "ctrl: session ID received",
		"ctrl: sent", "session: up", "session: keyboard text sent"} {
		if !strings.Contains(text, step) {
			t.Errorf("the logs miss %q:\n%s", step, text)
		}
	}
}

func TestKeyboardEnableEndsSession(t *testing.T) {
	// A PS5 that ends the stream right after the keyboard messages: WaitKeyboard says typing does not work.
	f := newFakePS5(t)
	d := &fakeDialer{}
	s, c := start(t, f, f.options(d))
	waited := make(chan error, 1)
	go func() { waited <- s.WaitKeyboard(t.Context()) }()
	c.expectAll(t, keyboardEnable)
	d.last(t).end(&takion.DisconnectError{Reason: "Server shutting down"}, false)
	select {
	case err := <-waited:
		wantUserError(t, err, "typing does not work over Remote Play")
		var de *takion.DisconnectError
		if !errors.As(err, &de) {
			t.Errorf("the cause is lost: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("WaitKeyboard did not return")
	}
	// The session's own error stays about the session.
	wantUserError(t, s.Err(), "going to rest mode")
}

func TestKeyboardOpenWithoutWait(t *testing.T) {
	// A keyboard the console announces by itself is usable without WaitKeyboard, and nothing gets enabled.
	f := newFakePS5(t)
	s, c := start(t, f, f.options(&fakeDialer{}))
	c.write(t, msgKeyboardOpen, make([]byte, 0x20))
	c.sync(t)
	if err := s.WaitKeyboard(t.Context()); err != nil {
		t.Fatal(err)
	}
	c.expectAll(t, keyboardEnable) // the first WaitKeyboard still enables them, once
	if err := s.Submit(t.Context()); err != nil {
		t.Fatal(err)
	}
	c.expect(t, msgKeyboardCloseReq, []byte{0, 0, 0, 0})
}
