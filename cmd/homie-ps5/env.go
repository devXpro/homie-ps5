package main

import (
	"context"

	"github.com/devXpro/homie-ps5/internal/store"
	"github.com/devXpro/homie-ps5/internal/tools"
	"github.com/devXpro/homie-ps5/ps5"
)

// newEnv builds the real environment of the tools around the store. This is the one place where the Remote Play
// Console (internal/console) and the PSN client (internal/psn) plug in; until they do, the console is a stub that
// says so and PSN linking is off (Env.PSN stays nil).
func newEnv(st *store.Store) tools.Env {
	return tools.Env{Store: st, Console: notImplemented{}}
}

// notImplemented is the Console of a build that cannot talk to a console yet.
type notImplemented struct{}

var errNotImplemented = &ps5.UserError{Msg: "Talking to the console is not implemented yet in this build."}

func (notImplemented) Discover(context.Context) ([]ps5.Host, error) { return nil, errNotImplemented }
func (notImplemented) Status(context.Context, string) (ps5.Host, error) {
	return ps5.Host{}, errNotImplemented
}
func (notImplemented) Register(context.Context, string, string, string) (ps5.Credentials, error) {
	return ps5.Credentials{}, errNotImplemented
}
func (notImplemented) Wake(context.Context, string, ps5.Credentials) error { return errNotImplemented }
func (notImplemented) Standby(context.Context, string, ps5.Credentials) error {
	return errNotImplemented
}
func (notImplemented) Home(context.Context, string, ps5.Credentials) error { return errNotImplemented }
func (notImplemented) Press(context.Context, string, ps5.Credentials, []tools.Step) error {
	return errNotImplemented
}
func (notImplemented) Type(context.Context, string, ps5.Credentials, string, bool) error {
	return errNotImplemented
}
func (notImplemented) WaitKeyboard(context.Context, string, ps5.Credentials) error {
	return errNotImplemented
}
func (notImplemented) Screenshot(context.Context, string, ps5.Credentials) ([]byte, error) {
	return nil, errNotImplemented
}
