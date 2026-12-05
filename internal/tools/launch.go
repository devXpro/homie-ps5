package tools

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"unicode"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/devXpro/homie-ps5/internal/store"
	"github.com/devXpro/homie-ps5/ps5"
)

// launch runs the launch macro (docs/PLAN.md section 3.4): wake if needed, home, the search path, wait for the
// keyboard, type the name, the result path, then poll the console until it reports the app running. Every step logs
// at DEBUG, so a live run shows where it went wrong.
func (h *handlers) launch(ctx context.Context, req *mcp.CallToolRequest, in launchArgs) (result, any, error) {
	name := strings.TrimSpace(in.Name)
	if name == "" {
		return failed("Say which game or app to launch in name.")
	}
	if len([]rune(name)) > maxText {
		return failed("The name is longer than %d characters.", maxText)
	}
	c, r := h.pick(in.PS5)
	if r != nil {
		return r, nil, nil
	}
	macro, err := h.env.Store.Macro()
	if err != nil {
		return failed("Could not read the launch macro: %v.", err)
	}
	log := slog.With("console", c.ID, "app", name)

	host, err := h.status(ctx, c, statusTimeout)
	if err != nil {
		return explain(c, err), nil, nil
	}
	log.Debug("launch: status", "state", host.State, "running", host.RunningAppName)
	if host.State == ps5.StateOn && sameTitle(host.RunningAppName, name) {
		h.remember(c, host)
		return done(fmt.Sprintf("%s is already running on %s.", host.RunningAppName, c.Name),
			map[string]any{"ps5": c.ID, "running_app": host.RunningAppName})
	}
	if host.State != ps5.StateOn {
		progress(ctx, req, "Waking the console", "Включаю приставку")
		log.Debug("launch: waking")
		if r := h.wakeUp(ctx, c); r != nil {
			return r, nil, nil
		}
	}

	step := func(what string, fn func() error) result {
		log.Debug("launch: " + what)
		if err := fn(); err != nil {
			log.Debug("launch: "+what+" failed", "err", err)
			return explain(c, err)
		}
		return nil
	}
	con, addr, creds := h.env.Console, c.Addr, c.Credentials

	progress(ctx, req, "Opening the search", "Открываю поиск")
	if r := step("home", func() error { return con.Home(ctx, addr, creds) }); r != nil {
		return r, nil, nil
	}
	if err := sleep(ctx, macro.HomeWait()); err != nil {
		return explain(c, err), nil, nil
	}
	if r := step("search path", func() error { return con.Press(ctx, addr, creds, toSteps(macro.SearchPath)) }); r != nil {
		return r, nil, nil
	}
	kctx, cancel := context.WithTimeout(ctx, macro.KeyboardTimeout())
	err = con.WaitKeyboard(kctx, addr, creds)
	cancel()
	log.Debug("launch: wait for the keyboard", "err", err)
	switch {
	case err == nil:
	case ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded):
		return failed("The on-screen keyboard did not open after the search path of the launch macro, so nothing was "+
			"typed. Look at ps5_screenshot: if %s does not show the search with its keyboard, fix the path with "+
			"ps5_macro_set; if it does, the console did not report its keyboard over Remote Play, and typing cannot "+
			"work on it.", c.Name)
	default:
		return explain(c, err), nil, nil
	}

	progress(ctx, req, "Searching for "+name, "Ищу «"+name+"»")
	if r := step("type the name", func() error { return con.Type(ctx, addr, creds, name, true) }); r != nil {
		return r, nil, nil
	}
	if err := sleep(ctx, macro.ResultsWait()); err != nil {
		return explain(c, err), nil, nil
	}
	// The result path goes one press at a time, so that a Store page that opened stops it before a press lands on
	// Purchase.
	for i := range macro.ResultPath {
		if i > 0 {
			if host, err := h.status(ctx, c, statusTimeout); err == nil && isStore(host) {
				log.Debug("launch: the PlayStation Store is open, stopping", "presses", i, "running", host.RunningAppName)
				return fail("The launch stopped after %d of the %d presses of the result path: %s shows the "+
					"PlayStation Store, so the search result was a Store item and not an installed game. Nothing more "+
					"was pressed. Check the name, or fix the result path with ps5_macro_set.", i, len(macro.ResultPath),
					c.Name), map[string]any{"ps5": c.ID}, nil
			}
		}
		if r := step(fmt.Sprintf("result path %d/%d", i+1, len(macro.ResultPath)), func() error {
			return con.Press(ctx, addr, creds, toSteps(macro.ResultPath[i:i+1]))
		}); r != nil {
			return r, nil, nil
		}
	}

	progress(ctx, req, "Waiting for the game to start", "Жду запуска игры")
	last, ok, err := h.waitRunning(ctx, c, name, macro)
	if err != nil {
		return explain(c, err), nil, nil
	}
	if ok {
		app := store.App{TitleID: last.RunningAppTitleID, Name: last.RunningAppName, LastLaunched: h.env.now()}
		if err := h.env.Store.RememberApp(c.ID, app); err != nil {
			log.Warn("could not remember the launched app", "err", err)
		}
		return done(fmt.Sprintf("Launched %s on %s.", last.RunningAppName, c.Name),
			map[string]any{"ps5": c.ID, "running_app": last.RunningAppName})
	}
	h.remember(c, last)
	data := map[string]any{"ps5": c.ID}
	if last.State == ps5.StateOn && last.RunningAppName != "" {
		data["running_app"] = last.RunningAppName
	}
	return mismatch(c, name, last), data, nil
}

