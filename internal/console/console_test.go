package console

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/devXpro/homie-ps5/internal/tools"
	"github.com/devXpro/homie-ps5/ps5"
	"github.com/devXpro/homie-ps5/ps5/ddp"
	"github.com/devXpro/homie-ps5/ps5/ddp/ddptest"
	"github.com/devXpro/homie-ps5/ps5/session"
	"github.com/devXpro/homie-ps5/ps5/takion"
	"github.com/devXpro/homie-ps5/ps5/video"
)

// Made-up registrations.
var (
	alice = ps5.Credentials{
		HostID: "0123456789ABCDEF0123456789ABCDEF", HostName: "Living room PS5", RegistKey: "3265626635333964",
		RPKey: bytes.Repeat([]byte{0x11}, 16), AccountID: "AAAAAAAAAAE=",
	}
	aliceAgain = ps5.Credentials{
		HostID: alice.HostID, HostName: alice.HostName, RegistKey: "3132333435363738",
		RPKey: bytes.Repeat([]byte{0x22}, 16), AccountID: alice.AccountID,
	}
)

func init() {
	// Quick timings for every test.
	wakeResend = 100 * time.Millisecond
	readyTimeout = time.Second
	readyRetry = 10 * time.Millisecond
	busyRetry = 50 * time.Millisecond
	keyboardGrace = 50 * time.Millisecond
	captureTimeout = time.Second
	closeGrace = 50 * time.Millisecond
}

// fakeSession stands in for a Remote Play session.
type fakeSession struct {
	id int

	mu        sync.Mutex
	calls     []string
	keyboard  bool
	ended     bool
	closed    bool
	active    int32 // commands running at once, for the turn test
	maxActive int32
	block     chan struct{} // Press waits on it when set
	done      chan struct{}
	err       error
}

func (s *fakeSession) record(call string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, call)
}

func (s *fakeSession) Calls() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.calls...)
}

func (s *fakeSession) Press(_ context.Context, steps []session.Step) error {
	n := atomic.AddInt32(&s.active, 1)
	defer atomic.AddInt32(&s.active, -1)
	s.mu.Lock()
	if n > s.maxActive {
		s.maxActive = n
	}
	block := s.block
	s.mu.Unlock()
	if block != nil {
		<-block
	}
	names := make([]string, len(steps))
	for i, st := range steps {
		names[i] = fmt.Sprintf("%s/%v/%v", st.Button, st.Hold, st.Wait)
	}
	s.record("press " + strings.Join(names, " "))
	return nil
}

func (s *fakeSession) Home(context.Context) error {
	s.record("home")
	return nil
}

func (s *fakeSession) Standby(context.Context) error {
	s.record("standby")
	return s.Close()
}

func (s *fakeSession) KeyboardOpen() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.keyboard
}

func (s *fakeSession) setKeyboard(open bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.keyboard = open
}

func (s *fakeSession) WaitKeyboard(ctx context.Context) error {
	s.record("wait keyboard")
	for {
		if s.KeyboardOpen() {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(5 * time.Millisecond):
		}
	}
}

func (s *fakeSession) SetText(_ context.Context, text string) error {
	if !s.KeyboardOpen() {
		return &ps5.UserError{Msg: "No on-screen keyboard is open."}
	}
	s.record("set text " + text)
	return nil
}

func (s *fakeSession) Submit(context.Context) error {
	s.record("submit")
	s.setKeyboard(false)
	return nil
}

func (s *fakeSession) CantDisplay() bool { return false }

func (s *fakeSession) Video() video.Source { return fakeSource{id: s.id} }

func (s *fakeSession) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.ended {
		s.ended, s.closed = true, true
		close(s.done)
	}
	return nil
}

// end ends the session as the console would.
func (s *fakeSession) end(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.ended {
		s.ended, s.err = true, err
		close(s.done)
	}
}

func (s *fakeSession) Done() <-chan struct{} { return s.done }

func (s *fakeSession) Err() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.err
}

func (s *fakeSession) wasClosed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}

type fakeSource struct{ id int }

