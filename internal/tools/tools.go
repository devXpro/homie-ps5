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
	"controller buttons, type into the on-screen keyboard, launch a game or app by name and take a screenshot. " +
	"Leave out `ps5` when only one console is set up. Waking takes up to a minute. Streaming apps such as Netflix " +
	"show no picture in a screenshot: Sony hides them from Remote Play."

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
			"Give plain names, or objects {button, hold_ms?, wait_ms?} to hold a button or pause after it. " +
			"`repeat` runs the whole sequence several times, e.g. buttons [\"down\"] with repeat 5.",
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
		}, "buttons"),
		// A button press can do anything the screen offers, so it is not marked harmless.
		Annotations: &mcp.ToolAnnotations{DestructiveHint: new(true)},
	}, time.Minute), "Нажать кнопки", "Кнопки геймпада по порядку: стрелки, крестик, круг и так далее.",
		map[string]string{"ps5": "Приставка", "buttons": "Кнопки", "repeat": "Повторов"}), h.press)
	mcp.AddTool(s, ru(&mcp.Tool{
		Name:  "ps5_type",
		Title: "Type text",
		Description: "Types text into the console's on-screen keyboard, which must already be open (a search box, a " +
			"name field). Set `submit` to press Enter after the text. It fails when no keyboard is open.",
		InputSchema: object(map[string]any{
			"ps5":    ps5Prop,
			"text":   map[string]any{"type": "string", "minLength": 1, "maxLength": maxText, "description": "The text to type."},
			"submit": map[string]any{"type": "boolean", "description": "Press Enter after the text. Default false."},
		}, "text"),
		Annotations: &mcp.ToolAnnotations{DestructiveHint: new(false)},
	}, "Ввести текст", "Текст в экранную клавиатуру. Клавиатура должна быть уже открыта.",
		map[string]string{"ps5": "Приставка", "text": "Текст", "submit": "Нажать Enter"}), h.typeText)
	mcp.AddTool(s, ru(pluginkit.Timeout(&mcp.Tool{
		Name:  "ps5_launch",
		Title: "Launch a game or app",
		Description: "Launches a game or app by name: wakes the console if needed, opens the search, types the name, " +
			"picks the first result and checks that it is running. Takes up to a minute or two. It fails and says " +
			"what is running instead when the first result was something else.",
		InputSchema: object(map[string]any{
			"ps5":  ps5Prop,
			"name": map[string]any{"type": "string", "minLength": 1, "maxLength": maxText, "description": "The game or app, e.g. Astro Bot."},
		}, "name"),
		Annotations: &mcp.ToolAnnotations{DestructiveHint: new(false), IdempotentHint: true},
	}, 2*time.Minute), "Запустить игру", "Найдёт игру или приложение по названию и запустит. Это займёт до пары минут.",
		map[string]string{"ps5": "Приставка", "name": "Название"}), h.launch)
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
			"picture: Sony hides them from Remote Play.",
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
	mcp.AddTool(s, ru(pluginkit.Admin(&mcp.Tool{
		Name:  "ps5_macro_set",
		Title: "Set the launch macro",
		Description: "Sets the button path ps5_launch follows: `search_path` goes from the home screen to the search " +
			"field and opens it, `result_path` goes from the submitted search to the game and starts it. Steps are " +
			"button names or {button, hold_ms, wait_ms}. Timings are in milliseconds; a field left out takes its " +
			"default. Call without `macro` (or with {}) to restore the default macro.",
		InputSchema: object(map[string]any{"macro": macroSchema()}),
		Annotations: &mcp.ToolAnnotations{DestructiveHint: new(false), IdempotentHint: true},
	}), "Путь запуска игр", "Какие кнопки нажимать, чтобы найти и запустить игру. Пустое значение вернёт стандартный путь.",
		map[string]string{"macro": "Путь запуска (JSON)"}), h.macroSet)
	return s
}

const (
	maxPressSteps = 50
	maxRepeat     = 20
	maxText       = 200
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

func macroSchema() map[string]any {
	step := map[string]any{"anyOf": []any{
		map[string]any{"type": "string"},
		map[string]any{
			"type": "object",
			"properties": map[string]any{
				"button":  map[string]any{"type": "string"},
				"hold_ms": map[string]any{"type": "integer", "minimum": 0, "maximum": store.MaxHoldMS},
				"wait_ms": map[string]any{"type": "integer", "minimum": 0, "maximum": store.MaxStepWait},
			},
			"required": []string{"button"}, "additionalProperties": false,
		},
	}}
	path := func(what string) map[string]any {
		return map[string]any{"type": "array", "minItems": 1, "maxItems": store.MaxSteps, "items": step, "description": what}
	}
	ms := func(what string) map[string]any {
		return map[string]any{"type": "integer", "minimum": 0, "description": what + " In milliseconds."}
	}
	return map[string]any{
		"type":        "object",
		"description": "The launch macro; a field left out takes its default.",
		"properties": map[string]any{
			"search_path":         path("Buttons from the home screen that open the search field."),
			"result_path":         path("Buttons from the submitted search to the game, ending with the press that starts it."),
			"home_wait_ms":        ms("Pause after going home."),
			"keyboard_timeout_ms": ms("How long to wait for the keyboard to open."),
			"results_wait_ms":     ms("Pause after the search is submitted."),
			"verify_timeout_ms":   ms("How long to wait for the game to run."),
			"poll_interval_ms":    ms("Pause between checks of what is running."),
		},
		"additionalProperties": false,
	}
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
		PS5     string       `json:"ps5,omitempty"`
		Buttons []store.Step `json:"buttons"`
		Repeat  int          `json:"repeat,omitempty"`
	}
	typeArgs struct {
		PS5    string `json:"ps5,omitempty"`
		Text   string `json:"text"`
		Submit bool   `json:"submit,omitempty"`
	}
	launchArgs struct {
		PS5  string `json:"ps5,omitempty"`
		Name string `json:"name"`
	}
	macroArgs struct {
		Macro *store.Macro `json:"macro,omitempty"`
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
func explain(c store.Console, err error) result {
	var ue *ps5.UserError
	switch {
	case errors.As(err, &ue):
		return fail("%s", ue.Msg)
	case errors.Is(err, context.DeadlineExceeded):
		return fail("%s did not answer in time. Check that it is on and on the home network, then try again.", c.Name)
	case errors.Is(err, context.Canceled):
		return fail("The call was cancelled before %s answered.", c.Name)
	}
	slog.Error("console call failed", "console", c.ID, "err", err)
	return fail("%s did not do it: %v.", c.Name, err)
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
