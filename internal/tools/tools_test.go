package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/devXpro/homie/pluginkit"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/devXpro/homie-ps5/internal/store"
	"github.com/devXpro/homie-ps5/ps5"
)

func TestToolList(t *testing.T) {
	f := newFixture(t)
	init := f.session.InitializeResult()
	if s := init.ServerInfo; s.Name != "homie-ps5" || s.Title != "PlayStation 5" || s.Version != "1.2.3" {
		t.Errorf("serverInfo = %+v", s)
	}
	if init.Instructions == "" {
		t.Error("no instructions")
	}
	res, err := f.session.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	type want struct {
		admin       bool
		inventory   bool
		timeout     float64 // 0 = hub default
		readOnly    bool
		destructive bool // DestructiveHint set to true
	}
	wants := map[string]want{
		"ps5_list":       {inventory: true, readOnly: true},
		"ps5_status":     {readOnly: true},
		"ps5_wake":       {timeout: 90},
		"ps5_standby":    {},
		"ps5_home":       {timeout: 90},
		"ps5_press":      {timeout: 60, destructive: true},
		"ps5_type":       {},
		"ps5_launch":     {timeout: 120},
		"ps5_apps":       {readOnly: true},
		"ps5_screenshot": {timeout: 60, readOnly: true},
		"ps5_discover":   {admin: true, timeout: 30, readOnly: true},
		"ps5_register":   {admin: true, timeout: 180},
		"ps5_rename":     {admin: true},
		"ps5_remove":     {admin: true, destructive: true},
		"ps5_psn_link":   {admin: true, timeout: 180},
		"ps5_macro_set":  {admin: true},
	}
	var assistant, admin int
	for _, tool := range res.Tools {
		w, ok := wants[tool.Name]
		if !ok {
			t.Errorf("unexpected tool %s", tool.Name)
			continue
		}
		delete(wants, tool.Name)
		if err := pluginkit.CheckToolName("ps5", tool.Name); err != nil {
			t.Error(err)
		}
		if tool.Description == "" || tool.Title == "" {
			t.Errorf("%s: no title or description", tool.Name)
		}
		if aud, _ := tool.Meta[pluginkit.MetaAudience].(string); (aud == "admin") != w.admin {
			t.Errorf("%s: audience %q, want admin=%v", tool.Name, aud, w.admin)
		}
		if w.admin {
			admin++
		} else {
			assistant++
		}
		if role, _ := tool.Meta[pluginkit.MetaRole].(string); (role == "inventory") != w.inventory {
			t.Errorf("%s: role %q, want inventory=%v", tool.Name, role, w.inventory)
		}
		if got, _ := tool.Meta[pluginkit.MetaTimeout].(float64); got != w.timeout {
			t.Errorf("%s: timeout %v, want %v", tool.Name, got, w.timeout)
		}
		a := tool.Annotations
		if a == nil || a.ReadOnlyHint != w.readOnly {
			t.Errorf("%s: annotations %+v, want readOnly=%v", tool.Name, a, w.readOnly)
		} else if destructive := a.DestructiveHint != nil && *a.DestructiveHint; destructive != w.destructive {
			t.Errorf("%s: destructive %v, want %v", tool.Name, destructive, w.destructive)
		}
		checkRussian(t, tool)
	}
	if len(wants) != 0 {
		t.Errorf("missing tools: %v", wants)
	}
	if assistant != 10 || admin != 6 {
		t.Errorf("%d assistant and %d admin tools, want 10 and 6", assistant, admin)
	}
}

// checkRussian checks that a tool has a Russian title, description and a label for every input property, and that
// only the ps5 argument is marked as an inventory device.
func checkRussian(t *testing.T, tool *mcp.Tool) {
	t.Helper()
	i18n, _ := tool.Meta[pluginkit.MetaI18n].(map[string]any)
	ru, _ := i18n["ru"].(map[string]any)
	title, _ := ru["title"].(string)
	desc, _ := ru["description"].(string)
	if !cyrillic(title) || !cyrillic(desc) {
		t.Errorf("%s: Russian texts %v", tool.Name, ru)
	}
	labels, _ := ru["properties"].(map[string]any)
	schema, _ := tool.InputSchema.(map[string]any)
	props, _ := schema["properties"].(map[string]any)
	for name, p := range props {
		if label, _ := labels[name].(string); !cyrillic(label) {
			t.Errorf("%s: no Russian label for %q (labels %v)", tool.Name, name, labels)
		}
		ref, _ := p.(map[string]any)[pluginkit.SchemaRef].(string)
		if (name == "ps5") != (ref == pluginkit.RefInventory) {
			t.Errorf("%s: property %q has %s %q", tool.Name, name, pluginkit.SchemaRef, ref)
		}
	}
	for name := range labels {
		if _, ok := props[name]; !ok {
			t.Errorf("%s: label for unknown property %q", tool.Name, name)
		}
	}
}

func cyrillic(s string) bool {
	return strings.ContainsFunc(s, func(r rune) bool { return r >= 'А' && r <= 'я' })
}