func (fakeSource) SetAVHandler(func(*takion.AVPacket))  {}
func (fakeSource) RequestIDR() error                    { return nil }
func (fakeSource) ReportCorruptFrame(_, _ uint16) error { return nil }
func (fakeSource) Info() takion.StreamInfo              { return takion.StreamInfo{} }

// opener hands out fake sessions, or the errors queued in fail first.
type opener struct {
	mu       sync.Mutex
	sessions []*fakeSession
	opts     []session.Options
	fail     []error
	creds    []ps5.Credentials
}

func (o *opener) open(_ context.Context, _ string, creds ps5.Credentials, opts session.Options) (liveSession, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.opts = append(o.opts, opts)
	o.creds = append(o.creds, creds)
	if len(o.fail) > 0 {
		err := o.fail[0]
		o.fail = o.fail[1:]
		return nil, err
	}
	s := &fakeSession{id: len(o.sessions) + 1, done: make(chan struct{})}
	o.sessions = append(o.sessions, s)
	return s, nil
}

func (o *opener) count() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return len(o.sessions)
}

func (o *opener) attempts() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return len(o.opts)
}

func (o *opener) last(t *testing.T) *fakeSession {
	t.Helper()
	o.mu.Lock()
	defer o.mu.Unlock()
	if len(o.sessions) == 0 {
		t.Fatal("no session was opened")
	}
	return o.sessions[len(o.sessions)-1]
}

// fixture is a Console against a fake console on 127.0.0.1 with fake sessions.
type fixture struct {
	c    *Console
	ps5  *ddptest.Console
	open *opener
	addr string

	mu          sync.Mutex
	standbys    int
	standbyErrs []error
}

func newFixture(t *testing.T, state ps5.State, cfg Config) *fixture {
	t.Helper()
	cred, err := ddp.UserCredential(alice.RegistKey)
	if err != nil {
		t.Fatal(err)
	}
	fake, err := ddptest.New(ps5.Host{
		HostID: alice.HostID, Name: alice.HostName, Type: "PS5", State: state, SystemVersion: "09400000",
		RequestPort: 997,
	}, cred)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = fake.Close() })
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.DiscardHandler)
	}
	f := &fixture{c: New(cfg), ps5: fake, open: &opener{}, addr: fake.Addr()}
	f.c.ddp = ddp.Client{
		Port: fake.Port(), LocalPorts: []int{0}, Broadcast: []netip.Addr{netip.MustParseAddr("127.0.0.1")},
		Timeout: 300 * time.Millisecond, Interval: 20 * time.Millisecond,
	}
	f.c.open = f.open.open
	f.c.standby = func(context.Context, string, ps5.Credentials, session.Options) error {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.standbys++
		if len(f.standbyErrs) > 0 {
			err := f.standbyErrs[0]
			f.standbyErrs = f.standbyErrs[1:]
			return err
		}
		return nil
	}
	f.c.capture = func(_ context.Context, src video.Source) ([]byte, error) {
		return []byte(fmt.Sprintf("jpeg of session %d", src.(fakeSource).id)), nil
	}
	t.Cleanup(func() { _ = f.c.Close() })
	return f
}

func userMsg(t *testing.T, err error) string {
	t.Helper()
	var ue *ps5.UserError
	if !errors.As(err, &ue) {
		t.Fatalf("%v (%T) is not a *ps5.UserError", err, err)
	}
	return ue.Msg
}

func TestStatusDiscoverWake(t *testing.T) {
	f := newFixture(t, ps5.StateStandby, Config{})
	ctx := t.Context()
	host, err := f.c.Status(ctx, f.addr)
	if err != nil || host.State != ps5.StateStandby || host.Name != alice.HostName {
		t.Fatalf("Status: %+v %v", host, err)
	}
	hosts, err := f.c.Discover(ctx)
	if err != nil || len(hosts) != 1 || hosts[0].Addr != "127.0.0.1" {
		t.Fatalf("Discover: %+v %v", hosts, err)
	}

	// The console takes longer to wake than one resend: WAKEUP goes out again until it answers On.
	f.ps5.SetWakeDelay(250 * time.Millisecond)
	if err := f.c.Wake(ctx, f.addr, alice); err != nil {
		t.Fatal(err)
	}
	if n := len(f.ps5.Wakeups()); n < 2 {
		t.Errorf("%d WAKEUPs, want them repeated", n)
	}
	if host, _ := f.c.Status(ctx, f.addr); host.State != ps5.StateOn {
		t.Errorf("after Wake: %v", host.State)
	}
}

