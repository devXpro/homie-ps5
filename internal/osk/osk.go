// Package osk plans D-pad routes over on-screen keyboards: the PS5 system keyboard (its Russian and ABC layouts) and
// the Netflix in-app keyboard. Remote Play cannot hand text to a PS5 (the keyboard messages make the console end the
// session), so text is typed the way a person does it with a controller: arrows to each key, then cross.
//
// The grids, the starting focus and the shortcut buttons come from docs/CALIBRATION.md (a PS5 Pro with the system
// language set to Russian). A route is exact: every move stays inside the grid, because a move past an edge does
// something else (up from the top row of the PS5 keyboard closes it).
package osk

import (
	"fmt"
	"strings"
	"unicode"

	"github.com/devXpro/homie-ps5/ps5"
)

// Shortcut buttons of the PS5 system keyboard (shown on the keyboard itself).
const (
	Space        = ps5.ButtonTriangle
	Backspace    = ps5.ButtonSquare
	Done         = ps5.ButtonR2
	SwitchLayout = ps5.ButtonR3
	Press        = ps5.ButtonCross
)

// pos is a key on a grid: row from the top, column from the left.
type pos struct{ row, col int }

// grid is a keyboard layout: rows of keys, all of the same length. A key is matched without regard to case.
type grid struct {
	name  string
	rows  []string // each row as runes, one key per rune
	start pos      // where the focus is when the layout appears (calibrated), or {-1,-1} when unknown
}

func (g grid) size() (rows, cols int) { return len(g.rows), len([]rune(g.rows[0])) }

// find returns the key of r on the grid.
func (g grid) find(r rune) (pos, bool) {
	r = unicode.ToLower(r)
	for i, row := range g.rows {
		for j, k := range []rune(row) {
			if unicode.ToLower(k) == r {
				return pos{i, j}, true
			}
		}
	}
	return pos{}, false
}

// The PS5 system keyboard layouts (docs/CALIBRATION.md, "On-screen keyboard").
var (
	// abc is the ABC layout; it shows after one r3 from the Russian layout, focus on H. Letters keep their places
	// whatever the case; only the punctuation of rows 2 and 3 changes, which is never typed here.
	abc = grid{name: "ABC", start: pos{2, 5}, rows: []string{
		"1234567890@",
		"qwertyuiop#",
		`asdfghjkl"/`,
		"zxcvbnm-_?!",
	}}
	// ruUpper is the Russian layout as it opens over an empty field (auto-shift on), focus on Е.
	ruUpper = grid{name: "Ру", start: pos{2, 4}, rows: []string{
		`!"#;%:?*()`,
		"Ё@$^&/_+ХЪ",
		"ЙЦУКЕНГШЩЗ",
		"ФЫВАПРОЛДЖ",
		"ЯЧСМИТЬБЮЭ",
	}}
	// ruLower is the Russian layout once auto-shift is off (after the first letter, or over existing text): rows 0
	// and 1 differ, the letters keep their places (ё, х and ъ too).
	ruLower = grid{name: "ру", start: pos{2, 4}, rows: []string{
		"1234567890",
		"ё',.?!-=хъ",
		"йцукенгшщз",
		"фывапролдж",
		"ячсмитьбюэ",
	}}
	// netflix is the Netflix in-app search keyboard: focus on a when it opens; triangle types a space, square
	// deletes.
	netflix = grid{name: "Netflix", start: pos{0, 0}, rows: []string{
		"abcdef",
		"ghijkl",
		"mnopqr",
		"stuvwx",
		"yz1234",
		"567890",
	}}
)

// route appends the moves from one key to another: rows first, then columns. Both keys are on a full rectangular
// grid, so every key on the way exists and no move goes past an edge.
func route(out []ps5.Button, from, to pos) []ps5.Button {
	for r := from.row; r < to.row; r++ {
		out = append(out, ps5.ButtonDown)
	}
	for r := from.row; r > to.row; r-- {
		out = append(out, ps5.ButtonUp)
	}
	for c := from.col; c < to.col; c++ {
		out = append(out, ps5.ButtonRight)
	}
	for c := from.col; c > to.col; c-- {
		out = append(out, ps5.ButtonLeft)
	}
	return out
}

// Script is the alphabet a text is typed in.
type Script string

// The scripts of the PS5 keyboard.
const (
	Latin    Script = "latin"    // a-z and digits, on the ABC layout
	Cyrillic Script = "cyrillic" // the Russian alphabet, on the Russian layout
)

