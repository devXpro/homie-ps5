// Package console is the Remote Play implementation of tools.Console: package ddp for discovery, status and wake,
// package regist for registration, and one Remote Play session (package session) per console for whatever presses,
// types or looks. Screenshots come from the session's video stream through package video.
//
// The first command that needs a session opens one, and the next commands reuse it, so a launch (home, search path,
// keyboard, result path) runs on one session. A session is closed after Config.IdleTimeout without commands, when
// the registration it was opened with changes, and by Close. Commands to one console run one at a time; a session
// that ended (the console went to rest mode, another device took over) is opened again by the next command.
//
// Home and Press wake a console in rest mode first. Type, WaitKeyboard and Screenshot do not: a sleeping console has
// no keyboard and no picture, and a screenshot is a read-only tool. Standby uses the running session when there is
// one, and otherwise the ctrl channel alone (session.Standby).
package console

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/devXpro/homie-ps5/internal/tools"
	"github.com/devXpro/homie-ps5/ps5"
	"github.com/devXpro/homie-ps5/ps5/ddp"
	"github.com/devXpro/homie-ps5/ps5/regist"
	"github.com/devXpro/homie-ps5/ps5/session"
	"github.com/devXpro/homie-ps5/ps5/video"
)

// DefaultIdleTimeout is how long a session stays open without a command.
const DefaultIdleTimeout = 5 * time.Minute

// Timings; tests shorten them.
var (
	// wakeResend is how often wake sends WAKEUP again while the console stays asleep (chiaki-ng's GUI resends it
	// every second).
	wakeResend = time.Second
	// wakeTimeout bounds how long Home and Press wait for a console in rest mode to wake up.
	wakeTimeout = 60 * time.Second
	// readyTimeout bounds how long a console that was just woken may refuse Remote Play before it is ready.
	readyTimeout = 30 * time.Second
	// readyRetry is the pause between those attempts.
	readyRetry = time.Second
	// busyRetry is the pause before one more attempt when the console says Remote Play is busy: a PS5 says so for
	// about ten seconds after any session ends (measured 9.2 to 10.9 s by others).
	busyRetry = 11 * time.Second
	// keyboardGrace is how long Type gives the console to report a keyboard that is open.
	keyboardGrace = time.Second
	// captureTimeout bounds the wait for a picture once the session runs; ffmpeg has a budget of its own (package
	// video).
	captureTimeout = 20 * time.Second
	// closeGrace is how long Close lets the last command's messages reach the console before ending its session.
	closeGrace = 500 * time.Millisecond
)

// Sentences for a console in rest mode, for the commands that do not wake it.
const (
	asleepKeyboard = "The PS5 at %s is in rest mode, so no on-screen keyboard is open: wake it and open a text " +
		"field first."
	asleepScreen = "The PS5 at %s is in rest mode, so its screen shows nothing: wake it first, then take the " +
		"screenshot."
)

var errClosed = errors.New("console: closed")

// Config tunes a Console. The zero value is right for a PS5 on the LAN.
type Config struct {
	// IdleTimeout closes a session after this long without commands; 0 means DefaultIdleTimeout.
	IdleTimeout time.Duration
	// LoginPasscode is sent when a console asks for the login passcode of its user (digits only, see
	// session.Options). Empty: such a console gets a *ps5.UserError that says to turn the passcode off.
	LoginPasscode string
	// Logger gets the protocol steps at DEBUG, never a key; nil means slog.Default() at the time of each call, so a
	// default logger set up after New is the one used.
	Logger *slog.Logger
}

// liveSession is what a Console uses of a session; *session.Session has it, with Video from realSession.
type liveSession interface {
	Press(ctx context.Context, steps []session.Step) error
	Home(ctx context.Context) error
	Standby(ctx context.Context) error
	KeyboardOpen() bool
	WaitKeyboard(ctx context.Context) error
	SetText(ctx context.Context, text string) error
	Submit(ctx context.Context) error
	CantDisplay() bool
	Video() video.Source
	Close() error
	Done() <-chan struct{}
	Err() error
}

type realSession struct{ *session.Session }

func (r realSession) Video() video.Source { return r.Stream() }

