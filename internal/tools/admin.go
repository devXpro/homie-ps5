package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode"

	"github.com/devXpro/homie/pluginkit"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/devXpro/homie-ps5/internal/store"
	"github.com/devXpro/homie-ps5/ps5"
)

// The questions the admin tools ask. A question's field name matters: the admin masks fields whose names say "pin",
// "code" or "token" (and the audit log hides their values). The PIN of a registration is on the TV screen for anyone
// to see and is easier to type when the field shows it, so its field is called "onscreen". The npsso token is a
// secret, so its field is called "token".
const (
	pinKey     = "pin"
	pinField   = "onscreen"
	tokenKey   = "psn"
	tokenField = "token"
	pinDigits  = 8
)

func (h *handlers) discover(ctx context.Context, req *mcp.CallToolRequest, _ noArgs) (result, any, error) {
	progress(ctx, req, "Looking for consoles on the home network", "Ищу приставки в домашней сети")
	dctx, cancel := context.WithTimeout(ctx, discoverTimeout)
	defer cancel()
	hosts, err := h.env.Console.Discover(dctx)
	if err != nil {
		return explain(store.Console{Name: "The network search"}, err), nil, nil
	}
	cs, err := h.env.Store.List()
	if err != nil {
		return failed("Could not read the console list: %v.", err)
	}
	found := make([]Found, len(hosts))
	lines := make([]string, len(hosts))
	for i, host := range hosts {
		found[i] = Found{
			Addr: host.Addr, Name: host.Name, Type: host.Type, State: string(host.State), SystemVersion: host.SystemVersion,
		}
		for _, c := range cs {
			if c.HostID == "" || !strings.EqualFold(c.HostID, host.HostID) {
				continue
			}
			found[i].Registered = c.ID
			if c.Addr != host.Addr && host.Addr != "" { // the router gave the console a new address
				if _, err := h.env.Store.Update(c.ID, func(x *store.Console) { x.Addr = host.Addr }); err != nil {
					return failed("Could not save the new address of %s: %v.", c.Name, err)
				}
			}
		}
		lines[i] = fmt.Sprintf("%s at %s (%s)", orDefault(host.Name, "PS5"), host.Addr, stateWord(host.State))
		if found[i].Registered != "" {
			lines[i] = strings.TrimSuffix(lines[i], ")") + "), registered as " + found[i].Registered
		}
	}
	data := map[string]any{"consoles": found}
	if len(found) == 0 {
		return done("No PlayStation answered. Make sure the console is on or in rest mode and on the same network as this computer.", data)
	}
	return done(fmt.Sprintf("Found %d console(s): %s.", len(found), strings.Join(lines, "; ")), data)
}

func stateWord(s ps5.State) string {
	switch s {
	case ps5.StateOn:
		return "on"
	case ps5.StateStandby:
		return "rest mode"
	case ps5.StateUnknown:
		return "unknown state"
	}
	return "off"
}

// register registers a console in one call that asks (pluginkit.Ask): the first round checks that the console
// answers and asks for the PIN it shows; the round after registers with it. The arguments come back unchanged in the
// second round, so nothing is kept between the rounds.
func (h *handlers) register(ctx context.Context, req *mcp.CallToolRequest, in registerArgs) (result, any, error) {
	host := strings.TrimSpace(in.Host)
	name := strings.TrimSpace(in.Name)
	if host == "" {
		return failed("Say the console's IP address in host.")
	}
	accountID := strings.TrimSpace(in.AccountID)
	if accountID == "" {
		link, ok, err := h.env.Store.PSN()
		if err != nil {
			return failed("Could not read the PSN link: %v.", err)
		}
		if !ok || link.AccountID == "" {
			return failed("Registration needs the PSN account ID of the person who plays: pass account_id, or link " +
				"the PSN account with ps5_psn_link first.")
		}
		accountID = link.AccountID
	}
	reply, answered := pluginkit.Answer(req, pinKey)
	if answered {
		return h.registerWithPIN(ctx, host, accountID, name, reply)
	}

	cs, err := h.env.Store.List()
	if err != nil {
		return failed("Could not read the console list: %v.", err)
	}
	if other, taken := match(cs, name); name != "" && taken && other.Addr != host {
		return failed("Another console is already called %q. Pass a different name.", name)
	}
	sctx, cancel := context.WithTimeout(ctx, statusTimeout)
	defer cancel()
	seen, err := h.env.Console.Status(sctx, host)
	switch {
	case err != nil:
		return explain(store.Console{Name: "The PS5 at " + host}, err), nil, nil
	case seen.State == ps5.StateOff:
		return failed("No PS5 answers at %s. Turn it on, check the address and try again.", host)
	case seen.State == ps5.StateStandby:
		return failed("The PS5 at %s is in rest mode. Turn it on and open Settings → System → Remote Play → "+
			"Link Device, then register again.", host)
	}
	return pluginkit.Ask(pinKey, pinQuestion(host, ""), "register"), nil, nil
}

