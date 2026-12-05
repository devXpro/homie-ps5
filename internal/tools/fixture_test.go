package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/devXpro/homie-ps5/internal/store"
	"github.com/devXpro/homie-ps5/ps5"
)

// Secrets that must never reach a result, an error or the structured content.
const (
	secretRegistKey = "regist-key-0123456789abcdef"
	secretNpsso     = "npsso-token-abcdefghijklmnopqrstuvwxyz0123456789"
	secretRefresh   = "refresh-token-secret"
)

// fakeConsole is a Console that records the calls it gets and plays a PS5.
type fakeConsole struct {
	mu    sync.Mutex
	calls []string
	hosts map[string]ps5.Host // what Status says, by address
	found []ps5.Host          // what Discover says
	errs  map[string]error    // a method name ("wake", "press", ...) -> the error it returns
	// Registration: the PIN it wants, and what it returns.
	wantPIN string
	creds   ps5.Credentials
	// The keyboard opens on WaitKeyboard; with noKeyboard WaitKeyboard waits until its context ends.
	keyboard   bool
	noKeyboard bool
	// wakeHangs makes Wake wait until its context ends; the console is never on.
	wakeHangs bool
	// afterPress runs after every Press, with the steps; it lets a test play "the game starts".
	afterPress func(*fakeConsole, []Step)
	shot       []byte
}

func (f *fakeConsole) record(call string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, call)
	name, _, _ := strings.Cut(call, " ")
	return f.errs[name]
}

func (f *fakeConsole) log() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls)
}

func (f *fakeConsole) setHost(addr string, mutate func(*ps5.Host)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	h := f.hosts[addr]
	mutate(&h)
	f.hosts[addr] = h
}

func (f *fakeConsole) Discover(context.Context) ([]ps5.Host, error) {
	if err := f.record("discover"); err != nil {
		return nil, err
	}
	return f.found, nil
}

func (f *fakeConsole) Status(_ context.Context, addr string) (ps5.Host, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, "status "+addr)
	if err := f.errs["status"]; err != nil {
		return ps5.Host{}, err
	}
	h, ok := f.hosts[addr]
	if !ok {
		return ps5.Host{Addr: addr, State: ps5.StateOff}, nil
	}
	return h, nil
}

func (f *fakeConsole) Register(_ context.Context, addr, accountID, pin string) (ps5.Credentials, error) {
	if err := f.record(fmt.Sprintf("register %s %s %s", addr, accountID, pin)); err != nil {
		return ps5.Credentials{}, err
	}
	if pin != f.wantPIN {
		return ps5.Credentials{}, &ps5.UserError{Msg: "The console did not accept the PIN. Get a new PIN and register again."}
	}
	return f.creds, nil
}

func (f *fakeConsole) Wake(ctx context.Context, addr string, _ ps5.Credentials) error {
	if err := f.record("wake"); err != nil {
		return err
	}
	if f.wakeHangs {
		<-ctx.Done()
		return ctx.Err()
	}
	f.setHost(addr, func(h *ps5.Host) { h.State = ps5.StateOn })
	return nil
}

func (f *fakeConsole) Standby(_ context.Context, addr string, _ ps5.Credentials) error {
	if err := f.record("standby"); err != nil {
		return err
	}
	f.setHost(addr, func(h *ps5.Host) { h.State = ps5.StateStandby })
	return nil
}

func (f *fakeConsole) Home(context.Context, string, ps5.Credentials) error { return f.record("home") }

func (f *fakeConsole) Press(_ context.Context, _ string, _ ps5.Credentials, steps []Step) error {
	if err := f.record("press " + stepsText(steps)); err != nil {
		return err
	}
	if f.afterPress != nil {
		f.afterPress(f, steps)
	}
	return nil
}

func (f *fakeConsole) Type(_ context.Context, _ string, _ ps5.Credentials, text string, submit bool) error {
	call := "type " + text
	if submit {
		call += " +submit"
	}
	if err := f.record(call); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.keyboard {
		return &ps5.UserError{Msg: "No on-screen keyboard is open on the console. Open a text field first."}
	}
	return nil
}

func (f *fakeConsole) WaitKeyboard(ctx context.Context, _ string, _ ps5.Credentials) error {
	if err := f.record("wait-keyboard"); err != nil {
		return err
	}
	if f.noKeyboard {
		<-ctx.Done()
		return ctx.Err()
	}
	f.mu.Lock()
	f.keyboard = true
	f.mu.Unlock()
	return nil
}

func (f *fakeConsole) Screenshot(context.Context, string, ps5.Credentials) ([]byte, error) {
	if err := f.record("screenshot"); err != nil {
		return nil, err
	}
	return f.shot, nil
}

func stepsText(steps []Step) string {
	parts := make([]string, len(steps))
	for i, s := range steps {
		parts[i] = string(s.Button)
		if s.Hold > 0 {
			parts[i] += fmt.Sprintf("(hold %v)", s.Hold)
		}
		if s.Wait > 0 {
			parts[i] += fmt.Sprintf("(wait %v)", s.Wait)
		}
	}
	return strings.Join(parts, ",")
}

// fakePSN is a PSN client that knows one npsso token.
type fakePSN struct {
	mu       sync.Mutex
	linkErr  error
	gamesErr error
	games    []store.Game
	// refreshed makes Games return a link with a new refresh token.
	refreshed bool
	tokens    []string // the npsso tokens it was given
}

func (p *fakePSN) Link(_ context.Context, npsso string) (store.PSN, error) {
	p.mu.Lock()
	p.tokens = append(p.tokens, npsso)
	p.mu.Unlock()
	if p.linkErr != nil {
		return store.PSN{}, p.linkErr
	}
	if npsso != secretNpsso {
		return store.PSN{}, &ps5.UserError{Msg: "PSN did not accept the token. Get a fresh npsso token."}
	}
	return store.PSN{AccountID: "AAECAwQFBgc=", RefreshToken: secretRefresh}, nil
}

