package tools

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"
	"unicode"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/devXpro/homie-ps5/internal/osk"
	"github.com/devXpro/homie-ps5/internal/store"
	"github.com/devXpro/homie-ps5/ps5"
)

// The calibrated sequences of ps5_search, ps5_youtube and ps5_netflix (docs/CALIBRATION.md, a PS5 Pro in Russian).
// There is no AI here: every press is fixed, and the assistant that called the tool checks the screenshots.

// homeSettle is the pause after going home, for the home screen to take the presses; a var so that tests skip it.
var homeSettle = 1500 * time.Millisecond

// Pauses after the presses that open something; the presses without one are paced by the video stream.
const (
	searchScreenWait = 1500 * time.Millisecond // cross on the search icon: the search screen
	tabWait          = 700 * time.Millisecond  // l1/r1: the search screen switches its tab
	keyboardWait     = 2 * time.Second         // cross on the search field: the on-screen keyboard
	clearWait        = 150 * time.Millisecond  // between the squares that clear old text: lost ones are covered by more
	resultsWait      = 2 * time.Second         // r2: the keyboard closes on the results
	moveWait         = 700 * time.Millisecond  // a move on the results

	netflixAppPageWait = 2500 * time.Millisecond // cross on the Netflix result: its page with Начать
	netflixStartWait   = 10 * time.Second        // Начать: Netflix starts (≥ 8 s live)
	netflixProfileWait = 10 * time.Second        // a profile: its home loads (≥ 8 s live)
	netflixKeyWait     = 400 * time.Millisecond  // each press inside Netflix, which is black: the pace that typed exact
	netflixMenuWait    = time.Second             // up, left on the top menu
	netflixScreenWait  = 2500 * time.Millisecond // cross: the search, the results of a suggestion
	netflixTitleWait   = 3 * time.Second         // cross: the title page
)

const (
	// clearSquares is how many backspaces clear the text the search field kept from before; its length is unknown.
	clearSquares = 24
	// netflixSearchText finds the Netflix app in the apps tab of the search.
	netflixSearchText = "netf"
	// defaultProfiles is the length of the Netflix profile list when the caller does not say: the most Netflix allows.
	defaultProfiles = maxProfiles
)

// toSearch goes from anywhere to the search screen with the focus on its field. ps5_home leaves the focus where it was
// last, so the path clamps: up ×6 reaches the top bar, left ×6 the "Игры" tab, right ×2 the search icon.
func toSearch() []Step {
	steps := taps(ps5.ButtonUp, 6, 0)
	steps = append(steps, taps(ps5.ButtonLeft, 6, 0)...)
	steps = append(steps, taps(ps5.ButtonRight, 2, 0)...)
	return append(steps, Step{Button: ps5.ButtonCross, Wait: searchScreenWait})
}

// toTab picks the tab of the search screen, which remembers its last one: l1 twice reaches "Игры", then r1 once
// "Мультимедиа". It assumes l1 stops at the first tab rather than going round, which is not calibrated; the screenshot
// at the end shows the tab.
func toTab(tab string) []Step {
	steps := taps(ps5.ButtonL1, 2, tabWait)
	if tab == tabApps {
		steps = append(steps, Step{Button: ps5.ButtonR1, Wait: tabWait})
	}
	return steps
}

// taps is n presses of b, each followed by wait (0: paced by the stream).
func taps(b ps5.Button, n int, wait time.Duration) []Step {
	steps := make([]Step, n)
	for i := range steps {
		steps[i] = Step{Button: b, Wait: wait}
	}
	return steps
}

// keys turns a keyboard route into steps: paced by the stream and pressed again when the stream shows a press was
// lost (wait 0), or at a fixed pace (inside Netflix, which is black).
func keys(presses []ps5.Button, wait time.Duration) []Step {
	steps := make([]Step, len(presses))
	for i, b := range presses {
		steps[i] = Step{Button: b, Wait: wait, Retry: wait == 0}
	}
	return steps
}

// searchPlan checks a search text and plans its typing on the PS5 keyboard; the error is the sentence for the caller.
func searchPlan(text string) (string, []Step, error) {
	clean := osk.Clean(text)
	if clean == "" {
		return "", nil, fmt.Errorf("there is nothing to type in %q: use letters or digits", text)
	}
	if n := len([]rune(clean)); n > maxSearch {
		return "", nil, fmt.Errorf("the text is %d characters; at most %d are typed with the D-pad, so use a shorter one", n, maxSearch)
	}
	presses, _, err := osk.PS5(clean)
	if err != nil {
		return "", nil, fmt.Errorf("%s", strings.TrimPrefix(err.Error(), "osk: "))
	}
	return clean, keys(presses, 0), nil
}

