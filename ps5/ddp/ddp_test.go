package ddp_test

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/devXpro/homie-ps5/ps5"
	"github.com/devXpro/homie-ps5/ps5/ddp"
	"github.com/devXpro/homie-ps5/ps5/ddp/ddptest"
)

// registKey is the PS5-RegistKey of a made-up registration: hex of the ASCII key "2ebf539d".
const (
	registKey  = "3265626635333964"
	credential = 0x2ebf539d
)

var livingRoom = ps5.Host{
	HostID:            "0123456789AB",
	Name:              "Living room PS5",
	Type:              "PS5",
	State:             ps5.StateOn,
	SystemVersion:     "09400004",
	RequestPort:       997,
	RunningAppTitleID: "PPSA01325",
	RunningAppName:    "Astro Bot: Rescue Mission",
}

func TestSearchMessage(t *testing.T) {
	// chiaki-ng: snprintf("SRCH * HTTP/1.1\ndevice-discovery-protocol-version:%s\n", "00030010") sent with its NUL.
	want := "SRCH * HTTP/1.1\ndevice-discovery-protocol-version:00030010\n\x00"
	if got := string(ddp.SearchMessage()); got != want {
		t.Errorf("SearchMessage() = %q, want %q", got, want)
	}
}

func TestWakeMessage(t *testing.T) {
	// chiaki-ng chiaki_discovery_packet_fmt, CHIAKI_DISCOVERY_CMD_WAKEUP, with its NUL.
	want := "WAKEUP * HTTP/1.1\n" +
		"client-type:vr\n" +
		"auth-type:R\n" +
		"model:w\n" +
		"app-type:r\n" +
		"user-credential:784290717\n" +
		"device-discovery-protocol-version:00030010\n" +
		"\x00"
	if got := string(ddp.WakeMessage(credential)); got != want {
		t.Errorf("WakeMessage() = %q, want %q", got, want)
	}
}

func TestUserCredential(t *testing.T) {
	for _, tc := range []struct {
		key  string
		want uint64
	}{
		{registKey, credential},
		{strings.ToUpper(registKey), credential},
		{registKey + "0000000000000000", credential}, // zero padding, as chiaki-ng stores rp_regist_key
		{" " + registKey + "\n", credential},
		{"3132", 0x12},
		{"6666666666666666", 0xffffffff},
	} {
		got, err := ddp.UserCredential(tc.key)
		if err != nil || got != tc.want {
			t.Errorf("UserCredential(%q) = %d, %v; want %d", tc.key, got, err, tc.want)
		}
	}
	for _, key := range []string{
		"",
		"zz",                                 // not hex
		"326",                                // odd length
		"00000000",                           // nothing before the first zero
		"313233343536373839",                 // 9 digits, chiaki-ng allows 8
		"7a7a7a7a",                           // "zzzz" is not a hex number
		"3132333435363738393031323334353637", // more than 16 bytes
	} {
		_, err := ddp.UserCredential(key)
		if err == nil {
			t.Errorf("UserCredential(%q) succeeded", key)
			continue
		}
		if key != "" && strings.Contains(err.Error(), key) {
			t.Errorf("UserCredential error %q leaks the key", err)
		}
	}
}

func TestParseAnswer(t *testing.T) {
	on := "HTTP/1.1 200 Ok\n" +
		"host-id:0123456789AB\n" +
		"host-type:PS5\n" +
		"host-name:Living room PS5\n" +
		"host-request-port:997\n" +
		"device-discovery-protocol-version:00030010\n" +
		"system-version:09400004\n" +
		"running-app-titleid:PPSA01325\n" +
		"running-app-name:Astro Bot: Rescue Mission\n"
	want := livingRoom
	for name, packet := range map[string]string{
		"plain":        on,
		"nul":          on + "\x00garbage after the terminator",
		"crlf":         strings.ReplaceAll(on, "\n", "\r\n"),
		"space":        strings.ReplaceAll(on, ":", ": ") + "unknown-key:x\n",
		"upper keys":   strings.Replace(on, "host-name", "Host-Name", 1),
		"no last nl":   strings.TrimSuffix(on, "\n"),
		"extra fields": on + "nonsense line without colon\nhost-model:whatever\n",
	} {
		got, err := ddp.ParseAnswer([]byte(packet))
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if name == "space" {
			// One space after the colon is skipped, like chiaki-ng; the app name had ": " inside and keeps it.
			want := livingRoom
			want.RunningAppName = "Astro Bot:  Rescue Mission"
			if got != want {
				t.Errorf("%s:\n got %+v\nwant %+v", name, got, want)
			}
			continue
		}
		if got != want {
			t.Errorf("%s:\n got %+v\nwant %+v", name, got, want)
		}
	}

	standby, err := ddp.ParseAnswer([]byte("HTTP/1.1 620 Server Standby\nhost-id:0123456789AB\nhost-type:PS5\n" +
		"host-name:Living room PS5\nhost-request-port:not-a-number\n"))
	if err != nil {
		t.Fatal(err)
	}
	if standby.State != ps5.StateStandby || standby.Name != "Living room PS5" || standby.RequestPort != 0 ||
		standby.RunningAppTitleID != "" {
		t.Errorf("standby answer: %+v", standby)
	}

	// Another code is kept, as chiaki-ng keeps it, in a state of its own.
	if h, err := ddp.ParseAnswer([]byte("HTTP/1.1 404 Not Found\nhost-id:1\n")); err != nil ||
		h.State != ps5.StateUnknown || h.HostID != "1" {
		t.Errorf("ParseAnswer(404) = %+v, %v; want state unknown", h, err)
	}

	for _, bad := range []string{
		"",
		string(ddp.SearchMessage()),
		string(ddp.WakeMessage(1)),
		"HTTP/1.0 200 Ok\nhost-id:1\n",
		"HTTP/1.1 abc\n",
		"\x00HTTP/1.1 200 Ok\n",
	} {
		if h, err := ddp.ParseAnswer([]byte(bad)); err == nil {
			t.Errorf("ParseAnswer(%q) = %+v, want an error", bad, h)
		}
	}
}

