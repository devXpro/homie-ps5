package tools

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/devXpro/homie-ps5/ps5"
)

// seq writes a press call as the fake console logs it: the steps joined by commas, n copies of a step as "x*n".
func seq(parts ...string) string {
	var out []string
	for _, p := range parts {
		if name, n, ok := strings.Cut(p, "*"); ok {
			for range atoi(n) {
				out = append(out, name)
			}
			continue
		}
		out = append(out, p)
	}
	return "press " + strings.Join(out, ",")
}

func atoi(s string) int {
	n := 0
	for _, r := range s {
		n = n*10 + int(r-'0')
	}
	return n
}

// The calibrated opening of every search (docs/CALIBRATION.md): home, up ×6, left ×6, right ×2, cross.
var (
	toSearchCall = seq("up*6", "left*6", "right*2", "cross(wait 1.5s)")
	gamesTab     = seq("l1(wait 700ms)*2")
	appsTab      = seq("l1(wait 700ms)*2", "r1(wait 700ms)")
	openKeyboard = seq("cross(wait 2s)")
	clearField   = seq("square(wait 150ms)*24")
	doneCall     = seq("r2(wait 2s)")
)

// typed is a route on the PS5 keyboard: every press paced by the stream and pressed again when lost ("!").
func typed(route string) string {
	parts := strings.Fields(route)
	for i, p := range parts {
		parts[i] = p + "!"
	}
	return seq(parts...)
}

func (f *fixture) callsSince(before int) []string {
	return slices.DeleteFunc(f.console.log()[before:], func(s string) bool { return strings.HasPrefix(s, "status ") })
}