// phase is one named part of a sequence.
type phase struct {
	name  string
	steps []Step
}

// run presses the phases in order on one console. It returns the result to send back when one fails.
func (h *handlers) run(ctx context.Context, c store.Console, tool string, phases ...phase) result {
	for _, p := range phases {
		if len(p.steps) == 0 {
			continue
		}
		slog.DebugContext(ctx, tool+": "+p.name, "console", c.ID, "presses", len(p.steps))
		if err := h.env.Console.Press(ctx, c.Addr, c.Credentials, p.steps); err != nil {
			slog.DebugContext(ctx, tool+": "+p.name+" failed", "console", c.ID, "err", err)
			return explain(c, err)
		}
	}
	return nil
}

// typeSearch goes home (waking the console if needed), opens the search on tab, clears the field, types the planned
// text and presses r2. The focus ends on the first result.
func (h *handlers) typeSearch(ctx context.Context, req *mcp.CallToolRequest, c store.Console, tool, text, tab string, typing []Step) result {
	progress(ctx, req, "Opening the search", "Открываю поиск")
	if err := h.env.Console.Home(ctx, c.Addr, c.Credentials); err != nil {
		return explain(c, err)
	}
	if err := sleep(ctx, homeSettle); err != nil {
		return explain(c, err)
	}
	if r := h.run(ctx, c, tool,
		phase{"to the search", toSearch()},
		phase{"tab " + tab, toTab(tab)},
		phase{"open the keyboard", []Step{{Button: ps5.ButtonCross, Wait: keyboardWait}}},
		phase{"clear the field", taps(osk.Backspace, clearSquares, clearWait)},
	); r != nil {
		return r
	}
	progress(ctx, req, "Typing "+text, "Набираю «"+text+"»")
	return h.run(ctx, c, tool,
		phase{"type", typing},
		phase{"done", []Step{{Button: osk.Done, Wait: resultsWait}}},
	)
}

func (h *handlers) search(ctx context.Context, req *mcp.CallToolRequest, in searchArgs) (result, any, error) {
	tab := strings.ToLower(strings.TrimSpace(in.Tab))
	switch tab {
	case "":
		tab = tabGames
	case tabGames, tabApps:
	default:
		return failed("tab must be %q or %q, not %q.", tabGames, tabApps, in.Tab)
	}
	text, typing, err := searchPlan(in.Text)
	if err != nil {
		return failed("Nothing was pressed: %v.", err)
	}
	c, r := h.pick(in.PS5)
	if r != nil {
		return r, nil, nil
	}
	if r := h.typeSearch(ctx, req, c, "search", text, tab, typing); r != nil {
		return r, nil, nil
	}
	tabName := map[string]string{tabGames: "games (Игры)", tabApps: "apps (Мультимедиа)"}[tab]
	msg := fmt.Sprintf("Typed %q in the %s tab of the search on %s and pressed Done. Check the screenshot: the tab, "+
		"the text in the field, and the first result, which has the focus. Launch it with ps5_press cross (its page "+
		"opens), check that page, then cross on Играть/Начать.", text, tabName, c.Name)
	return h.withScreenshot(ctx, c, msg, map[string]any{"ps5": c.ID, "text": text, "tab": tab})
}

func (h *handlers) youtube(ctx context.Context, req *mcp.CallToolRequest, in youtubeArgs) (result, any, error) {
	text, typing, err := searchPlan(in.Query)
	if err != nil {
		return failed("Nothing was pressed: %v.", err)
	}
	c, r := h.pick(in.PS5)
	if r != nil {
		return r, nil, nil
	}
	if r := h.typeSearch(ctx, req, c, "youtube", text, tabApps, typing); r != nil {
		return r, nil, nil
	}
	if r := h.run(ctx, c, "youtube", phase{"to the YouTube search place", []Step{{Button: ps5.ButtonDown, Wait: moveWait}}}); r != nil {
		return r, nil, nil
	}
	msg := fmt.Sprintf("Typed %q in the apps search on %s, pressed Done and down. Check the screenshot: the focus "+
		"should be on \"Место поиска: YouTube\". If it is not, move to it with ps5_press (screenshot true). Then "+
		"ps5_press [{\"button\":\"cross\",\"wait_ms\":5000},\"cross\"] opens YouTube's results for the query and plays "+
		"the first video; YouTube is black over Remote Play: check with tv_screenshot if the TV tool is there, else "+
		"let the person confirm on the TV.", text, c.Name)
	return h.withScreenshot(ctx, c, msg, map[string]any{"ps5": c.ID, "query": text})
}

