// Ported from chiaki-ng lib/src/session.c and lib/src/ctrl.c (AGPL-3.0).

package session

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strconv"
	"sync"
	"time"

	"github.com/devXpro/homie-ps5/ps5"
	"github.com/devXpro/homie-ps5/ps5/rpcrypt"
	"github.com/devXpro/homie-ps5/ps5/takion"
)

// Port is the PS5's session init and ctrl port (chiaki-ng SESSION_PORT, SESSION_CTRL_PORT).
const Port = 9295

// Defaults of Options and of Press.
const (
	// DefaultTimeout bounds one step of Open: a connect, a send, an answer (SESSION_EXPECT_TIMEOUT_MS and
	// CTRL_EXPECT_TIMEOUT, 5000 ms).
	DefaultTimeout = 5 * time.Second
	// DefaultSessionIDTimeout bounds the wait for the session ID once ctrl is up (SESSION_EXPECT_CTRL_START_MS).
	DefaultSessionIDTimeout = 10 * time.Second
	// DefaultWait is the pause after a step of Press that sets none, when the video stream gives no signal to pace
	// it by (see Pacing): the pace that lost no press on a live console.
	DefaultWait = 350 * time.Millisecond
)

const (
	// ctrlStartDelay is chiaki-ng's pause between session init and ctrl ("PS4 doesn't always react right away").
	ctrlStartDelay = 10 * time.Millisecond
	// textEchoWait bounds the wait for the console's TEXT_CHANGE_RES after a TEXT_CHANGE_REQ.
	textEchoWait = time.Second
	// standbyGrace is how long Standby waits for the console to end the session after GOTO_BED before ending it
	// itself, so that the stream's DISCONNECT cannot overtake GOTO_BED.
	standbyGrace = 3 * time.Second
	// keyboardEndWindow is how soon after the keyboard messages a session end is blamed on them.
	keyboardEndWindow = 5 * time.Second
	// sessionIDSizeMax is CHIAKI_SESSION_ID_SIZE_MAX, the session ID with its NUL.
	sessionIDSizeMax = 80
	// sessionIDMin is the shortest session ID chiaki-ng takes.
	sessionIDMin = 24
	// sessionIDMarker is the first byte of a session ID message (chiaki-ng warns when it differs).
	sessionIDMarker = 0x4a
)

var aLongTimeAgo = time.Unix(1, 0)

// A console that vanished without closing anything (unplugged, off the network) is only seen by its silence: a
// streaming console sends something many times a second. Tests shorten these.
var (
	// silenceTimeout is how long the stream may stay silent before the session counts as ended.
	silenceTimeout = 5 * time.Second
	// silenceCheck is how often watch looks.
	silenceCheck = time.Second
)

// errSilent is the cause of a session ended by silenceTimeout.
var errSilent = errors.New("session: the console stopped sending")

// Options tune Open. The zero value is right for a PS5 on the LAN.
type Options struct {
	// LoginPasscode is the login passcode of the console's user, digits only, sent when the console asks for it
	// (LOGIN_PIN_REQ), as chiaki-ng sends the console PIN it keeps per host. Empty: Open fails with a
	// *ps5.UserError when the console asks.
	LoginPasscode string
	// Width, Height, MaxFPS and BitrateKbps are the video the stream asks for; zero picks the takion defaults
	// (1280x720, 30 fps).
	Width, Height, MaxFPS, BitrateKbps int
	// Logger gets the protocol steps at DEBUG, never a key, the session ID, the passcode or typed text. nil means
	// slog.Default().
	Logger *slog.Logger

	// Port is the console's session init and ctrl port; 0 means Port. For tests.
	Port int
	// StreamPort is the console's stream port; 0 means takion.StreamPort. For tests.
	StreamPort int
	// Timeout bounds each step of Open; 0 means DefaultTimeout. The stream gets three of them, chiaki-ng's 5 s for
	// each of the Takion handshake, BANG and STREAMINFO.
	Timeout time.Duration
	// SessionIDTimeout bounds the wait for the session ID; 0 means DefaultSessionIDTimeout. When it passes, the
	// session goes on with a made-up session ID, as chiaki-ng does.
	SessionIDTimeout time.Duration
	// Pacing tunes how Press paces steps that set no pause; zero fields take DefaultPacing's values.
	Pacing Pacing

	// dial replaces takion.Dial in tests.
	dial func(context.Context, takion.Config) (stream, error)
}

// stream is what a Session uses of a takion.Stream.
type stream interface {
	Tap(ctx context.Context, b ps5.Button, hold time.Duration) error
	Close() error
	Done() <-chan struct{}
	Err() error
	LastReceived() time.Time
}