// TestFullRound walks the whole life of a console: register with the PIN the admin types, list, wake from rest mode,
// launch a game through the macro, take a screenshot, and rest mode again.
func TestFullRound(t *testing.T) {
	f := newFixture(t)
	c := f.console
	c.hosts["192.0.2.10"] = ps5.Host{Addr: "192.0.2.10", HostID: "0A0B0C0D0E0F", Name: "PS5-123", State: ps5.StateOn}
	f.answers("1234 5678") // the PIN as people type it, with a space

	r := f.call(t, "ps5_register", map[string]any{"host": "192.0.2.10", "account_id": "AAECAwQFBgc=", "name": "Living room PS5"})
	if r.isError || r.text != "Registered Living room PS5 (id ps5) at 192.0.2.10." {
		t.Fatalf("register = %v %s", r.isError, r.raw)
	}
	if want := `{"message":"Registered Living room PS5 (id ps5) at 192.0.2.10.","ps5":{"addr":"192.0.2.10","id":"ps5","name":"Living room PS5"}}`; r.raw == "" ||
		!strings.Contains(r.raw, `"structuredContent":`+want) {
		t.Errorf("register result %s, want structured %s", r.raw, want)
	}
	if len(f.asked) != 1 || !strings.Contains(f.asked[0].Message, "8-digit PIN") || !strings.Contains(f.asked[0].Message, "192.0.2.10") {
		t.Fatalf("questions %+v", f.asked)
	}
	if !slices.Contains(c.log(), "register 192.0.2.10 AAECAwQFBgc= 12345678") {
		t.Errorf("calls %v: the PIN must reach the console as 8 digits", c.log())
	}
	stored, err := f.store.Get("ps5")
	if err != nil || stored.Name != "Living room PS5" || stored.HostID != "0A0B0C0D0E0F" || stored.Credentials.RegistKey != secretRegistKey {
		t.Fatalf("stored %+v, %v", stored, err)
	}

	r = f.call(t, "ps5_list", nil)
	if r.isError || !strings.Contains(r.raw, `"state":"on"`) {
		t.Fatalf("list = %v %s", r.isError, r.raw)
	}

	// Rest mode: wake it.
	c.setHost("192.0.2.10", func(h *ps5.Host) { h.State = ps5.StateStandby })
	if r = f.call(t, "ps5_status", nil); r.text != "Living room PS5 is in rest mode." || r.data["state"] != "standby" {
		t.Errorf("status = %q %v", r.text, r.data)
	}
	if r = f.call(t, "ps5_wake", nil); r.isError || r.text != "Living room PS5 is on." {
		t.Fatalf("wake = %v %q", r.isError, r.text)
	}
	if r = f.call(t, "ps5_wake", nil); r.text != "Living room PS5 is already on." {
		t.Errorf("second wake = %q", r.text)
	}

	// Launch: the result path starts the game.
	c.afterPress = func(c *fakeConsole, steps []Step) {
		if steps[len(steps)-1].Button == ps5.ButtonCross && len(steps) == 1 { // the default result path
			c.setHost("192.0.2.10", func(h *ps5.Host) { h.RunningAppTitleID, h.RunningAppName = "PPSA01234_00", "ASTRO BOT" })
		}
	}
	before := len(c.log())
	r = f.call(t, "ps5_launch", map[string]any{"name": "astro bot"})
	if r.isError || r.text != "Launched ASTRO BOT on Living room PS5." {
		t.Fatalf("launch = %v %q", r.isError, r.text)
	}
	got := slices.DeleteFunc(c.log()[before:], func(s string) bool { return strings.HasPrefix(s, "status ") })
	want := []string{
		"home", "press triangle(wait 500ms),cross", "wait-keyboard", "type astro bot +submit", "press cross",
	}
	if !slices.Equal(got, want) {
		t.Errorf("launch calls\n%v\nwant\n%v", got, want)
	}
	app, _ := f.store.Get("ps5")
	if len(app.Apps) != 1 || app.Apps[0].Name != "ASTRO BOT" || app.Apps[0].TitleID != "PPSA01234_00" || app.Apps[0].LastLaunched.IsZero() {
		t.Errorf("remembered apps %+v", app.Apps)
	}

	r = f.call(t, "ps5_screenshot", nil)
	if r.isError || !strings.HasPrefix(r.text, "Screenshot of Living room PS5") || string(r.image) != string(c.shot) {
		t.Errorf("screenshot = %v %q, image %d bytes", r.isError, r.text, len(r.image))
	}

	if r = f.call(t, "ps5_standby", nil); r.isError || r.text != "Living room PS5 is going to rest mode." {
		t.Errorf("standby = %v %q", r.isError, r.text)
	}
	if r = f.call(t, "ps5_status", nil); r.text != "Living room PS5 is in rest mode." {
		t.Errorf("status after standby = %q", r.text)
	}
}