func TestWakeFails(t *testing.T) {
	f := newFixture(t, ps5.StateStandby, Config{})
	// Another registration's credential does not wake it; ctx bounds the wait.
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	if err := f.c.Wake(ctx, f.addr, aliceAgain); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Wake with another registration: %v", err)
	}
	bad := alice
	bad.RegistKey = "zz"
	msg := userMsg(t, f.c.Wake(t.Context(), f.addr, bad))
	if !strings.Contains(msg, "cannot wake it") || strings.Contains(msg, "zz") {
		t.Errorf("bad key: %q", msg)
	}
}

func TestSessionReusedThenClosedWhenIdle(t *testing.T) {
	f := newFixture(t, ps5.StateOn, Config{IdleTimeout: 150 * time.Millisecond, LoginPasscode: "246810"})
	ctx := t.Context()
	if err := f.c.Home(ctx, f.addr, alice); err != nil {
		t.Fatal(err)
	}
	if err := f.c.Press(ctx, f.addr, alice, []tools.Step{{Button: ps5.ButtonDown}, {Button: ps5.ButtonCross, Hold: time.Second, Wait: 2 * time.Second}}); err != nil {
		t.Fatal(err)
	}
	if n := f.open.count(); n != 1 {
		t.Fatalf("%d sessions for two commands", n)
	}
	first := f.open.last(t)
	want := []string{"home", "press down/0s/0s cross/1s/2s"}
	if got := first.Calls(); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("calls %q, want %q", got, want)
	}
	if opts := f.open.opts[0]; opts.LoginPasscode != "246810" || opts.Logger == nil {
		t.Errorf("session options %+v", opts)
	}

	// Without commands the session closes; the next command opens another.
	deadline := time.Now().Add(2 * time.Second)
	for !first.wasClosed() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if !first.wasClosed() {
		t.Fatal("the idle session stayed open")
	}
	if err := f.c.Home(ctx, f.addr, alice); err != nil {
		t.Fatal(err)
	}
	if n := f.open.count(); n != 2 {
		t.Errorf("%d sessions after the idle close", n)
	}
}

func TestCommandsKeepTheSessionAlive(t *testing.T) {
	f := newFixture(t, ps5.StateOn, Config{IdleTimeout: 200 * time.Millisecond})
	ctx := t.Context()
	for range 5 {
		if err := f.c.Home(ctx, f.addr, alice); err != nil {
			t.Fatal(err)
		}
		time.Sleep(80 * time.Millisecond)
	}
	if n := f.open.count(); n != 1 || f.open.last(t).wasClosed() {
		t.Errorf("%d sessions, closed %v: commands within the idle time must keep one", n, f.open.last(t).wasClosed())
	}
}

func TestReopenAfterTheSessionEnded(t *testing.T) {
	f := newFixture(t, ps5.StateOn, Config{})
	ctx := t.Context()
	if err := f.c.Home(ctx, f.addr, alice); err != nil {
		t.Fatal(err)
	}
	f.open.last(t).end(errors.New("the console took Remote Play back"))
	if err := f.c.Home(ctx, f.addr, alice); err != nil {
		t.Fatal(err)
	}
	if n := f.open.count(); n != 2 {
		t.Errorf("%d sessions", n)
	}
}

func TestNewRegistrationNewSession(t *testing.T) {
	f := newFixture(t, ps5.StateOn, Config{})
	ctx := t.Context()
	if err := f.c.Home(ctx, f.addr, alice); err != nil {
		t.Fatal(err)
	}
	first := f.open.last(t)
	if err := f.c.Home(ctx, f.addr, aliceAgain); err != nil {
		t.Fatal(err)
	}
	if !first.wasClosed() || f.open.count() != 2 || f.open.creds[1].RegistKey != aliceAgain.RegistKey {
		t.Errorf("old session closed %v, %d sessions", first.wasClosed(), f.open.count())
	}
}

