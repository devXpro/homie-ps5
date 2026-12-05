// Package ps5 holds the types shared by the Remote Play packages and the plugin. It has no dependency on Homie.
package ps5

// State of a console as discovery sees it.
type State string

// Console states.
const (
	StateOn      State = "on"      // answered 200 Ok
	StateStandby State = "standby" // answered 620 Server Standby (rest mode)
	StateOff     State = "off"     // did not answer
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
type Credentials struct {
	HostID    string // hex
	HostName  string
	ServerMAC string
	RegistKey string // RP-RegistKey as the console sends it (hex string)
	RPKeyType int
	RPKey     []byte // 16 bytes, the "morning"
	APSSID    string
	APBSSID   string
	APKey     string
	APName    string
	AccountID string // PSN account ID, base64 of 8 bytes, as the owner entered it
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