// waitRunning polls the console until it reports an app that matches name, for as long as the macro allows. It
// returns the last answer and whether it matched; the error is the caller's context ending.
func (h *handlers) waitRunning(ctx context.Context, c store.Console, name string, macro store.Macro) (ps5.Host, bool, error) {
	vctx, cancel := context.WithTimeout(ctx, macro.VerifyTimeout())
	defer cancel()
	var last ps5.Host
	for {
		host, err := h.env.Console.Status(vctx, c.Addr)
		slog.Debug("launch: poll", "console", c.ID, "state", host.State, "running", host.RunningAppName, "err", err)
		if err == nil {
			last = host
			if host.State == ps5.StateOn && sameTitle(host.RunningAppName, name) {
				return host, true, nil
			}
		}
		if err := sleep(vctx, macro.PollInterval()); err != nil {
			return last, false, ctx.Err() // nil when only the macro's own limit ended
		}
	}
}

// mismatch is the result of a launch that ended with something else running (or nothing).
func mismatch(c store.Console, name string, last ps5.Host) result {
	switch {
	case last.State == ps5.StateOn && last.RunningAppName != "":
		return fail("The launch path ran, but %s is running %s, not %q. The first search result was probably "+
			"something else: fix the launch path with ps5_macro_set, or try a more exact name.", c.Name, last.RunningAppName, name)
	case last.State == ps5.StateOn:
		return fail("The launch path ran, but %s does not report any app running. The game may still be loading; "+
			"check with ps5_status, or fix the launch path with ps5_macro_set.", c.Name)
	}
	return fail("The launch path ran, but %s is not on any more. Check it and try again.", c.Name)
}

// sameTitle reports whether two app names are the same title: without case, spaces and punctuation, one contains the
// other ("Astro Bot" and "ASTRO BOT™", or "Spider-Man" and "Marvel's Spider Man 2"). A name shorter than
// minContained letters and digits must match whole: "Go" is not in every title with "go" in it.
func sameTitle(a, b string) bool {
	a, b = normalize(a), normalize(b)
	if a == "" || b == "" {
		return false
	}
	if a == b {
		return true
	}
	return (len([]rune(b)) >= minContained && strings.Contains(a, b)) ||
		(len([]rune(a)) >= minContained && strings.Contains(b, a))
}

// minContained is the shortest normalized name that sameTitle finds inside a longer one.
const minContained = 3

// storeTitleID is the PlayStation Store's title ID as the community's PS5 Dev Wiki lists it; no console has
// confirmed it over DDP yet, so isStore looks at the name too.
const storeTitleID = "NPXS40047"

// isStore reports whether the console shows the PlayStation Store: its title ID, or a running app named "Store" or
// with "PlayStation Store" in it (any case, spaces and ™ ignored). What a PS5 reports for the Store is not confirmed:
// if it reports nothing, this sees nothing, and the cap on cross presses (store.MaxResultCross) is the only guard.
func isStore(host ps5.Host) bool {
	if host.State != ps5.StateOn {
		return false
	}
	if strings.EqualFold(host.RunningAppTitleID, storeTitleID) {
		return true
	}
	n := normalize(host.RunningAppName)
	return n == "store" || strings.Contains(n, "playstationstore")
}

func normalize(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return unicode.ToLower(r)
		}
		return -1
	}, s)
}
