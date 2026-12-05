// Ported from chiaki-ng lib/src/session.c and lib/src/ctrl.c (AGPL-3.0): the fake console answers session init and
// ctrl the way those files expect a PS5 to.

package session

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/devXpro/homie-ps5/ps5"
	"github.com/devXpro/homie-ps5/ps5/rpcrypt"
	"github.com/devXpro/homie-ps5/ps5/takion"
)

// Made-up credentials. The registration key "3265626635333964" is the 8 ASCII hex digits "2ebf539d".
var testCreds = ps5.Credentials{
	HostID:    "0123456789ABCDEF0123456789ABCDEF",
	HostName:  "Living room PS5",
	ServerMAC: "0a0b0c0d0e0f",
	RegistKey: "3265626635333964",
	RPKey:     []byte{0x10, 0x21, 0x32, 0x43, 0x54, 0x65, 0x76, 0x87, 0x98, 0xa9, 0xba, 0xcb, 0xdc, 0xed, 0xfe, 0x0f},
	AccountID: "AAAAAAAAAAE=",
}

// testSessionID is a session ID as a console sends it: 24 to 78 letters and digits.
const testSessionID = "AliceSession0123456789abcdefABCDEF"

const (
	testStreamPort = 19296
	// Special answers of fakePS5.initAnswer.
	answerSilent = "silent" // read the request, never answer
	answerCut    = "HTTP/1.1 200 OK\r\n"
)

// fakePS5 is a console's session port on 127.0.0.1: it answers session init with a fresh nonce, checks nothing
// itself (the tests check the requests it keeps) and hands every answered ctrl connection to the test.
type fakePS5 struct {
	ln   net.Listener
	port int

	mu           sync.Mutex
	seq          byte
	nonce        []byte          // the nonce of the last session init
	cipher       *rpcrypt.Cipher // the console's copy of the session cipher of the last session init
	inits        [][]byte        // session init requests as they came
	ctrlReqs     [][]byte        // ctrl requests as they came
	initAnswer   string          // "" answers 200 with a fresh nonce
	ctrlAnswer   func(c *rpcrypt.Cipher) (header string, counter uint64)
	silentCtrl   int    // ctrl requests to leave unanswered
	idWithAnswer string // a session ID sent in the same write as the ctrl answer
	conns        []net.Conn

	ctrls chan *fakeCtrl
}

func newFakePS5(t *testing.T) *fakePS5 {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	tcp, ok := ln.Addr().(*net.TCPAddr)
	if !ok {
		t.Fatalf("listening on %v", ln.Addr())
	}
	f := &fakePS5{ln: ln, port: tcp.Port, ctrls: make(chan *fakeCtrl, 8)}
	go f.accept()
	t.Cleanup(func() {
		_ = ln.Close()
		f.mu.Lock()
		defer f.mu.Unlock()
		for _, c := range f.conns {
			_ = c.Close()
		}
	})
	return f
}

func (f *fakePS5) accept() {
	for {
		conn, err := f.ln.Accept()
		if err != nil {
			return
		}
		f.mu.Lock()
		f.conns = append(f.conns, conn)
		f.mu.Unlock()
		go f.serve(conn)
	}
}

// readRequest reads a request header up to its empty line, as it came.
func readRequest(r *bufio.Reader) ([]byte, error) {
	var raw []byte
	for {
		line, err := r.ReadBytes('\n')
		raw = append(raw, line...)
		if err != nil {
			return raw, err
		}
		if string(line) == "\r\n" {
			return raw, nil
		}
	}
}

func (f *fakePS5) serve(conn net.Conn) {
	r := bufio.NewReader(conn)
	raw, err := readRequest(r)
	if err != nil {
		_ = conn.Close()
		return
	}
	switch {
	case bytes.HasPrefix(raw, []byte("GET /sie/ps5/rp/sess/init HTTP/1.1\r\n")):
		f.serveInit(conn, raw)
	case bytes.HasPrefix(raw, []byte("GET /sie/ps5/rp/sess/ctrl HTTP/1.1\r\n")):
		f.serveCtrl(conn, r, raw)
	default:
		_ = conn.Close()
	}
}