func TestCommandsTakeTurns(t *testing.T) {
	f := newFixture(t, ps5.StateOn, Config{})
	ctx := t.Context()
	if err := f.c.Home(ctx, f.addr, alice); err != nil {
		t.Fatal(err)
	}
	sess := f.open.last(t)
	release := make(chan struct{})
	sess.mu.Lock()
	sess.block = release
	sess.mu.Unlock()
	errs := make(chan error, 3)
	for range 3 {
		go func() { errs <- f.c.Press(ctx, f.addr, alice, []tools.Step{{Button: ps5.ButtonUp}}) }()
	}
	time.Sleep(100 * time.Millisecond)
	if n := atomic.LoadInt32(&sess.active); n != 1 {
		t.Errorf("%d presses run at once", n)
	}
	// A command for the console waits its turn, within its ctx.
	short, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	if err := f.c.Home(short, f.addr, alice); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Home while another command runs: %v", err)
	}
	cancel()
	close(release)
	for range 3 {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	sess.mu.Lock()
	defer sess.mu.Unlock()
	if sess.maxActive != 1 {
		t.Errorf("up to %d presses at once", sess.maxActive)
	}
}

func TestWakeBeforeOpen(t *testing.T) {
	f := newFixture(t, ps5.StateStandby, Config{})
	f.ps5.SetWakeDelay(50 * time.Millisecond)
	// A console just woken refuses Remote Play for a moment: the session is tried again.
	f.open.fail = []error{
		fmt.Errorf("refused: %w", session.ErrRefused), fmt.Errorf("silent: %w", session.ErrNoAnswer),
	}
	if err := f.c.Home(t.Context(), f.addr, alice); err != nil {
		t.Fatal(err)
	}
	if len(f.ps5.Wakeups()) == 0 {
		t.Error("Home did not wake the console")
	}
	if got := f.open.last(t).Calls(); fmt.Sprint(got) != "[home]" || f.open.attempts() != 3 {
		t.Errorf("calls %q after %d attempts", got, f.open.attempts())
	}
}

// TestWakeThenHome wakes the console with Wake before Home, as ps5_launch does: Home still gives Remote Play time to
// get ready, until readyTimeout after the wake.
func TestWakeThenHome(t *testing.T) {
	f := newFixture(t, ps5.StateStandby, Config{})
	ctx := t.Context()
	if err := f.c.Wake(ctx, f.addr, alice); err != nil {
		t.Fatal(err)
	}
	f.open.fail = []error{fmt.Errorf("refused: %w", session.ErrRefused), fmt.Errorf("silent: %w", session.ErrNoAnswer)}
	if err := f.c.Home(ctx, f.addr, alice); err != nil || f.open.attempts() != 3 {
		t.Fatalf("Home after Wake: %v after %d attempts", err, f.open.attempts())
	}
	f.open.last(t).end(errors.New("gone"))
	f.c.mu.Lock()
	f.c.woken[f.addr] = time.Now().Add(-2 * readyTimeout)
	f.c.mu.Unlock()
	f.open.fail = []error{fmt.Errorf("refused: %w", session.ErrRefused)}
	if err := f.c.Home(ctx, f.addr, alice); !errors.Is(err, session.ErrRefused) || f.open.attempts() != 4 {
		t.Errorf("Home long after the wake: %v after %d attempts", err, f.open.attempts())
	}
}

// TestHomeWakeBounded: Home's wake has its own limit and a sentence that says what to turn on.
func TestHomeWakeBounded(t *testing.T) {
	old := wakeTimeout
	wakeTimeout = 300 * time.Millisecond
	t.Cleanup(func() { wakeTimeout = old })
	f := newFixture(t, ps5.StateStandby, Config{})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	// Another registration's credential does not wake it.
	msg := userMsg(t, f.c.Home(ctx, f.addr, aliceAgain))
	if !strings.Contains(msg, "did not wake up") || !strings.Contains(msg, "Enable Turning on PS5 from Network") {
		t.Errorf("Home: %q", msg)
	}
}

func TestRefusalsAreNotRetriedWithoutWake(t *testing.T) {
	f := newFixture(t, ps5.StateOn, Config{})
	refused := fmt.Errorf("refused: %w", session.ErrRefused)
	f.open.fail = []error{refused}
	if err := f.c.Home(t.Context(), f.addr, alice); !errors.Is(err, session.ErrRefused) || f.open.attempts() != 1 {
		t.Errorf("Home: %v after %d attempts", err, f.open.attempts())
	}
}

