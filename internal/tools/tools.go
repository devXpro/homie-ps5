// Package tools is the MCP face of homie-ps5: the ps5_* tools the hub exposes to assistants and to the admin. They
// run over the Console interface, so tests use a fake and the real Remote Play implementation plugs in through Env.
package tools

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/devXpro/homie/pluginkit"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/devXpro/homie-ps5/internal/store"
	"github.com/devXpro/homie-ps5/ps5"
)

const instructions = "Controls the PlayStation 5 at home: wake it, put it to rest mode, go to the home screen, press " +
	"controller buttons, search for a game or app, find a video on YouTube, open a title in Netflix, and take a " +
	"screenshot. You are the eyes: the tools press buttons in fixed, calibrated steps and return screenshots, so look " +
	"at each one before the next step and correct with ps5_press. Leave out `ps5` when only one console is set up. " +
	"Waking takes up to a minute. YouTube and Netflix show a black picture over Remote Play (Sony's rule), so inside " +
	"them this plugin sees nothing. " + tvHint

// Timings the tools use; tests shorten them.
var (
	// wakeTimeout bounds waiting for a console to come out of rest mode.
	wakeTimeout = 60 * time.Second
	// statusTimeout bounds one status check of a single console.
	statusTimeout = 5 * time.Second
	// listProbe bounds the check ps5_list makes on each console.
	listProbe = 3 * time.Second
	// discoverTimeout bounds the network search.
	discoverTimeout = 15 * time.Second
)

