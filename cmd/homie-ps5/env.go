package main

import (
	"os"

	"github.com/devXpro/homie-ps5/internal/console"
	"github.com/devXpro/homie-ps5/internal/psn"
	"github.com/devXpro/homie-ps5/internal/store"
	"github.com/devXpro/homie-ps5/internal/tools"
)

// envLoginPasscode names the environment variable with the login passcode of the console's user, for a PS5 that asks
// for one over Remote Play; without it such a console gets a sentence that says to turn the passcode off.
const envLoginPasscode = "HOMIE_PS5_LOGIN_PASSCODE" //nolint:gosec // G101: the name of a variable, not a credential

// newEnv builds the real environment of the tools around the store: the Remote Play console (internal/console) and
// the PSN client (internal/psn). The console logs through slog.Default() at the time of each call, so -v, which is
// set up after newEnv, shows the protocol steps.
func newEnv(st *store.Store) tools.Env {
	return tools.Env{
		Store:   st,
		Console: console.New(console.Config{LoginPasscode: os.Getenv(envLoginPasscode)}),
		PSN:     psn.NewAdapter(psn.New(psn.Config{})),
	}
}