// frameObservable is a stream that reports its video frames; *takion.Stream is one.
type frameObservable interface {
	SetFrameObserver(func(takion.FrameStart))
}

// Step is one press of a sequence.
type Step struct {
	Button ps5.Button
	Hold   time.Duration // 0: takion.DefaultTapHold (100 ms)
	// Wait is a fixed pause after the press. 0 paces the press by the video stream (see Pacing): on when the picture
	// has changed and settled, else after DefaultWait.
	Wait time.Duration
	// Retry presses a step with Wait 0 once more when the stream shows that the press did not arrive. Only for presses
	// whose repeat is harmless if the stream was wrong (moves and keys on a keyboard), never for one that confirms
	// something.
	Retry bool
}

// Session is a running Remote Play session: the ctrl channel and the stream. Its methods are safe for concurrent
// use.
type Session struct {
	log    *slog.Logger
	addr   string // as the caller gave it, for messages
	ctrl   *ctrl
	stream stream
	takion *takion.Stream // the same stream; nil when a test replaced the dialer
	pacer  *pacer

	mu              sync.Mutex
	changed         chan struct{} // closed and replaced on every change below
	sessionID       string
	haveID          bool
	pinRequested    bool // the console asked for the login passcode (session->ctrl_login_pin_requested)
	pinPending      bool // a passcode request is unanswered or was refused (ctrl->login_pin_requested)
	keyboardEnabled bool // the keyboard messages of enableKeyboard went out
	keyboardOpen    bool
	textAnswers     int // TEXT_CHANGE_RES messages received
	cantDisplayA    bool
	cantDisplayB    bool
	cantDisplay     bool // the last "cannot display" state the console signalled

	endOnce sync.Once
	done    chan struct{}
	err     error // why the session ended; set before done closes
}

// Open starts a Remote Play session with the PS5 at addr (an IPv4 address) with the credentials of its
// registration, and returns once the console streams. ctx bounds Open only; Close ends the session.
func Open(ctx context.Context, addr string, creds ps5.Credentials, opts Options) (*Session, error) {
	o, err := newOpener(addr, creds, opts)
	if err != nil {
		return nil, err
	}
	return o.open(ctx)
}

// opener holds what Open works with.
type opener struct {
	addr       string
	port       int
	streamPort int
	timeout    time.Duration
	idTimeout  time.Duration
	log        *slog.Logger
	registKey  [rpcrypt.KeySize]byte
	morning    []byte
	opts       Options
}

func newOpener(addr string, creds ps5.Credentials, opts Options) (*opener, error) {
	registKey, err := ps5.DecodeRegistKey(creds.RegistKey)
	if err != nil {
		return nil, &ps5.UserError{Msg: "The saved registration of the PS5 at " + addr + " is damaged (" + err.Error() + ")."}
	}
	if len(creds.RPKey) != rpcrypt.KeySize {
		return nil, &ps5.UserError{Msg: "The saved registration of the PS5 at " + addr + " has no valid RP-Key: register the console again."}
	}
	if opts.LoginPasscode != "" && !isDigits(opts.LoginPasscode) {
		return nil, &ps5.UserError{Msg: "The login passcode for Remote Play must be digits only."}
	}
	o := &opener{
		addr: addr, port: opts.Port, streamPort: opts.StreamPort, timeout: opts.Timeout, idTimeout: opts.SessionIDTimeout,
		log: opts.Logger, registKey: registKey, morning: creds.RPKey, opts: opts,
	}
	if o.port == 0 {
		o.port = Port
	}
	if o.streamPort == 0 {
		o.streamPort = takion.StreamPort
	}
	if o.timeout <= 0 {
		o.timeout = DefaultTimeout
	}
	if o.idTimeout <= 0 {
		o.idTimeout = DefaultSessionIDTimeout
	}
	if o.log == nil {
		o.log = slog.Default()
	}
	return o, nil
}

