// Ported from chiaki-ng lib/src/feedback.c (AGPL-3.0).

package takion

import (
	"encoding/binary"
	"errors"
	"math"
)

// Feedback state sizes (feedback.h).
const (
	feedbackStateSizeV9  = 0x19
	feedbackStateSizeV12 = 0x1c
)

const (
	gyroMin  float32 = -30
	gyroMax  float32 = 30
	accelMin float32 = -5
	accelMax float32 = 5
)

// sqrt1_2 is M_SQRT1_2, a double; feedback.c mixes it with floats, so it stays a float64 variable here to keep the
// same roundings.
var sqrt1_2 = 0.70710678118654752440

// compressQuat packs the orientation quaternion into 32 bits: the sign and index of the largest component, then the
// other three in 9 bits each (compress_quat).
func compressQuat(q [4]float32) uint32 {
	largest := 0
	for i := 1; i < 4; i++ {
		if math.Abs(float64(q[i])) > math.Abs(float64(q[largest])) {
			largest = i
		}
	}
	var r uint32
	if q[largest] < 0 {
		r = 1
	}
	r |= uint32(largest&3) << 1 // largest is 0..3
	for i := range 3 {
		qi := i
		if i >= largest {
			qi = i + 1
		}
		v := q[qi]
		if float64(v) < -sqrt1_2 {
			v = float32(-sqrt1_2)
		}
		if float64(v) > sqrt1_2 {
			v = float32(sqrt1_2)
		}
		v = float32(float64(v) + sqrt1_2)
		v = float32(float64(v) * (float64(float32(0x1ff)) / (float64(float32(2)) * sqrt1_2)))
		r |= uint32(v) << (3 + i*9)
	}
	return r
}

// scale16 maps a float from [min, max] to 0..0xffff in float arithmetic, then truncates like a C cast through int.
func scale16(v, minV, maxV float32) uint16 {
	f := float32(float32(0xffff)*float32(v-minV)) / (maxV - minV)
	return uint16(int32(f) & 0xffff)
}

// formatFeedbackStateV9 writes the 25-byte feedback state of protocol 9 (chiaki_feedback_state_format_v9). Gyro and
// accelerometer values go little-endian, the sticks big-endian.
func formatFeedbackStateV9(buf []byte, s *ControllerState) {
	buf[0] = 0xa0
	binary.LittleEndian.PutUint16(buf[0x1:], scale16(s.GyroX, gyroMin, gyroMax))
	binary.LittleEndian.PutUint16(buf[0x3:], scale16(s.GyroY, gyroMin, gyroMax))
	binary.LittleEndian.PutUint16(buf[0x5:], scale16(s.GyroZ, gyroMin, gyroMax))
	binary.LittleEndian.PutUint16(buf[0x7:], scale16(s.AccelX, accelMin, accelMax))
	binary.LittleEndian.PutUint16(buf[0x9:], scale16(s.AccelY, accelMin, accelMax))
	binary.LittleEndian.PutUint16(buf[0xb:], scale16(s.AccelZ, accelMin, accelMax))
	binary.LittleEndian.PutUint32(buf[0xd:], compressQuat([4]float32{s.OrientX, s.OrientY, s.OrientZ, s.OrientW}))
	binary.BigEndian.PutUint16(buf[0x11:], uint16(int32(s.LeftX)&0xffff))
	binary.BigEndian.PutUint16(buf[0x13:], uint16(int32(s.LeftY)&0xffff))
	binary.BigEndian.PutUint16(buf[0x15:], uint16(int32(s.RightX)&0xffff))
	binary.BigEndian.PutUint16(buf[0x17:], uint16(int32(s.RightY)&0xffff))
}

// formatFeedbackStateV12 writes the 28-byte feedback state of protocol 12, the PS5's
// (chiaki_feedback_state_format_v12).
func formatFeedbackStateV12(buf []byte, s *ControllerState) {
	formatFeedbackStateV9(buf, s)
	buf[0x19] = 0
	buf[0x1a] = 0
	buf[0x1b] = 1
}

// historyEvent is one button or touch event of the feedback history, 2 to 5 bytes.
type historyEvent struct {
	buf [5]byte
	len int
}

func (e *historyEvent) bytes() []byte { return e.buf[:e.len] }

var errUnknownButton = errors.New("takion: no history event for this button")