func (f *fakePS5) serveInit(conn net.Conn, raw []byte) {
	defer conn.Close()
	f.mu.Lock()
	f.inits = append(f.inits, raw)
	answer := f.initAnswer
	if answer == "" {
		f.seq++
		f.nonce = make([]byte, rpcrypt.KeySize)
		for i := range f.nonce {
			f.nonce[i] = f.seq<<4 | byte(i)
		}
		c, err := rpcrypt.NewAuthCipher(rpcrypt.PS5, f.nonce, testCreds.RPKey)
		if err != nil {
			panic(err)
		}
		f.cipher = c
		answer = "HTTP/1.1 200 OK\r\nContent-Length: 0\r\nRP-Nonce: " + base64.StdEncoding.EncodeToString(f.nonce) +
			"\r\nRP-Version: 1.0\r\n\r\n"
	}
	f.mu.Unlock()
	if answer == answerSilent {
		_, _ = io.Copy(io.Discard, conn) // until the client gives up
		return
	}
	_, _ = conn.Write([]byte(answer))
}

// defaultCtrlAnswer is a PS5's ctrl answer: RP-Server-Type 2 (PS5), encrypted at the console's counter 0.
func defaultCtrlAnswer(c *rpcrypt.Cipher) (string, uint64) {
	serverType := make([]byte, rpcrypt.KeySize)
	serverType[0] = 2
	return "HTTP/1.1 200 OK\r\nContent-Length: 0\r\nRP-Version: 1.0\r\nRP-Server-Type: " +
		base64.StdEncoding.EncodeToString(c.Encrypt(0, serverType)) + "\r\n\r\n", 1
}

func (f *fakePS5) serveCtrl(conn net.Conn, r *bufio.Reader, raw []byte) {
	f.mu.Lock()
	f.ctrlReqs = append(f.ctrlReqs, raw)
	silent := f.silentCtrl > 0
	if silent {
		f.silentCtrl--
	}
	c := f.cipher
	answerFunc := f.ctrlAnswer
	if answerFunc == nil {
		answerFunc = defaultCtrlAnswer
	}
	id := f.idWithAnswer
	f.mu.Unlock()
	if silent {
		_, _ = io.Copy(io.Discard, conn)
		_ = conn.Close()
		return
	}
	answer, counter := answerFunc(c)
	fc := &fakeCtrl{conn: conn, cipher: c, send: counter, recv: 5, msgs: make(chan ctrlMsg, 256), closed: make(chan struct{})}
	out := []byte(answer)
	if id != "" {
		out = append(out, fc.frame(msgSessionID, append([]byte{0x4a}, id...))...)
	}
	if _, err := conn.Write(out); err != nil {
		_ = conn.Close()
		return
	}
	go fc.read(r)
	f.ctrls <- fc
}

// ctrl returns the next answered ctrl connection.
func (f *fakePS5) ctrl(t *testing.T) *fakeCtrl {
	t.Helper()
	select {
	case c := <-f.ctrls:
		return c
	case <-time.After(5 * time.Second):
		t.Fatal("no ctrl connection")
		return nil
	}
}

func (f *fakePS5) set(fn func(f *fakePS5)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f)
}

func (f *fakePS5) requests() (inits, ctrls [][]byte, c *rpcrypt.Cipher) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([][]byte(nil), f.inits...), append([][]byte(nil), f.ctrlReqs...), f.cipher
}

// ctrlMsg is a ctrl message, decrypted.
type ctrlMsg struct {
	typ     uint16
	payload []byte
	err     error // the framing was wrong
}

func (m ctrlMsg) String() string { return fmt.Sprintf("type %#x payload %x", m.typ, m.payload) }

// fakeCtrl is the console's side of one ctrl connection.
type fakeCtrl struct {
	conn   net.Conn
	cipher *rpcrypt.Cipher
	wmu    sync.Mutex
	send   uint64 // the console's next counter
	recv   uint64 // the client's next counter; the reader's
	msgs   chan ctrlMsg
	closed chan struct{} // closed when the client's side ended
}

// frame frames a message from the console. The caller holds wmu, or nobody else writes yet.
func (c *fakeCtrl) frame(typ uint16, payload []byte) []byte {
	msg := make([]byte, 8+len(payload))
	binary.BigEndian.PutUint32(msg, uint32(len(payload)&0xffffffff))
	binary.BigEndian.PutUint16(msg[4:], typ)
	if len(payload) > 0 {
		copy(msg[8:], c.cipher.Encrypt(c.send, payload))
		c.send++
	}
	return msg
}

func (c *fakeCtrl) write(t *testing.T, typ uint16, payload []byte) {
	t.Helper()
	c.wmu.Lock()
	defer c.wmu.Unlock()
	if _, err := c.conn.Write(c.frame(typ, payload)); err != nil {
		t.Fatalf("console write %#x: %v", typ, err)
	}
}