// open runs session_thread_func up to the running stream.
func (o *opener) open(ctx context.Context) (*Session, error) {
	o.log.DebugContext(ctx, "session: starting", "addr", o.addr)
	nonce, ip, err := o.requestSession(ctx)
	if err != nil {
		return nil, err
	}
	cipher, err := rpcrypt.NewAuthCipher(rpcrypt.PS5, nonce, o.morning)
	if err != nil {
		return nil, fmt.Errorf("session: %w", err)
	}
	if err := sleep(ctx, ctrlStartDelay); err != nil {
		return nil, err
	}

	s := &Session{log: o.log, addr: o.addr, changed: make(chan struct{}), done: make(chan struct{})}
	c, rest, prohibit, err := o.startCtrl(ctx, ip, cipher)
	if err != nil {
		return nil, err
	}
	s.ctrl = c
	s.cantDisplay = prohibit
	c.onMessage = s.onCtrlMessage
	c.start(rest)

	if err := s.waitSessionID(ctx, o); err != nil {
		c.close()
		return nil, err
	}
	s.mu.Lock()
	id := s.sessionID
	s.mu.Unlock()

	st, ts, err := o.dialStream(ctx, ip, id, cipher)
	if err != nil {
		c.close()
		return nil, err
	}
	s.stream, s.takion = st, ts
	s.pacer = &pacer{cfg: o.opts.Pacing.withDefaults(), meter: newFrameMeter(time.Now), log: o.log, now: time.Now}
	if fo, ok := st.(frameObservable); ok {
		fo.SetFrameObserver(s.pacer.meter.observe)
	}
	go s.watch(silenceTimeout, silenceCheck)
	o.log.DebugContext(ctx, "session: up", "addr", o.addr)
	return s, nil
}

// startCtrl connects the ctrl channel and runs its request (ctrl_connect). It returns the channel, what came after
// the answer header, and whether the console prohibits showing its picture (RP-Prohibit).
func (o *opener) startCtrl(ctx context.Context, ip net.IP, cipher *rpcrypt.Cipher) (*ctrl, []byte, bool, error) {
	did, err := newDID()
	if err != nil {
		return nil, nil, false, err
	}
	req, local := ctrlRequest(ip.String(), o.port, cipher, o.registKey, did)
	conn, header, rest, err := o.ctrlExchange(ctx, req)
	if err != nil {
		return nil, nil, false, err
	}
	fail := func(err error) (*ctrl, []byte, bool, error) {
		_ = conn.Close()
		return nil, nil, false, err
	}
	r, err := parseResponse(header)
	if err != nil {
		return fail(fmt.Errorf("session: ctrl: %w", err))
	}
	o.log.DebugContext(ctx, "session: ctrl answer", "code", r.code)
	if r.code != 200 {
		return fail(refusal(o.addr, "ctrl", r))
	}
	// parse_ctrl_response and what ctrl_connect does with it: RP-Server-Type is 16 bytes encrypted at remote
	// counter 0; a value of another size is ignored and uses no counter, one that is not base64 fails the session.
	var remote uint64
	if v, ok := r.get("RP-Server-Type"); ok {
		raw, err := decodeBase64(v)
		if err != nil || len(raw) > rpcrypt.KeySize {
			return fail(errors.New("session: ctrl: the console sent an RP-Server-Type that is not base64 of 16 bytes"))
		}
		if len(raw) == rpcrypt.KeySize {
			serverType := cipher.Decrypt(remote, raw)[0] // 0 PS4, 1 PS4 Pro, 2 PS5
			remote++
			o.log.DebugContext(ctx, "session: ctrl server type", "type", serverType)
		} else {
			o.log.DebugContext(ctx, "session: ctrl answer without a valid server type")
		}
	}
	prohibit := false
	if v, ok := r.get("RP-Prohibit"); ok {
		n, _ := strconv.Atoi(v)
		prohibit = n == 1
	}
	return newCtrl(o.log, conn, cipher, o.timeout, local, remote), rest, prohibit, nil
}

// ctrlExchange connects, sends the ctrl request and reads the answer header. When the answer times out the first
// time it connects again and sends the same request once more, as ctrl_connect does.
func (o *opener) ctrlExchange(ctx context.Context, req []byte) (conn net.Conn, header, rest []byte, err error) {
	for retried := false; ; retried = true {
		conn, err = o.connect(ctx, "ctrl")
		if err != nil {
			return nil, nil, nil, err
		}
		c := conn // the AfterFunc may still run after a return has cleared conn
		stop := context.AfterFunc(ctx, func() { _ = c.SetDeadline(aLongTimeAgo) })
		err = o.send(ctx, conn, req)
		if err == nil {
			o.log.DebugContext(ctx, "session: ctrl request sent", "path", ctrlPath)
			header, rest, err = o.receive(ctx, conn)
		}
		if !stop() && err == nil {
			err = ctx.Err() // ctx ended and moved the deadline
		}
		if err == nil {
			if err := conn.SetDeadline(time.Time{}); err != nil {
				_ = conn.Close()
				return nil, nil, nil, fmt.Errorf("session: ctrl: %w", err)
			}
			return conn, header, rest, nil
		}
		_ = conn.Close()
		var ne net.Error
		if !retried && ctx.Err() == nil && errors.As(err, &ne) && ne.Timeout() {
			o.log.DebugContext(ctx, "session: ctrl request timed out, sending it again")
			continue
		}
		return nil, nil, nil, o.netError(ctx, "ctrl", err)
	}
}

