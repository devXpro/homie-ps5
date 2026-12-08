package tools

import (
	"context"
	"fmt"
	"log/slog"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/devXpro/homie-ps5/internal/store"
	"github.com/devXpro/homie-ps5/ps5"
)

// status asks the console what it is doing, within the status timeout.
func (h *handlers) status(ctx context.Context, c store.Console, limit time.Duration) (ps5.Host, error) {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	return h.env.Console.Status(ctx, c.Addr)
}

// remember keeps the app a console reports running; a store that cannot write is no reason to fail a call.
func (h *handlers) remember(c store.Console, host ps5.Host) {
	if host.State != ps5.StateOn || host.RunningAppName == "" {
		return
	}
	app := store.App{TitleID: host.RunningAppTitleID, Name: host.RunningAppName}
	if err := h.env.Store.RememberApp(c.ID, app); err != nil {
		slog.Warn("could not remember the running app", "console", c.ID, "err", err)
	}
}

// sentence says what a status answer means.
func sentence(name string, host ps5.Host) string {
	switch host.State {
	case ps5.StateOn:
		if host.RunningAppName != "" {
			return fmt.Sprintf("%s is on, running %s.", name, host.RunningAppName)
		}
		return name + " is on."
	case ps5.StateStandby:
		return name + " is in rest mode."
	case ps5.StateUnknown:
		return name + " answers, but with a state this plugin does not know; try again in a moment."
	}
	return name + " is off or not on the network."
}

func (h *handlers) list(ctx context.Context, _ *mcp.CallToolRequest, _ noArgs) (result, any, error) {
	cs, err := h.env.Store.List()
	if err != nil {
		return failed("Could not read the console list: %v.", err)
	}
	items := make([]Item, len(cs))
	lines := make([]string, len(cs))
	var wg sync.WaitGroup
	for i, c := range cs {
		wg.Go(func() {
			if len(c.Credentials.RPKey) == 0 {
				items[i] = Item{ID: c.ID, Name: c.Name, Subtitle: c.Addr + " · not registered", State: "unpaired"}
				lines[i] = fmt.Sprintf("%s (%s) is not registered.", c.Name, c.ID)
				return
			}
			host, err := h.status(ctx, c, listProbe)
			it := Item{ID: c.ID, Name: c.Name}
			var what string
			switch {
			case err != nil || host.State == ps5.StateUnknown:
				it.State, what = "unknown", "not known"
			case host.State == ps5.StateOn:
				it.State, what = "on", "on"
				if host.RunningAppName != "" {
					what = "on, running " + host.RunningAppName
				}
			case host.State == ps5.StateStandby:
				it.State, what = "off", "in rest mode"
			default:
				it.State, what = "offline", "not answering"
			}
			if err == nil {
				h.remember(c, host)
			}
			it.Subtitle = c.Addr + " · " + what
			items[i] = it
			lines[i] = fmt.Sprintf("%s (%s) is %s.", c.Name, c.ID, what)
		})
	}
	wg.Wait()
	if len(items) == 0 {
		return done("No PS5 is set up yet. Register one in the Homie admin.", map[string]any{"items": items})
	}
	return done(strings.Join(lines, "\n"), map[string]any{"items": items})
}

func (h *handlers) statusTool(ctx context.Context, _ *mcp.CallToolRequest, in targetArg) (result, any, error) {
	c, r := h.pick(in.PS5)
	if r != nil {
		return r, nil, nil
	}
	host, err := h.status(ctx, c, statusTimeout)
	if err != nil {
		return explain(c, err), nil, nil
	}
	h.remember(c, host)
	data := map[string]any{"ps5": c.ID, "state": string(host.State)}
	if host.RunningAppName != "" {
		data["running_app"] = host.RunningAppName
	}
	if host.RunningAppTitleID != "" {
		data["title_id"] = host.RunningAppTitleID
	}
	if host.SystemVersion != "" {
		data["system_version"] = host.SystemVersion
	}
	return done(sentence(c.Name, host), data)
}

func (h *handlers) wake(ctx context.Context, _ *mcp.CallToolRequest, in targetArg) (result, any, error) {
	c, r := h.pick(in.PS5)
	if r != nil {
		return r, nil, nil
	}
	if host, err := h.status(ctx, c, statusTimeout); err == nil && host.State == ps5.StateOn {
		return done(c.Name+" is already on.", map[string]any{"ps5": c.ID, "state": "on"})
	}
	if r := h.wakeUp(ctx, c); r != nil {
		return r, nil, nil
	}
	return done(c.Name+" is on.", map[string]any{"ps5": c.ID, "state": "on"})
}

