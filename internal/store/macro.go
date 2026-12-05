package store

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/devXpro/homie-ps5/ps5"
)

// Step is one controller press: a tap, or a hold, and a pause after it. In JSON it is {"button":"down","hold_ms":0,
// "wait_ms":300}, or just the button name as a string.
type Step struct {
	Button ps5.Button `json:"button"`
	HoldMS int        `json:"hold_ms,omitempty"` // 0 = a tap
	WaitMS int        `json:"wait_ms,omitempty"` // 0 = the console's default pause
}

// UnmarshalJSON accepts a plain button name or an object; the object may not carry unknown fields, so a typo in a
// hand-written macro is an error instead of a silently ignored setting.
func (s *Step) UnmarshalJSON(b []byte) error {
	b = bytes.TrimSpace(b)
	if len(b) > 0 && b[0] == '"' {
		var name string
		if err := json.Unmarshal(b, &name); err != nil {
			return err
		}
		*s = Step{Button: ps5.Button(name)}
		return nil
	}
	type plain Step
	var p plain
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&p); err != nil {
		return fmt.Errorf("a step is a button name or {\"button\", \"hold_ms\", \"wait_ms\"}: %w", err)
	}
	*s = Step(p)
	return nil
}

// buttonAliases are names people and assistants use for a button.
var buttonAliases = map[string]ps5.Button{"share": ps5.ButtonCreate, "x": ps5.ButtonCross}

// ParseButton turns a button name into a Button: case does not matter, and "share" is the PS5's "create" button.
func ParseButton(name string) (ps5.Button, error) {
	n := strings.ToLower(strings.TrimSpace(name))
	if b, ok := buttonAliases[n]; ok {
		return b, nil
	}
	for _, b := range ps5.Buttons {
		if string(b) == n {
			return b, nil
		}
	}
	return "", fmt.Errorf("%q is not a button: use one of %s", name, buttonList())
}

func buttonList() string {
	names := make([]string, len(ps5.Buttons))
	for i, b := range ps5.Buttons {
		names[i] = string(b)
	}
	return strings.Join(names, ", ")
}

// Limits of a step and of a macro, so a typo cannot hold a console busy for minutes.
const (
	MaxSteps     = 20
	MaxHoldMS    = 3000
	MaxStepWait  = 5000
	maxHomeWait  = 10000
	maxKeyboard  = 30000
	maxResults   = 10000
	maxVerify    = 40000
	minPollEvery = 10
	maxPollEvery = 5000
)

// MaxResultCross caps the cross presses of the result path: search results mix installed games with PlayStation
// Store items, where one cross opens the item's page and the next ones could reach Purchase.
const MaxResultCross = 2

// Check validates the step and returns it with the button normalized.
func (s Step) Check() (Step, error) {
	b, err := ParseButton(string(s.Button))
	if err != nil {
		return Step{}, err
	}
	s.Button = b
	if s.HoldMS < 0 || s.HoldMS > MaxHoldMS {
		return Step{}, fmt.Errorf("hold_ms of %s must be 0 to %d, not %d", b, MaxHoldMS, s.HoldMS)
	}
	if s.WaitMS < 0 || s.WaitMS > MaxStepWait {
		return Step{}, fmt.Errorf("wait_ms of %s must be 0 to %d, not %d", b, MaxStepWait, s.WaitMS)
	}
	return s, nil
}

// Macro is how ps5_launch gets from the home screen to a game. See docs/PLAN.md section 3.4. Zero fields mean
// "the default"; the paths are button presses, the timings are milliseconds.
type Macro struct {
	// SearchPath goes from the home screen to the search field and opens it (it ends with the press that opens it).
	SearchPath []Step `json:"search_path"`
	// ResultPath goes from the submitted search to the game's start (it ends with the press that starts it).
	ResultPath []Step `json:"result_path"`
	// HomeWaitMS is the pause after "go home", for the home screen to settle.
	HomeWaitMS int `json:"home_wait_ms"`
	// KeyboardTimeoutMS is how long to wait for the on-screen keyboard after SearchPath.
	KeyboardTimeoutMS int `json:"keyboard_timeout_ms"`
	// ResultsWaitMS is the pause after the search is submitted, for the results to load.
	ResultsWaitMS int `json:"results_wait_ms"`
	// VerifyTimeoutMS is how long to wait, after ResultPath, for the console to report the game running.
	VerifyTimeoutMS int `json:"verify_timeout_ms"`
	// PollIntervalMS is the pause between those checks.
	PollIntervalMS int `json:"poll_interval_ms"`
}