// waitSessionID waits for the session ID, answering a login passcode request on the way (the part of
// session_thread_func between chiaki_ctrl_start and Senkusha).
func (s *Session) waitSessionID(ctx context.Context, o *opener) error {
	passcodeSent := false
	for {
		got, err := s.waitCond(ctx, o.idTimeout, func() bool { return s.haveID || s.pinRequested })
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return userError(err, "The PS5 at %s closed the Remote Play session while it was starting: try again; "+
				"restart the PS5 if this keeps happening.", o.addr)
		}
		s.mu.Lock()
		asked := s.pinRequested
		s.pinRequested = false
		s.mu.Unlock()
		switch {
		case asked && passcodeSent:
			return &ps5.UserError{Msg: fmt.Sprintf("The PS5 at %s did not accept the login passcode: check the "+
				"passcode of the console's user, or turn it off (Settings > Users and Accounts > Login Settings > "+
				"Login Passcode), then try again.", o.addr)}
		case asked && o.opts.LoginPasscode == "":
			return &ps5.UserError{Msg: fmt.Sprintf("The PS5 at %s asks for the login passcode of its user, and none "+
				"is set up here: turn the passcode off (Settings > Users and Accounts > Login Settings > Login "+
				"Passcode), then try again.", o.addr)}
		case asked:
			o.log.DebugContext(ctx, "session: the console asks for the login passcode, sending it")
			if err := s.ctrl.send(msgLoginPinRep, []byte(o.opts.LoginPasscode)); err != nil {
				return err
			}
			passcodeSent = true
			continue
		case got:
			return nil
		}
		// No session ID in time: go on with a made-up one (ctrl_message_set_fallback_session_id), and with the
		// features that would have followed the real one.
		o.log.DebugContext(ctx, "session: no session ID from the console, using a fallback one")
		if err := s.setFallbackSessionID(); err != nil {
			return err
		}
		s.enableFeatures()
		return nil
	}
}

// dialStream starts the stream (chiaki_stream_connection_run up to STATE_IDLE).
func (o *opener) dialStream(ctx context.Context, ip net.IP, id string, cipher *rpcrypt.Cipher) (stream, *takion.Stream, error) {
	cfg := takion.Config{
		Addr:        net.JoinHostPort(ip.String(), strconv.Itoa(o.streamPort)),
		SessionID:   id,
		Encrypt:     cipher.Encrypt,
		Width:       o.opts.Width,
		Height:      o.opts.Height,
		MaxFPS:      o.opts.MaxFPS,
		BitrateKbps: o.opts.BitrateKbps,
		Logger:      o.log,
	}
	dctx, cancel := context.WithTimeout(ctx, 3*o.timeout)
	defer cancel()
	o.log.DebugContext(ctx, "session: starting the stream", "to", cfg.Addr)
	var st stream
	var ts *takion.Stream
	var err error
	if o.opts.dial != nil {
		st, err = o.opts.dial(dctx, cfg)
	} else if ts, err = takion.Dial(dctx, cfg); err == nil {
		st = ts
	}
	if err == nil {
		return st, ts, nil
	}
	if ctx.Err() != nil {
		return nil, nil, ctx.Err()
	}
	o.log.DebugContext(ctx, "session: the stream did not start", "err", err)
	var de *takion.DisconnectError
	switch {
	case errors.As(err, &de):
		return nil, nil, userError(err, "The PS5 at %s ended the Remote Play stream as it started (%q): try again.",
			o.addr, truncate(de.Reason))
	case dctx.Err() != nil:
		return nil, nil, userError(errors.Join(ErrNoAnswer, err), "The PS5 at %s did not start the Remote Play "+
			"stream: check that nothing blocks UDP port %d between this computer and the PS5, then try again.",
			o.addr, o.streamPort)
	}
	return nil, nil, fmt.Errorf("session: stream: %w", err)
}

// watch ends the session when either channel ends, or when the stream stays silent for longer than silent; it looks
// every check.
func (s *Session) watch(silent, check time.Duration) {
	tick := time.NewTicker(check)
	defer tick.Stop()
	for {
		select {
		case <-s.stream.Done():
			s.finish(s.stream.Err())
			return
		case <-s.ctrl.done:
			s.finish(s.ctrl.err)
			return
		case <-s.done:
			return
		case <-tick.C:
			if quiet := time.Since(s.stream.LastReceived()); quiet > silent {
				s.log.Debug("session: the console went silent", "addr", s.addr, "for", quiet)
				s.finish(userError(errSilent, "The PS5 stopped answering: it was turned off, unplugged or lost the "+
					"network. Try again."))
				return
			}
		}
	}
}