// New returns the homie-ps5 MCP server with every tool registered.
func New(env Env, version string) *mcp.Server {
	s := pluginkit.New(pluginkit.Plugin{
		ID: "ps5", Name: "homie-ps5", Title: "PlayStation 5", Version: version, Instructions: instructions,
	})
	h := &handlers{env: env}

	// Assistant tools.
	mcp.AddTool(s, ru(pluginkit.Inventory(&mcp.Tool{
		Name:        "ps5_list",
		Title:       "List consoles",
		Description: "Lists the PlayStation consoles at home with their id, name and state (on, off for rest mode, offline).",
		InputSchema: object(nil),
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}), "Приставки", "Все PlayStation дома и включены ли они.", nil), h.list)
	mcp.AddTool(s, ru(&mcp.Tool{
		Name:        "ps5_status",
		Title:       "Console status",
		Description: "Says whether a console is on, in rest mode or off, and which game or app is running.",
		InputSchema: object(map[string]any{"ps5": ps5Prop}),
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, "Состояние приставки", "Включена ли приставка и что на ней запущено.", ps5Label), h.statusTool)
	mcp.AddTool(s, ru(pluginkit.Timeout(&mcp.Tool{
		Name:        "ps5_wake",
		Title:       "Wake a console",
		Description: "Wakes a console from rest mode and waits until it is on, which can take up to a minute.",
		InputSchema: object(map[string]any{"ps5": ps5Prop}),
		Annotations: command(),
	}, 90*time.Second), "Включить приставку", "Выведет приставку из режима покоя. Это может занять до минуты.",
		ps5Label), h.wake)
	mcp.AddTool(s, ru(&mcp.Tool{
		Name:        "ps5_standby",
		Title:       "Put a console to rest mode",
		Description: "Puts a console to rest mode. A running game is suspended and saved by the console.",
		InputSchema: object(map[string]any{"ps5": ps5Prop}),
		Annotations: command(),
	}, "Режим покоя", "Приставка перейдёт в режим покоя.", ps5Label), h.standby)
	// Home wakes a console in rest mode first, which takes as long as ps5_wake.
	mcp.AddTool(s, ru(pluginkit.Timeout(&mcp.Tool{
		Name:        "ps5_home",
		Title:       "Go to the home screen",
		Description: "Takes a console to its home screen; a running game keeps running in the background.",
		InputSchema: object(map[string]any{"ps5": ps5Prop}),
		Annotations: command(),
	}, 90*time.Second), "Домой", "Главный экран приставки.", ps5Label), h.home)
	mcp.AddTool(s, ru(pluginkit.Timeout(&mcp.Tool{
		Name:  "ps5_press",
		Title: "Press controller buttons",
		Description: "Presses controller buttons in order, for navigating menus. Buttons: " + buttonNames() + ". " +
			"Give plain names, or objects {button, hold_ms?, wait_ms?} to hold a button or pause after it. Without " +
			"wait_ms each press waits until the picture has changed and settled, or 350 ms when nothing on screen " +
			"shows it (inside YouTube and Netflix always). `repeat` runs the whole sequence several times, e.g. " +
			"buttons [\"down\"] with repeat 5. Set `screenshot` to get a picture of the screen after the presses, to " +
			"check where the focus landed before the next step. " + tvHint,
		InputSchema: object(map[string]any{
			"ps5": ps5Prop,
			"buttons": map[string]any{
				"type": "array", "minItems": 1, "maxItems": maxPressSteps, "description": "The presses, in order.",
				"items": map[string]any{"anyOf": []any{
					map[string]any{"type": "string", "description": "A button name."},
					map[string]any{
						"type": "object",
						"properties": map[string]any{
							"button":  map[string]any{"type": "string", "description": "A button name."},
							"hold_ms": map[string]any{"type": "integer", "minimum": 0, "maximum": store.MaxHoldMS, "description": "Hold it this long; 0 is a tap."},
							"wait_ms": map[string]any{"type": "integer", "minimum": 0, "maximum": store.MaxStepWait, "description": "Pause after it; 0 is the default."},
						},
						"required": []string{"button"}, "additionalProperties": false,
					},
				}},
			},
			"repeat": map[string]any{
				"type": "integer", "minimum": 1, "maximum": maxRepeat, "description": "Run the sequence this many times. Default 1.",
			},
			"screenshot": map[string]any{
				"type": "boolean", "description": "Return a screenshot after the presses. Default false.",
			},
		}, "buttons"),
		// A button press can do anything the screen offers, so it is not marked harmless.
		Annotations: &mcp.ToolAnnotations{DestructiveHint: new(true)},
	}, time.Minute), "Нажать кнопки", "Кнопки геймпада по порядку: стрелки, крестик, круг и так далее.",
		map[string]string{"ps5": "Приставка", "buttons": "Кнопки", "repeat": "Повторов", "screenshot": "Скриншот после"}),
		h.press)
	mcp.AddTool(s, ru(pluginkit.Timeout(&mcp.Tool{
		Name:  "ps5_search",
		Title: "Search on the console",
		Description: "Opens the console's search from anywhere and types `text` on the on-screen keyboard with the " +
			"D-pad: home, up ×6, left ×6, right ×2, cross (search screen), the tab, cross (keyboard), square many " +
			"times to clear old text, the text, r2 (Done). It wakes the console if needed and takes 20-60 s. It " +
			"returns a screenshot with the focus on the first result: look at it. `tab` games (default) searches " +
			"games, apps searches apps (YouTube, Netflix, Spotify...). The search screen remembers its last tab and " +
			"the tool switches with l1/r1 assuming they stop at the ends, so check the tab in the screenshot (Игры / " +
			"Мультимедиа). Check the typed text too: a lost press can drop or change a letter; fix it with ps5_press " +
			"or search again. An installed game shows \"Установленные\" under its name; a Store item shows a price or " +
			"\"Бесплатно\". To launch the first result: ps5_press cross (its page opens, focus on Играть/Начать), check " +
			"with a screenshot that it is the right title, then ps5_press cross. Never press on a Store item with a " +
			"price. Text: Latin or Russian letters, digits and spaces, one alphabet per call; punctuation becomes a space.",
		InputSchema: object(map[string]any{
			"ps5":  ps5Prop,
			"text": map[string]any{"type": "string", "minLength": 1, "maxLength": maxSearch, "description": "What to search for, e.g. Astro Bot."},
			"tab": map[string]any{
				"type": "string", "enum": []string{tabGames, tabApps},
				"description": "games (default) or apps.",
			},
		}, "text"),
		Annotations: &mcp.ToolAnnotations{DestructiveHint: new(false)},
	}, 2*time.Minute), "Поиск на приставке", "Откроет поиск, наберёт текст экранной клавиатурой и покажет скриншот результатов.",
		map[string]string{"ps5": "Приставка", "text": "Что искать", "tab": "Вкладка"}), h.search)
	mcp.AddTool(s, ru(pluginkit.Timeout(&mcp.Tool{
		Name:  "ps5_youtube",
		Title: "Find a video on YouTube",
		Description: "Step 1 of 2 for playing a YouTube video by query: runs ps5_search with the query in the apps " +
			"tab, presses r2 and down, and returns a screenshot. Look at it: the focus should be on \"Место поиска: " +
			"YouTube\" (a YouTube tile). When an app also matches the query, that item sits lower, below " +
			"\"Приложения\": move to it with ps5_press (down, screenshot true) first. Step 2: ps5_press with buttons " +
			"[{\"button\":\"cross\",\"wait_ms\":5000},\"cross\"]: the first cross hands the query to YouTube, which " +
			"opens its own results with the focus on the first video, the second plays it. YouTube is black over " +
			"Remote Play, so step 2 is blind here. " + tvHint,
		InputSchema: object(map[string]any{
			"ps5":   ps5Prop,
			"query": map[string]any{"type": "string", "minLength": 1, "maxLength": maxSearch, "description": "What to look for on YouTube, e.g. lofi hip hop."},
		}, "query"),
		Annotations: &mcp.ToolAnnotations{DestructiveHint: new(false)},
	}, 2*time.Minute), "Видео на YouTube", "Наберёт запрос в поиске приставки и подведёт к поиску в YouTube; скриншот для проверки.",
		map[string]string{"ps5": "Приставка", "query": "Запрос"}), h.youtube)
	mcp.AddTool(s, ru(pluginkit.Timeout(&mcp.Tool{
		Name:  "ps5_netflix",
		Title: "Open a title in Netflix",
		Description: "Opens a film or series in Netflix, blind (Netflix is black over Remote Play; " + tvHintShort + "), by a calibrated " +
			"sequence: launch Netflix from the search (apps tab, \"netf\", Начать), wait, pick the profile, open " +
			"Netflix search, type the title on its keyboard, take the first suggestion and the first result. It stops " +
			"on the title page with the focus on Play/Resume and does NOT start it: tell the person what should be on " +
			"the TV, and when they confirm, ps5_press cross plays it. Takes about a minute. Netflix must not be " +
			"running: a running Netflix opens where it was, not on the profile list, and the sequence would go wrong. " +
			"The tool refuses when the console reports Netflix running; when unsure, ask, or close it first (the " +
			"result of the refusal says how). `profile` is the profile's place in the list from the top (1 = first), " +
			"`profiles` how many the list has (default 5, the most Netflix allows), so the route is exact. Title: " +
			"Latin letters, digits and spaces; a few distinctive words are enough.",
		InputSchema: object(map[string]any{
			"ps5":      ps5Prop,
			"title":    map[string]any{"type": "string", "minLength": 1, "maxLength": maxSearch, "description": "The film or series, e.g. Stranger Things."},
			"profile":  map[string]any{"type": "integer", "minimum": 1, "maximum": maxProfiles, "description": "The profile's place in the list, from the top. Default 1."},
			"profiles": map[string]any{"type": "integer", "minimum": 1, "maximum": maxProfiles, "description": "How many profiles the list shows. Default 5."},
		}, "title"),
		Annotations: &mcp.ToolAnnotations{DestructiveHint: new(false)},
	}, 3*time.Minute), "Фильм в Netflix", "Вслепую откроет Netflix, профиль и страницу фильма; запуск — после подтверждения.",
		map[string]string{"ps5": "Приставка", "title": "Название", "profile": "Профиль (номер сверху)", "profiles": "Профилей в списке"}),
		h.netflix)
	mcp.AddTool(s, ru(&mcp.Tool{
		Name:        "ps5_apps",
		Title:       "List games and apps",
		Description: "Lists the games and apps seen running on a console or launched through Homie, and the games of the linked PSN account.",
		InputSchema: object(map[string]any{"ps5": ps5Prop}),
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, "Игры и приложения", "Что запускали или видели на приставке, и игры аккаунта PSN.", ps5Label), h.apps)
	mcp.AddTool(s, ru(pluginkit.Timeout(&mcp.Tool{
		Name:  "ps5_screenshot",
		Title: "Take a screenshot",
		Description: "Takes a picture of what the console shows now, as a JPEG. Streaming apps such as Netflix show no " +
			"picture: Sony hides them from Remote Play. " + tvHint,
		InputSchema: object(map[string]any{"ps5": ps5Prop}),
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, time.Minute), "Скриншот", "Картинка с экрана приставки. Стриминговые приложения (Netflix и др.) картинки не дают.",
		ps5Label), h.screenshot)

	// Admin tools.
	mcp.AddTool(s, ru(pluginkit.Admin(pluginkit.Timeout(&mcp.Tool{
		Name:        "ps5_discover",
		Title:       "Find consoles",
		Description: "Searches the home network for PlayStation consoles, on or in rest mode, and marks the registered ones.",
		InputSchema: object(nil),
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, 30*time.Second)), "Найти приставки", "Ищет PlayStation в домашней сети: включённые и в режиме покоя.", nil), h.discover)
	mcp.AddTool(s, ru(pluginkit.Admin(pluginkit.Timeout(&mcp.Tool{
		Name:  "ps5_register",
		Title: "Register a console",
		Description: "Registers Homie with the PS5 at an IPv4 address. The console must be on, at Settings → System → " +
			"Remote Play → Link Device, which shows an 8-digit PIN; the Homie admin asks for that PIN in the same window. " +
			"Needs the PSN account ID (account_id), unless a PSN account is linked with ps5_psn_link.",
		InputSchema: object(map[string]any{
			"host": map[string]any{"type": "string", "minLength": 1, "description": "The console's IPv4 address, e.g. 192.0.2.10."},
			"account_id": map[string]any{
				"type": "string", "description": "The PSN account ID, base64 of 8 bytes. Optional when a PSN account is linked.",
			},
			"name": map[string]any{"type": "string", "description": "What people call the console, e.g. Living room PS5."},
		}, "host"),
		Annotations: &mcp.ToolAnnotations{DestructiveHint: new(false)},
	}, 3*time.Minute)), "Подключить приставку",
		"Приставка должна быть включена и показывать PIN: Настройки → Система → Удалённая игра → Привязать устройство.",
		map[string]string{"host": "IP-адрес", "account_id": "ID аккаунта PSN", "name": "Название"}), h.register)
	mcp.AddTool(s, ru(pluginkit.Admin(&mcp.Tool{
		Name:        "ps5_rename",
		Title:       "Rename a console",
		Description: "Gives a console a new name; its id stays the same.",
		InputSchema: object(map[string]any{
			"ps5":  ps5Required,
			"name": map[string]any{"type": "string", "minLength": 1, "description": "The new name."},
		}, "ps5", "name"),
		Annotations: command(),
	}), "Переименовать приставку", "Новое название для приставки.",
		map[string]string{"ps5": "Приставка", "name": "Новое название"}), h.rename)
	mcp.AddTool(s, ru(pluginkit.Admin(&mcp.Tool{
		Name:        "ps5_remove",
		Title:       "Remove a console",
		Description: "Forgets a console, its registration and its list of apps. To use it again, register it anew.",
		InputSchema: object(map[string]any{"ps5": ps5Required}, "ps5"),
		Annotations: &mcp.ToolAnnotations{DestructiveHint: new(true), IdempotentHint: true},
	}), "Удалить приставку", "Приставка пропадёт из списка, регистрация забудется.", ps5Label), h.remove)
	mcp.AddTool(s, ru(pluginkit.Admin(pluginkit.Timeout(&mcp.Tool{
		Name:  "ps5_psn_link",
		Title: "Link a PSN account",
		Description: "Links a PSN account, which gives the list of its games and the account ID that registration " +
			"needs. The Homie admin asks for the npsso token in the same window: sign in at playstation.com, then " +
			"open https://ca.account.sony.com/api/v1/ssocookie and copy the npsso value.",
		InputSchema: object(nil),
		Annotations: &mcp.ToolAnnotations{DestructiveHint: new(false), IdempotentHint: true},
	}, 3*time.Minute)), "Привязать аккаунт PSN",
		"Даёт список игр и ID аккаунта. Токен npsso вы введёте здесь же.", nil), h.psnLink)
	return s
}

const (
	maxPressSteps = 50
	maxRepeat     = 20
	// maxSearch bounds a text typed with the D-pad: about four presses a letter.
	maxSearch = 40
	// maxProfiles is the most profiles a Netflix account has.
	maxProfiles = 5
)

// The tabs of ps5_search.
const (
	tabGames = "games"
	tabApps  = "apps"
)

// ps5Label is the Russian label of the ps5 argument.
var ps5Label = map[string]string{"ps5": "Приставка"}

// ru adds the Russian texts the Homie admin shows; assistants keep the English ones.
func ru(t *mcp.Tool, title, description string, labels map[string]string) *mcp.Tool {
	return pluginkit.I18n(t, "ru", pluginkit.Text{Title: title, Description: description, Properties: labels})
}

// The ps5 argument names a console from ps5_list (the inventory), so the admin shows a console picker for it.
var (
	ps5Prop = pluginkit.InventoryRef(map[string]any{
		"type":        "string",
		"description": "The console's id or name, as ps5_list shows it. Leave it out when only one console is set up.",
	})
	ps5Required = pluginkit.InventoryRef(map[string]any{
		"type": "string", "description": "The console's id or name, as ps5_list shows it.",
	})
)

func object(props map[string]any, required ...string) map[string]any {
	if props == nil {
		props = map[string]any{}
	}
	s := map[string]any{"type": "object", "properties": props}
	if len(required) > 0 {
		s["required"] = required
	}
	return s
}

// command annotates a tool that changes a console's state and can safely run twice.
func command() *mcp.ToolAnnotations {
	return &mcp.ToolAnnotations{DestructiveHint: new(false), IdempotentHint: true}
}

func buttonNames() string {
	names := make([]string, len(ps5.Buttons))
	for i, b := range ps5.Buttons {
		names[i] = string(b)
	}
	return strings.Join(names, ", ")
}

type (
	noArgs    struct{}
	targetArg struct {
		PS5 string `json:"ps5,omitempty"`
	}
	registerArgs struct {
		Host      string `json:"host"`
		AccountID string `json:"account_id,omitempty"`
		Name      string `json:"name,omitempty"`
	}
	renameArgs struct {
		PS5  string `json:"ps5"`
		Name string `json:"name"`
	}
	pressArgs struct {
		PS5        string       `json:"ps5,omitempty"`
		Buttons    []store.Step `json:"buttons"`
		Repeat     int          `json:"repeat,omitempty"`
		Screenshot bool         `json:"screenshot,omitempty"`
	}
	searchArgs struct {
		PS5  string `json:"ps5,omitempty"`
		Text string `json:"text"`
		Tab  string `json:"tab,omitempty"`
	}
	youtubeArgs struct {
		PS5   string `json:"ps5,omitempty"`
		Query string `json:"query"`
	}
	netflixArgs struct {
		PS5      string `json:"ps5,omitempty"`
		Title    string `json:"title"`
		Profile  int    `json:"profile,omitempty"`
		Profiles int    `json:"profiles,omitempty"`
	}
)

// Item is one entry of the inventory (ps5_list).
type Item struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Subtitle string `json:"subtitle,omitempty"`
	State    string `json:"state"`
}

// Found is one console that ps5_discover saw on the network.
type Found struct {
	Addr          string `json:"addr"`
	Name          string `json:"name,omitempty"`
	Type          string `json:"type,omitempty"`
	State         string `json:"state"`
	SystemVersion string `json:"system_version,omitempty"`
	Registered    string `json:"registered,omitempty"` // the id it is registered under, if any
}

// Info is a registered console as the admin tools return it; the credentials never leave the store.
type Info struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Addr string `json:"addr"`
}

func info(c store.Console) Info { return Info{ID: c.ID, Name: c.Name, Addr: c.Addr} }

// AppInfo is an app or game in ps5_apps.
type AppInfo struct {
	TitleID      string `json:"title_id,omitempty"`
	Name         string `json:"name"`
	LastLaunched string `json:"last_launched,omitempty"` // RFC 3339
}

// GameInfo is a game of the linked PSN account in ps5_apps.
type GameInfo struct {
	TitleID    string `json:"title_id,omitempty"`
	Name       string `json:"name"`
	Platform   string `json:"platform,omitempty"`
	LastPlayed string `json:"last_played,omitempty"` // RFC 3339
}

type handlers struct {
	env Env
	mu  sync.Mutex // serializes the tools that change the store's list of consoles
}

type result = *mcp.CallToolResult

// done is a successful result: text for people, and data, which carries the same text as "message" because the hub's
// REST façade gives assistant Sites only the structured content.
func done(text string, data map[string]any) (result, any, error) {
	data["message"] = text
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: text}}}, data, nil
}

