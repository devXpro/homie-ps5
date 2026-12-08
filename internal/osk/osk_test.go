package osk

import (
	"strings"
	"testing"
	"unicode"

	"github.com/devXpro/homie-ps5/ps5"
)

// screen plays a keyboard as docs/CALIBRATION.md describes it, and fails on anything a route must never do: a move
// past an edge (up from the top row closes the PS5 keyboard), a layout switch that is not calibrated, a button the
// keyboard has no use for.
type screen struct {
	t       *testing.T
	g       grid
	at      pos
	typed   []rune
	ps5     bool // the PS5 system keyboard (with layouts and auto-shift), else Netflix
	letters int  // letters typed: the Russian layout shows its lowercase variant after the first one
	r3      int
}

func (s *screen) press(b ps5.Button) {
	s.t.Helper()
	rows, cols := s.g.size()
	switch b {
	case ps5.ButtonUp:
		if s.at.row == 0 {
			s.t.Fatalf("up from the top row of %s: the keyboard would close", s.g.name)
		}
		s.at.row--
	case ps5.ButtonDown:
		if s.at.row == rows-1 {
			s.t.Fatalf("down from the bottom row of %s", s.g.name)
		}
		s.at.row++
	case ps5.ButtonLeft:
		if s.at.col == 0 {
			s.t.Fatalf("left from the first column of %s", s.g.name)
		}
		s.at.col--
	case ps5.ButtonRight:
		if s.at.col == cols-1 {
			s.t.Fatalf("right from the last column of %s", s.g.name)
		}
		s.at.col++
	case ps5.ButtonCross:
		g := s.g
		if s.ps5 && g.name == ruUpper.name && s.letters > 0 {
			g = ruLower
		}
		k := []rune(g.rows[s.at.row])[s.at.col]
		if unicode.IsLetter(k) {
			s.letters++
		}
		s.typed = append(s.typed, k)
	case ps5.ButtonTriangle:
		s.typed = append(s.typed, ' ')
	case ps5.ButtonR3:
		if !s.ps5 {
			s.t.Fatalf("r3 on the Netflix keyboard")
		}
		s.r3++
		if s.r3 > 1 || s.g.name != ruUpper.name {
			s.t.Fatalf("a layout switch that is not calibrated (r3 number %d from %s)", s.r3, s.g.name)
		}
		s.g, s.at = abc, abc.start
	default:
		s.t.Fatalf("unexpected button %s", b)
	}
}

func (s *screen) text() string { return strings.ToLower(string(s.typed)) }

func typePS5(t *testing.T, text string) (string, Script, int) {
	t.Helper()
	presses, script, err := PS5(text)
	if err != nil {
		t.Fatalf("PS5(%q): %v", text, err)
	}
	s := &screen{t: t, g: ruUpper, at: ruUpper.start, ps5: true}
	for _, b := range presses {
		s.press(b)
	}
	return s.text(), script, len(presses)
}

func TestPS5Routes(t *testing.T) {
	for _, tc := range []struct {
		text   string
		script Script
	}{
		{"Fortnite", Latin},
		{"lofi hip hop", Latin},
		{"netflix", Latin},
		{"GTA 5", Latin},
		{"1234567890", Latin},
		{"qazwsxedcrfvtgbyhnujmikolp", Latin},
		{"Ведьмак 3", Cyrillic},
		{"ёлка", Cyrillic},
		{"Съешь ещё этих мягких французских булок", Cyrillic},
		{"ЙЦУКЕНГШЩЗХЪФЫВАПРОЛДЖЭЯЧСМИТЬБЮЁ", Cyrillic},
		{"х", Cyrillic},
	} {
		got, script, _ := typePS5(t, tc.text)
		if got != strings.ToLower(tc.text) || script != tc.script {
			t.Errorf("%q typed as %q in %s, want %s", tc.text, got, script, tc.script)
		}
	}
}

// TestPS5Calibrated checks the route that came out exact on the console: "Fortnite" from H after one r3.
func TestPS5Calibrated(t *testing.T) {
	presses, _, err := PS5("Fortnite")
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	for _, p := range presses {
		b.WriteString(string(p) + " ")
	}
	// H(2,5) → f(2,3): left left; → o(1,8): up right×5; → r(1,3): left×5; → t(1,4): right; → n(3,5): down down right;
	// → i(1,7): up up right right; → t(1,4): left×3; → e(1,2): left left.
	want := "r3 left left cross up right right right right right cross left left left left left cross right cross " +
		"down down right cross up up right right cross left left left cross left left cross "
	if b.String() != want {
		t.Errorf("Fortnite:\n%s\nwant\n%s", b.String(), want)
	}
}

func TestPS5Shortest(t *testing.T) {
	// Every pair of keys: the route is the Manhattan distance, no more.
	for _, g := range []grid{abc, ruUpper, netflix} {
		rows, cols := g.size()
		for a := range rows * cols {
			for b := range rows * cols {
				from, to := pos{a / cols, a % cols}, pos{b / cols, b % cols}
				moves := route(nil, from, to)
				if want := abs(from.row-to.row) + abs(from.col-to.col); len(moves) != want {
					t.Fatalf("%s %v→%v: %d moves, want %d", g.name, from, to, len(moves), want)
				}
				s := &screen{t: t, g: g, at: from}
				for _, m := range moves {
					s.press(m)
				}
				if s.at != to {
					t.Fatalf("%s %v→%v ends at %v", g.name, from, to, s.at)
				}
			}
		}
	}
}

func abs(n int) int {
	if n < 0 {
		return -n
	}
	return n
}

func TestPS5Refuses(t *testing.T) {
	for _, text := range []string{"", "Ведьмак Witcher", "3 богатыря", "café", "Ґанок", "a.b"} {
		if _, _, err := PS5(text); err == nil {
			t.Errorf("PS5(%q): no error", text)
		}
	}
}

func TestNetflix(t *testing.T) {
	for _, text := range []string{"stranger", "Stranger Things", "1899", "the 100", "zz top 90"} {
		presses, last, err := Netflix(Clean(text))
		if err != nil {
			t.Fatalf("Netflix(%q): %v", text, err)
		}
		s := &screen{t: t, g: netflix, at: netflix.start}
		for _, b := range presses {
			s.press(b)
		}
		if s.text() != strings.ToLower(Clean(text)) || last != s.at.row {
			t.Errorf("%q typed as %q, last row %d (at %v)", text, s.text(), last, s.at)
		}
	}
	// "stranger" ends on r, row 2: four downs reach the first suggestion.
	if _, last, _ := Netflix("stranger"); NetflixRows()-last != 4 {
		t.Errorf("stranger: %d downs to the suggestions", NetflixRows()-last)
	}
	for _, text := range []string{"", "Ведьмак", "a-b"} {
		if _, _, err := Netflix(text); err == nil {
			t.Errorf("Netflix(%q): no error", text)
		}
	}
}

func TestClean(t *testing.T) {
	for in, want := range map[string]string{
		"  Marvel's Spider-Man 2 ": "Marvel s Spider Man 2",
		"GTA   V":                  "GTA V",
		"!!!":                      "",
		"Ведьмак 3: Дикая Охота": "Ведьмак 3 Дикая Охота",
	} {
		if got := Clean(in); got != want {
			t.Errorf("Clean(%q) = %q, want %q", in, got, want)
		}
	}
}