func openSession(ctx context.Context, addr string, creds ps5.Credentials, opts session.Options) (liveSession, error) {
	s, err := session.Open(ctx, addr, creds, opts)
	if err != nil {
		return nil, err
	}
	return realSession{s}, nil
}

// Console talks to the PS5s on the LAN. It implements tools.Console and is safe for concurrent use.
type Console struct {
	cfg Config

	// What tests replace.
	ddp     ddp.Client
	reg     regist.Registrar
	open    func(ctx context.Context, addr string, creds ps5.Credentials, opts session.Options) (liveSession, error)
	standby func(ctx context.Context, addr string, creds ps5.Credentials, opts session.Options) error
	capture func(ctx context.Context, src video.Source) ([]byte, error)

	mu     sync.Mutex
	slots  map[string]*slot     // by console address
	woken  map[string]time.Time // by console address: when wake last saw it come up
	closed bool
	last   time.Time // when the last command ended
}

var _ tools.Console = (*Console)(nil)

// New returns a Console.
func New(cfg Config) *Console {
	return &Console{
		cfg: cfg, open: openSession, standby: session.Standby, capture: video.Capture, slots: map[string]*slot{},
		woken: map[string]time.Time{},
	}
}

// slot is one console's session and the turn of its commands.
type slot struct {
	turn chan struct{} // holds a token while a command runs

	mu    sync.Mutex // guards what follows
	sess  liveSession
	creds ps5.Credentials // what sess was opened with
	timer *time.Timer     // the idle close
	gen   uint64          // counts commands, so that an idle close armed before one does nothing
}

// acquire waits for the console's turn.
func (c *Console) acquire(ctx context.Context, addr string) (*slot, error) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil, errClosed
	}
	s := c.slots[addr]
	if s == nil {
		s = &slot{turn: make(chan struct{}, 1)}
		c.slots[addr] = s
	}
	c.mu.Unlock()
	select {
	case s.turn <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	s.mu.Lock()
	s.gen++
	if s.timer != nil {
		s.timer.Stop()
		s.timer = nil
	}
	s.mu.Unlock()
	return s, nil
}

// release ends the turn and arms the idle close of the session, if there is one.
func (c *Console) release(s *slot, addr string) {
	s.mu.Lock()
	if s.sess != nil {
		gen := s.gen
		s.timer = time.AfterFunc(c.idleTimeout(), func() { c.closeIdle(s, addr, gen) })
	}
	s.mu.Unlock()
	c.mu.Lock()
	c.last = time.Now()
	c.mu.Unlock()
	<-s.turn
}

// closeIdle closes the session armed for at generation gen, unless a command came since.
func (c *Console) closeIdle(s *slot, addr string, gen uint64) {
	select {
	case s.turn <- struct{}{}:
	default:
		return // a command runs; it arms the close again when it ends
	}
	defer func() { <-s.turn }()
	s.mu.Lock()
	sess := s.sess
	if s.gen != gen || sess == nil {
		s.mu.Unlock()
		return
	}
	s.sess, s.timer = nil, nil
	s.mu.Unlock()
	c.log().Debug("console: closing the idle Remote Play session", "addr", addr, "idle", c.idleTimeout())
	_ = sess.Close()
}

// current returns the slot's session when it still runs and was opened with creds. One that ended, or belongs to an
// older registration, is let go. The caller has the turn.
func (c *Console) current(s *slot, addr string, creds ps5.Credentials) liveSession {
	s.mu.Lock()
	sess, old := s.sess, s.creds
	s.mu.Unlock()
	if sess == nil {
		return nil
	}
	select {
	case <-sess.Done():
		c.log().Debug("console: the Remote Play session has ended; opening a new one", "addr", addr, "why", sess.Err())
	default:
		if sameRegistration(old, creds) {
			return sess
		}
		c.log().Debug("console: the registration changed; closing the old session", "addr", addr)
		_ = sess.Close()
	}
	s.drop(sess)
	return nil
}

// drop forgets sess if it is still the slot's session.
func (s *slot) drop(sess liveSession) {
	s.mu.Lock()
	if s.sess == sess {
		s.sess = nil
	}
	s.mu.Unlock()
}