func (p *fakePSN) Games(_ context.Context, link store.PSN) ([]store.Game, store.PSN, error) {
	if p.gamesErr != nil {
		return nil, link, p.gamesErr
	}
	if p.refreshed {
		link.RefreshToken += "-2"
	}
	return p.games, link, nil
}

type fixture struct {
	store   *store.Store
	console *fakeConsole
	psn     *fakePSN
	session *mcp.ClientSession
	// reply answers the tools' questions, as the hub's admin does; asked records them.
	reply func(*mcp.ElicitParams) *mcp.ElicitResult
	asked []*mcp.ElicitParams
}

// answers makes the fixture answer the questions with these values in turn, into the field of the question; "" closes
// the question instead.
func (f *fixture) answers(values ...string) {
	f.reply = func(p *mcp.ElicitParams) *mcp.ElicitResult {
		v := values[0]
		values = values[1:]
		if v == "" {
			return &mcp.ElicitResult{Action: "cancel"}
		}
		raw, _ := json.Marshal(p.RequestedSchema)
		var form struct {
			Required []string `json:"required"`
		}
		_ = json.Unmarshal(raw, &form)
		return &mcp.ElicitResult{Action: "accept", Content: map[string]any{form.Required[0]: v}}
	}
}

var (
	living = store.Console{
		ID: "ps5", Name: "Living room PS5", Addr: "192.0.2.10", HostID: "AABBCCDDEEFF",
		Credentials: ps5.Credentials{HostID: "AABBCCDDEEFF", RegistKey: secretRegistKey, RPKey: []byte("0123456789abcdef"), AccountID: "AAECAwQFBgc="},
	}
	bedroom = store.Console{
		ID: "ps5-2", Name: "Bedroom", Addr: "192.0.2.11", HostID: "112233445566",
		Credentials: ps5.Credentials{HostID: "112233445566", RegistKey: secretRegistKey, RPKey: []byte("fedcba9876543210")},
	}
)

func newFixture(t *testing.T, consoles ...store.Console) *fixture {
	t.Helper()
	f := &fixture{
		store: store.New(t.TempDir()),
		console: &fakeConsole{
			hosts: map[string]ps5.Host{}, errs: map[string]error{}, wantPIN: "12345678", shot: []byte{0xff, 0xd8, 0xff, 0xe0, 'J', 'F', 'I', 'F'},
			creds: ps5.Credentials{HostID: "0A0B0C0D0E0F", HostName: "PS5-123", RegistKey: secretRegistKey, RPKey: []byte("0123456789abcdef")},
		},
		psn: &fakePSN{},
	}
	for _, c := range consoles {
		if err := f.store.Add(c); err != nil {
			t.Fatal(err)
		}
		f.console.hosts[c.Addr] = ps5.Host{Addr: c.Addr, HostID: c.HostID, Name: c.Name, Type: "PS5", State: ps5.StateOn}
	}
	// Fast timings, so a launch that waits does not slow the tests.
	if _, err := f.store.SetMacro(store.Macro{
		HomeWaitMS: 1, KeyboardTimeoutMS: 100, ResultsWaitMS: 1, VerifyTimeoutMS: 200, PollIntervalMS: 10,
	}); err != nil {
		t.Fatal(err)
	}
	f.session = f.connect(t, Env{Store: f.store, Console: f.console, PSN: f.psn})
	return f
}

func (f *fixture) connect(t *testing.T, env Env) *mcp.ClientSession {
	t.Helper()
	ctx := t.Context()
	srvT, cliT := mcp.NewInMemoryTransports()
	ss, err := New(env, "1.2.3").Connect(ctx, srvT, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ss.Close() })
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, &mcp.ClientOptions{
		ElicitationHandler: func(_ context.Context, req *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
			f.asked = append(f.asked, req.Params)
			if f.reply == nil {
				return nil, errors.New("no one to ask")
			}
			return f.reply(req.Params), nil
		},
	}).Connect(ctx, cliT, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	return cs
}

type reply struct {
	isError bool
	text    string
	data    map[string]any
	raw     string // the whole result as JSON
	image   []byte
}

func (f *fixture) call(t *testing.T, name string, args map[string]any) reply {
	t.Helper()
	if args == nil {
		args = map[string]any{}
	}
	res, err := f.session.CallTool(t.Context(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	raw, _ := json.Marshal(res)
	for _, secret := range []string{secretRegistKey, secretNpsso, secretRefresh} {
		if strings.Contains(string(raw), secret) {
			t.Errorf("%s leaked a secret: %s", name, raw)
		}
	}
	r := reply{isError: res.IsError, raw: string(raw)}
	for _, c := range res.Content {
		switch c := c.(type) {
		case *mcp.TextContent:
			r.text += c.Text
		case *mcp.ImageContent:
			r.image = c.Data
			if c.MIMEType != "image/jpeg" {
				t.Errorf("%s: image type %q", name, c.MIMEType)
			}
		}
	}
	if res.StructuredContent != nil {
		b, _ := json.Marshal(res.StructuredContent)
		if err := json.Unmarshal(b, &r.data); err != nil {
			t.Fatalf("%s: structured content %s: %v", name, b, err)
		}
	}
	// The hub's REST façade passes on only the structured content, so it must carry the text too.
	if !r.isError && (r.text == "" || r.data["message"] != r.text) {
		t.Errorf("%s: structured message %q, want the text %q", name, r.data["message"], r.text)
	}
	return r
}
