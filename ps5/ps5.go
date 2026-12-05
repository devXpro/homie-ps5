// Package ps5 holds the types shared by the Remote Play packages and the plugin. It has no dependency on Homie.
package ps5

import (
	"encoding/hex"
	"errors"
	"strings"
)

// State of a console as discovery sees it.
type State string

// Console states.
const (
	StateOn      State = "on"      // answered 200 Ok
	StateStandby State = "standby" // answered 620 Server Standby (rest mode)
	StateOff     State = "off"     // did not answer
	StateUnknown State = "unknown" // answered with another status code
)

// Host is one discovery answer.
type Host struct {
	Addr              string // IPv4
	HostID            string // host-id, hex
	Name              string // host-name
	Type              string // host-type, "PS5"
	State             State
	SystemVersion     string
	RequestPort       int
	RunningAppTitleID string // empty when nothing runs or the console does not say
	RunningAppName    string
}

// Credentials are what registration returns and what wake and a session need. The store persists them.
// RegistKey, RPKey and APKey are secrets: never log them or put them in an error.
type Credentials struct {
	HostID    string // host-id from discovery, hex
	HostName  string // PS5-Nickname from registration, else host-name from discovery
	ServerMAC string // PS5-Mac as the console sends it, 12 hex digits
	RegistKey string // PS5-RegistKey as the console sends it: hex of ASCII hex digits; see DecodeRegistKey
	RPKeyType int    // RP-KeyType
	RPKey     []byte // RP-Key, 16 bytes, the "morning" of the session cipher
	APSSID    string
	APBSSID   string
	APKey     string
	APName    string
	AccountID string // PSN account ID, base64 of 8 bytes, as the owner entered it (normalized to padded standard base64)
}

// DecodeRegistKey returns the registration key as the 16 bytes a session authenticates with (chiaki-ng
// rp_regist_key, the plaintext of RP-Auth): the bytes of the RegistKey hex, padded with zeros. Those bytes are
// themselves ASCII hex digits, usually 8 (registKey "3265626635333964" is the key "2ebf539d"). The error never
// contains the key.
func DecodeRegistKey(registKey string) ([16]byte, error) {
	var key [16]byte
	b, err := hex.DecodeString(strings.TrimSpace(registKey))
	if err != nil {
		return key, errors.New("the registration key is not hex; register the console again")
	}
	if len(b) == 0 || len(b) > len(key) {
		return key, errors.New("the registration key has a wrong length; register the console again")
	}
	copy(key[:], b)
	return key, nil
}

// Button is a controller button.
type Button string

// Controller buttons. ButtonCreate is the PS5's "share" button.
const (
	ButtonUp       Button = "up"
	ButtonDown     Button = "down"
	ButtonLeft     Button = "left"
	ButtonRight    Button = "right"
	ButtonCross    Button = "cross"
	ButtonCircle   Button = "circle"
	ButtonSquare   Button = "square"
	ButtonTriangle Button = "triangle"
	ButtonL1       Button = "l1"
	ButtonR1       Button = "r1"
	ButtonL2       Button = "l2"
	ButtonR2       Button = "r2"
	ButtonL3       Button = "l3"
	ButtonR3       Button = "r3"
	ButtonOptions  Button = "options"
	ButtonCreate   Button = "create"
	ButtonPS       Button = "ps"
	ButtonTouchpad Button = "touchpad"
)

// Buttons lists every button in a stable order.
var Buttons = []Button{
	ButtonUp, ButtonDown, ButtonLeft, ButtonRight, ButtonCross, ButtonCircle, ButtonSquare, ButtonTriangle,
	ButtonL1, ButtonR1, ButtonL2, ButtonR2, ButtonL3, ButtonR3, ButtonOptions, ButtonCreate, ButtonPS, ButtonTouchpad,
}

// UserError is a failure the person can fix. Msg is one English sentence that says what to do; tools return it as
// an isError result.
type UserError struct{ Msg string }

func (e *UserError) Error() string { return e.Msg }