// keep makes sess the slot's session; after Close it closes sess instead.
func (c *Console) keep(s *slot, sess liveSession, creds ps5.Credentials) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		_ = sess.Close()
		return errClosed
	}
	s.mu.Lock()
	s.sess, s.creds = sess, creds
	s.mu.Unlock()
	return nil
}

func sameRegistration(a, b ps5.Credentials) bool {
	return a.RegistKey == b.RegistKey && bytes.Equal(a.RPKey, b.RPKey)
}

// do runs fn on the console's session in the console's turn, opening a session when there is none. asleep is the
// sentence for a console in rest mode; empty means wake it first.
func (c *Console) do(ctx context.Context, what, addr string, creds ps5.Credentials, asleep string, fn func(liveSession) error) error {
	c.log().DebugContext(ctx, "console: "+what, "addr", addr)
	s, err := c.acquire(ctx, addr)
	if err != nil {
		return err
	}
	defer c.release(s, addr)
	sess := c.current(s, addr, creds)
	if sess == nil {
		woke, err := c.ensureOn(ctx, addr, creds, asleep)
		if err != nil {
			return err
		}
		if sess, err = c.openSession(ctx, addr, creds, woke); err != nil {
			return err
		}
		if err := c.keep(s, sess, creds); err != nil {
			return err
		}
	}
	return fn(sess)
}

// ensureOn checks that the console is on. One in rest mode is woken when asleep is empty, else it is a
// *ps5.UserError with that sentence; one that does not answer is a *ps5.UserError too. woke is also true for a
// console that is on because a wake (this one or an earlier Wake) brought it up less than readyTimeout ago: it may
// still refuse Remote Play for a while.
func (c *Console) ensureOn(ctx context.Context, addr string, creds ps5.Credentials, asleep string) (woke bool, err error) {
	host, err := c.ddpClient().Status(ctx, addr)
	if err != nil {
		return false, err
	}
	switch host.State {
	case ps5.StateOn:
		return c.justWoken(addr), nil
	case ps5.StateStandby:
		if asleep != "" {
			return false, &ps5.UserError{Msg: fmt.Sprintf(asleep, addr)}
		}
		c.log().DebugContext(ctx, "console: in rest mode, waking it", "addr", addr)
		wctx, cancel := context.WithTimeout(ctx, wakeTimeout)
		defer cancel()
		err := c.wake(wctx, addr, creds)
		if err != nil && ctx.Err() == nil && wctx.Err() != nil {
			return true, &ps5.UserError{Msg: fmt.Sprintf("The PS5 at %s did not wake up. In its settings under Power "+
				"Saving → Features Available in Rest Mode, turn on Stay Connected to the Internet and Enable Turning "+
				"on PS5 from Network, or turn it on by hand.", addr)}
		}
		return true, err
	}
	return false, stateError(addr, host.State)
}

// justWoken reports whether a wake brought the console at addr up less than readyTimeout ago.
func (c *Console) justWoken(addr string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	at, ok := c.woken[addr]
	return ok && time.Since(at) < readyTimeout
}

func offError(addr string) error {
	return &ps5.UserError{Msg: fmt.Sprintf("The PS5 at %s does not answer: it is off or not on this network.", addr)}
}

// stateError is offError for a console that answered, or the sentence for a state this plugin does not know.
func stateError(addr string, state ps5.State) error {
	if state == ps5.StateUnknown {
		return &ps5.UserError{Msg: fmt.Sprintf("The PS5 at %s answers with a state this plugin does not know; try "+
			"again in a moment.", addr)}
	}
	return offError(addr)
}

// openSession opens a session, trying again as retry allows.
func (c *Console) openSession(ctx context.Context, addr string, creds ps5.Credentials, woke bool) (liveSession, error) {
	opts := c.sessionOptions()
	var sess liveSession
	err := c.retry(ctx, addr, woke, func() error {
		var err error
		sess, err = c.open(ctx, addr, creds, opts)
		return err
	})
	return sess, err
}