// wakeUp wakes a console and waits until it is on; it returns the result to send back when that fails.
func (h *handlers) wakeUp(ctx context.Context, c store.Console) result {
	wctx, cancel := context.WithTimeout(ctx, wakeTimeout)
	defer cancel()
	err := h.env.Console.Wake(wctx, c.Addr, c.Credentials)
	switch {
	case err == nil:
		return nil
	case ctx.Err() == nil && wctx.Err() != nil: // our own limit, not the caller's
		return fail("%s did not wake up. In its settings under Power Saving → Features Available in Rest Mode, "+
			"turn on Stay Connected to the Internet and Enable Turning on PS5 from Network, or turn it on by hand.", c.Name)
	}
	return explain(c, err)
}

func (h *handlers) standby(ctx context.Context, _ *mcp.CallToolRequest, in targetArg) (result, any, error) {
	c, r := h.pick(in.PS5)
	if r != nil {
		return r, nil, nil
	}
	if err := h.env.Console.Standby(ctx, c.Addr, c.Credentials); err != nil {
		return explain(c, err), nil, nil
	}
	return done(c.Name+" is going to rest mode.", map[string]any{"ps5": c.ID, "state": "standby"})
}

func (h *handlers) home(ctx context.Context, _ *mcp.CallToolRequest, in targetArg) (result, any, error) {
	c, r := h.pick(in.PS5)
	if r != nil {
		return r, nil, nil
	}
	if err := h.env.Console.Home(ctx, c.Addr, c.Credentials); err != nil {
		return explain(c, err), nil, nil
	}
	return done(c.Name+" is on its home screen.", map[string]any{"ps5": c.ID})
}

// maxPresses bounds one ps5_press call: buttons times repeat.
const maxPresses = 100

func (h *handlers) press(ctx context.Context, _ *mcp.CallToolRequest, in pressArgs) (result, any, error) {
	repeat := max(in.Repeat, 1)
	if repeat > maxRepeat {
		return failed("repeat must be 1 to %d, not %d.", maxRepeat, in.Repeat)
	}
	if len(in.Buttons) == 0 || len(in.Buttons) > maxPressSteps {
		return failed("buttons needs 1 to %d presses, not %d.", maxPressSteps, len(in.Buttons))
	}
	if len(in.Buttons)*repeat > maxPresses {
		return failed("That is %d presses; the limit is %d in one call.", len(in.Buttons)*repeat, maxPresses)
	}
	one := make([]store.Step, len(in.Buttons))
	names := make([]string, len(in.Buttons))
	for i, s := range in.Buttons {
		c, err := s.Check()
		if err != nil {
			return failed("Press %d: %v.", i+1, err)
		}
		one[i], names[i] = c, string(c.Button)
	}
	c, r := h.pick(in.PS5)
	if r != nil {
		return r, nil, nil
	}
	var steps []Step
	for range repeat {
		steps = append(steps, toSteps(one)...)
	}
	if err := h.env.Console.Press(ctx, c.Addr, c.Credentials, steps); err != nil {
		return explain(c, err), nil, nil
	}
	text := fmt.Sprintf("Pressed %s on %s.", strings.Join(names, ", "), c.Name)
	if repeat > 1 {
		text = fmt.Sprintf("Pressed %s, %d times, on %s.", strings.Join(names, ", "), repeat, c.Name)
	}
	data := map[string]any{"ps5": c.ID, "presses": len(steps)}
	if !in.Screenshot {
		return done(text, data)
	}
	return h.withScreenshot(ctx, c, text, data)
}

func (h *handlers) screenshot(ctx context.Context, _ *mcp.CallToolRequest, in targetArg) (result, any, error) {
	c, r := h.pick(in.PS5)
	if r != nil {
		return r, nil, nil
	}
	img, err := h.env.Console.Screenshot(ctx, c.Addr, c.Credentials)
	if err != nil {
		return explain(c, err), nil, nil
	}
	if len(img) == 0 {
		return failed("%s sent no picture. Streaming apps such as Netflix show none over Remote Play: look with "+
			"tv_screenshot (the TV the PS5 is connected to) if that tool is there, or try the home screen.", c.Name)
	}
	text := fmt.Sprintf("Screenshot of %s, %d KB.", c.Name, (len(img)+1023)/1024)
	return withImage(text, map[string]any{"ps5": c.ID, "bytes": len(img)}, img)
}