// finish ends the session once: the stream first (DISCONNECT), then ctrl, as chiaki_session_stop does.
func (s *Session) finish(cause error) {
	s.endOnce.Do(func() {
		s.log.Debug("session: ending", "addr", s.addr, "cause", cause)
		_ = s.stream.Close()
		s.ctrl.close()
		s.mu.Lock()
		s.err = cause
		s.changedLocked()
		s.mu.Unlock()
		close(s.done)
	})
}

// Close ends the session: DISCONNECT on the stream, then the ctrl connection. It may be called more than once.
func (s *Session) Close() error {
	s.finish(ErrClosed)
	return nil
}

// Done is closed when the session has ended: Close, or the console or the network ended one of its channels.
func (s *Session) Done() <-chan struct{} { return s.done }

// Err says why the session ended: ErrClosed after Close, else a *ps5.UserError (with the cause in its chain). It
// is nil while the session runs.
func (s *Session) Err() error {
	select {
	case <-s.done:
	default:
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return ended(s.err)
}

// alive returns nil while both channels run, else the error the session ended with. When a channel has just ended,
// it waits for watch to end the session, so that the error is the first cause and not the other channel's close.
func (s *Session) alive() error {
	select {
	case <-s.done:
	case <-s.stream.Done():
		<-s.done
	case <-s.ctrl.done:
		<-s.done
	default:
		return nil
	}
	return s.Err()
}

// failed returns the session's end error when err happened because the session ended, else err.
func (s *Session) failed(err error) error {
	if e := s.alive(); e != nil {
		return e
	}
	return err
}

// Stream returns the stream, for the video of a screenshot.
func (s *Session) Stream() *takion.Stream { return s.takion }

// Tap presses a button, holds it (hold <= 0: takion.DefaultTapHold) and releases it.
func (s *Session) Tap(ctx context.Context, b ps5.Button, hold time.Duration) error {
	if err := s.alive(); err != nil {
		return err
	}
	if err := s.stream.Tap(ctx, b, hold); err != nil {
		return s.failed(err)
	}
	return nil
}

// Press taps the steps in order. A step with a Wait pauses that long after it; a step without one is paced by the
// video stream (Pacing), and pressed once more when it set Retry and the stream shows it did not arrive.
func (s *Session) Press(ctx context.Context, steps []Step) error {
	for i, st := range steps {
		s.log.DebugContext(ctx, "session: press", "step", i+1, "button", st.Button, "hold", st.Hold, "wait", st.Wait)
		if st.Wait > 0 || s.pacer == nil {
			if err := s.Tap(ctx, st.Button, st.Hold); err != nil {
				return err
			}
			if err := s.pause(ctx, cmp.Or(st.Wait, DefaultWait)); err != nil {
				return err
			}
			continue
		}
		if err := s.pacer.step(ctx, st, s.Tap, s.pause); err != nil {
			return err
		}
	}
	return nil
}

// pause waits d, or until ctx or the session ends.
func (s *Session) pause(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-s.done:
		return s.Err()
	}
}

// Home takes the console to its home screen (GO_HOME, ctrl_message_go_home). The home screen has no keyboard open,
// so the keyboard counts as closed afterwards.
func (s *Session) Home(ctx context.Context) error {
	if err := s.ready(ctx); err != nil {
		return err
	}
	if err := s.ctrl.send(msgGoHome, goHomePayload); err != nil {
		return s.failed(err)
	}
	s.setKeyboard(false)
	return nil
}

// Standby puts the console to rest mode (GOTO_BED, chiaki_ctrl_goto_bed) and ends the session: it waits up to
// standbyGrace for the console to end it, then closes it.
func (s *Session) Standby(ctx context.Context) error {
	if err := s.ready(ctx); err != nil {
		return err
	}
	if err := s.ctrl.send(msgGotoBed, nil); err != nil {
		return s.failed(err)
	}
	t := time.NewTimer(standbyGrace)
	defer t.Stop()
	select {
	case <-s.done:
	case <-s.ctrl.done:
		s.log.DebugContext(ctx, "session: the console closed ctrl after GOTO_BED")
	case <-s.stream.Done():
		s.log.DebugContext(ctx, "session: the console ended the stream after GOTO_BED", "err", s.stream.Err())
	case <-t.C:
		s.log.DebugContext(ctx, "session: the console kept the session after GOTO_BED", "waited", standbyGrace)
	case <-ctx.Done():
	}
	return s.Close()
}

// KeyboardOpen reports whether the console has an on-screen keyboard open, as far as the ctrl channel said.
func (s *Session) KeyboardOpen() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.keyboardOpen
}

