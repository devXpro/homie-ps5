// Ported from chiaki-ng lib/src/controller.c (AGPL-3.0).

package takion

import (
	"fmt"

	"github.com/devXpro/homie-ps5/ps5"
)

// Button bits of ControllerState.Buttons (chiaki ChiakiControllerButton). MaskL2 and MaskR2 are chiaki's analog
// buttons: they never go into Buttons; the triggers are ControllerState.L2 and R2.
const (
	MaskCross    uint32 = 1 << 0
	MaskCircle   uint32 = 1 << 1 // chiaki MOON
	MaskSquare   uint32 = 1 << 2 // chiaki BOX
	MaskTriangle uint32 = 1 << 3 // chiaki PYRAMID
	MaskLeft     uint32 = 1 << 4
	MaskRight    uint32 = 1 << 5
	MaskUp       uint32 = 1 << 6
	MaskDown     uint32 = 1 << 7
	MaskL1       uint32 = 1 << 8
	MaskR1       uint32 = 1 << 9
	MaskL3       uint32 = 1 << 10
	MaskR3       uint32 = 1 << 11
	MaskOptions  uint32 = 1 << 12
	MaskCreate   uint32 = 1 << 13 // chiaki SHARE
	MaskTouchpad uint32 = 1 << 14 // the touchpad click
	MaskPS       uint32 = 1 << 15
	MaskL2       uint32 = 1 << 16
	MaskR2       uint32 = 1 << 17
)

const (
	buttonsCount = 16 // CHIAKI_CONTROLLER_BUTTONS_COUNT
	touchesMax   = 2
	touchIDMask  = 0x7f
)

var buttonMasks = map[ps5.Button]uint32{
	ps5.ButtonUp:       MaskUp,
	ps5.ButtonDown:     MaskDown,
	ps5.ButtonLeft:     MaskLeft,
	ps5.ButtonRight:    MaskRight,
	ps5.ButtonCross:    MaskCross,
	ps5.ButtonCircle:   MaskCircle,
	ps5.ButtonSquare:   MaskSquare,
	ps5.ButtonTriangle: MaskTriangle,
	ps5.ButtonL1:       MaskL1,
	ps5.ButtonR1:       MaskR1,
	ps5.ButtonL2:       MaskL2,
	ps5.ButtonR2:       MaskR2,
	ps5.ButtonL3:       MaskL3,
	ps5.ButtonR3:       MaskR3,
	ps5.ButtonOptions:  MaskOptions,
	ps5.ButtonCreate:   MaskCreate,
	ps5.ButtonPS:       MaskPS,
	ps5.ButtonTouchpad: MaskTouchpad,
}

// ButtonMask returns the mask of a button; ok is false for a name that is not a button.
func ButtonMask(b ps5.Button) (mask uint32, ok bool) {
	mask, ok = buttonMasks[b]
	return mask, ok
}

// Touch is a finger on the touchpad. ID is -1 when the slot is free.
type Touch struct {
	X, Y uint16 // X up to 1920, Y up to 942
	ID   int8
}

// ControllerState is the whole state of the virtual controller (chiaki ChiakiControllerState). Start from
// IdleControllerState: its zero value is not idle (the accelerometer reads gravity and the orientation is the
// identity quaternion).
type ControllerState struct {
	Buttons                            uint32 // Mask* bits, without MaskL2 and MaskR2
	L2, R2                             uint8  // triggers, 0 to 0xff
	LeftX, LeftY, RightX, RightY       int16  // sticks
	TouchIDNext                        uint8
	Touches                            [touchesMax]Touch
	GyroX, GyroY, GyroZ                float32
	AccelX, AccelY, AccelZ             float32
	OrientX, OrientY, OrientZ, OrientW float32
}

// IdleControllerState is a controller nobody touches (chiaki_controller_state_set_idle).
func IdleControllerState() ControllerState {
	return ControllerState{
		Touches: [touchesMax]Touch{{ID: -1}, {ID: -1}},
		AccelY:  1,
		OrientW: 1,
	}
}