func (h *handlers) registerWithPIN(ctx context.Context, host, accountID, name string, reply pluginkit.Reply) (result, any, error) {
	if !reply.Accepted() {
		return failed("Registration of the PS5 at %s was cancelled; nothing was saved.", host)
	}
	pin := strings.Map(func(r rune) rune {
		if unicode.IsDigit(r) {
			return r
		}
		return -1
	}, reply.String(pinField))
	if len(pin) != pinDigits {
		return pluginkit.Ask(pinKey, pinQuestion(host, fmt.Sprintf("The PIN has %d digits.", pinDigits)), "register"), nil, nil
	}
	creds, err := h.env.Console.Register(ctx, host, accountID, pin)
	if err != nil {
		return explain(store.Console{Name: "The PS5 at " + host}, err), nil, nil
	}

	h.mu.Lock()
	defer h.mu.Unlock()
	cs, err := h.env.Store.List()
	if err != nil {
		return failed("The console registered, but the list could not be read: %v. Register it again.", err)
	}
	var c store.Console
	// A console registered before keeps its id, name and apps; only its address and credentials are new.
	if i := indexByHostID(cs, creds.HostID); i >= 0 {
		c, err = h.env.Store.Update(cs[i].ID, func(x *store.Console) {
			x.Addr, x.Credentials = host, creds
			if name != "" {
				x.Name = name
			}
		})
	} else {
		c = store.Console{
			ID:   freeID(cs, "ps5"),
			Name: uniqueName(cs, orDefault(name, orDefault(creds.HostName, "PS5"))),
			Addr: host, HostID: creds.HostID, Credentials: creds,
		}
		err = h.env.Store.Add(c)
	}
	if err != nil {
		return failed("The console registered, but it could not be saved: %v. Register it again.", err)
	}
	return done(fmt.Sprintf("Registered %s (id %s) at %s.", c.Name, c.ID, c.Addr), map[string]any{"ps5": info(c)})
}

func indexByHostID(cs []store.Console, hostID string) int {
	for i, c := range cs {
		if hostID != "" && strings.EqualFold(c.HostID, hostID) {
			return i
		}
	}
	return -1
}

// uniqueName returns name, or name with a number when another console has it.
func uniqueName(cs []store.Console, name string) string {
	out := name
	for n := 2; ; n++ {
		if _, taken := match(cs, out); !taken {
			return out
		}
		out = fmt.Sprintf("%s %d", name, n)
	}
}

// pinQuestion asks for the PIN the console shows; problem says what was wrong with the answer before, if anything.
func pinQuestion(host, problem string) pluginkit.Question {
	msg := fmt.Sprintf("Enter the 8-digit PIN that the PS5 at %s shows on the TV (Settings → System → Remote Play → Link Device).", host)
	ruMsg := fmt.Sprintf("Введите 8-значный PIN, который приставка %s показывает на экране (Настройки → Система → Удалённая игра → Привязать устройство).", host)
	if problem != "" {
		msg = problem + " " + msg
		ruMsg = fmt.Sprintf("В PIN должно быть %d цифр. ", pinDigits) + ruMsg
	}
	return pluginkit.Question{
		Message: msg,
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				pinField: map[string]any{"type": "string", "title": "PIN", "minLength": 1, "maxLength": 16},
			},
			"required": []string{pinField},
		},
		I18n: map[string]pluginkit.QuestionText{"ru": {Message: ruMsg, Properties: map[string]string{pinField: "PIN с экрана"}}},
	}
}