func checkCalls(t *testing.T, got, want []string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Errorf("calls\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestSearch(t *testing.T) {
	f := newFixture(t, living)
	r := f.call(t, "ps5_search", map[string]any{"text": "Fortnite"})
	if r.isError || string(r.image) != string(f.console.shot) || r.data["tab"] != "games" || r.data["text"] != "Fortnite" {
		t.Fatalf("search = %v %q %v", r.isError, r.text, r.data)
	}
	// "Fortnite" from H after r3: the route that came out exact on the console.
	fortnite := "r3 left left cross up right right right right right cross left left left left left cross right cross " +
		"down down right cross up up right right cross left left left cross left left cross"
	checkCalls(t, f.callsSince(0), []string{
		"home", toSearchCall, gamesTab, openKeyboard, clearField, typed(fortnite), doneCall, "screenshot",
	})

	// Russian on the Russian layout, no r3; the apps tab.
	before := len(f.console.log())
	r = f.call(t, "ps5_search", map[string]any{"text": "  Ёж!", "tab": "apps"})
	if r.isError || r.data["text"] != "Ёж" {
		t.Fatalf("search = %v %q", r.isError, r.text)
	}
	// Е(2,4) → Ё(1,0): up, left ×4; → Ж(3,9): down down, right ×9.
	checkCalls(t, f.callsSince(before), []string{
		"home", toSearchCall, appsTab, openKeyboard, clearField,
		typed("up left left left left cross down down right right right right right right right right right cross"),
		doneCall, "screenshot",
	})
}

func TestSearchRefuses(t *testing.T) {
	f := newFixture(t, living)
	for name, args := range map[string]map[string]any{
		"mixed alphabets":  {"text": "Ведьмак Witcher"},
		"only punctuation": {"text": "!!!"},
		"too long":         {"text": strings.Repeat("ab ", 20)},
		"other alphabet":   {"text": "café"},
		"unknown tab":      {"text": "Astro", "tab": "players"},
		"digit first":      {"text": "3 богатыря"},
	} {
		if r := f.call(t, "ps5_search", args); !r.isError {
			t.Errorf("%s: no error, got %q", name, r.text)
		}
	}
	if got := f.console.log(); len(got) != 0 {
		t.Errorf("a refused search reached the console: %v", got)
	}
}

func TestSearchFails(t *testing.T) {
	f := newFixture(t, living)
	f.console.errs["press"] = &ps5.UserError{Msg: "The PS5 stopped answering."}
	r := f.call(t, "ps5_search", map[string]any{"text": "Astro"})
	if !r.isError || r.text != "The PS5 stopped answering." {
		t.Errorf("search = %v %q", r.isError, r.text)
	}
	if got := f.console.log(); len(got) != 2 { // home, the first press
		t.Errorf("calls after a failed press: %v", got)
	}

	// The presses are done, the screenshot fails: said, no error.
	f.console.errs = map[string]error{"screenshot": errors.New("no keyframe")}
	r = f.call(t, "ps5_search", map[string]any{"text": "Astro"})
	if r.isError || !strings.Contains(r.text, "No screenshot: Living room PS5 did not do it: no keyframe.") || r.image != nil {
		t.Errorf("search = %v %q", r.isError, r.text)
	}
}

func TestYouTube(t *testing.T) {
	f := newFixture(t, living)
	r := f.call(t, "ps5_youtube", map[string]any{"query": "lofi"})
	if r.isError || string(r.image) != string(f.console.shot) || !strings.Contains(r.text, "Место поиска: YouTube") ||
		!strings.Contains(r.text, "tv_screenshot") {
		t.Fatalf("youtube = %v %q", r.isError, r.text)
	}
	// H(2,5) → l(2,8): right ×3; → o(1,8): up; → f(2,3): down, left ×5; → i(1,7): up, right ×4.
	checkCalls(t, f.callsSince(0), []string{
		"home", toSearchCall, appsTab, openKeyboard, clearField,
		typed("r3 right right right cross up cross down left left left left left cross up right right right right cross"),
		doneCall, seq("down(wait 700ms)"), "screenshot",
	})
}

func TestNetflix(t *testing.T) {
	f := newFixture(t, living)
	r := f.call(t, "ps5_netflix", map[string]any{"title": "Stranger"})
	if r.isError || r.image != nil || !strings.Contains(r.text, "Play or Resume") || r.data["profile"] != float64(1) {
		t.Fatalf("netflix = %v %q %v", r.isError, r.text, r.data)
	}
	// "netf" from H: n(3,5) down; e(1,2) up up, left ×3; t(1,4) right ×2; f(2,3) down, left.
	netf := typed("r3 down cross up up left left left cross right right cross down left cross")
	// "stranger" on the Netflix grid from a, 400 ms a press (black, so no pacing by the stream).
	key := func(route string) string {
		parts := strings.Fields(route)
		for i, p := range parts {
			parts[i] = p + "(wait 400ms)"
		}
		return seq(parts...)
	}
	stranger := key("down down down cross right cross up right right right right cross up up left left left left left cross " +
		"down down right cross up left cross up right right right right cross down down right cross")
	want := []string{
		"home", toSearchCall, appsTab, openKeyboard, clearField, netf, doneCall,
		seq("cross(wait 2.5s)", "cross(wait 10s)"),
		seq("up(wait 400ms)*4", "cross(wait 10s)"), // the list opens on the last of 5 profiles
		seq("up(wait 1s)", "left(wait 1s)", "cross(wait 2.5s)"),
		stranger,
		seq("down(wait 400ms)*4", "cross(wait 2.5s)", "right(wait 1s)", "cross(wait 3s)"), // r is on row 2 of 6
	}
	checkCalls(t, f.callsSince(0), want)

	// The third of three profiles is the last: no moves.
	before := len(f.console.log())
	if r := f.call(t, "ps5_netflix", map[string]any{"title": "dark", "profile": 3, "profiles": 3}); r.isError {
		t.Fatalf("netflix = %q", r.text)
	}
	if got := f.callsSince(before); len(got) < 9 || got[8] != seq("cross(wait 10s)") {
		t.Errorf("profile 3 of 3: %v", got)
	}
}

func TestNetflixRefuses(t *testing.T) {
	f := newFixture(t, living)
	for name, args := range map[string]map[string]any{
		"Cyrillic title":      {"title": "Ведьмак"},
		"empty title":         {"title": "?!"},
		"profile beyond list": {"title": "dark", "profile": 4, "profiles": 3},
		"six profiles":        {"title": "dark", "profiles": 6},
	} {
		if r := f.call(t, "ps5_netflix", args); !r.isError {
			t.Errorf("%s: no error, got %q", name, r.text)
		}
	}
	if got := f.console.log(); len(got) != 0 {
		t.Errorf("a refused call reached the console: %v", got)
	}

	// Netflix already runs: nothing is pressed, the refusal says how to close it.
	f.console.setHost(living.Addr, func(h *ps5.Host) { h.RunningAppName = "Netflix" })
	r := f.call(t, "ps5_netflix", map[string]any{"title": "dark"})
	if !r.isError || !strings.Contains(r.text, "already running") || !strings.Contains(r.text, "Закрыть приложение") {
		t.Errorf("netflix while running = %v %q", r.isError, r.text)
	}
	if got := f.callsSince(0); len(got) != 0 {
		t.Errorf("pressed while Netflix runs: %v", got)
	}
}

func TestPressScreenshot(t *testing.T) {
	f := newFixture(t, living)
	r := f.call(t, "ps5_press", map[string]any{"buttons": []any{"down"}, "screenshot": true})
	if r.isError || string(r.image) != string(f.console.shot) || !strings.HasPrefix(r.text, "Pressed down on Living room PS5.") {
		t.Fatalf("press = %v %q", r.isError, r.text)
	}
	checkCalls(t, f.callsSince(0), []string{"press down", "screenshot"})
	f.console.shot = nil
	r = f.call(t, "ps5_press", map[string]any{"buttons": []any{"down"}, "screenshot": true})
	if r.isError || !strings.Contains(r.text, "No screenshot") {
		t.Errorf("press with an empty picture = %v %q", r.isError, r.text)
	}
}