func TestBusyIsTriedOnceMore(t *testing.T) {
	f := newFixture(t, ps5.StateOn, Config{})
	busy := fmt.Errorf("in use: %w", session.ErrBusy)
	f.open.fail = []error{busy}
	if err := f.c.Home(t.Context(), f.addr, alice); err != nil || f.open.attempts() != 2 {
		t.Errorf("Home: %v after %d attempts", err, f.open.attempts())
	}
	f.open.last(t).end(errors.New("gone"))
	f.open.fail = []error{busy, busy}
	if err := f.c.Home(t.Context(), f.addr, alice); !errors.Is(err, session.ErrBusy) || f.open.attempts() != 4 {
		t.Errorf("Home: %v after %d attempts", err, f.open.attempts())
	}
}

func TestCommandsThatDoNotWake(t *testing.T) {
	f := newFixture(t, ps5.StateStandby, Config{})
	ctx := t.Context()
	for name, err := range map[string]error{
		"type":     f.c.Type(ctx, f.addr, alice, "Astro Bot", true),
		"keyboard": f.c.WaitKeyboard(ctx, f.addr, alice),
		"screenshot": func() error {
			_, err := f.c.Screenshot(ctx, f.addr, alice)
			return err
		}(),
	} {
		if msg := userMsg(t, err); !strings.Contains(msg, "rest mode") {
			t.Errorf("%s: %q", name, msg)
		}
	}
	if f.open.attempts() != 0 || len(f.ps5.Wakeups()) != 0 {
		t.Errorf("%d sessions, %d WAKEUPs", f.open.attempts(), len(f.ps5.Wakeups()))
	}
}

func TestConsoleOff(t *testing.T) {
	f := newFixture(t, ps5.StateOff, Config{})
	ctx := t.Context()
	if msg := userMsg(t, f.c.Home(ctx, f.addr, alice)); !strings.Contains(msg, "does not answer") {
		t.Errorf("Home: %q", msg)
	}
	if msg := userMsg(t, f.c.Standby(ctx, f.addr, alice)); !strings.Contains(msg, "does not answer") {
		t.Errorf("Standby: %q", msg)
	}
}

func TestType(t *testing.T) {
	f := newFixture(t, ps5.StateOn, Config{})
	ctx := t.Context()

	// No keyboard: a UserError, after the grace wait (which enables the keyboard messages).
	err := f.c.Type(ctx, f.addr, alice, "Astro Bot", true)
	if msg := userMsg(t, err); !strings.Contains(msg, "No on-screen keyboard") {
		t.Errorf("Type without a keyboard: %q", msg)
	}
	sess := f.open.last(t)
	if got := sess.Calls(); fmt.Sprint(got) != "[wait keyboard]" {
		t.Errorf("calls %q", got)
	}

	// A keyboard that opens during the grace wait is used.
	go func() {
		time.Sleep(10 * time.Millisecond)
		sess.setKeyboard(true)
	}()
	if err := f.c.Type(ctx, f.addr, alice, "Astro Bot", true); err != nil {
		t.Fatal(err)
	}
	// An open keyboard is typed into at once; without submit it stays open.
	sess.setKeyboard(true)
	if err := f.c.Type(ctx, f.addr, alice, "Astro", false); err != nil {
		t.Fatal(err)
	}
	want := []string{"wait keyboard", "wait keyboard", "set text Astro Bot", "submit", "set text Astro"}
	if got := sess.Calls(); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("calls %q, want %q", got, want)
	}

	// WaitKeyboard passes the caller's deadline on, which launch turns into its own sentence.
	sess.setKeyboard(false)
	short, cancel := context.WithTimeout(ctx, 30*time.Millisecond)
	defer cancel()
	if err := f.c.WaitKeyboard(short, f.addr, alice); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("WaitKeyboard: %v", err)
	}
}