// WaitKeyboard waits until the console opens its on-screen keyboard (KEYBOARD_OPEN); it returns at once when one is
// open. The first call of a session enables the keyboard messages first (see enableKeyboard). It fails when ctx or
// the session ends first; a session that ends right after it enabled them fails with a *ps5.UserError that says
// typing does not work over Remote Play on this console.
func (s *Session) WaitKeyboard(ctx context.Context) error {
	if err := s.ready(ctx); err != nil {
		return err
	}
	enabled, err := s.enableKeyboard()
	if err != nil {
		return s.failed(err)
	}
	enabledAt := time.Now()
	_, err = s.waitCond(ctx, 0, func() bool { return s.keyboardOpen })
	if err != nil && enabled && s.alive() != nil && time.Since(enabledAt) < keyboardEndWindow {
		return userError(err, "The PS5 at %s ended the Remote Play session when it was asked for its on-screen "+
			"keyboard: typing does not work over Remote Play on this console. Other commands still work.", s.addr)
	}
	return err
}

// SetText replaces the text of the open keyboard (TEXT_CHANGE_REQ, chiaki_ctrl_keyboard_set_text) and waits up to a
// second for the console's TEXT_CHANGE_RES. Without an open keyboard it fails with ErrNoKeyboard (and a
// *ps5.UserError).
func (s *Session) SetText(ctx context.Context, text string) error {
	if err := s.ready(ctx); err != nil {
		return err
	}
	s.mu.Lock()
	open, answers := s.keyboardOpen, s.textAnswers
	s.mu.Unlock()
	if !open {
		return s.noKeyboard()
	}
	if err := s.ctrl.sendText(text); err != nil {
		return s.failed(err)
	}
	s.log.DebugContext(ctx, "session: keyboard text sent", "bytes", len(text))
	echoed, err := s.waitCond(ctx, textEchoWait, func() bool { return s.textAnswers > answers || !s.keyboardOpen })
	if err != nil {
		return err
	}
	if !echoed {
		s.log.DebugContext(ctx, "session: no TEXT_CHANGE_RES from the console", "waited", textEchoWait)
	}
	return nil
}

// Submit accepts the text of the open keyboard (CLOSE_REQ accept, chiaki_ctrl_keyboard_accept), as Enter does.
func (s *Session) Submit(ctx context.Context) error { return s.closeKeyboard(ctx, keyboardAccept) }

// CancelKeyboard closes the open keyboard without accepting its text (CLOSE_REQ reject,
// chiaki_ctrl_keyboard_reject).
func (s *Session) CancelKeyboard(ctx context.Context) error {
	return s.closeKeyboard(ctx, keyboardReject)
}

func (s *Session) closeKeyboard(ctx context.Context, payload []byte) error {
	if err := s.ready(ctx); err != nil {
		return err
	}
	if !s.KeyboardOpen() {
		return s.noKeyboard()
	}
	if err := s.ctrl.send(msgKeyboardCloseReq, payload); err != nil {
		return s.failed(err)
	}
	s.setKeyboard(false)
	return nil
}

func (s *Session) noKeyboard() error {
	return userError(ErrNoKeyboard, "No on-screen keyboard is open on the PS5 at %s: select a text field first "+
		"(for example with ps5_press), then type.", s.addr)
}

// CantDisplay reports whether the console said it cannot show its picture over Remote Play (RP-Prohibit, or the
// DISPLAYA/DISPLAYB messages of protected content such as a video app).
func (s *Session) CantDisplay() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cantDisplay
}

// ready checks ctx and the session before a command.
func (s *Session) ready(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.alive()
}

func (s *Session) setKeyboard(open bool) {
	s.mu.Lock()
	s.keyboardOpen = open
	s.changedLocked()
	s.mu.Unlock()
}

func (s *Session) changedLocked() {
	close(s.changed)
	s.changed = make(chan struct{})
}

// waitCond waits until cond, run with s.mu held, is true. It returns false when timeout (if above 0) passes first,
// and an error when ctx ends or the session or its ctrl channel ends.
func (s *Session) waitCond(ctx context.Context, timeout time.Duration, cond func() bool) (bool, error) {
	var expired <-chan time.Time
	if timeout > 0 {
		t := time.NewTimer(timeout)
		defer t.Stop()
		expired = t.C
	}
	// While Open runs, the end of ctrl is the end; once the stream runs, watch turns the end of either channel into
	// the end of the session, with its first cause.
	ctrlDone := s.ctrl.done
	if s.stream != nil {
		ctrlDone = nil
	}
	for {
		s.mu.Lock()
		ok, changed := cond(), s.changed
		s.mu.Unlock()
		if ok {
			return true, nil
		}
		select {
		case <-changed:
		case <-expired:
			return false, nil
		case <-ctx.Done():
			return false, ctx.Err()
		case <-s.done:
			return false, s.Err()
		case <-ctrlDone:
			return false, ended(s.ctrl.err)
		}
	}
}

