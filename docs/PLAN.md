# homie-ps5 build plan

homie-ps5 is a [Homie](https://github.com/devXpro/homie) plugin that controls a PlayStation 5 (PS5 and PS5 Pro) on the
home LAN over Sony's Remote Play protocol: discover, register with the console's PIN, show status, wake from rest
mode, put to rest, press controller buttons, type into the on-screen keyboard, go home, launch a game or app by
name, list apps, and take a screenshot from the Remote Play video stream.

The protocol is not documented by Sony. The references are [chiaki-ng](https://github.com/streetpea/chiaki-ng)
(C, AGPL-3.0) and [pyremoteplay](https://github.com/ktnrg45/pyremoteplay) (Python, GPL-3.0). homie-ps5 ports parts of
them to Go, so it is **AGPL-3.0-only** (see LICENSE). Keep a short attribution comment at the top of every ported
file: `// Ported from chiaki-ng lib/src/<file>.c (AGPL-3.0).`

Read-only reference checkouts live in `/tmp/ps5-ref/chiaki-ng` and `/tmp/ps5-ref/pyremoteplay`. Never run anything
from them; read them as text.

## 1. Ground rules for every task

- Go 1.26 (toolchain go1.26.11), `golangci-lint run ./...` clean with `.golangci.yml`, `go test -race ./...` green.
- Pure Go, `CGO_ENABLED=0`: the release builds darwin/linux × amd64/arm64 and linux/armv7 (a Raspberry Pi is the
  target home box). No cgo, no OpenSSL. Standard library crypto plus `golang.org/x/crypto` when needed;
  `google.golang.org/protobuf` for the Takion protobuf. The only external program allowed is `ffmpeg`, and only
  for screenshots, found on `PATH` at call time.
- **Nobody touches the LAN or a real console, and nobody calls a Sony/PSN endpoint.** Tests use fakes (UDP/TCP
  listeners on 127.0.0.1, recorded byte vectors). The owner runs live tests himself with the CLI (section 5).
  Where the reference has test vectors (chiaki-ng `test/`, pyremoteplay `tests/`), port them: they are the only
  proof that the crypto matches without a console.
- **This repository is public.** Fixtures are neutral: names like Alice, consoles named "Living room PS5", hosts in
  192.0.2.0/24, account IDs and keys made up. Never a real person's name, a real IP of any LAN, a domain of the
  owner, a local path under `/Users/...`.
- Never start, stop or touch a running `homed`. If a task needs a hub, use a scratch `HOMED_DATA_DIR` under `/tmp`.
- Secrets (registration keys, PSN tokens, npsso) never reach logs at INFO or above, tool results, or errors.
- stdout of `serve` is the MCP protocol: logs go to stderr (`slog`).
- English in code, comments and docs. Errors that reach a person say what to do.
- Each task keeps a progress log in `docs/progress/<ID>.md`: what was done, what was ported from where, open
  questions, what needs a live check. Update it as you go, so an interrupted task can be resumed.
- Do not commit and do not run `go mod tidy` (other tasks edit go.mod at the same time); add a dependency with `go get` only. The lead commits and tidies after review.

## 2. Layout

```
cmd/homie-ps5/          main: serve | discover | status | register | wake | standby | press | type | home |
                        launch | apps | screenshot | version   (CLI = the owner's live-test tool)
ps5/                    shared types (Host, State, Credentials, Button), no dependencies on Homie
ps5/ddp/                discovery, status and wake over UDP 9302 (PS5) — task P1
ps5/rpcrypt/            the Remote Play key derivation and AES used by registration, ctrl and session init — P1
ps5/regist/             registration with the PIN — P1
ps5/takion/             the Takion UDP transport, ECDH, GKCrypt, the protobuf messages, controller state — P2
ps5/session/            session init over HTTP, the ctrl channel (heartbeat, login PIN, go to bed, go home,
                        keyboard), Takion stream, controller input, idle close — P4
ps5/video/              video receiver, frame assembly, FEC, ffmpeg decode to JPEG — P5
internal/psn/           PSN: account ID from an npsso token, the list of games of the account — P6
internal/store/         ps5.json in the data dir: consoles, credentials, apps seen, macro settings — P3
internal/tools/         the MCP tools (pluginkit) over the Console interface below — P3
internal/console/       the real Console: glues ddp, regist, session, video, psn; one live session per console
                        with a 5-minute idle close — P4
```

## 3. Contracts

### 3.1 Shared types (package `ps5`, already in `ps5/ps5.go`; everyone imports it)

```go
package ps5

// State of a console as discovery sees it.
type State string

const (
	StateOn      State = "on"      // answered 200 Ok
	StateStandby State = "standby" // answered 620 Server Standby (rest mode)
	StateOff     State = "off"     // did not answer
)

// Host is one discovery answer.
type Host struct {
	Addr              string // IPv4
	HostID            string // host-id, hex
	Name              string // host-name
	Type              string // host-type, "PS5"
	State             State
	SystemVersion     string
	RequestPort       int
	RunningAppTitleID string // empty when nothing runs / not reported
	RunningAppName    string
}

// Credentials are what registration returns and what wake and session need. Persisted by the store.
type Credentials struct {
	HostID     string // hex
	HostName   string
	ServerMAC  string
	RegistKey  string // RP-RegistKey as the console sends it (hex string)
	RPKeyType  int
	RPKey      []byte // 16 bytes ("morning")
	APSSID, APBSSID, APKey, APName string
	AccountID  string // PSN account ID, base64 of 8 bytes, as the owner entered it
}

// Button is a controller button. Names are lowercase: up, down, left, right, cross, circle, square, triangle,
// l1, r1, l2, r2, l3, r3, options, create (the PS5 "share"), ps, touchpad.
type Button string
```

P1 may add fields when the protocol needs them; say so in its progress log.

### 3.2 The Console interface (package `internal/tools`, written by P3, implemented by P4)

```go
// Step is one press in a sequence.
type Step struct {
	Button ps5.Button
	Hold   time.Duration // 0 = a tap (~100 ms)
	Wait   time.Duration // pause after it; 0 = a default (~300 ms)
}

type Console interface {
	Discover(ctx context.Context) ([]ps5.Host, error)
	Status(ctx context.Context, addr string) (ps5.Host, error)
	Register(ctx context.Context, addr, accountID, pin string) (ps5.Credentials, error)
	Wake(ctx context.Context, addr string, c ps5.Credentials) error            // returns once the console answers On, or ctx ends
	Standby(ctx context.Context, addr string, c ps5.Credentials) error
	Home(ctx context.Context, addr string, c ps5.Credentials) error
	Press(ctx context.Context, addr string, c ps5.Credentials, steps []Step) error
	Type(ctx context.Context, addr string, c ps5.Credentials, text string, submit bool) error // fails when no keyboard is open
	// WaitKeyboard waits until the console opens its on-screen keyboard (the ctrl KEYBOARD_OPEN message).
	WaitKeyboard(ctx context.Context, addr string, c ps5.Credentials) error
	Screenshot(ctx context.Context, addr string, c ps5.Credentials) ([]byte, error) // JPEG, ~1280x720
}
```

A failure the person can fix is an error of type `*ps5.UserError{Msg string}` (P1 defines it), which tools turn into
an `isError` result with that sentence; any other error is a bug.

### 3.3 Tools (P3)

Rights follow homie-tv: setup is admin-only, control is for everyone the owner gives the plugin to.

| Tool | Kind | Args | Notes |
|---|---|---|---|
| `ps5_discover` | admin | – | lists consoles on the LAN, marks the registered ones |
| `ps5_register` | admin, 180 s | `host`, `account_id`, `name` | asks for the 8-digit PIN with `pluginkit.Ask` (field not called "pin": the admin masks it; the PIN is on the TV for anyone to see) |
| `ps5_rename` / `ps5_remove` | admin | `ps5`, `name` | remove forgets the credentials (destructive) |
| `ps5_psn_link` | admin | asks for the npsso token | P6: stores it, resolves the account ID, enables the game list |
| `ps5_macro_set` | admin | JSON of the launch macro | lets the owner tune the launch path without a rebuild |
| `ps5_list` | inventory | – | id, name, subtitle (state + running app), state on/off/unknown/unpaired |
| `ps5_status` | assistant, read-only | `ps5`? | on / rest mode / off, running app |
| `ps5_wake` | assistant | `ps5`? | waits until on (up to ~60 s) |
| `ps5_standby` | assistant | `ps5`? | rest mode |
| `ps5_home` | assistant | `ps5`? | home screen |
| `ps5_press` | assistant | `ps5`?, `buttons` (array of {button, hold_ms?, wait_ms?} or plain names), `repeat`? | navigation |
| `ps5_type` | assistant | `ps5`?, `text`, `submit`? | into the open keyboard |
| `ps5_launch` | assistant, 120 s | `ps5`?, `name` | wakes if needed, runs the launch macro, verifies with the running app, remembers the app |
| `ps5_apps` | assistant, read-only | `ps5`? | apps seen running or launched + PSN games when linked |
| `ps5_screenshot` | assistant, read-only, 60 s | `ps5`? | returns an MCP image content (JPEG) plus a sentence |

`ps5` is optional when one console is registered and accepts an id or a name. Every tool has Russian i18n texts
(`pluginkit.I18n`, "ru"), like homie-tv.

### 3.4 The launch macro (P4, data in the store, editable by `ps5_macro_set`)

Default, to be calibrated live by the owner:

1. wake if in rest mode; open/refresh the session;
2. go home (ctrl GO_HOME);
3. open search: a configurable button path from home (default to be found in references/community notes;
   document the guess);
4. wait for KEYBOARD_OPEN (ctrl), type the name, submit;
5. a configurable path to the first result + `cross`;
6. poll discovery up to ~20 s until the running app name matches (case-insensitive contains, either way); report
   the app that is running if it does not.

Every step logs at DEBUG what it did, so a live run shows where it went wrong.

## 4. Tasks and waves

| ID | Wave | What | Model / effort |
|---|---|---|---|
| P1 | 1 | `ps5` types, `ddp`, `rpcrypt`, `regist` + ported test vectors | Opus, max |
| P2 | 1 | `takion`: transport, ECDH, GKCrypt, protobuf (generated code committed, with the .proto), controller state packets (feedback state + history) + tests | Opus, max |
| P3 | 1 | `store`, `tools` (all tools over the Console interface with a fake), `cmd/homie-ps5` serve + CLI skeleton, README | Sonnet, high |
| P6 | 1 | `internal/psn`: npsso → tokens → account ID; game list; fakes only | Sonnet, high |
| P4 | 2 | `session` (init, ctrl, stream wiring, input, keyboard, standby, home, idle close), `internal/console`, launch macro, CLI wiring | Opus, max |
| P5 | 2 | `video` + screenshot via ffmpeg | Opus, max |
| R  | 3 | independent review of the whole repo (correctness vs references, security, public-repo hygiene) | Opus, high |
| F  | 3 | fixes from R, docs/TESTING.md live runbook, release v0.1.0 | lead |

## 5. Live tests (the owner)

The CLI works without a hub, against a data dir (`--data-dir`, default `./data`):

```
homie-ps5 discover
homie-ps5 register --host <ip> --account-id <base64>   # prompts for the PIN
homie-ps5 status | wake | standby | home
homie-ps5 press down down cross
homie-ps5 type "Astro Bot" --submit
homie-ps5 launch "Astro Bot"
homie-ps5 screenshot -o shot.jpg
```

`-v` turns on DEBUG logs with protocol steps (never key material). docs/TESTING.md (task F) lists the order to
try them in and what to send back when something fails.