func newConsole(t *testing.T, h ps5.Host) *ddptest.Console {
	t.Helper()
	c, err := ddptest.New(h, credential)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func client(port int) *ddp.Client {
	return &ddp.Client{
		Port:       port,
		LocalAddr:  netip.MustParseAddr("127.0.0.1"),
		LocalPorts: []int{0},
		Broadcast:  []netip.Addr{netip.MustParseAddr("127.0.0.1")},
		Timeout:    400 * time.Millisecond,
		Interval:   50 * time.Millisecond,
	}
}

func TestDiscover(t *testing.T) {
	console := newConsole(t, livingRoom)
	c := client(console.Port())
	c.Broadcast = append(c.Broadcast, netip.MustParseAddr("127.0.0.1")) // a duplicate target: one host anyway
	hosts, err := c.Discover(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := livingRoom
	want.Addr = "127.0.0.1"
	if len(hosts) != 1 || hosts[0] != want {
		t.Fatalf("Discover() = %+v, want [%+v]", hosts, want)
	}
	searches := console.Searches()
	if len(searches) < 2 {
		t.Fatalf("the search was sent %d times in 400 ms at a 50 ms interval", len(searches))
	}
	for _, s := range searches {
		if string(s) != string(ddp.SearchMessage()) {
			t.Fatalf("the console got %q", s)
		}
	}
}

func TestDiscoverNothing(t *testing.T) {
	c := client(freeUDPPort(t))
	start := time.Now()
	hosts, err := c.Discover(context.Background())
	if err != nil || len(hosts) != 0 {
		t.Fatalf("Discover() = %+v, %v; want nothing", hosts, err)
	}
	if d := time.Since(start); d < 350*time.Millisecond || d > 2*time.Second {
		t.Errorf("Discover took %v with a 400 ms timeout", d)
	}
}

func TestDiscoverCanceled(t *testing.T) {
	c := client(freeUDPPort(t))
	c.Timeout = time.Minute
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := c.Discover(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Discover() error = %v, want the context's", err)
	}
	if d := time.Since(start); d > time.Second {
		t.Errorf("Discover returned %v after the context ended", d)
	}
}

// cancelAt is a log handler that cancels a context when a message is logged, to end it at an exact point.
type cancelAt struct {
	msg    string
	cancel context.CancelFunc
}

func (h cancelAt) Enabled(context.Context, slog.Level) bool { return true }
func (h cancelAt) WithAttrs([]slog.Attr) slog.Handler       { return h }
func (h cancelAt) WithGroup(string) slog.Handler            { return h }

func (h cancelAt) Handle(_ context.Context, r slog.Record) error {
	if r.Message == h.msg {
		h.cancel()
		time.Sleep(50 * time.Millisecond) // the AfterFunc of the context runs now, before the read deadline is set
	}
	return nil
}

// TestDiscoverCanceledBeforeRead ends ctx after the send and before the read deadline is set: Discover still returns
// at once, not an Interval later.
func TestDiscoverCanceledBeforeRead(t *testing.T) {
	c := client(freeUDPPort(t))
	c.Timeout, c.Interval = time.Minute, 3*time.Second
	// A target the IPv4 socket cannot send to: the failure is logged between the send and the read.
	c.Broadcast = append(c.Broadcast, netip.MustParseAddr("::1"))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c.Log = slog.New(cancelAt{msg: "ddp: search not sent", cancel: cancel})
	start := time.Now()
	if _, err := c.Discover(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("Discover() error = %v, want context.Canceled", err)
	}
	if d := time.Since(start); d > time.Second {
		t.Errorf("Discover returned %v after the cancel", d)
	}
}

func TestStatus(t *testing.T) {
	console := newConsole(t, livingRoom)
	c := client(console.Port())
	ctx := context.Background()

	got, err := c.Status(ctx, console.Addr())
	want := livingRoom
	want.Addr = "127.0.0.1"
	if err != nil || got != want {
		t.Fatalf("Status() = %+v, %v; want %+v", got, err, want)
	}

	console.SetState(ps5.StateStandby)
	if got, err := c.Status(ctx, " 127.0.0.1 "); err != nil || got.State != ps5.StateStandby || got.Name != livingRoom.Name {
		t.Fatalf("Status() in rest mode = %+v, %v", got, err)
	}

	console.SetState(ps5.StateOff)
	got, err = c.Status(ctx, console.Addr())
	if err != nil || got != (ps5.Host{Addr: "127.0.0.1", State: ps5.StateOff}) {
		t.Fatalf("Status() of a silent console = %+v, %v", got, err)
	}
}

func TestStatusByName(t *testing.T) {
	console := newConsole(t, livingRoom)
	got, err := client(console.Port()).Status(context.Background(), "localhost")
	if err != nil {
		t.Fatal(err)
	}
	if got.Addr != "127.0.0.1" || got.State != ps5.StateOn {
		t.Errorf("Status(localhost) = %+v", got)
	}
}

func TestBadAddress(t *testing.T) {
	c := client(freeUDPPort(t))
	ctx := context.Background()
	// None of these reaches the resolver: the tests stay off the network.
	for _, addr := range []string{"", "  ", "::1", "192.0.2.10:9302", "192.0.2.300", "not a host name"} {
		_, err := c.Status(ctx, addr)
		var ue *ps5.UserError
		if !errors.As(err, &ue) {
			t.Errorf("Status(%q) error = %v, want a *ps5.UserError", addr, err)
		}
		if err := c.Wake(ctx, addr, registKey); !errors.As(err, &ue) {
			t.Errorf("Wake(%q) error = %v, want a *ps5.UserError", addr, err)
		}
		if _, err := c.WaitOn(ctx, addr); !errors.As(err, &ue) {
			t.Errorf("WaitOn(%q) error = %v, want a *ps5.UserError", addr, err)
		}
	}
}

func TestWakeAndWaitOn(t *testing.T) {
	standby := livingRoom
	standby.State = ps5.StateStandby
	standby.RunningAppTitleID, standby.RunningAppName = "", ""
	console := newConsole(t, standby)
	console.SetWakeDelay(300 * time.Millisecond)
	c := client(console.Port())
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if err := c.Wake(ctx, console.Addr(), registKey); err != nil {
		t.Fatal(err)
	}
	host, err := c.WaitOn(ctx, console.Addr())
	if err != nil || host.State != ps5.StateOn || host.Addr != "127.0.0.1" || host.HostID != livingRoom.HostID {
		t.Fatalf("WaitOn() = %+v, %v", host, err)
	}
	wakeups := console.Wakeups()
	if len(wakeups) != 1 || string(wakeups[0]) != string(ddp.WakeMessage(credential)) {
		t.Fatalf("the console got wakeups %q", wakeups)
	}
}

func TestWakeWrongKey(t *testing.T) {
	standby := livingRoom
	standby.State = ps5.StateStandby
	console := newConsole(t, standby)
	c := client(console.Port())
	if err := c.Wake(context.Background(), console.Addr(), "3131313131313131"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
	defer cancel()
	host, err := c.WaitOn(ctx, console.Addr())
	if !errors.Is(err, context.DeadlineExceeded) || host.State != ps5.StateStandby {
		t.Fatalf("WaitOn() = %+v, %v; want rest mode and the context's error", host, err)
	}
}

func TestWakeBadKey(t *testing.T) {
	c := client(freeUDPPort(t))
	if err := c.Wake(context.Background(), "127.0.0.1", "not hex"); err == nil {
		t.Fatal("Wake accepted a key that is not hex")
	}
}

func TestWaitOnCanceled(t *testing.T) {
	c := client(freeUDPPort(t))
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(150*time.Millisecond, cancel)
	start := time.Now()
	host, err := c.WaitOn(ctx, "127.0.0.1")
	if !errors.Is(err, context.Canceled) || host.State != ps5.StateOff {
		t.Fatalf("WaitOn() = %+v, %v; want off and context.Canceled", host, err)
	}
	if d := time.Since(start); d > time.Second {
		t.Errorf("WaitOn returned %v after the cancel", d)
	}
}

// freeUDPPort returns a 127.0.0.1 UDP port nothing listens on, so searches sent there get no answer.
func freeUDPPort(t *testing.T) int {
	t.Helper()
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	port := conn.LocalAddr().(*net.UDPAddr).Port
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	return port
}