// onCtrlMessage handles one ctrl message on the receive loop (ctrl_message_received).
func (s *Session) onCtrlMessage(typ uint16, payload []byte) error {
	switch typ {
	case msgSessionID:
		s.receivedSessionID(payload)
		s.enableFeatures()
	case msgHeartbeatReq:
		if err := s.ctrl.send(msgHeartbeatRep, nil); err != nil {
			s.log.Debug("ctrl: heartbeat reply failed", "err", err)
		}
	case msgLoginPinReq:
		return s.receivedLoginPinRequest()
	case msgLogin:
		s.receivedLogin(payload)
	case msgKeyboardOpen:
		if len(payload) < keyboardOpenSize {
			s.log.Debug("ctrl: keyboard open message too short", "size", len(payload))
			return nil
		}
		s.log.Debug("ctrl: keyboard open", "text_bytes", binary.BigEndian.Uint32(payload[0x1c:]))
		s.setKeyboard(true)
	case msgKeyboardTextChangeRes:
		if len(payload) < textChangeResponseSize {
			s.log.Debug("ctrl: keyboard text message too short", "size", len(payload))
			return nil
		}
		s.log.Debug("ctrl: keyboard text changed", "text_bytes", binary.BigEndian.Uint32(payload[8:]))
		s.mu.Lock()
		s.textAnswers++
		s.changedLocked()
		s.mu.Unlock()
	case msgKeyboardCloseRemote:
		s.log.Debug("ctrl: keyboard closed on the console")
		s.setKeyboard(false)
	case msgDisplayA:
		s.receivedDisplayA(payload)
	case msgDisplayB:
		s.receivedDisplayB(payload)
	case msgSwitchToStreamConnection:
		s.log.Debug("ctrl: switch to stream connection (a PSN message, ignored)")
	default:
		s.log.Debug("ctrl: message of an unknown type", "type", fmt.Sprintf("%#x", typ), "size", len(payload))
	}
	return nil
}

// receivedSessionID takes the session ID (ctrl_message_received_session_id): a marker byte, then 24 to 78
// letters and digits. Anything else gets a fallback session ID, as in chiaki-ng.
func (s *Session) receivedSessionID(payload []byte) {
	s.mu.Lock()
	have := s.haveID
	s.mu.Unlock()
	if have {
		s.log.Debug("ctrl: another session ID message, ignored")
		return
	}
	reason := ""
	switch {
	case len(payload) < 2:
		reason = "empty"
	case len(payload)-1 >= sessionIDSizeMax-1:
		reason = "too long"
	case len(payload)-1 < sessionIDMin:
		reason = "too short"
	case !alphanumeric(payload[1:]):
		reason = "invalid characters"
	}
	if len(payload) > 0 && payload[0] != sessionIDMarker {
		s.log.Debug("ctrl: session ID message with an unexpected first byte", "byte", payload[0])
	}
	if reason != "" {
		s.log.Debug("ctrl: bad session ID, using a fallback one", "why", reason, "size", len(payload))
		if err := s.setFallbackSessionID(); err != nil {
			s.log.Debug("ctrl: fallback session ID failed", "err", err)
		}
		return
	}
	s.mu.Lock()
	s.sessionID, s.haveID = string(payload[1:]), true
	s.changedLocked()
	s.mu.Unlock()
	s.log.Debug("ctrl: session ID received", "length", len(payload)-1)
}

func alphanumeric(b []byte) bool {
	for _, c := range b {
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') {
			return false
		}
	}
	return true
}

