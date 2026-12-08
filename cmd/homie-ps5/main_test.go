package main

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/devXpro/homie-ps5/internal/store"
	"github.com/devXpro/homie-ps5/internal/tools"
	"github.com/devXpro/homie-ps5/ps5"
)

// notImplemented is a Console that can do nothing; fakeConsole adds what the CLI tests use.
type notImplemented struct{}

var errNotImplemented = &ps5.UserError{Msg: "Talking to the console is not implemented yet in this build."}

func (notImplemented) Discover(context.Context) ([]ps5.Host, error) { return nil, errNotImplemented }
func (notImplemented) Status(context.Context, string) (ps5.Host, error) {
	return ps5.Host{}, errNotImplemented
}
func (notImplemented) Register(context.Context, string, string, string) (ps5.Credentials, error) {
	return ps5.Credentials{}, errNotImplemented
}
func (notImplemented) Wake(context.Context, string, ps5.Credentials) error { return errNotImplemented }
func (notImplemented) Standby(context.Context, string, ps5.Credentials) error {
	return errNotImplemented
}
func (notImplemented) Home(context.Context, string, ps5.Credentials) error { return errNotImplemented }
func (notImplemented) Press(context.Context, string, ps5.Credentials, []tools.Step) error {
	return errNotImplemented
}
func (notImplemented) Screenshot(context.Context, string, ps5.Credentials) ([]byte, error) {
	return nil, errNotImplemented
}

// fakeConsole is the stub console with the few methods the CLI tests use.
type fakeConsole struct {
	notImplemented
	pressed []tools.Step
}

func (fakeConsole) Status(_ context.Context, addr string) (ps5.Host, error) {
	return ps5.Host{Addr: addr, State: ps5.StateOn, RunningAppName: "Astro Bot"}, nil
}

func (fakeConsole) Register(_ context.Context, _, _, pin string) (ps5.Credentials, error) {
	if pin != "12345678" {
		return ps5.Credentials{}, &ps5.UserError{Msg: "Wrong PIN."}
	}
	return ps5.Credentials{HostID: "AABB", HostName: "PS5-1", RPKey: []byte("0123456789abcdef")}, nil
}

func (f *fakeConsole) Press(_ context.Context, _ string, _ ps5.Credentials, steps []tools.Step) error {
	f.pressed = steps
	return nil
}

func (fakeConsole) Screenshot(context.Context, string, ps5.Credentials) ([]byte, error) {
	return []byte{0xff, 0xd8, 0xff, 0xd9}, nil
}

// runCLI runs one command line against a fake console and a fresh data dir.
func runCLI(t *testing.T, con tools.Console, stdin string, args ...string) (out, errOut string, err error) {
	t.Helper()
	var o, e bytes.Buffer
	a := app{
		in: strings.NewReader(stdin), out: &o, err: &e,
		newEnv: func(st *store.Store) tools.Env { return tools.Env{Store: st, Console: con} },
	}
	err = a.run(t.Context(), args)
	return o.String(), e.String(), err
}

func TestRunArgs(t *testing.T) {
	out, _, err := runCLI(t, nil, "", "version")
	if err != nil || strings.TrimSpace(out) != version {
		t.Errorf("version: %q, %v", out, err)
	}
	if out, _, err = runCLI(t, nil, "", "help"); err != nil || !strings.Contains(out, "usage: homie-ps5") {
		t.Errorf("help: %q, %v", out, err)
	}
	dir := t.TempDir()
	for _, args := range [][]string{{"nope"}, {"serve", "extra"}, {"press"}, {"search"}, {"netflix"}, {"type", "x"}, {"launch", "x"}, {"register"}, {"status", "--bogus"}} {
		if _, _, err := runCLI(t, fakeConsoleOf(), "", append(args, "--data-dir", dir)...); err == nil {
			t.Errorf("run(%q) returned no error", args)
		}
	}
}

func fakeConsoleOf() *fakeConsole { return &fakeConsole{} }