func failed(format string, a ...any) (result, any, error) {
	return &mcp.CallToolResult{
		IsError: true,
		Content: []mcp.Content{&mcp.TextContent{Text: fmt.Sprintf(format, a...)}},
	}, nil, nil
}

// fail is failed as a bare result, for helpers that return the result to send back.
func fail(format string, a ...any) result {
	r, _, _ := failed(format, a...)
	return r
}

// explain turns an error of a Console call into a result that says what to do.
func explain(c store.Console, err error) result { return fail("%s", explainText(c, err)) }

// explainText is the sentence of explain.
func explainText(c store.Console, err error) string {
	var ue *ps5.UserError
	switch {
	case errors.As(err, &ue):
		return ue.Msg
	case errors.Is(err, context.DeadlineExceeded):
		return c.Name + " did not answer in time. Check that it is on and on the home network, then try again."
	case errors.Is(err, context.Canceled):
		return "The call was cancelled before " + c.Name + " answered."
	}
	slog.Error("console call failed", "console", c.ID, "err", err)
	return fmt.Sprintf("%s did not do it: %v.", c.Name, err)
}

// pick finds the console a call is about. ref is an id or a name; it may be empty when only one console is set up.
// On failure it returns the tool result to send back.
func (h *handlers) pick(ref string) (store.Console, result) {
	cs, err := h.env.Store.List()
	if err != nil {
		return store.Console{}, fail("Could not read the console list: %v.", err)
	}
	if len(cs) == 0 {
		return store.Console{}, fail("No PS5 is set up yet. Register one in the Homie admin.")
	}
	ref = strings.TrimSpace(ref)
	if ref == "" {
		if len(cs) == 1 {
			return cs[0], nil
		}
		return store.Console{}, fail("Which console? Set ps5 to one of: %s.", known(cs))
	}
	if c, ok := match(cs, ref); ok {
		return c, nil
	}
	return store.Console{}, fail("There is no console %q. Set ps5 to one of: %s.", ref, known(cs))
}