// retry runs attempt until it succeeds or fails for good. A console that was just woken may refuse Remote Play, or
// not answer, until it is ready (up to readyTimeout); a console that says Remote Play is busy gets one more attempt
// after busyRetry, which is how long a PS5 stays busy after a session ends.
func (c *Console) retry(ctx context.Context, addr string, woke bool, attempt func() error) error {
	begin := time.Now()
	busyTried := false
	for {
		err := attempt()
		if err == nil {
			return nil
		}
		var wait time.Duration
		switch {
		case errors.Is(err, session.ErrBusy) && !busyTried:
			busyTried, wait = true, busyRetry
		case woke && (errors.Is(err, session.ErrRefused) || errors.Is(err, session.ErrNoAnswer)) &&
			time.Since(begin) < readyTimeout:
			wait = readyRetry
		default:
			return err
		}
		c.log().DebugContext(ctx, "console: Remote Play not ready, trying again", "addr", addr, "in", wait, "why", err)
		if err := sleep(ctx, wait); err != nil {
			return err
		}
	}
}

func (c *Console) sessionOptions() session.Options {
	return session.Options{LoginPasscode: c.cfg.LoginPasscode, Logger: c.log()}
}

// Discover searches the LAN for consoles.
func (c *Console) Discover(ctx context.Context) ([]ps5.Host, error) {
	return c.ddpClient().Discover(ctx)
}

// Status asks the console at addr for its state.
func (c *Console) Status(ctx context.Context, addr string) (ps5.Host, error) {
	return c.ddpClient().Status(ctx, addr)
}

// Register registers with the console at addr. A session opened with an older registration is closed by the next
// command.
func (c *Console) Register(ctx context.Context, addr, accountID, pin string) (ps5.Credentials, error) {
	r := c.reg
	r.Discovery, r.Log = c.ddpClient(), c.log()
	return r.Register(ctx, addr, accountID, pin)
}

// Wake wakes the console at addr from rest mode and returns once it answers On. It sends WAKEUP again every
// wakeResend while the console stays asleep, until ctx ends.
func (c *Console) Wake(ctx context.Context, addr string, creds ps5.Credentials) error {
	return c.wake(ctx, addr, creds)
}

func (c *Console) wake(ctx context.Context, addr string, creds ps5.Credentials) error {
	if _, err := ddp.UserCredential(creds.RegistKey); err != nil {
		return &ps5.UserError{Msg: fmt.Sprintf("The saved registration of the PS5 at %s cannot wake it: %v.", addr, err)}
	}
	d := c.ddpClient()
	for {
		if err := d.Wake(ctx, addr, creds.RegistKey); err != nil {
			return err
		}
		wctx, cancel := context.WithTimeout(ctx, wakeResend)
		_, err := d.WaitOn(wctx, addr)
		cancel()
		switch {
		case err == nil:
			c.log().DebugContext(ctx, "console: awake", "addr", addr)
			c.mu.Lock()
			c.woken[addr] = time.Now()
			c.mu.Unlock()
			return nil
		case ctx.Err() != nil:
			return ctx.Err()
		case !errors.Is(err, context.DeadlineExceeded):
			return err
		}
	}
}

// Standby puts the console at addr to rest mode: over its running session when there is one, else over the ctrl
// channel alone. A console already in rest mode is left as it is.
func (c *Console) Standby(ctx context.Context, addr string, creds ps5.Credentials) error {
	c.log().DebugContext(ctx, "console: standby", "addr", addr)
	s, err := c.acquire(ctx, addr)
	if err != nil {
		return err
	}
	defer c.release(s, addr)
	if sess := c.current(s, addr, creds); sess != nil {
		err := sess.Standby(ctx)
		s.drop(sess)
		return err
	}
	host, err := c.ddpClient().Status(ctx, addr)
	if err != nil {
		return err
	}
	switch host.State {
	case ps5.StateStandby:
		c.log().DebugContext(ctx, "console: already in rest mode", "addr", addr)
		return nil
	case ps5.StateOn:
		opts := c.sessionOptions()
		return c.retry(ctx, addr, false, func() error { return c.standby(ctx, addr, creds, opts) })
	}
	return stateError(addr, host.State)
}

