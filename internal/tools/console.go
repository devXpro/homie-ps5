package tools

import (
	"context"
	"time"

	"github.com/devXpro/homie-ps5/internal/store"
	"github.com/devXpro/homie-ps5/ps5"
)

// Step is one press in a sequence.
type Step struct {
	Button ps5.Button
	Hold   time.Duration // 0 = a tap (~100 ms)
	// Wait is a fixed pause after the press. 0 paces it by the video stream: on as soon as the picture has changed
	// and settled, or after a safe default (350 ms) when the stream gives no signal.
	Wait time.Duration
	// Retry presses a step with Wait 0 once more when the stream shows that the press did not arrive; only for
	// presses whose repeat is harmless (moves and keys on a keyboard).
	Retry bool
}

// Console is everything the tools need from a PS5 on the LAN. internal/console implements it over Remote Play.
//
// A failure the person can fix is an error of type *ps5.UserError, which the tools turn into an isError result with
// its sentence; any other error is a bug and is worded as "did not do it".
type Console interface {
	Discover(ctx context.Context) ([]ps5.Host, error)
	Status(ctx context.Context, addr string) (ps5.Host, error)
	Register(ctx context.Context, addr, accountID, pin string) (ps5.Credentials, error)
	Wake(ctx context.Context, addr string, c ps5.Credentials) error // returns once the console answers On, or ctx ends
	Standby(ctx context.Context, addr string, c ps5.Credentials) error
	Home(ctx context.Context, addr string, c ps5.Credentials) error
	Press(ctx context.Context, addr string, c ps5.Credentials, steps []Step) error
	Screenshot(ctx context.Context, addr string, c ps5.Credentials) ([]byte, error) // JPEG, ~1280x720
}

// PSN is the PSN side: linking an account and listing its games. internal/psn implements it. The link lives in the
// store (store.PSN), which the tools save after Link and, when Games returns a changed link (refreshed tokens), after
// Games.
type PSN interface {
	// Link signs in with an npsso token and returns the link to store, with the account ID filled in. The error is a
	// *ps5.UserError when the token is wrong or expired. The token must not appear in the link's errors.
	Link(ctx context.Context, npsso string) (store.PSN, error)
	// Games lists the games of the linked account. It returns the link to keep: the one it was given, or one with
	// refreshed tokens.
	Games(ctx context.Context, link store.PSN) ([]store.Game, store.PSN, error)
}

// Env is everything the tools touch. The serve command and the CLI build one; tests build one around fakes.
type Env struct {
	Store   *store.Store
	Console Console
	// PSN is nil when this build cannot talk to PSN: ps5_psn_link then says so, and ps5_apps lists only the apps the
	// plugin has seen.
	PSN PSN
}