func TestLaunchFailures(t *testing.T) {
	startsGame := func(app string) func(*fakeConsole, []Step) {
		return func(c *fakeConsole, steps []Step) {
			if len(steps) == 1 {
				c.setHost("192.0.2.10", func(h *ps5.Host) { h.RunningAppName = app })
			}
		}
	}
	t.Run("another app is running", func(t *testing.T) {
		f := newFixture(t, living)
		f.console.afterPress = startsGame("Netflix")
		r := f.call(t, "ps5_launch", map[string]any{"name": "Astro Bot"})
		if !r.isError || !strings.Contains(r.text, "is running Netflix, not \"Astro Bot\"") || !strings.Contains(r.text, "ps5_macro_set") {
			t.Errorf("launch = %v %q", r.isError, r.text)
		}
		if got, _ := f.store.Get("ps5"); len(got.Apps) != 1 || got.Apps[0].Name != "Netflix" || !got.Apps[0].LastLaunched.IsZero() {
			t.Errorf("a mismatch must remember what runs, not a launch: %+v", got.Apps)
		}
	})
	t.Run("nothing is running", func(t *testing.T) {
		f := newFixture(t, living)
		r := f.call(t, "ps5_launch", map[string]any{"name": "Astro Bot"})
		if !r.isError || !strings.Contains(r.text, "does not report any app running") {
			t.Errorf("launch = %v %q", r.isError, r.text)
		}
	})
	t.Run("the keyboard does not open", func(t *testing.T) {
		f := newFixture(t, living)
		f.console.noKeyboard = true
		r := f.call(t, "ps5_launch", map[string]any{"name": "Astro Bot"})
		if !r.isError || !strings.Contains(r.text, "keyboard did not open") {
			t.Errorf("launch = %v %q", r.isError, r.text)
		}
		for _, call := range f.console.log() {
			if strings.HasPrefix(call, "type ") {
				t.Errorf("typed without a keyboard: %v", f.console.log())
			}
		}
	})
	t.Run("already running", func(t *testing.T) {
		f := newFixture(t, living)
		f.console.setHost("192.0.2.10", func(h *ps5.Host) { h.RunningAppName = "Astro Bot™" })
		r := f.call(t, "ps5_launch", map[string]any{"name": "astro bot"})
		if r.isError || r.text != "Astro Bot™ is already running on Living room PS5." {
			t.Errorf("launch = %v %q", r.isError, r.text)
		}
		if calls := f.console.log(); slices.Contains(calls, "home") {
			t.Errorf("went home for a game that runs: %v", calls)
		}
	})
	t.Run("wakes a console in rest mode first", func(t *testing.T) {
		f := newFixture(t, living)
		f.console.setHost("192.0.2.10", func(h *ps5.Host) { h.State = ps5.StateStandby })
		f.console.afterPress = startsGame("Astro Bot")
		if r := f.call(t, "ps5_launch", map[string]any{"name": "Astro Bot"}); r.isError {
			t.Fatalf("launch = %q", r.text)
		}
		calls := f.console.log()
		if i, j := slices.Index(calls, "wake"), slices.Index(calls, "home"); i < 0 || j < i {
			t.Errorf("calls %v: wake must come before home", calls)
		}
	})
	t.Run("a step fails", func(t *testing.T) {
		f := newFixture(t, living)
		f.console.errs["home"] = &ps5.UserError{Msg: "Someone else is streaming from the console."}
		if r := f.call(t, "ps5_launch", map[string]any{"name": "X"}); !r.isError || r.text != "Someone else is streaming from the console." {
			t.Errorf("launch = %v %q", r.isError, r.text)
		}
	})
	t.Run("the name is missing", func(t *testing.T) {
		f := newFixture(t, living)
		if r := f.call(t, "ps5_launch", map[string]any{"name": "  "}); !r.isError {
			t.Errorf("launch with a blank name = %q", r.text)
		}
	})
	t.Run("a custom macro", func(t *testing.T) {
		f := newFixture(t, living)
		if _, err := f.store.SetMacro(store.Macro{
			SearchPath: []store.Step{{Button: "triangle", HoldMS: 200}}, ResultPath: []store.Step{{Button: "down"}, {Button: "cross", WaitMS: 50}},
			HomeWaitMS: 1, KeyboardTimeoutMS: 100, ResultsWaitMS: 1, VerifyTimeoutMS: 200, PollIntervalMS: 10,
		}); err != nil {
			t.Fatal(err)
		}
		f.console.afterPress = func(c *fakeConsole, steps []Step) {
			if steps[0].Button == ps5.ButtonCross {
				c.setHost("192.0.2.10", func(h *ps5.Host) { h.RunningAppName = "Astro Bot" })
			}
		}
		if r := f.call(t, "ps5_launch", map[string]any{"name": "Astro Bot"}); r.isError {
			t.Fatalf("launch = %q", r.text)
		}
		var presses []string
		for _, c := range f.console.log() {
			if strings.HasPrefix(c, "press ") {
				presses = append(presses, c)
			}
		}
		// The result path goes one press at a time.
		if want := []string{"press triangle(hold 200ms)", "press down", "press cross(wait 50ms)"}; !slices.Equal(presses, want) {
			t.Errorf("presses %v, want %v", presses, want)
		}
	})
	t.Run("the Store opens", func(t *testing.T) {
		f := newFixture(t, living)
		if _, err := f.store.SetMacro(store.Macro{
			SearchPath: []store.Step{{Button: "triangle"}, {Button: "cross"}}, ResultPath: []store.Step{{Button: "cross"}, {Button: "cross"}},
			HomeWaitMS: 1, KeyboardTimeoutMS: 100, ResultsWaitMS: 1, VerifyTimeoutMS: 200, PollIntervalMS: 10,
		}); err != nil {
			t.Fatal(err)
		}
		f.console.afterPress = func(c *fakeConsole, steps []Step) {
			if len(steps) == 1 { // a press of the result path: the first result was a Store item
				c.setHost("192.0.2.10", func(h *ps5.Host) { h.RunningAppName = "PlayStation™Store" })
			}
		}
		r := f.call(t, "ps5_launch", map[string]any{"name": "Astro Bot"})
		if !r.isError || !strings.Contains(r.text, "after 1 of the 2 presses") || !strings.Contains(r.text, "PlayStation Store") {
			t.Errorf("launch = %v %q", r.isError, r.text)
		}
		if n := slices.Index(f.console.log(), "press cross"); n < 0 || slices.Contains(f.console.log()[n+1:], "press cross") {
			t.Errorf("calls %v: the second cross went out on the Store", f.console.log())
		}
	})
}

