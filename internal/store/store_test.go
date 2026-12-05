package store

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/devXpro/homie-ps5/ps5"
)

var living = Console{
	ID: "ps5", Name: "Living room PS5", Addr: "192.0.2.10", HostID: "AABBCCDDEEFF",
	Credentials: ps5.Credentials{HostID: "AABBCCDDEEFF", RegistKey: "0123abcd", RPKey: []byte("0123456789abcdef"), AccountID: "AAECAwQFBgc="},
}

func TestConsoleRoundTrip(t *testing.T) {
	dir := t.TempDir()
	s := New(dir)
	if cs, err := s.List(); err != nil || len(cs) != 0 {
		t.Fatalf("empty store: %v, %v", cs, err)
	}
	if err := s.Add(living); err != nil {
		t.Fatal(err)
	}
	if err := s.Add(living); !errors.Is(err, ErrExists) {
		t.Errorf("duplicate id: %v", err)
	}
	// A second Store on the same dir sees the file: nothing is cached.
	got, err := New(dir).Get("ps5")
	if err != nil || !reflect.DeepEqual(got, living) {
		t.Errorf("Get = %+v, %v\nwant %+v", got, err, living)
	}
	up, err := s.Update("ps5", func(c *Console) { c.Name = "Den"; c.ID = "changed" })
	if err != nil || up.Name != "Den" || up.ID != "ps5" {
		t.Errorf("Update = %+v, %v: the id must stay", up, err)
	}
	if _, err := s.Update("nope", func(*Console) {}); !errors.Is(err, ErrNotFound) {
		t.Errorf("Update of a missing console: %v", err)
	}
	if err := s.Remove("ps5"); err != nil {
		t.Fatal(err)
	}
	if err := s.Remove("ps5"); !errors.Is(err, ErrNotFound) {
		t.Errorf("second Remove: %v", err)
	}
}

func TestFileMode(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "sub")
	s := New(dir)
	if err := s.Add(living); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(filepath.Join(dir, FileName))
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("mode %v, want 0600", fi.Mode().Perm())
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Errorf("leftover files: %v", entries)
	}
}