func (h *handlers) rename(_ context.Context, _ *mcp.CallToolRequest, in renameArgs) (result, any, error) {
	name := strings.TrimSpace(in.Name)
	if name == "" {
		return failed("The new name is empty.")
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	c, r := h.pick(in.PS5)
	if r != nil {
		return r, nil, nil
	}
	cs, err := h.env.Store.List()
	if err != nil {
		return failed("Could not read the console list: %v.", err)
	}
	if other, taken := match(cs, name); taken && other.ID != c.ID {
		return failed("Another console is already called %q.", name)
	}
	old := c.Name
	c, err = h.env.Store.Update(c.ID, func(x *store.Console) { x.Name = name })
	if err != nil {
		return failed("Could not rename %s: %v.", old, err)
	}
	return done(fmt.Sprintf("Renamed %s to %s.", old, c.Name), map[string]any{"ps5": info(c)})
}

func (h *handlers) remove(_ context.Context, _ *mcp.CallToolRequest, in targetArg) (result, any, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	c, r := h.pick(in.PS5)
	if r != nil {
		return r, nil, nil
	}
	if err := h.env.Store.Remove(c.ID); err != nil {
		return failed("Could not remove %s: %v.", c.Name, err)
	}
	return done(fmt.Sprintf("Removed %s.", c.Name), map[string]any{"removed": c.ID})
}

// psnLink links a PSN account in one call that asks: the first round asks for the npsso token, the round after signs
// in with it. The token is a secret: it is never echoed, logged or stored, only what Link makes of it is.
func (h *handlers) psnLink(ctx context.Context, req *mcp.CallToolRequest, _ noArgs) (result, any, error) {
	if h.env.PSN == nil {
		return failed("This build of homie-ps5 cannot link a PSN account.")
	}
	reply, answered := pluginkit.Answer(req, tokenKey)
	if !answered {
		return pluginkit.Ask(tokenKey, tokenQuestion(""), "psn"), nil, nil
	}
	if !reply.Accepted() {
		return failed("Linking the PSN account was cancelled; nothing was saved.")
	}
	npsso := npssoFrom(reply.String(tokenField))
	if len(npsso) < 20 || strings.ContainsFunc(npsso, unicode.IsSpace) {
		return pluginkit.Ask(tokenKey, tokenQuestion("That does not look like an npsso token: it is one long string of letters and digits."), "psn"), nil, nil
	}
	link, err := h.env.PSN.Link(ctx, npsso)
	if err != nil {
		return explainPSN(err, npsso), nil, nil
	}
	if link.AccountID == "" {
		return failed("PSN accepted the token but gave no account ID. Try again; if it keeps failing, report it.")
	}
	if err := h.env.Store.SetPSN(link); err != nil {
		return failed("The PSN account signed in, but the link could not be saved: %v. Try again.", err)
	}
	return done(fmt.Sprintf("Linked the PSN account with ID %s. ps5_register can use it, and ps5_apps lists its games.", link.AccountID),
		map[string]any{"account_id": link.AccountID})
}

// npssoFrom takes the token from what the person pasted: the bare value, or the whole {"npsso":"..."} page.
func npssoFrom(s string) string {
	s = strings.TrimSpace(s)
	if strings.HasPrefix(s, "{") {
		var v struct {
			Npsso string `json:"npsso"`
		}
		if json.Unmarshal([]byte(s), &v) == nil && v.Npsso != "" {
			return strings.TrimSpace(v.Npsso)
		}
	}
	return strings.Trim(s, "\"' ")
}

// explainPSN words a failed Link, without the token it might have echoed.
func explainPSN(err error, npsso string) result {
	text := strings.ReplaceAll(err.Error(), npsso, "[token]")
	var ue *ps5.UserError
	if errors.As(err, &ue) {
		return fail("%s", text)
	}
	return fail("PSN did not accept the sign-in: %s. Get a fresh npsso token and run ps5_psn_link again.", strings.TrimSuffix(text, "."))
}

func tokenQuestion(problem string) pluginkit.Question {
	msg := "Sign in at playstation.com in a browser, then open https://ca.account.sony.com/api/v1/ssocookie and " +
		"paste the npsso value (or the whole page) here."
	ruMsg := "Войдите на playstation.com в браузере, затем откройте https://ca.account.sony.com/api/v1/ssocookie " +
		"и вставьте сюда значение npsso (или всю страницу)."
	if problem != "" {
		msg = problem + " " + msg
		ruMsg = "Это не похоже на токен npsso: нужна одна длинная строка из букв и цифр. " + ruMsg
	}
	return pluginkit.Question{
		Message: msg,
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				tokenField: map[string]any{"type": "string", "title": "npsso", "minLength": 1},
			},
			"required": []string{tokenField},
		},
		I18n: map[string]pluginkit.QuestionText{
			"ru": {Message: ruMsg, Properties: map[string]string{tokenField: "Токен npsso"}}, //nolint:gosec // G101: a field label, not a credential
		},
	}
}

func (h *handlers) macroSet(_ context.Context, _ *mcp.CallToolRequest, in macroArgs) (result, any, error) {
	var m store.Macro
	if in.Macro == nil || emptyMacro(*in.Macro) {
		if err := h.env.Store.ResetMacro(); err != nil {
			return failed("Could not save the launch macro: %v.", err)
		}
		m = store.DefaultMacro()
		return done("Restored the default launch macro. "+describeMacro(m), map[string]any{"macro": m})
	}
	m, err := h.env.Store.SetMacro(*in.Macro)
	if err != nil {
		return failed("The launch macro is not valid: %v. Nothing was changed.", err)
	}
	return done("Saved the launch macro. "+describeMacro(m), map[string]any{"macro": m})
}

func emptyMacro(m store.Macro) bool {
	return len(m.SearchPath) == 0 && len(m.ResultPath) == 0 && m.HomeWaitMS == 0 && m.KeyboardTimeoutMS == 0 &&
		m.ResultsWaitMS == 0 && m.VerifyTimeoutMS == 0 && m.PollIntervalMS == 0
}

func describeMacro(m store.Macro) string {
	return fmt.Sprintf("Search path: %s. Result path: %s.", describeSteps(m.SearchPath), describeSteps(m.ResultPath))
}

func describeSteps(steps []store.Step) string {
	names := make([]string, len(steps))
	for i, s := range steps {
		names[i] = string(s.Button)
	}
	return strings.Join(names, ", ")
}