func TestSameTitle(t *testing.T) {
	for _, tt := range []struct {
		a, b string
		want bool
	}{
		{"Astro Bot", "ASTRO BOT™", true},
		{"Spider-Man", "Marvel's Spider Man 2", true},
		{"astro", "Astro Bot", true},
		{"Netflix", "Astro Bot", false},
		{"", "Astro Bot", false},
		{"™", "Astro Bot", false},
		{"GT", "GT7", false}, // too short to be found inside another title
		{"GT", "gt™", true},
		{"GT7", "Gran Turismo GT7", true},
	} {
		if got := sameTitle(tt.a, tt.b); got != tt.want {
			t.Errorf("sameTitle(%q, %q) = %v", tt.a, tt.b, got)
		}
	}
}

func TestWakeFailures(t *testing.T) {
	old := wakeTimeout
	wakeTimeout = 30 * time.Millisecond
	t.Cleanup(func() { wakeTimeout = old })
	f := newFixture(t, living)
	f.console.setHost("192.0.2.10", func(h *ps5.Host) { h.State = ps5.StateStandby })
	f.console.wakeHangs = true
	r := f.call(t, "ps5_wake", nil)
	if !r.isError || !strings.Contains(r.text, "did not wake up") || !strings.Contains(r.text, "Enable Turning on PS5 from Network") {
		t.Errorf("wake that hangs = %v %q", r.isError, r.text)
	}
}

func TestPress(t *testing.T) {
	f := newFixture(t, living)
	r := f.call(t, "ps5_press", map[string]any{"buttons": []any{"down", "Share", map[string]any{"button": "cross", "hold_ms": 500, "wait_ms": 100}}})
	if r.isError || r.text != "Pressed down, create, cross on Living room PS5." {
		t.Fatalf("press = %v %q", r.isError, r.text)
	}
	if got := f.console.log(); got[len(got)-1] != "press down,create,cross(hold 500ms)(wait 100ms)" {
		t.Errorf("calls %v", got)
	}
	r = f.call(t, "ps5_press", map[string]any{"buttons": []any{"down"}, "repeat": 3})
	if r.isError || r.text != "Pressed down, 3 times, on Living room PS5." || r.data["presses"] != float64(3) {
		t.Errorf("repeat = %v %q %v", r.isError, r.text, r.data)
	}
	if got := f.console.log(); got[len(got)-1] != "press down,down,down" {
		t.Errorf("calls %v", got)
	}

	before := len(f.console.log())
	for name, args := range map[string]map[string]any{
		"unknown button": {"buttons": []any{"down", "jump"}},
		"no buttons":     {"buttons": []any{}},
		"missing":        {},
		"long hold":      {"buttons": []any{map[string]any{"button": "cross", "hold_ms": 99999}}},
		"typo field":     {"buttons": []any{map[string]any{"button": "cross", "hold": 5}}},
		"repeat 0":       {"buttons": []any{"up"}, "repeat": 0},
		"repeat 21":      {"buttons": []any{"up"}, "repeat": 21},
		"too many":       {"buttons": slices.Repeat([]any{"up"}, 50), "repeat": 3},
	} {
		if r := f.call(t, "ps5_press", args); !r.isError {
			t.Errorf("%s: no error, got %q", name, r.text)
		}
	}
	if got := f.console.log(); len(got) != before {
		t.Errorf("a bad press reached the console: %v", got[before:])
	}
	if r := f.call(t, "ps5_press", map[string]any{"buttons": []any{"jump"}}); !strings.Contains(r.text, "cross") {
		t.Errorf("an unknown button must list the real ones: %q", r.text)
	}
}

func TestType(t *testing.T) {
	f := newFixture(t, living)
	r := f.call(t, "ps5_type", map[string]any{"text": "Astro Bot", "submit": true})
	if !r.isError || r.text != "No on-screen keyboard is open on the console. Open a text field first." {
		t.Errorf("type without a keyboard = %v %q", r.isError, r.text)
	}
	f.console.keyboard = true
	r = f.call(t, "ps5_type", map[string]any{"text": " Astro Bot", "submit": true})
	if r.isError || r.text != "Typed the text and pressed Enter on Living room PS5." {
		t.Errorf("type = %v %q", r.isError, r.text)
	}
	if got := f.console.log(); got[len(got)-1] != "type  Astro Bot +submit" {
		t.Errorf("the text must reach the console untouched: %v", got)
	}
	if r = f.call(t, "ps5_type", map[string]any{"text": "hi"}); r.text != "Typed the text on Living room PS5." {
		t.Errorf("type = %q", r.text)
	}
	for _, text := range []string{"", "  ", strings.Repeat("x", maxText+1)} {
		if r := f.call(t, "ps5_type", map[string]any{"text": text}); !r.isError {
			t.Errorf("type %q: no error", text)
		}
	}
}

func TestHome(t *testing.T) {
	f := newFixture(t, living)
	if r := f.call(t, "ps5_home", nil); r.isError || r.text != "Living room PS5 is on its home screen." {
		t.Errorf("home = %v %q", r.isError, r.text)
	}
}

func TestPickingAConsole(t *testing.T) {
	f := newFixture(t, living, bedroom)
	tests := []struct {
		ps5     string
		addr    string // the console that must get the call; "" for an error
		inError []string
	}{
		{"", "", []string{"Which console?", `"ps5" (Living room PS5)`, `"ps5-2" (Bedroom)`}},
		{"ps5-2", "192.0.2.11", nil},
		{"living ROOM ps5", "192.0.2.10", nil},
		{"kitchen", "", []string{`no console "kitchen"`, `"ps5-2"`}},
	}
	for _, tt := range tests {
		before := len(f.console.log())
		r := f.call(t, "ps5_home", map[string]any{"ps5": tt.ps5})
		if (tt.addr == "") != r.isError {
			t.Errorf("ps5=%q: isError=%v %q", tt.ps5, r.isError, r.text)
		}
		for _, s := range tt.inError {
			if !strings.Contains(strings.ToLower(r.text), strings.ToLower(s)) {
				t.Errorf("ps5=%q: %q does not mention %q", tt.ps5, r.text, s)
			}
		}
		if tt.addr == "" {
			if len(f.console.log()) != before {
				t.Errorf("ps5=%q: reached the console", tt.ps5)
			}
		}
	}
}