func (c *fakeCtrl) read(r io.Reader) {
	defer close(c.closed)
	for {
		var h [8]byte
		if _, err := io.ReadFull(r, h[:]); err != nil {
			return
		}
		size, typ := binary.BigEndian.Uint32(h[:]), binary.BigEndian.Uint16(h[4:])
		if z := binary.BigEndian.Uint16(h[6:]); z != 0 {
			c.msgs <- ctrlMsg{err: fmt.Errorf("type %#x: header bytes 6-7 are %#x, not zero", typ, z)}
			return
		}
		payload := make([]byte, size)
		if _, err := io.ReadFull(r, payload); err != nil {
			return
		}
		if size > 0 {
			payload = c.cipher.Decrypt(c.recv, payload)
			c.recv++
		}
		c.msgs <- ctrlMsg{typ: typ, payload: payload}
	}
}

func (c *fakeCtrl) next(t *testing.T) ctrlMsg {
	t.Helper()
	select {
	case m := <-c.msgs:
		if m.err != nil {
			t.Fatal(m.err)
		}
		return m
	case <-time.After(5 * time.Second):
		t.Fatal("no ctrl message from the client")
		return ctrlMsg{}
	}
}

func (c *fakeCtrl) expect(t *testing.T, typ uint16, payload []byte) {
	t.Helper()
	m := c.next(t)
	if m.typ != typ || !bytes.Equal(m.payload, payload) {
		t.Fatalf("client sent %v, want type %#x payload %x", m, typ, payload)
	}
}

// features are what ctrl_enable_features sends after a session ID with chiaki-ng's GUI settings: enable_dualsense
// on, enable_keyboard off.
var features = []ctrlMsg{
	{typ: 0x13, payload: []byte{0x00, 0x40, 0x00}},
	{typ: 0x11, payload: []byte{0xa0, 0xab, 0x51, 0xbd, 0xd1, 0x7e, 0x00, 0x00, 0xff, 0xff, 0xff, 0xff, 0xff, 0x00, 0x00, 0x00}},
	{typ: 0x36, payload: []byte{0x00, 0x01, 0x01, 89}},
	{typ: 0x36, payload: []byte{0x00, 0x01, 0x01, 89}},
	{typ: 0x910, payload: []byte{0x00, 0x00, 0x00, 0x00}},
}

// keyboardEnable is the keyboard part of ctrl_enable_features, which WaitKeyboard sends once.
var keyboardEnable = []ctrlMsg{
	{typ: 0x0d, payload: []byte{0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x05, 0xae, 0, 0, 0, 0, 0, 0, 0, 0}},
	{typ: 0x20, payload: []byte{0x01}},
}

func (c *fakeCtrl) expectAll(t *testing.T, msgs []ctrlMsg) {
	t.Helper()
	for _, m := range msgs {
		c.expect(t, m.typ, m.payload)
	}
}

func (c *fakeCtrl) expectFeatures(t *testing.T) {
	t.Helper()
	c.expectAll(t, features)
}

// sync makes a heartbeat round trip: the client has handled everything the console sent before.
func (c *fakeCtrl) sync(t *testing.T) {
	t.Helper()
	c.write(t, 0xfe, nil)
	c.expect(t, 0x1fe, nil)
}

// quiet fails when the client sends anything within d.
func (c *fakeCtrl) quiet(t *testing.T, d time.Duration) {
	t.Helper()
	select {
	case m := <-c.msgs:
		t.Fatalf("client sent %v", m)
	case <-time.After(d):
	}
}

func (c *fakeCtrl) waitClosed(t *testing.T) {
	t.Helper()
	select {
	case <-c.closed:
	case <-time.After(5 * time.Second):
		t.Fatal("the client kept the ctrl connection open")
	}
}

// fakeStream stands in for the takion stream.
type fakeStream struct {
	cfg takion.Config

	mu     sync.Mutex
	taps   []tapCall
	err    error
	closed bool      // by Close, not by the console
	quiet  time.Time // when the console went silent; zero while it sends
	once   sync.Once
	done   chan struct{}
}

func (s *fakeStream) LastReceived() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.quiet.IsZero() {
		return s.quiet
	}
	return time.Now()
}

// silence makes the console stop sending without a word, as one that was unplugged.
func (s *fakeStream) silence() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.quiet = time.Now()
}

type tapCall struct {
	b    ps5.Button
	hold time.Duration
}

func (s *fakeStream) Tap(_ context.Context, b ps5.Button, hold time.Duration) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	select {
	case <-s.done:
		return errors.New("fake stream: ended")
	default:
	}
	s.taps = append(s.taps, tapCall{b, hold})
	return nil
}