func TestStandby(t *testing.T) {
	t.Run("running session", func(t *testing.T) {
		f := newFixture(t, ps5.StateOn, Config{})
		ctx := t.Context()
		if err := f.c.Home(ctx, f.addr, alice); err != nil {
			t.Fatal(err)
		}
		if err := f.c.Standby(ctx, f.addr, alice); err != nil {
			t.Fatal(err)
		}
		if got := f.open.last(t).Calls(); fmt.Sprint(got) != "[home standby]" || f.standbys != 0 {
			t.Errorf("calls %q, ctrl-only standbys %d", got, f.standbys)
		}
		// The next command opens a new session.
		if err := f.c.Home(ctx, f.addr, alice); err != nil {
			t.Fatal(err)
		}
		if f.open.count() != 2 {
			t.Errorf("%d sessions", f.open.count())
		}
	})

	t.Run("ctrl only", func(t *testing.T) {
		f := newFixture(t, ps5.StateOn, Config{})
		f.standbyErrs = []error{fmt.Errorf("in use: %w", session.ErrBusy)}
		if err := f.c.Standby(t.Context(), f.addr, alice); err != nil {
			t.Fatal(err)
		}
		if f.standbys != 2 || f.open.attempts() != 0 {
			t.Errorf("%d ctrl-only standbys, %d sessions", f.standbys, f.open.attempts())
		}
	})

	t.Run("already asleep", func(t *testing.T) {
		f := newFixture(t, ps5.StateStandby, Config{})
		if err := f.c.Standby(t.Context(), f.addr, alice); err != nil {
			t.Fatal(err)
		}
		if f.standbys != 0 || f.open.attempts() != 0 || len(f.ps5.Wakeups()) != 0 {
			t.Error("Standby touched a console in rest mode")
		}
	})
}

func TestScreenshot(t *testing.T) {
	f := newFixture(t, ps5.StateOn, Config{})
	img, err := f.c.Screenshot(t.Context(), f.addr, alice)
	if err != nil || string(img) != "jpeg of session 1" {
		t.Fatalf("Screenshot: %q %v", img, err)
	}
	f.c.capture = func(ctx context.Context, _ video.Source) ([]byte, error) {
		<-ctx.Done()
		return nil, &ps5.UserError{Msg: "no picture"}
	}
	begin := time.Now()
	if _, err := f.c.Screenshot(t.Context(), f.addr, alice); userMsg(t, err) != "no picture" {
		t.Errorf("Screenshot: %v", err)
	}
	if time.Since(begin) > 3*captureTimeout {
		t.Error("the capture was not bounded")
	}
}

func TestClose(t *testing.T) {
	f := newFixture(t, ps5.StateOn, Config{})
	if err := f.c.Home(t.Context(), f.addr, alice); err != nil {
		t.Fatal(err)
	}
	begin := time.Now()
	if err := f.c.Close(); err != nil {
		t.Fatal(err)
	}
	if time.Since(begin) < closeGrace/2 {
		t.Error("Close did not give the last command a moment")
	}
	if !f.open.last(t).wasClosed() {
		t.Error("Close left the session open")
	}
	if err := f.c.Home(t.Context(), f.addr, alice); !errors.Is(err, errClosed) {
		t.Errorf("Home after Close: %v", err)
	}
	if err := f.c.Close(); err != nil {
		t.Errorf("second Close: %v", err)
	}
}

func TestRegisterUsesTheConsoleClients(t *testing.T) {
	// The console is in rest mode: registration fails at its status check, which goes through the test DDP client.
	f := newFixture(t, ps5.StateStandby, Config{})
	f.c.reg.Timeout = 200 * time.Millisecond
	_, err := f.c.Register(t.Context(), f.addr, alice.AccountID, "12345678")
	if msg := userMsg(t, err); !strings.Contains(msg, "rest mode") {
		t.Errorf("Register: %q", msg)
	}
}

func TestLoggerAtCallTime(t *testing.T) {
	// A Console made before the default logger is set up logs to the one set up later, as the CLI's -v needs.
	f := newFixture(t, ps5.StateOn, Config{})
	f.c.cfg.Logger = nil
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(old) })
	if _, err := f.c.Status(t.Context(), f.addr); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), "ddp:") {
		t.Errorf("no DDP steps in the default log:\n%s", buf.String())
	}
}