// Home takes the console to its home screen, waking it first when it is in rest mode.
func (c *Console) Home(ctx context.Context, addr string, creds ps5.Credentials) error {
	return c.do(ctx, "home", addr, creds, "", func(sess liveSession) error { return sess.Home(ctx) })
}

// Press presses the steps in order, waking the console first when it is in rest mode.
func (c *Console) Press(ctx context.Context, addr string, creds ps5.Credentials, steps []tools.Step) error {
	ss := make([]session.Step, len(steps))
	for i, st := range steps {
		ss[i] = session.Step{Button: st.Button, Hold: st.Hold, Wait: st.Wait}
	}
	return c.do(ctx, "press", addr, creds, "", func(sess liveSession) error { return sess.Press(ctx, ss) })
}

// Type replaces the text of the open on-screen keyboard and, with submit, accepts it. Without an open keyboard it
// fails with a *ps5.UserError.
func (c *Console) Type(ctx context.Context, addr string, creds ps5.Credentials, text string, submit bool) error {
	return c.do(ctx, "type", addr, creds, asleepKeyboard, func(sess liveSession) error {
		if !sess.KeyboardOpen() {
			// The keyboard messages go out on a session's first WaitKeyboard; give a console that has a keyboard
			// open a moment to say so.
			gctx, cancel := context.WithTimeout(ctx, keyboardGrace)
			err := sess.WaitKeyboard(gctx)
			cancel()
			if err != nil && ctx.Err() == nil && !errors.Is(err, context.DeadlineExceeded) {
				return err
			}
		}
		if err := sess.SetText(ctx, text); err != nil {
			return err
		}
		if submit {
			return sess.Submit(ctx)
		}
		return nil
	})
}

// WaitKeyboard waits until the console opens its on-screen keyboard, or ctx ends.
func (c *Console) WaitKeyboard(ctx context.Context, addr string, creds ps5.Credentials) error {
	return c.do(ctx, "wait for the keyboard", addr, creds, asleepKeyboard, func(sess liveSession) error {
		return sess.WaitKeyboard(ctx)
	})
}

// Screenshot returns a JPEG of what the console shows.
func (c *Console) Screenshot(ctx context.Context, addr string, creds ps5.Credentials) ([]byte, error) {
	var img []byte
	err := c.do(ctx, "screenshot", addr, creds, asleepScreen, func(sess liveSession) error {
		cctx, cancel := context.WithTimeout(ctx, captureTimeout)
		defer cancel()
		var err error
		if img, err = c.capture(cctx, sess.Video()); err != nil {
			c.log().DebugContext(ctx, "console: screenshot failed", "addr", addr, "cannot_display", sess.CantDisplay(),
				"err", err)
		}
		return err
	})
	return img, err
}

// Close ends every session, after giving the last command's messages a moment to reach the console. Later commands
// fail.
func (c *Console) Close() error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	c.closed = true
	last := c.last
	slots := make([]*slot, 0, len(c.slots))
	for _, s := range c.slots {
		slots = append(slots, s)
	}
	c.mu.Unlock()
	var open []liveSession
	for _, s := range slots {
		s.mu.Lock()
		if s.timer != nil {
			s.timer.Stop()
			s.timer = nil
		}
		s.gen++
		if s.sess != nil {
			open = append(open, s.sess)
			s.sess = nil
		}
		s.mu.Unlock()
	}
	if len(open) == 0 {
		return nil
	}
	if wait := closeGrace - time.Since(last); wait > 0 {
		time.Sleep(wait)
	}
	for _, sess := range open {
		_ = sess.Close()
	}
	c.log().Debug("console: closed", "sessions", len(open))
	return nil
}

func (c *Console) ddpClient() *ddp.Client {
	d := c.ddp
	d.Log = c.log()
	return &d
}

func (c *Console) log() *slog.Logger {
	if c.cfg.Logger != nil {
		return c.cfg.Logger
	}
	return slog.Default()
}

func (c *Console) idleTimeout() time.Duration {
	if c.cfg.IdleTimeout > 0 {
		return c.cfg.IdleTimeout
	}
	return DefaultIdleTimeout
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
