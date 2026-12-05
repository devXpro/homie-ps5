// Ported from chiaki-ng lib/src/session.c (AGPL-3.0): the RP-Application-Reason codes and what they mean.

package session

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/devXpro/homie-ps5/ps5"
	"github.com/devXpro/homie-ps5/ps5/takion"
)

// RP-Application-Reason codes (chiaki-ng CHIAKI_RP_APPLICATION_REASON_*, pyremoteplay RPErrorHandler.Type).
const (
	reasonRegistFailed = 0x80108b09
	reasonInvalidPSNID = 0x80108b02
	reasonInUse        = 0x80108b10
	reasonCrash        = 0x80108b15
	reasonRPVersion    = 0x80108b11
	reasonUnknown      = 0x80108bff
)

// Errors in the chain of what Open and the commands return; the *ps5.UserError in the same chain is what a person
// reads.
var (
	// ErrRefused means the console refused a connection to 9295: Remote Play is not running there (rest mode, just
	// woken and not ready yet, or turned off in the settings).
	ErrRefused = errors.New("session: the console refused the connection")
	// ErrNoAnswer means a connect or an answer timed out.
	ErrNoAnswer = errors.New("session: the console did not answer")
	// ErrBusy means the console refused a session as in use (RP-Application-Reason 0x80108b10) or for an unknown
	// reason (0x80108bff). A PS5 answers so for another device's session, and also for about ten seconds after any
	// session ends, so a caller may try once more after a pause.
	ErrBusy = errors.New("session: the console's Remote Play is busy")
	// ErrNoKeyboard means a keyboard command came while no on-screen keyboard was open.
	ErrNoKeyboard = errors.New("session: no on-screen keyboard is open")
	// ErrClosed is what a closed session returns.
	ErrClosed = errors.New("session: closed")
)

// userCause is a *ps5.UserError with the error behind it: errors.As finds the sentence, errors.Is the cause.
type userCause struct {
	user  *ps5.UserError
	cause error
}

func (e *userCause) Error() string   { return e.user.Msg }
func (e *userCause) Unwrap() []error { return []error{e.user, e.cause} }

func userError(cause error, format string, args ...any) error {
	return &userCause{user: &ps5.UserError{Msg: fmt.Sprintf(format, args...)}, cause: cause}
}

// parseReason reads RP-Application-Reason as chiaki-ng's strtoul(value, NULL, 16) does: the hex digits at the
// start, "0x" allowed; no digits is 0.
func parseReason(text string) uint32 {
	s := strings.TrimSpace(text)
	if len(s) > 1 && s[0] == '0' && (s[1] == 'x' || s[1] == 'X') {
		s = s[2:]
	}
	end := 0
	for end < len(s) && strings.IndexByte("0123456789abcdefABCDEF", s[end]) >= 0 {
		end++
	}
	v, err := strconv.ParseUint(s[:end], 16, 32)
	if err != nil {
		return 0
	}
	return uint32(v & 0xffffffff)
}

// refusal is the error of a session init or ctrl answer that is not a success, by its RP-Application-Reason
// (chiaki_rp_application_reason_string and the quit reasons of session_thread_request_session).
func refusal(addr, stage string, r response) error {
	reasonText, _ := r.get("RP-Application-Reason")
	reason := parseReason(reasonText)
	cause := fmt.Errorf("session: %s answered HTTP %d, reason %#x", stage, r.code, reason)
	// A version mismatch, as session_thread_request_session sees it: the reason says so, or it is "unknown" and the
	// console names another version. chiaki-ng then retries with that version, but a PS5 knows only 1.0.
	version, haveVersion := r.get("RP-Version")
	if reason == reasonRPVersion || reason == reasonUnknown && haveVersion && version != rpVersion {
		return userError(cause, "The PS5 at %s refused Remote Play version %s (it named %q): update its system "+
			"software and try again.", addr, rpVersion, truncate(version))
	}
	switch reason {
	case reasonInUse:
		return userError(errors.Join(ErrBusy, cause), "Remote Play on the PS5 at %s is in use by another device (the "+
			"PS App, PS Remote Play or a PlayStation Portal), or a session ended only seconds ago: end that session or "+
			"wait ten seconds, then try again.", addr)
	case reasonUnknown:
		return userError(errors.Join(ErrBusy, cause), "The PS5 at %s refused the Remote Play session (reason %#x): "+
			"it may still be busy with a session that ended seconds ago, or another device uses Remote Play. Wait ten "+
			"seconds and try again; check that Remote Play is on (Settings > System > Remote Play) if this keeps "+
			"happening.", addr, reason)
	case reasonCrash:
		return userError(cause, "Remote Play on the PS5 at %s crashed: restart the PS5 and try again.", addr)
	case reasonRegistFailed, reasonInvalidPSNID:
		return userError(cause, "The PS5 at %s does not accept this registration any more: register the console again "+
			"(Settings > System > Remote Play > Link Device).", addr)
	}
	return userError(cause, "The PS5 at %s refused the Remote Play session (HTTP %d, reason %#x): check that Remote "+
		"Play is on (Settings > System > Remote Play > Enable Remote Play), and register the console again if this "+
		"keeps happening.", addr, r.code, reason)
}

// ended is the error of a session that the console or the network ended. A cause that is already ErrClosed or
// worded for a person stays as it is.
func ended(cause error) error {
	var ue *ps5.UserError
	if errors.Is(cause, ErrClosed) || errors.As(cause, &ue) {
		return cause
	}
	var de *takion.DisconnectError
	if errors.As(cause, &de) {
		if strings.EqualFold(de.Reason, "Server shutting down") {
			return userError(cause, "The PS5 ended the Remote Play session: it is going to rest mode or shutting down.")
		}
		return userError(cause, "The PS5 ended the Remote Play session (%q). Try again.", truncate(de.Reason))
	}
	if errors.Is(cause, errCtrlClosed) {
		return userError(cause, "The PS5 ended the Remote Play session: it went to rest mode, or another device "+
			"took Remote Play over. Try again.")
	}
	return userError(cause, "The Remote Play session with the PS5 broke off. Try again.")
}
