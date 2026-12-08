package store

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/devXpro/homie-ps5/ps5"
)

// Step is one controller press: a tap, or a hold, and a pause after it. In JSON it is {"button":"down","hold_ms":0,
// "wait_ms":300}, or just the button name as a string.
type Step struct {
	Button ps5.Button `json:"button"`
	HoldMS int        `json:"hold_ms,omitempty"` // 0 = a tap
	WaitMS int        `json:"wait_ms,omitempty"` // 0 = paced by the video stream (350 ms without a signal)
}

// UnmarshalJSON accepts a plain button name or an object; the object may not carry unknown fields, so a typo in a
// press is an error instead of a silently ignored setting.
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

// Limits of a step, so a typo cannot hold a console busy for minutes.
const (
	MaxHoldMS   = 3000
	MaxStepWait = 5000
)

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