func TestNoConsoles(t *testing.T) {
	f := newFixture(t)
	if r := f.call(t, "ps5_wake", nil); !r.isError || !strings.Contains(r.text, "No PS5 is set up") {
		t.Errorf("wake = %v %q", r.isError, r.text)
	}
	r := f.call(t, "ps5_list", nil)
	if r.isError || !strings.Contains(r.raw, `"items":[]`) {
		t.Errorf("list = %v %s", r.isError, r.raw)
	}
}

func TestErrorTexts(t *testing.T) {
	tests := []struct {
		name string
		err  error
		hint string
	}{
		{"user error", &ps5.UserError{Msg: "Turn the console on first."}, "Turn the console on first."},
		{"wrapped user error", fmt.Errorf("x: %w", &ps5.UserError{Msg: "Close the other session."}), "Close the other session."},
		{"timeout", fmt.Errorf("x: %w", context.DeadlineExceeded), "did not answer in time"},
		{"bug", errors.New("takion: bad cookie"), "did not do it: takion: bad cookie"},
	}
	for _, tt := range tests {
		for tool, method := range map[string]string{"ps5_home": "home", "ps5_standby": "standby", "ps5_screenshot": "screenshot", "ps5_status": "status"} {
			f := newFixture(t, living)
			f.console.errs[method] = tt.err
			r := f.call(t, tool, nil)
			if !r.isError || !strings.Contains(r.text, tt.hint) {
				t.Errorf("%s with %s = %v %q, want %q", tool, tt.name, r.isError, r.text, tt.hint)
			}
		}
	}
	f := newFixture(t, living)
	f.console.shot = nil
	if r := f.call(t, "ps5_screenshot", nil); !r.isError || !strings.Contains(r.text, "Netflix") {
		t.Errorf("an empty screenshot = %v %q", r.isError, r.text)
	}
}

func TestListStates(t *testing.T) {
	kitchen := store.Console{ID: "kitchen", Name: "Kitchen", Addr: "192.0.2.12", HostID: "AA"}
	hall := store.Console{ID: "hall", Name: "Hall", Addr: "192.0.2.13", HostID: "BB", Credentials: bedroom.Credentials}
	f := newFixture(t, living, bedroom, kitchen, hall)
	f.console.setHost("192.0.2.10", func(h *ps5.Host) { h.RunningAppName = "Astro Bot"; h.RunningAppTitleID = "PPSA1" })
	f.console.setHost("192.0.2.11", func(h *ps5.Host) { h.State = ps5.StateStandby })
	delete(f.console.hosts, "192.0.2.13") // no answer
	r := f.call(t, "ps5_list", nil)
	if r.isError {
		t.Fatal(r.text)
	}
	var got struct{ Items []Item }
	b, _ := json.Marshal(r.data)
	_ = json.Unmarshal(b, &got)
	want := []Item{
		{ID: "ps5", Name: "Living room PS5", Subtitle: "192.0.2.10 · on, running Astro Bot", State: "on"},
		{ID: "ps5-2", Name: "Bedroom", Subtitle: "192.0.2.11 · in rest mode", State: "off"},
		{ID: "kitchen", Name: "Kitchen", Subtitle: "192.0.2.12 · not registered", State: "unpaired"},
		{ID: "hall", Name: "Hall", Subtitle: "192.0.2.13 · not answering", State: "offline"},
	}
	if !slices.Equal(got.Items, want) {
		t.Errorf("items = %+v\nwant %+v", got.Items, want)
	}
	for _, line := range []string{"Living room PS5 (ps5) is on, running Astro Bot.", "Bedroom (ps5-2) is in rest mode."} {
		if !strings.Contains(r.text, line) {
			t.Errorf("text = %q, want %q in it", r.text, line)
		}
	}
	if c, _ := f.store.Get("ps5"); len(c.Apps) != 1 || c.Apps[0].TitleID != "PPSA1" {
		t.Errorf("the running app was not remembered: %+v", c.Apps)
	}
	// A console that answers with a status code DDP does not know.
	f.console.setHost("192.0.2.10", func(h *ps5.Host) { h.State = ps5.StateUnknown })
	if r := f.call(t, "ps5_list", nil); !strings.Contains(r.text, "Living room PS5 (ps5) is not known.") ||
		!strings.Contains(r.raw, `"state":"unknown"`) {
		t.Errorf("list with a console in an unknown state = %q", r.text)
	}
	f.console.errs["status"] = errors.New("boom")
	if r := f.call(t, "ps5_list", nil); !strings.Contains(r.raw, `"state":"unknown"`) {
		t.Errorf("list with a failing console = %s", r.raw)
	}
}