// Clean prepares text for a keyboard: letters and digits stay, anything else (punctuation, symbols, several spaces)
// becomes one space, and the ends are trimmed. Searches on the PS5 and in Netflix match words, so "Marvel's
// Spider-Man" is found as "Marvel s Spider Man".
func Clean(text string) string {
	var b strings.Builder
	space := false
	for _, r := range text {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			if space && b.Len() > 0 {
				b.WriteByte(' ')
			}
			space = false
			b.WriteRune(r)
			continue
		}
		space = true
	}
	return b.String()
}

// PS5 plans typing text on the PS5 system keyboard as it opens: Russian layout, focus on Е. Latin text (with digits)
// goes on the ABC layout, which one r3 brings up with the focus on H; Cyrillic text goes on the Russian layout. text
// must be Clean and in one script: the focus after the other layout switches (ABC → @#: → Ру) is not calibrated, so
// a route cannot cross scripts. Digits in Cyrillic text go on the row of digits the Russian layout shows once a
// letter is typed, so Cyrillic text must start with a letter. It returns the presses, ending on the last character
// (Done is the caller's), and the script used.
func PS5(text string) ([]ps5.Button, Script, error) {
	if text == "" {
		return nil, "", fmt.Errorf("osk: nothing to type")
	}
	script, err := scriptOf(text)
	if err != nil {
		return nil, "", err
	}
	var out []ps5.Button
	g, at := ruUpper, ruUpper.start
	if script == Latin {
		out = append(out, SwitchLayout)
		g, at = abc, abc.start
	}
	letterTyped := false
	for _, r := range text {
		if r == ' ' {
			out = append(out, Space)
			continue
		}
		key := g
		if script == Cyrillic && unicode.IsDigit(r) {
			// The digits are on row 0 only on the lowercase variant, which shows once a letter is typed.
			if !letterTyped {
				return nil, "", fmt.Errorf("osk: Cyrillic text cannot start with a digit (%q): the Russian keyboard "+
					"shows its digits only after a letter", text)
			}
			key = ruLower
		}
		p, ok := key.find(r)
		if !ok {
			return nil, "", fmt.Errorf("osk: %q is not on the %s keyboard", r, key.name)
		}
		out = route(out, at, p)
		out = append(out, Press)
		at = p
		if unicode.IsLetter(r) {
			letterTyped = true
		}
	}
	return out, script, nil
}

// scriptOf says which script text is in: Latin letters and digits, or Cyrillic letters and digits. Mixed text and
// letters of other alphabets are an error that says what to do.
func scriptOf(text string) (Script, error) {
	var latin, cyrillic bool
	for _, r := range text {
		switch {
		case r == ' ' || (r >= '0' && r <= '9'):
		case r < unicode.MaxASCII && unicode.IsLetter(r):
			latin = true
		case unicode.Is(unicode.Cyrillic, r):
			if _, ok := ruUpper.find(r); !ok {
				return "", fmt.Errorf("osk: %q is not on the Russian keyboard; use the Russian alphabet", r)
			}
			cyrillic = true
		default:
			return "", fmt.Errorf("osk: %q cannot be typed: only Latin or Russian letters, digits and spaces", r)
		}
	}
	switch {
	case latin && cyrillic:
		return "", fmt.Errorf("osk: %q mixes Latin and Cyrillic letters; type one alphabet per call", text)
	case cyrillic:
		return Cyrillic, nil
	}
	return Latin, nil
}

// Netflix plans typing text on the Netflix search keyboard as it opens, focus on a: Latin letters, digits and
// spaces (triangle). text must be Clean. It returns the presses and the row the focus ends on, from which the
// suggestions below the keyboard are Rows()-row presses of down away.
func Netflix(text string) (presses []ps5.Button, lastRow int, err error) {
	if text == "" {
		return nil, 0, fmt.Errorf("osk: nothing to type")
	}
	at := netflix.start
	for _, r := range text {
		if r == ' ' {
			presses = append(presses, Space)
			continue
		}
		p, ok := netflix.find(r)
		if !ok {
			return nil, 0, fmt.Errorf("osk: %q is not on the Netflix keyboard: only Latin letters, digits and spaces", r)
		}
		presses = route(presses, at, p)
		presses = append(presses, Press)
		at = p
	}
	return presses, at.row, nil
}

// NetflixRows is the number of key rows of the Netflix keyboard; the first suggestion is one down past the last.
func NetflixRows() int {
	rows, _ := netflix.size()
	return rows
}