// withScreenshot ends a tool that did its presses with a screenshot of the screen. The presses are done either way,
// so a screenshot that fails is said in the text and is no error.
func (h *handlers) withScreenshot(ctx context.Context, c store.Console, text string, data map[string]any) (result, any, error) {
	img, err := h.env.Console.Screenshot(ctx, c.Addr, c.Credentials)
	switch {
	case err != nil:
		return done(text+" No screenshot: "+explainText(c, err), data)
	case len(img) == 0:
		return done(text+" No screenshot: the console sent no picture.", data)
	}
	data["bytes"] = len(img)
	return withImage(text, data, img)
}

// withImage is a successful result with a JPEG and its text.
func withImage(text string, data map[string]any, img []byte) (result, any, error) {
	data["message"] = text
	return &mcp.CallToolResult{Content: []mcp.Content{
		&mcp.ImageContent{Data: img, MIMEType: "image/jpeg"},
		&mcp.TextContent{Text: text},
	}}, data, nil
}

// maxGamesListed bounds the games ps5_apps puts in its answer.
const maxGamesListed = 300

func (h *handlers) apps(ctx context.Context, _ *mcp.CallToolRequest, in targetArg) (result, any, error) {
	c, r := h.pick(in.PS5)
	if r != nil {
		return r, nil, nil
	}
	apps := make([]AppInfo, len(c.Apps))
	names := make([]string, len(c.Apps))
	for i, a := range c.Apps {
		apps[i] = AppInfo{TitleID: a.TitleID, Name: a.Name}
		names[i] = a.Name
		if !a.LastLaunched.IsZero() {
			apps[i].LastLaunched = a.LastLaunched.UTC().Format(time.RFC3339)
		}
	}
	text := "No app has been seen on " + c.Name + " yet."
	if len(names) > 0 {
		text = fmt.Sprintf("Seen on %s: %s.", c.Name, strings.Join(names, ", "))
	}
	data := map[string]any{"ps5": c.ID, "apps": apps}

	link, linked, err := h.env.Store.PSN()
	switch {
	case err != nil:
		return failed("Could not read the PSN link: %v.", err)
	case !linked || h.env.PSN == nil:
		text += " The PSN game list is off: link an account with ps5_psn_link in the Homie admin."
	default:
		games, newLink, err := h.env.PSN.Games(ctx, link)
		if err != nil {
			text += " The PSN game list is not available now: " + errText(err) + "."
			break
		}
		if !reflect.DeepEqual(newLink, link) {
			if err := h.env.Store.SetPSN(newLink); err != nil {
				slog.Warn("could not save the refreshed PSN link", "err", err)
			}
		}
		out := make([]GameInfo, 0, min(len(games), maxGamesListed))
		for _, g := range games[:min(len(games), maxGamesListed)] {
			gi := GameInfo{TitleID: g.TitleID, Name: g.Name, Platform: g.Platform}
			if !g.LastPlayed.IsZero() {
				gi.LastPlayed = g.LastPlayed.UTC().Format(time.RFC3339)
			}
			out = append(out, gi)
		}
		data["games"] = out
		text += " " + gamesSentence(games)
	}
	return done(text, data)
}

// gamesSentence names the first games of the PSN list.
func gamesSentence(games []store.Game) string {
	if len(games) == 0 {
		return "The linked PSN account has no games."
	}
	const shown = 15
	names := make([]string, 0, shown)
	for _, g := range games[:min(len(games), shown)] {
		names = append(names, g.Name)
	}
	s := fmt.Sprintf("The linked PSN account has %d games: %s", len(games), strings.Join(names, ", "))
	if len(games) > shown {
		s += fmt.Sprintf(" and %d more", len(games)-shown)
	}
	return s + "."
}

// errText is the sentence of an error from a collaborator: a *ps5.UserError says what to do, anything else is shown
// as it is.
func errText(err error) string {
	return strings.TrimSuffix(err.Error(), ".")
}