func TestDiscover(t *testing.T) {
	f := newFixture(t, living)
	f.console.found = []ps5.Host{
		{Addr: "192.0.2.99", HostID: "aabbccddeeff", Name: "PS5-111", Type: "PS5", State: ps5.StateOn, SystemVersion: "09000000"}, // moved
		{Addr: "192.0.2.70", HostID: "0102030405", Name: "PS5-222", Type: "PS5", State: ps5.StateStandby},
	}
	r := f.call(t, "ps5_discover", nil)
	if r.isError {
		t.Fatal(r.text)
	}
	want := "Found 2 console(s): PS5-111 at 192.0.2.99 (on), registered as ps5; PS5-222 at 192.0.2.70 (rest mode)."
	if r.text != want {
		t.Errorf("text = %q\nwant %q", r.text, want)
	}
	if c, _ := f.store.Get("ps5"); c.Addr != "192.0.2.99" {
		t.Errorf("the new address of a known console was not saved: %q", c.Addr)
	}
	f.console.found = nil
	if r := f.call(t, "ps5_discover", nil); r.isError || !strings.Contains(r.text, "No PlayStation answered") {
		t.Errorf("empty discover = %v %q", r.isError, r.text)
	}
	f.console.errs["discover"] = &ps5.UserError{Msg: "The network is down."}
	if r := f.call(t, "ps5_discover", nil); !r.isError || r.text != "The network is down." {
		t.Errorf("failed discover = %v %q", r.isError, r.text)
	}
}

func TestRegister(t *testing.T) {
	account := map[string]any{"host": "192.0.2.10", "account_id": "AAECAwQFBgc="}
	on := func(f *fixture) {
		f.console.hosts["192.0.2.10"] = ps5.Host{Addr: "192.0.2.10", Name: "PS5-123", State: ps5.StateOn}
	}

	t.Run("a wrong PIN is asked for again, a failed one is reported", func(t *testing.T) {
		f := newFixture(t)
		on(f)
		f.answers("123", "12345678")
		r := f.call(t, "ps5_register", account)
		if r.isError || r.text != "Registered PS5-123 (id ps5) at 192.0.2.10." {
			t.Fatalf("register = %v %q", r.isError, r.text)
		}
		if len(f.asked) != 2 || !strings.HasPrefix(f.asked[1].Message, "The PIN has 8 digits.") {
			t.Errorf("questions %+v", f.asked)
		}
		i18n, _ := json.Marshal(f.asked[0].Meta[pluginkit.MetaI18n])
		if !strings.Contains(string(i18n), "PIN с экрана") || !strings.Contains(string(i18n), "Введите 8-значный PIN") {
			t.Errorf("question texts %s", i18n)
		}
		schema, _ := json.Marshal(f.asked[0].RequestedSchema)
		if !strings.Contains(string(schema), `"onscreen"`) || strings.Contains(strings.ToLower(string(schema)), `"pin":`) {
			t.Errorf("the PIN field must not be called pin (the admin would mask it): %s", schema)
		}

		g := newFixture(t)
		on(g)
		g.answers("87654321")
		r = g.call(t, "ps5_register", account)
		if !r.isError || !strings.Contains(r.text, "did not accept the PIN") {
			t.Errorf("a wrong PIN = %v %q", r.isError, r.text)
		}
		if cs, _ := g.store.List(); len(cs) != 0 {
			t.Errorf("a failed registration saved %+v", cs)
		}
	})
	t.Run("cancelled", func(t *testing.T) {
		f := newFixture(t)
		on(f)
		f.answers("")
		if r := f.call(t, "ps5_register", account); !r.isError || !strings.Contains(r.text, "cancelled") {
			t.Errorf("register = %v %q", r.isError, r.text)
		}
		if got := f.console.log(); slices.ContainsFunc(got, func(s string) bool { return strings.HasPrefix(s, "register ") }) {
			t.Error("registered after a cancel")
		}
	})
	t.Run("the console is not ready", func(t *testing.T) {
		f := newFixture(t)
		if r := f.call(t, "ps5_register", account); !r.isError || !strings.Contains(r.text, "No PS5 answers at 192.0.2.10") {
			t.Errorf("off = %v %q", r.isError, r.text)
		}
		f.console.hosts["192.0.2.10"] = ps5.Host{State: ps5.StateStandby}
		if r := f.call(t, "ps5_register", account); !r.isError || !strings.Contains(r.text, "rest mode") || !strings.Contains(r.text, "Link Device") {
			t.Errorf("standby = %v %q", r.isError, r.text)
		}
		if len(f.asked) != 0 {
			t.Error("asked for a PIN the console does not show")
		}
	})
	t.Run("needs the account ID, or a PSN link", func(t *testing.T) {
		f := newFixture(t)
		on(f)
		if r := f.call(t, "ps5_register", map[string]any{"host": "192.0.2.10"}); !r.isError || !strings.Contains(r.text, "ps5_psn_link") {
			t.Errorf("register without an account = %v %q", r.isError, r.text)
		}
		if err := f.store.SetPSN(store.PSN{AccountID: "LINKEDACCOUNT=", RefreshToken: secretRefresh}); err != nil {
			t.Fatal(err)
		}
		f.answers("12345678")
		if r := f.call(t, "ps5_register", map[string]any{"host": "192.0.2.10"}); r.isError {
			t.Fatalf("register with a linked account = %q", r.text)
		}
		if !slices.Contains(f.console.log(), "register 192.0.2.10 LINKEDACCOUNT= 12345678") {
			t.Errorf("calls %v: the linked account ID must be used", f.console.log())
		}
	})
	t.Run("names and ids", func(t *testing.T) {
		f := newFixture(t, living)
		f.console.hosts["192.0.2.20"] = ps5.Host{State: ps5.StateOn}
		other := func(name string) map[string]any {
			return map[string]any{"host": "192.0.2.20", "account_id": "AAECAwQFBgc=", "name": name}
		}
		if r := f.call(t, "ps5_register", other("living ROOM ps5")); !r.isError || !strings.Contains(r.text, "already called") {
			t.Errorf("a taken name = %v %q", r.isError, r.text)
		}
		f.answers("12345678")
		r := f.call(t, "ps5_register", other("Bedroom"))
		if r.isError || !strings.Contains(r.text, "(id ps5-2)") {
			t.Errorf("second console = %v %q", r.isError, r.text)
		}
		// A name from the console that is already taken gets a number.
		f.console.creds.HostID, f.console.creds.HostName = "FFEEDDCCBBAA", "Bedroom"
		f.console.hosts["192.0.2.30"] = ps5.Host{State: ps5.StateOn}
		f.answers("12345678")
		r = f.call(t, "ps5_register", map[string]any{"host": "192.0.2.30", "account_id": "x"})
		if r.isError || !strings.Contains(r.text, "Registered Bedroom 2 (id ps5-3)") {
			t.Errorf("third console = %v %q", r.isError, r.text)
		}
	})
	t.Run("registering again keeps the id, the name and the apps", func(t *testing.T) {
		f := newFixture(t, living)
		on(f)
		if err := f.store.RememberApp("ps5", store.App{Name: "Astro Bot"}); err != nil {
			t.Fatal(err)
		}
		f.console.creds.HostID = "aabbccddeeff" // the same console, as registration spells its id
		f.console.creds.RegistKey = secretRegistKey + "-new"
		f.answers("12345678")
		r := f.call(t, "ps5_register", account)
		if r.isError || !strings.Contains(r.text, "Registered Living room PS5 (id ps5)") {
			t.Fatalf("register again = %v %q", r.isError, r.text)
		}
		cs, _ := f.store.List()
		if len(cs) != 1 || cs[0].Credentials.RegistKey != secretRegistKey+"-new" || len(cs[0].Apps) != 1 || cs[0].Addr != "192.0.2.10" {
			t.Errorf("stored %+v", cs)
		}
	})
}