func match(cs []store.Console, ref string) (store.Console, bool) {
	for _, c := range cs {
		if c.ID == ref {
			return c, true
		}
	}
	for _, c := range cs {
		if strings.EqualFold(c.Name, ref) {
			return c, true
		}
	}
	return store.Console{}, false
}

func known(cs []store.Console) string {
	names := make([]string, len(cs))
	for i, c := range cs {
		names[i] = fmt.Sprintf("%q (%s)", c.ID, c.Name)
	}
	return strings.Join(names, ", ")
}

func freeID(cs []store.Console, base string) string {
	id := base
	for n := 2; ; n++ {
		if !slices.ContainsFunc(cs, func(c store.Console) bool { return c.ID == id }) {
			return id
		}
		id = fmt.Sprintf("%s-%d", base, n)
	}
}

func orDefault(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

// progress tells the admin what a long call is doing, when it asked for progress. A lost report is no reason to fail
// the call, so its error is ignored.
func progress(ctx context.Context, req *mcp.CallToolRequest, message, ruMessage string) {
	_ = pluginkit.Progress(ctx, req, 1, 0, message, map[string]string{"ru": ruMessage})
}

// sleep waits for d or until ctx ends, and reports which.
func sleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// toSteps converts stored steps to the steps of a Console call.
func toSteps(steps []store.Step) []Step {
	out := make([]Step, len(steps))
	for i, s := range steps {
		out[i] = Step{
			Button: s.Button,
			Hold:   time.Duration(s.HoldMS) * time.Millisecond,
			Wait:   time.Duration(s.WaitMS) * time.Millisecond,
		}
	}
	return out
}

// tvHint tells the assistant where to look when the console's picture is black over Remote Play. It is a hint only:
// this plugin does not depend on the TV plugin.
const (
	tvHint = "When the picture is black over Remote Play (YouTube, Netflix and other streaming apps), look at the " +
		"TV instead if a TV tool is available: tv_screenshot of the TV the PS5 is connected to shows the HDMI " +
		"picture, Netflix included, so blind steps can be checked and driven by it; else say what was pressed and " +
		"let the person confirm on the TV."
	tvHintShort = "if a tv_screenshot tool of the TV the PS5 is connected to is available, it shows the picture"
)