func (h *handlers) netflix(ctx context.Context, req *mcp.CallToolRequest, in netflixArgs) (result, any, error) {
	profiles := in.Profiles
	if profiles == 0 {
		profiles = defaultProfiles
	}
	profile := max(in.Profile, 1)
	if profiles < 1 || profiles > maxProfiles || profile > profiles || in.Profile < 0 {
		return failed("profile must be 1 to profiles, and profiles 1 to %d (got profile %d of %d).", maxProfiles, in.Profile, profiles)
	}
	title := osk.Clean(in.Title)
	if title == "" || len([]rune(title)) > maxSearch {
		return failed("The title must have 1 to %d letters or digits.", maxSearch)
	}
	presses, lastRow, err := osk.Netflix(strings.ToLower(title))
	if err != nil {
		return failed("Nothing was pressed: %s.", strings.TrimPrefix(err.Error(), "osk: "))
	}
	_, launch, err := searchPlan(netflixSearchText)
	if err != nil {
		return failed("Nothing was pressed: %v.", err)
	}
	c, r := h.pick(in.PS5)
	if r != nil {
		return r, nil, nil
	}
	host, err := h.status(ctx, c, statusTimeout)
	if err != nil {
		return explain(c, err), nil, nil
	}
	if host.State == ps5.StateOn && strings.Contains(letters(host.RunningAppName), "netflix") {
		return failed("Netflix is already running on %s, so starting it again would open it where it was, not on "+
			"the profile list, and the blind sequence would go wrong. Nothing was pressed. Close it first: "+
			"ps5_search {text: \"netflix\", tab: \"apps\"}, then ps5_press {buttons: [\"options\"], screenshot: true}; "+
			"in the menu that opens, move to \"Закрыть приложение\" (Close App) with ps5_press, press cross, check "+
			"with ps5_status, then call ps5_netflix again.", c.Name)
	}

	if r := h.typeSearch(ctx, req, c, "netflix", netflixSearchText, tabApps, launch); r != nil {
		return r, nil, nil
	}
	progress(ctx, req, "Starting Netflix", "Запускаю Netflix")
	if r := h.run(ctx, c, "netflix",
		phase{"start Netflix", []Step{{Button: ps5.ButtonCross, Wait: netflixAppPageWait}, {Button: ps5.ButtonCross, Wait: netflixStartWait}}},
		// The profile list opens with the focus on the last profile.
		phase{"pick the profile", append(taps(ps5.ButtonUp, profiles-profile, netflixKeyWait),
			Step{Button: ps5.ButtonCross, Wait: netflixProfileWait})},
	); r != nil {
		return r, nil, nil
	}
	progress(ctx, req, "Searching Netflix for "+title, "Ищу в Netflix «"+title+"»")
	toSuggestion := taps(ps5.ButtonDown, osk.NetflixRows()-lastRow, netflixKeyWait)
	if r := h.run(ctx, c, "netflix",
		// After the profile loads the focus is on Play of the hero: up to the top menu (on Home), left to search.
		phase{"open the search", []Step{
			{Button: ps5.ButtonUp, Wait: netflixMenuWait}, {Button: ps5.ButtonLeft, Wait: netflixMenuWait},
			{Button: ps5.ButtonCross, Wait: netflixScreenWait},
		}},
		phase{"type the title", keys(presses, netflixKeyWait)},
		phase{"open the title", append(toSuggestion,
			Step{Button: ps5.ButtonCross, Wait: netflixScreenWait}, Step{Button: ps5.ButtonRight, Wait: netflixMenuWait},
			Step{Button: ps5.ButtonCross, Wait: netflixTitleWait})},
	); r != nil {
		return r, nil, nil
	}
	msg := fmt.Sprintf("Netflix on %s should now show the page of the first result for %q (profile %d of %d) with "+
		"the focus on Play or Resume; nothing is playing yet. Netflix is black over Remote Play, so this was done "+
		"blind: check with tv_screenshot if the TV tool is there, else ask the person to look at the TV. Once "+
		"confirmed, ps5_press cross plays it; if the TV shows "+
		"something else, ps5_home and try again.", c.Name, title, profile, profiles)
	return done(msg, map[string]any{"ps5": c.ID, "title": title, "profile": profile})
}

// letters is s in lowercase with only its letters and digits.
func letters(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return unicode.ToLower(r)
		}
		return -1
	}, s)
}