func TestCLIRegisterAndControl(t *testing.T) {
	dir := t.TempDir()
	con := fakeConsoleOf()
	common := []string{"--data-dir", dir}

	// register reads the PIN from stdin and asks for it on stderr.
	out, errOut, err := runCLI(t, con, "1234 5678\n", append([]string{"register", "--host", "192.0.2.10", "--account-id", "AAECAwQFBgc="}, common...)...)
	if err != nil || !strings.Contains(out, "Registered PS5-1 (id ps5) at 192.0.2.10.") {
		t.Fatalf("register: %q %q %v", out, errOut, err)
	}
	if !strings.Contains(errOut, "8-digit PIN") {
		t.Errorf("the PIN question must be shown on stderr: %q", errOut)
	}
	if _, err := store.New(dir).Get("ps5"); err != nil {
		t.Errorf("the console was not stored: %v", err)
	}
	if _, _, err := runCLI(t, con, "", append([]string{"register", "--host", "192.0.2.11", "--account-id", "x"}, common...)...); err == nil {
		t.Error("a registration without a PIN succeeded")
	}

	out, _, err = runCLI(t, con, "", append([]string{"status"}, common...)...)
	if err != nil || strings.TrimSpace(out) != "PS5-1 is on, running Astro Bot." {
		t.Errorf("status: %q %v", out, err)
	}

	// Flags may follow the arguments.
	out, _, err = runCLI(t, con, "", append([]string{"press", "down", "down", "cross", "--repeat", "2"}, common...)...)
	if err != nil || !strings.Contains(out, "Pressed down, down, cross, 2 times") || len(con.pressed) != 6 {
		t.Errorf("press: %q %v, %d steps", out, err, len(con.pressed))
	}

	shot := filepath.Join(t.TempDir(), "shot.jpg")
	out, _, err = runCLI(t, con, "", append([]string{"press", "down", "--screenshot", "-o", shot}, common...)...)
	if err != nil || !strings.Contains(out, "Saved "+shot) || !strings.Contains(out, "Pressed down") {
		t.Errorf("press --screenshot: %q %v", out, err)
	}
	out, _, err = runCLI(t, con, "", append([]string{"screenshot", "-o", shot}, common...)...)
	if err != nil || !strings.Contains(out, "Saved "+shot+" (4 bytes)") {
		t.Errorf("screenshot: %q %v", out, err)
	}
	if b, _ := os.ReadFile(shot); len(b) != 4 { //nolint:gosec // a path from t.TempDir
		t.Errorf("screenshot file has %d bytes", len(b))
	}

	// A console that cannot do it says why.
	_, _, err = runCLI(t, con, "", append([]string{"home"}, common...)...)
	if err == nil || !strings.Contains(err.Error(), "not implemented yet") {
		t.Errorf("home on the stub: %v", err)
	}
}

// fakePSN links any token to a made-up account and keeps the tokens it got.
type fakePSN struct{ tokens []string }

func (p *fakePSN) Link(_ context.Context, npsso string) (store.PSN, error) {
	p.tokens = append(p.tokens, npsso)
	return store.PSN{AccountID: "AAECAwQFBgc=", RefreshToken: "made-up-refresh-token"}, nil
}

func (p *fakePSN) Games(_ context.Context, link store.PSN) ([]store.Game, store.PSN, error) {
	return nil, link, nil
}

func TestCLIPSNLink(t *testing.T) {
	const npsso = "made-up-npsso-abcdefghijklmnopqrstuvwxyz0123456789"
	psn := &fakePSN{}
	var o, e bytes.Buffer
	a := app{
		in: strings.NewReader(npsso + "\n"), out: &o, err: &e,
		newEnv: func(st *store.Store) tools.Env { return tools.Env{Store: st, Console: fakeConsoleOf(), PSN: psn} },
	}
	if err := a.run(t.Context(), []string{"psn-link", "--data-dir", t.TempDir()}); err != nil {
		t.Fatalf("psn-link: %v (stderr %q)", err, e.String())
	}
	// The question goes to stderr, the account ID to stdout, the token nowhere.
	if !strings.Contains(o.String(), "AAECAwQFBgc=") || !strings.Contains(e.String(), "npsso") {
		t.Errorf("stdout %q, stderr %q", o.String(), e.String())
	}
	if len(psn.tokens) != 1 || psn.tokens[0] != npsso || strings.Contains(o.String()+e.String(), npsso) {
		t.Errorf("tokens %q; stdout %q, stderr %q", psn.tokens, o.String(), e.String())
	}
}

func TestParseFlags(t *testing.T) {
	o, rest, err := parseFlags("search", []string{"Astro", "--tab", "apps", "Bot", "-v", "--ps5", "den", "--screenshot"})
	if err != nil || o.tab != "apps" || !o.shot || !o.verbose || o.ps5 != "den" || strings.Join(rest, " ") != "Astro Bot" {
		t.Errorf("parseFlags = %+v %q %v", o, rest, err)
	}
}

// TestServeOverStdio builds the binary and talks to it the way the hub does: over stdio, in a fresh data dir.
func TestServeOverStdio(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "homie-ps5")
	build := exec.Command("go", "build", "-o", bin, ".") //nolint:gosec // test-built binary in a temp dir
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	data := t.TempDir()
	cmd := exec.Command(bin, "serve") //nolint:gosec // the binary built above
	cmd.Env = append(os.Environ(), "HOMIE_DATA_DIR="+data, "HOMIE_LOG_LEVEL=error")
	cmd.Stderr = os.Stderr

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "hub", Version: "0"}, nil).
		Connect(ctx, &mcp.CommandTransport{Command: cmd}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	if name := cs.InitializeResult().ServerInfo.Name; name != "homie-ps5" {
		t.Errorf("serverInfo.name = %q", name)
	}
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "ps5_list", Arguments: map[string]any{}})
	if err != nil {
		t.Fatal(err)
	}
	if res.IsError {
		t.Errorf("ps5_list failed: %+v", res.Content)
	}
}