// Press holds a button down: its bit, or the full trigger for l2 and r2.
func (s *ControllerState) Press(b ps5.Button) error {
	return s.set(b, true)
}

// Release lets a button go.
func (s *ControllerState) Release(b ps5.Button) error {
	return s.set(b, false)
}

func (s *ControllerState) set(b ps5.Button, down bool) error {
	mask, ok := ButtonMask(b)
	if !ok {
		return fmt.Errorf("takion: %q is not a controller button", b)
	}
	var trigger uint8
	if down {
		trigger = 0xff
	}
	switch mask {
	case MaskL2:
		s.L2 = trigger
	case MaskR2:
		s.R2 = trigger
	default:
		if down {
			s.Buttons |= mask
		} else {
			s.Buttons &^= mask
		}
	}
	return nil
}

// StartTouch puts a finger down and returns its ID, or -1 when both slots are taken
// (chiaki_controller_state_start_touch).
func (s *ControllerState) StartTouch(x, y uint16) int8 {
	for i := range s.Touches {
		t := &s.Touches[i]
		if t.ID < 0 {
			t.ID = int8(s.TouchIDNext & touchIDMask)
			s.TouchIDNext = (s.TouchIDNext + 1) & touchIDMask
			t.X, t.Y = x, y
			return t.ID
		}
	}
	return -1
}

// StopTouch lifts the finger with the ID (chiaki_controller_state_stop_touch).
func (s *ControllerState) StopTouch(id uint8) {
	for i := range s.Touches {
		if int(s.Touches[i].ID) == int(id) {
			s.Touches[i].ID = -1
			return
		}
	}
}

// SetTouchPos moves the finger with the ID (chiaki_controller_state_set_touch_pos).
func (s *ControllerState) SetTouchPos(id uint8, x, y uint16) {
	id &= touchIDMask
	for i := range s.Touches {
		if int(s.Touches[i].ID) == int(id) {
			s.Touches[i].X, s.Touches[i].Y = x, y
			return
		}
	}
}

// Equal compares two states the way chiaki_controller_state_equals does: positions of free touch slots and the
// next touch ID do not count, motion values match within 1e-7.
func (s *ControllerState) Equal(o *ControllerState) bool {
	if s.Buttons != o.Buttons || s.L2 != o.L2 || s.R2 != o.R2 ||
		s.LeftX != o.LeftX || s.LeftY != o.LeftY || s.RightX != o.RightX || s.RightY != o.RightY {
		return false
	}
	for i := range s.Touches {
		a, b := s.Touches[i], o.Touches[i]
		if a.ID != b.ID {
			return false
		}
		if a.ID >= 0 && (a.X != b.X || a.Y != b.Y) {
			return false
		}
	}
	return s.motionEqual(o)
}

// motionEqual is chiaki's CHECKF over the gyro, accelerometer and orientation.
func (s *ControllerState) motionEqual(o *ControllerState) bool {
	a := [...]float32{s.GyroX, s.GyroY, s.GyroZ, s.AccelX, s.AccelY, s.AccelZ, s.OrientX, s.OrientY, s.OrientZ, s.OrientW}
	b := [...]float32{o.GyroX, o.GyroY, o.GyroZ, o.AccelX, o.AccelY, o.AccelZ, o.OrientX, o.OrientY, o.OrientZ, o.OrientW}
	const eps = float32(0.0000001)
	for i := range a {
		if a[i] < b[i]-eps || a[i] > b[i]+eps {
			return false
		}
	}
	return true
}

// feedbackEqual reports whether nothing the feedback state carries changed: sticks and motion
// (controller_state_equals_for_feedback_state).
func (s *ControllerState) feedbackEqual(o *ControllerState) bool {
	return s.LeftX == o.LeftX && s.LeftY == o.LeftY && s.RightX == o.RightX && s.RightY == o.RightY &&
		s.motionEqual(o)
}