// buttonEvent returns the history event of a button change (chiaki_feedback_history_event_set_button). state is 0
// for released, 0xff for pressed, anything between for the analog triggers. Some buttons carry the state as a third
// byte, others in the second.
func buttonEvent(mask uint32, state uint8) (historyEvent, error) {
	e := historyEvent{len: 2}
	e.buf[0] = 0x80
	pick := func(pressed, released byte) historyEvent {
		e.buf[1] = released
		if state != 0 {
			e.buf[1] = pressed
		}
		return e
	}
	switch mask {
	case MaskCross:
		e.buf[1] = 0x88
	case MaskCircle:
		e.buf[1] = 0x89
	case MaskSquare:
		e.buf[1] = 0x8a
	case MaskTriangle:
		e.buf[1] = 0x8b
	case MaskLeft:
		e.buf[1] = 0x82
	case MaskRight:
		e.buf[1] = 0x83
	case MaskUp:
		e.buf[1] = 0x80
	case MaskDown:
		e.buf[1] = 0x81
	case MaskL1:
		e.buf[1] = 0x84
	case MaskR1:
		e.buf[1] = 0x85
	case MaskL2:
		e.buf[1] = 0x86
	case MaskR2:
		e.buf[1] = 0x87
	case MaskL3:
		return pick(0xaf, 0x8f), nil
	case MaskR3:
		return pick(0xb0, 0x90), nil
	case MaskOptions:
		return pick(0xac, 0x8c), nil
	case MaskCreate:
		return pick(0xad, 0x8d), nil
	case MaskTouchpad:
		return pick(0xb1, 0x91), nil
	case MaskPS:
		return pick(0xae, 0x8e), nil
	default:
		return e, errUnknownButton
	}
	e.buf[2] = state
	e.len = 3
	return e, nil
}

// touchEvent returns the history event of a finger going down, moving or going up
// (chiaki_feedback_history_event_set_touchpad).
func touchEvent(down bool, pointerID int8, x, y uint16) historyEvent {
	e := historyEvent{len: 5}
	e.buf[0] = 0xc0
	if down {
		e.buf[0] = 0xd0
	}
	e.buf[1] = byte(int16(pointerID) & 0x7f)
	e.buf[2] = uint8(x >> 4 & 0xff)
	e.buf[3] = uint8((x&0xf)<<4) | uint8(y>>8&0xff)
	e.buf[4] = uint8(y & 0xff)
	return e
}

// historyBuffer is the ring of the most recent history events, newest first (chiaki ChiakiFeedbackHistoryBuffer).
type historyBuffer struct {
	events []historyEvent
	begin  int
	len    int
}

func newHistoryBuffer(size int) *historyBuffer {
	return &historyBuffer{events: make([]historyEvent, size)}
}

// push puts an event in front, dropping the oldest when the ring is full.
func (h *historyBuffer) push(e historyEvent) {
	size := len(h.events)
	h.begin = (h.begin + size - 1) % size
	h.len++
	if h.len >= size {
		h.len = size
	}
	h.events[h.begin] = e
}

// format writes the events newest first (chiaki_feedback_history_buffer_format).
func (h *historyBuffer) format() []byte {
	var out []byte
	for i := range h.len {
		out = append(out, h.events[(h.begin+i)%len(h.events)].bytes()...)
	}
	return out
}

// recordState pushes the events for the change from prev to now in the order a real controller makes them: button
// releases, touch changes, button presses, then the triggers. pushed runs after every event, because the console
// takes only one new event from each history packet (chiaki_feedback_history_buffer_record_state).
func (h *historyBuffer) recordState(prev, now *ControllerState, pushed func()) bool {
	recorded := false
	push := func(e historyEvent) {
		h.push(e)
		recorded = true
		if pushed != nil {
			pushed()
		}
	}
	buttons := func(pressed bool) {
		for i := range buttonsCount {
			mask := uint32(1) << i
			was, is := prev.Buttons&mask != 0, now.Buttons&mask != 0
			if was == is || is != pressed {
				continue
			}
			var state uint8
			if is {
				state = 0xff
			}
			e, err := buttonEvent(mask, state)
			if err != nil {
				continue
			}
			push(e)
		}
	}

	buttons(false)
	for i := range touchesMax {
		p, n := prev.Touches[i], now.Touches[i]
		switch {
		case p.ID != n.ID && p.ID >= 0:
			push(touchEvent(false, p.ID, p.X, p.Y))
		case n.ID >= 0 && (p.ID != n.ID || p.X != n.X || p.Y != n.Y):
			push(touchEvent(true, n.ID, n.X, n.Y))
		}
	}
	buttons(true)
	analog := func(mask uint32, was, is uint8) {
		if was == is {
			return
		}
		if e, err := buttonEvent(mask, is); err == nil {
			push(e)
		}
	}
	analog(MaskL2, prev.L2, now.L2)
	analog(MaskR2, prev.R2, now.R2)
	return recorded
}