func TestRenameAndRemove(t *testing.T) {
	f := newFixture(t, living, bedroom)
	if r := f.call(t, "ps5_rename", map[string]any{"ps5": "ps5-2", "name": "living room ps5"}); !r.isError {
		t.Errorf("rename to a taken name = %q", r.text)
	}
	r := f.call(t, "ps5_rename", map[string]any{"ps5": "ps5-2", "name": " Kids room "})
	if r.isError || r.text != "Renamed Bedroom to Kids room." {
		t.Errorf("rename = %v %q", r.isError, r.text)
	}
	if got, _ := f.store.Get("ps5-2"); got.Name != "Kids room" {
		t.Errorf("stored name %q", got.Name)
	}
	r = f.call(t, "ps5_remove", map[string]any{"ps5": "Kids room"})
	if r.isError || r.text != "Removed Kids room." {
		t.Errorf("remove = %v %q", r.isError, r.text)
	}
	if _, err := f.store.Get("ps5-2"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("Get after remove = %v", err)
	}
	if r := f.call(t, "ps5_remove", map[string]any{"ps5": "ps5-2"}); !r.isError {
		t.Error("removing twice gave no error")
	}
}

func TestApps(t *testing.T) {
	launched := time.Date(2026, 12, 1, 18, 30, 0, 0, time.UTC)
	f := newFixture(t, living)
	if err := f.store.RememberApp("ps5", store.App{TitleID: "PPSA1", Name: "Astro Bot", LastLaunched: launched}); err != nil {
		t.Fatal(err)
	}
	r := f.call(t, "ps5_apps", nil)
	if r.isError || !strings.Contains(r.text, "Seen on Living room PS5: Astro Bot.") || !strings.Contains(r.text, "ps5_psn_link") {
		t.Fatalf("apps without PSN = %v %q", r.isError, r.text)
	}
	if !strings.Contains(r.raw, `"last_launched":"2026-12-01T18:30:00Z"`) || strings.Contains(r.raw, `"games"`) {
		t.Errorf("structured %s", r.raw)
	}

	if err := f.store.SetPSN(store.PSN{AccountID: "AAECAwQFBgc=", RefreshToken: secretRefresh}); err != nil {
		t.Fatal(err)
	}
	f.psn.games = []store.Game{
		{TitleID: "PPSA2", Name: "Gran Turismo 7", Platform: "PS5", LastPlayed: launched},
		{Name: "Ratchet", Platform: "PS4"},
	}
	f.psn.refreshed = true
	r = f.call(t, "ps5_apps", nil)
	if r.isError || !strings.Contains(r.text, "has 2 games: Gran Turismo 7, Ratchet.") ||
		!strings.Contains(r.raw, `"platform":"PS5"`) || !strings.Contains(r.raw, `"last_played":"2026-12-01T18:30:00Z"`) {
		t.Errorf("apps with PSN = %v %s", r.isError, r.raw)
	}
	if link, _, _ := f.store.PSN(); link.RefreshToken != secretRefresh+"-2" {
		t.Errorf("the refreshed link was not saved: %+v", link)
	}

	f.psn.gamesErr = &ps5.UserError{Msg: "Link the PSN account again"}
	r = f.call(t, "ps5_apps", nil)
	if r.isError || !strings.Contains(r.text, "Seen on Living room PS5") || !strings.Contains(r.text, "not available now: Link the PSN account again.") {
		t.Errorf("apps with a failing PSN = %v %q", r.isError, r.text)
	}

	// A build without PSN support keeps the plain list.
	g := newFixture(t, living)
	if err := g.store.SetPSN(store.PSN{AccountID: "x"}); err != nil {
		t.Fatal(err)
	}
	g.session = g.connect(t, Env{Store: g.store, Console: g.console})
	if r := g.call(t, "ps5_apps", nil); r.isError || !strings.Contains(r.text, "No app has been seen") {
		t.Errorf("apps without a PSN client = %v %q", r.isError, r.text)
	}
}