func (s *fakeStream) Close() error {
	s.end(nil, true)
	return nil
}

// end ends the stream: err is why, byUs whether Close did it.
func (s *fakeStream) end(err error, byUs bool) {
	s.once.Do(func() {
		s.mu.Lock()
		s.err, s.closed = err, byUs
		s.mu.Unlock()
		close(s.done)
	})
}

func (s *fakeStream) Done() <-chan struct{} { return s.done }

func (s *fakeStream) Err() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.err
}

func (s *fakeStream) tapped() []tapCall {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]tapCall(nil), s.taps...)
}

func (s *fakeStream) closedByUs() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}

// fakeDialer replaces takion.Dial: it keeps the configs and hands out fake streams, or fails.
type fakeDialer struct {
	mu      sync.Mutex
	streams []*fakeStream
	fail    error // returned instead of a stream
	block   bool  // wait for ctx instead
}

func (d *fakeDialer) dial(ctx context.Context, cfg takion.Config) (stream, error) {
	d.mu.Lock()
	fail, block := d.fail, d.block
	d.mu.Unlock()
	if block {
		<-ctx.Done()
		return nil, fmt.Errorf("fake dial: %w", ctx.Err())
	}
	if fail != nil {
		return nil, fail
	}
	s := &fakeStream{cfg: cfg, done: make(chan struct{})}
	d.mu.Lock()
	d.streams = append(d.streams, s)
	d.mu.Unlock()
	return s, nil
}

func (d *fakeDialer) last(t *testing.T) *fakeStream {
	t.Helper()
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.streams) == 0 {
		t.Fatal("no stream was dialed")
	}
	return d.streams[len(d.streams)-1]
}

// logBuffer collects logs from several goroutines.
type logBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func discardLogger() *slog.Logger { return slog.New(slog.DiscardHandler) }

// options are Options for f with the fake dialer, quick timeouts and no logs.
func (f *fakePS5) options(d *fakeDialer) Options {
	return Options{
		Port: f.port, StreamPort: testStreamPort, Timeout: 2 * time.Second, SessionIDTimeout: 2 * time.Second,
		Logger: discardLogger(), dial: d.dial,
	}
}

type opened struct {
	s   *Session
	err error
}

// openAsync runs Open against 127.0.0.1 while the test plays the console.
func openAsync(ctx context.Context, opts Options) <-chan opened {
	ch := make(chan opened, 1)
	go func() {
		s, err := Open(ctx, "127.0.0.1", testCreds, opts)
		ch <- opened{s, err}
	}()
	return ch
}

func waitOpen(t *testing.T, ch <-chan opened) (*Session, error) {
	t.Helper()
	select {
	case r := <-ch:
		if r.s != nil {
			t.Cleanup(func() { _ = r.s.Close() })
		}
		return r.s, r.err
	case <-time.After(10 * time.Second):
		t.Fatal("Open did not return")
		return nil, nil
	}
}

// start opens a session and plays the console up to the running stream.
func start(t *testing.T, f *fakePS5, opts Options) (*Session, *fakeCtrl) {
	t.Helper()
	ch := openAsync(t.Context(), opts)
	c := f.ctrl(t)
	c.write(t, msgSessionID, append([]byte{0x4a}, testSessionID...))
	c.expectFeatures(t)
	s, err := waitOpen(t, ch)
	if err != nil {
		t.Fatal(err)
	}
	return s, c
}

// userMsg returns the person's sentence of err, failing when there is none.
func userMsg(t *testing.T, err error) string {
	t.Helper()
	var ue *ps5.UserError
	if !errors.As(err, &ue) {
		t.Fatalf("%v (%T) is not a *ps5.UserError", err, err)
	}
	return ue.Msg
}

func wantUserError(t *testing.T, err error, parts ...string) {
	t.Helper()
	msg := userMsg(t, err)
	for _, p := range parts {
		if !strings.Contains(msg, p) {
			t.Errorf("%q does not say %q", msg, p)
		}
	}
	noSecrets(t, msg)
}

// noSecrets fails when text holds a key, the RP-Key or the session ID of the tests.
func noSecrets(t *testing.T, text string) {
	t.Helper()
	for _, secret := range []string{
		testCreds.RegistKey, "2ebf539d", fmt.Sprintf("%x", testCreds.RPKey),
		base64.StdEncoding.EncodeToString(testCreds.RPKey), testSessionID,
	} {
		if strings.Contains(text, secret) {
			t.Errorf("%q holds a secret", text)
		}
	}
}