// setFallbackSessionID makes up a session ID (ctrl_message_set_fallback_session_id): seconds as decimal (chiaki-ng
// takes a monotonic clock; any number does) and base64 of 48 random bytes. A real one that came first wins.
func (s *Session) setFallbackSessionID() error {
	var r [48]byte
	if _, err := rand.Read(r[:]); err != nil {
		return fmt.Errorf("session: random fallback session ID: %w", err)
	}
	secs := strconv.FormatInt(time.Now().Unix(), 10)
	if len(secs) > 15 {
		secs = secs[:15]
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.haveID {
		s.sessionID, s.haveID = secs+base64.StdEncoding.EncodeToString(r[:]), true
		s.changedLocked()
	}
	return nil
}

// enableFeatures sends what ctrl_enable_features sends after the session ID with chiaki-ng's GUI settings, in its
// order: the DualSense features (enable_dualsense; the stream announces a DualSense), the microphone unmuted twice
// and the display devices. The keyboard (enable_keyboard) is off there, as in chiaki-ng's GUI: a PS5 ends the
// session right after it (see enableKeyboard).
func (s *Session) enableFeatures() {
	_ = s.sendAll( // a failed send ends the receive loop's read soon after; sendAll logs it
		outMsg{msgEnableDualSenseFeatures, dualSenseFeatures},
		outMsg{msgDualSenseConnect, dualSenseConnect},
		outMsg{msgMicToggle, micUnmuted},
		outMsg{msgMicToggle, micUnmuted},
		outMsg{msgDisplayDevices, displayDevices},
	)
}

type outMsg struct {
	typ     uint16
	payload []byte
}

// sendAll sends messages back to back, nothing in between; it stops at the first that fails.
func (s *Session) sendAll(msgs ...outMsg) error {
	c := s.ctrl
	c.wmu.Lock()
	defer c.wmu.Unlock()
	for _, m := range msgs {
		if err := c.sendLocked(m.typ, m.payload); err != nil {
			s.log.Debug("ctrl: sending failed", "type", fmt.Sprintf("%#x", m.typ), "err", err)
			return err
		}
	}
	return nil
}

// enableKeyboard sends the keyboard part of ctrl_enable_features (KEYBOARD_ENABLE with its "signature", then
// KEYBOARD_ENABLE_TOGGLE 1) the first time it is called in a session, and reports whether it sent them now. chiaki-ng
// sends them after the session ID only when enable_keyboard is set, which its GUI never does, and a PS5 has been seen
// to end the stream with "Server shutting down" right after them; so a session sends them only when a command needs
// the on-screen keyboard.
func (s *Session) enableKeyboard() (bool, error) {
	s.mu.Lock()
	if s.keyboardEnabled {
		s.mu.Unlock()
		return false, nil
	}
	s.keyboardEnabled = true
	s.mu.Unlock()
	s.log.Debug("ctrl: enabling the on-screen keyboard")
	return true, s.sendAll(
		outMsg{msgKeyboardEnable, keyboardSignature},
		outMsg{msgKeyboardEnableToggle, keyboardEnableToggle},
	)
}

// receivedLoginPinRequest is ctrl_message_received_login_pin_req: before the session ID the session answers it;
// after, the session cannot go on.
func (s *Session) receivedLoginPinRequest() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pinPending = true
	if s.haveID {
		return userError(errors.New("session: the console asked for the login passcode after the session started"),
			"The PS5 at %s asked for the login passcode in the middle of the Remote Play session, which cannot go on: "+
				"turn the passcode off (Settings > Users and Accounts > Login Settings > Login Passcode), then try "+
				"again.", s.addr)
	}
	s.log.Debug("ctrl: the console asks for the login passcode")
	s.pinRequested = true
	s.changedLocked()
	return nil
}

// receivedLogin is ctrl_message_received_login: 0 is a success, 1 a wrong passcode, which counts as another request.
func (s *Session) receivedLogin(payload []byte) {
	if len(payload) < 1 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	switch payload[0] {
	case 0:
		s.log.Debug("ctrl: login accepted")
		s.pinPending = false
	case 1:
		s.log.Debug("ctrl: login passcode incorrect")
		if s.pinPending {
			s.pinRequested = true
			s.changedLocked()
		}
	default:
		s.log.Debug("ctrl: login message", "state", payload[0])
	}
}

// receivedDisplayA and receivedDisplayB follow the "cannot display" state as chiaki-ng does: DISPLAYA 1 then a
// DISPLAYB other than 01 ff means protected content; DISPLAYA 0 (unless DISPLAYB still says so) means a picture.
func (s *Session) receivedDisplayA(payload []byte) {
	if len(payload) < 1 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case payload[0] == 1:
		s.cantDisplayA = true
	case payload[0] == 0 && !s.cantDisplayB:
		s.cantDisplayA = false
		s.setCantDisplayLocked(false)
	}
}

func (s *Session) receivedDisplayB(payload []byte) {
	if len(payload) < 2 {
		return
	}
	allClear := payload[0] == 0x01 && payload[1] == 0xff
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cantDisplayA && !allClear && !s.cantDisplayB {
		s.setCantDisplayLocked(true)
		s.cantDisplayB = true
	}
	if s.cantDisplayB && allClear {
		s.cantDisplayB = false
	}
}

func (s *Session) setCantDisplayLocked(v bool) {
	if s.cantDisplay != v {
		s.log.Debug("ctrl: the console says it can show its picture", "can", !v)
	}
	s.cantDisplay = v
}