func TestBrokenFile(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, FileName), []byte("{nope"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := New(dir).List(); err == nil || !strings.Contains(err.Error(), FileName) {
		t.Errorf("a broken file gave %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, FileName), []byte("  \n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if cs, err := New(dir).List(); err != nil || len(cs) != 0 {
		t.Errorf("a blank file gave %v, %v", cs, err)
	}
}

func TestRememberApp(t *testing.T) {
	s := New(t.TempDir())
	if err := s.Add(living); err != nil {
		t.Fatal(err)
	}
	t0 := time.Date(2026, 12, 1, 18, 0, 0, 0, time.UTC)
	steps := []struct {
		app  App
		want []App
	}{
		{App{TitleID: "PPSA01", Name: "Astro Bot"}, []App{{TitleID: "PPSA01", Name: "Astro Bot"}}},
		{App{TitleID: "PPSA01", Name: "Astro Bot", LastLaunched: t0}, []App{{TitleID: "PPSA01", Name: "Astro Bot", LastLaunched: t0}}},
		// Seen again without a launch time: the launch time stays.
		{App{TitleID: "PPSA01", Name: "ASTRO BOT"}, []App{{TitleID: "PPSA01", Name: "ASTRO BOT", LastLaunched: t0}}},
		// No title id: matched by name.
		{App{Name: "astro bot", LastLaunched: t0.Add(time.Hour)}, []App{{TitleID: "PPSA01", Name: "astro bot", LastLaunched: t0.Add(time.Hour)}}},
		{App{Name: "Netflix"}, []App{
			{TitleID: "PPSA01", Name: "astro bot", LastLaunched: t0.Add(time.Hour)}, {Name: "Netflix"},
		}},
		{App{Name: "  "}, nil}, // ignored: want is checked against the previous list below
	}
	var prev []App
	for i, st := range steps {
		if err := s.RememberApp("ps5", st.app); err != nil {
			t.Fatal(err)
		}
		c, _ := s.Get("ps5")
		want := st.want
		if want == nil {
			want = prev
		}
		if !reflect.DeepEqual(c.Apps, want) {
			t.Errorf("step %d: apps %+v\nwant %+v", i, c.Apps, want)
		}
		prev = c.Apps
	}
	if err := s.RememberApp("nope", App{Name: "X"}); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown console: %v", err)
	}

	// An unchanged app writes nothing.
	path := filepath.Join(filepath.Dir(s.path), FileName)
	before, _ := os.Stat(path)
	time.Sleep(10 * time.Millisecond)
	if err := s.RememberApp("ps5", App{Name: "Netflix"}); err != nil {
		t.Fatal(err)
	}
	after, _ := os.Stat(path)
	if !after.ModTime().Equal(before.ModTime()) {
		t.Error("the file was rewritten for an unchanged app")
	}
}

func TestMacro(t *testing.T) {
	s := New(t.TempDir())
	m, err := s.Macro()
	if err != nil || !reflect.DeepEqual(m, DefaultMacro()) {
		t.Fatalf("default macro = %+v, %v", m, err)
	}
	if err := m.Validate(); err != nil {
		t.Errorf("the default macro is invalid: %v", err)
	}

	// Zero fields take the default; buttons are normalized.
	set, err := s.SetMacro(Macro{SearchPath: []Step{{Button: "Share"}, {Button: "DOWN", WaitMS: 100}}, HomeWaitMS: 7})
	if err != nil {
		t.Fatal(err)
	}
	if set.SearchPath[0].Button != ps5.ButtonCreate || set.SearchPath[1].Button != ps5.ButtonDown ||
		set.HomeWaitMS != 7 || set.VerifyTimeoutMS != DefaultMacro().VerifyTimeoutMS ||
		!reflect.DeepEqual(set.ResultPath, DefaultMacro().ResultPath) {
		t.Errorf("stored macro %+v", set)
	}
	got, err := New(filepath.Dir(s.path)).Macro()
	if err != nil || !reflect.DeepEqual(got, set) {
		t.Errorf("Macro = %+v, %v\nwant %+v", got, err, set)
	}

	for name, bad := range map[string]Macro{
		"unknown button": {SearchPath: []Step{{Button: "jump"}}},
		"long hold":      {ResultPath: []Step{{Button: "cross", HoldMS: MaxHoldMS + 1}}},
		"long wait":      {ResultPath: []Step{{Button: "cross", WaitMS: MaxStepWait + 1}}},
		"too many steps": {SearchPath: make([]Step, MaxSteps+1)},
		"slow keyboard":  {KeyboardTimeoutMS: maxKeyboard + 1},
		"fast poll":      {PollIntervalMS: 1},
		"negative wait":  {HomeWaitMS: -1},
		"three crosses":  {ResultPath: []Step{{Button: "cross"}, {Button: "down"}, {Button: "cross"}, {Button: "cross"}}},
	} {
		if name == "too many steps" {
			for i := range bad.SearchPath {
				bad.SearchPath[i].Button = "up"
			}
		}
		if _, err := s.SetMacro(bad); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	if again, _ := s.Macro(); !reflect.DeepEqual(again, set) {
		t.Error("a rejected macro changed the stored one")
	}
}

func TestStepJSON(t *testing.T) {
	var steps []Step
	if err := json.Unmarshal([]byte(`["down", {"button":"cross","hold_ms":200,"wait_ms":50}]`), &steps); err != nil {
		t.Fatal(err)
	}
	want := []Step{{Button: "down"}, {Button: "cross", HoldMS: 200, WaitMS: 50}}
	if !reflect.DeepEqual(steps, want) {
		t.Errorf("steps = %+v, want %+v", steps, want)
	}
	if err := json.Unmarshal([]byte(`[{"button":"cross","hold":200}]`), &steps); err == nil {
		t.Error("an unknown field was accepted")
	}
	out, _ := json.Marshal(want)
	if string(out) != `[{"button":"down"},{"button":"cross","hold_ms":200,"wait_ms":50}]` {
		t.Errorf("marshalled %s", out)
	}
}

func TestPSN(t *testing.T) {
	dir := t.TempDir()
	s := New(dir)
	if _, ok, err := s.PSN(); ok || err != nil {
		t.Fatalf("PSN of an empty store: %v, %v", ok, err)
	}
	link := PSN{AccountID: "AAECAwQFBgc=", RefreshToken: "refresh", Data: json.RawMessage(`{"expires":"2026-12-31"}`)}
	if err := s.SetPSN(link); err != nil {
		t.Fatal(err)
	}
	got, ok, err := New(dir).PSN()
	var data bytes.Buffer // the file is indented, so Data comes back with other white space
	_ = json.Compact(&data, got.Data)
	if err != nil || !ok || got.AccountID != link.AccountID || got.RefreshToken != "refresh" || data.String() != string(link.Data) {
		t.Errorf("PSN = %+v, %v, %v", got, ok, err)
	}
	// The link does not disturb the consoles or the macro, and the other way round.
	if err := s.Add(living); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetMacro(DefaultMacro()); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := s.PSN(); !ok {
		t.Error("the PSN link was lost")
	}
	if cs, _ := s.List(); len(cs) != 1 {
		t.Error("the console was lost")
	}
}