// DefaultMacro is the launch path before anybody calibrates it. On the PS5 home screen triangle moves the focus
// straight to the search icon (the magnifying glass at the top right), and cross opens the search with its on-screen
// keyboard; this is the shortcut the PS5 guides of the gaming press describe, and it does not depend on where the
// focus was. On the results, cross presses the first one. The owner tunes it on the real console with
// ps5_macro_set.
func DefaultMacro() Macro {
	return Macro{
		SearchPath:        []Step{{Button: ps5.ButtonTriangle, WaitMS: 500}, {Button: ps5.ButtonCross}},
		ResultPath:        []Step{{Button: ps5.ButtonCross}},
		HomeWaitMS:        2000,
		KeyboardTimeoutMS: 10000,
		ResultsWaitMS:     3000,
		VerifyTimeoutMS:   20000,
		PollIntervalMS:    1000,
	}
}

// WithDefaults returns m with every zero field replaced by its default.
func (m Macro) WithDefaults() Macro {
	d := DefaultMacro()
	if len(m.SearchPath) == 0 {
		m.SearchPath = d.SearchPath
	}
	if len(m.ResultPath) == 0 {
		m.ResultPath = d.ResultPath
	}
	for _, f := range []struct{ v, def *int }{
		{&m.HomeWaitMS, &d.HomeWaitMS}, {&m.KeyboardTimeoutMS, &d.KeyboardTimeoutMS},
		{&m.ResultsWaitMS, &d.ResultsWaitMS}, {&m.VerifyTimeoutMS, &d.VerifyTimeoutMS},
		{&m.PollIntervalMS, &d.PollIntervalMS},
	} {
		if *f.v == 0 {
			*f.v = *f.def
		}
	}
	return m
}

// Validate checks the buttons, the limits and the timings; it also normalizes the buttons ("Share" becomes
// "create"), so call it on the macro it will store.
func (m *Macro) Validate() error {
	var err error
	if m.SearchPath, err = checkPath("search_path", m.SearchPath); err != nil {
		return err
	}
	if m.ResultPath, err = checkPath("result_path", m.ResultPath); err != nil {
		return err
	}
	crosses := 0
	for _, s := range m.ResultPath {
		if s.Button == ps5.ButtonCross {
			crosses++
		}
	}
	if crosses > MaxResultCross {
		return fmt.Errorf("result_path presses cross %d times, and at most %d are allowed: search results mix "+
			"installed games with PlayStation Store items, and more presses on a Store item could reach Purchase",
			crosses, MaxResultCross)
	}
	for _, f := range []struct {
		name     string
		v        int
		min, max int
	}{
		{"home_wait_ms", m.HomeWaitMS, 0, maxHomeWait},
		{"keyboard_timeout_ms", m.KeyboardTimeoutMS, 1, maxKeyboard},
		{"results_wait_ms", m.ResultsWaitMS, 0, maxResults},
		{"verify_timeout_ms", m.VerifyTimeoutMS, 1, maxVerify},
		{"poll_interval_ms", m.PollIntervalMS, minPollEvery, maxPollEvery},
	} {
		if f.v < f.min || f.v > f.max {
			return fmt.Errorf("%s must be %d to %d, not %d", f.name, f.min, f.max, f.v)
		}
	}
	return nil
}

func checkPath(name string, steps []Step) ([]Step, error) {
	if len(steps) == 0 || len(steps) > MaxSteps {
		return nil, fmt.Errorf("%s needs 1 to %d steps, not %d", name, MaxSteps, len(steps))
	}
	out := make([]Step, len(steps))
	for i, s := range steps {
		c, err := s.Check()
		if err != nil {
			return nil, fmt.Errorf("%s step %d: %w", name, i+1, err)
		}
		out[i] = c
	}
	return out, nil
}

// Duration helpers for the timings.

// HomeWait is the pause after "go home".
func (m Macro) HomeWait() time.Duration { return ms(m.HomeWaitMS) }

// KeyboardTimeout is how long to wait for the keyboard.
func (m Macro) KeyboardTimeout() time.Duration { return ms(m.KeyboardTimeoutMS) }

// ResultsWait is the pause after the search is submitted.
func (m Macro) ResultsWait() time.Duration { return ms(m.ResultsWaitMS) }

// VerifyTimeout is how long to wait for the game to run.
func (m Macro) VerifyTimeout() time.Duration { return ms(m.VerifyTimeoutMS) }

// PollInterval is the pause between status checks.
func (m Macro) PollInterval() time.Duration { return ms(m.PollIntervalMS) }

func ms(n int) time.Duration { return time.Duration(n) * time.Millisecond }