func TestPSNLink(t *testing.T) {
	t.Run("links with the token", func(t *testing.T) {
		f := newFixture(t)
		f.answers(secretNpsso)
		r := f.call(t, "ps5_psn_link", nil)
		if r.isError || !strings.Contains(r.text, "AAECAwQFBgc=") {
			t.Fatalf("link = %v %q", r.isError, r.text)
		}
		link, ok, _ := f.store.PSN()
		if !ok || link.AccountID != "AAECAwQFBgc=" || link.RefreshToken != secretRefresh {
			t.Errorf("stored link %+v", link)
		}
		q := f.asked[0]
		if !strings.Contains(q.Message, "https://ca.account.sony.com/api/v1/ssocookie") || !strings.Contains(q.Message, "playstation.com") {
			t.Errorf("the question must say where to get the token: %q", q.Message)
		}
		schema, _ := json.Marshal(q.RequestedSchema)
		if !strings.Contains(string(schema), `"token"`) {
			t.Errorf("the token field must be named so the admin masks it: %s", schema)
		}
	})
	t.Run("the pasted page works too", func(t *testing.T) {
		f := newFixture(t)
		f.answers(fmt.Sprintf(`{"npsso":"%s"}`, secretNpsso))
		if r := f.call(t, "ps5_psn_link", nil); r.isError {
			t.Fatalf("link = %q", r.text)
		}
		if len(f.psn.tokens) != 1 || f.psn.tokens[0] != secretNpsso {
			t.Errorf("the client got %q", f.psn.tokens)
		}
	})
	t.Run("a short answer is asked again", func(t *testing.T) {
		f := newFixture(t)
		f.answers("abc", secretNpsso)
		if r := f.call(t, "ps5_psn_link", nil); r.isError {
			t.Fatalf("link = %q", r.text)
		}
		if len(f.asked) != 2 || len(f.psn.tokens) != 1 {
			t.Errorf("asked %d times, client called %d times", len(f.asked), len(f.psn.tokens))
		}
	})
	t.Run("a wrong token", func(t *testing.T) {
		f := newFixture(t)
		f.answers(secretNpsso + "-nope")
		r := f.call(t, "ps5_psn_link", nil)
		if !r.isError || r.text != "PSN did not accept the token. Get a fresh npsso token." {
			t.Errorf("link = %v %q", r.isError, r.text)
		}
		if _, ok, _ := f.store.PSN(); ok {
			t.Error("a failed link was stored")
		}
	})
	t.Run("the token never comes back in an error", func(t *testing.T) {
		f := newFixture(t)
		f.psn.linkErr = fmt.Errorf("psn: POST failed for npsso=%s", secretNpsso)
		f.answers(secretNpsso)
		r := f.call(t, "ps5_psn_link", nil) // call() also checks that no secret is in the result
		if !r.isError || !strings.Contains(r.text, "[token]") {
			t.Errorf("link = %v %q", r.isError, r.text)
		}
	})
	t.Run("cancelled, or no PSN in this build", func(t *testing.T) {
		f := newFixture(t)
		f.answers("")
		if r := f.call(t, "ps5_psn_link", nil); !r.isError || !strings.Contains(r.text, "cancelled") {
			t.Errorf("cancel = %v %q", r.isError, r.text)
		}
		g := newFixture(t)
		g.session = g.connect(t, Env{Store: g.store, Console: g.console})
		if r := g.call(t, "ps5_psn_link", nil); !r.isError || !strings.Contains(r.text, "cannot link") {
			t.Errorf("no PSN = %v %q", r.isError, r.text)
		}
		if len(g.asked) != 0 {
			t.Error("asked for a token that nothing can use")
		}
	})
}

func TestMacroSet(t *testing.T) {
	f := newFixture(t)
	r := f.call(t, "ps5_macro_set", map[string]any{"macro": map[string]any{
		"search_path":  []any{"up", map[string]any{"button": "Share", "wait_ms": 700}},
		"result_path":  []any{"down", "cross"},
		"home_wait_ms": 1234,
	}})
	if r.isError || r.text != "Saved the launch macro. Search path: up, create. Result path: down, cross." {
		t.Fatalf("macro_set = %v %q", r.isError, r.text)
	}
	m, _ := f.store.Macro()
	if m.HomeWaitMS != 1234 || m.SearchPath[1] != (store.Step{Button: ps5.ButtonCreate, WaitMS: 700}) || m.VerifyTimeoutMS != store.DefaultMacro().VerifyTimeoutMS {
		t.Errorf("stored macro %+v", m)
	}

	for name, macro := range map[string]map[string]any{
		"unknown button": {"search_path": []any{"jump"}},
		"empty path":     {"result_path": []any{}},
		"typo":           {"serach_path": []any{"up"}},
		"slow":           {"keyboard_timeout_ms": 10_000_000},
		"fast poll":      {"poll_interval_ms": 1},
	} {
		if r := f.call(t, "ps5_macro_set", map[string]any{"macro": macro}); !r.isError {
			t.Errorf("%s: no error, got %q", name, r.text)
		}
	}
	if again, _ := f.store.Macro(); again.HomeWaitMS != 1234 {
		t.Error("a rejected macro changed the stored one")
	}

	r = f.call(t, "ps5_macro_set", nil)
	if r.isError || !strings.HasPrefix(r.text, "Restored the default launch macro.") {
		t.Errorf("reset = %v %q", r.isError, r.text)
	}
	if m, _ := f.store.Macro(); m.HomeWaitMS != store.DefaultMacro().HomeWaitMS {
		t.Errorf("macro after reset %+v", m)
	}
}
