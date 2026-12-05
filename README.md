# homie-ps5

A [Homie](https://github.com/devXpro/homie) plugin for the PlayStation 5 and PS5 Pro. Tell ChatGPT or Claude *"turn on the
PlayStation"*, *"launch Astro Bot"* or *"what is on the PS5 screen?"* and it happens. The hub starts homie-ps5 and speaks MCP
to it over stdio; homie-ps5 talks to the console on your home network over Sony's Remote Play protocol. No cloud
service is involved, except PSN when you choose to link an account for the game list.

It can:

- find consoles on the LAN and register Homie with the console's PIN;
- show the state (on, rest mode, off) and the running game or app;
- wake a console from rest mode, put it to rest mode, go to the home screen;
- press controller buttons and type into the on-screen keyboard;
- launch a game or app by name (it drives the console's search, then checks that the game runs);
- list the apps it has seen and, with a linked PSN account, the games of the account;
- take a screenshot of what the console shows.

## License and credits

homie-ps5 is licensed under the **GNU Affero General Public License v3.0 only** (see [LICENSE](LICENSE)). The Remote
Play protocol is not documented by Sony; this project ports parts of two open-source implementations and would not exist
without them:

- [chiaki-ng](https://github.com/streetpea/chiaki-ng) (C, AGPL-3.0), and its ancestor chiaki;
- [pyremoteplay](https://github.com/ktnrg45/pyremoteplay) (Python, GPL-3.0).

Ported files say where they come from at the top. PlayStation is a trademark of Sony Interactive Entertainment; this
project is not affiliated with or endorsed by Sony.

## Set up the console

Once, on the PS5 (menu names vary a little between system software versions):

1. **Remote Play on**: Settings → System → Remote Play → **Enable Remote Play**.
2. **Rest mode keeps the network up**: Settings → System → Power Saving → Features Available in Rest Mode →
   turn on **Stay Connected to the Internet** and **Enable Turning on PS5 from Network**. Without them a console in rest
   mode cannot be woken.
3. Give the console a **fixed IP address** (a DHCP reservation in your router). homie-ps5 also follows a changed address
   when you run *Find consoles*, but a fixed one is simpler.

Only one Remote Play session can run at a time: while homie-ps5 is connected, the PS Remote Play app on a phone cannot
be. homie-ps5 closes its session after five idle minutes.

## Install

In the Homie admin:

1. **Devices → Add devices** → the PlayStation 5 module → **Install**.
2. Switch the console on. Open **PlayStation 5** → **Find consoles** to check that Homie sees it.
3. **Register a console** with its IP address and the PSN **account ID** of the person who plays (see below). The console
   shows a PIN, which the admin asks for in the same window.
4. Optional: **Link a PSN account** to get the list of games.

Then start a new chat in ChatGPT or Claude so the assistant sees the new tools.

A local build instead of a release:

```sh
go build -o homie-ps5 ./cmd/homie-ps5
homed plugin add --id ps5 -- /path/to/homie-ps5 serve
```

### Where to find the PIN and the account ID

- **The PIN** is on the console: Settings → System → Remote Play → **Link Device**. It shows an 8-digit code for a few
  minutes. Open that screen before you register; the admin asks for the PIN as the registration starts.
- **The account ID** is the PSN account's internal ID, 8 bytes written in base64 (for example `AAECAwQFBgc=`). The easiest
  way to get it is **Link a PSN account** (`ps5_psn_link`): sign in at playstation.com in a browser, open
  `https://ca.account.sony.com/api/v1/ssocookie`, and paste the `npsso` value when the admin asks. Homie then knows the
  account ID and uses it when you register. The npsso token is a secret: it is used once for the sign-in and never shown or
  logged.

## Tools

Assistant tools are what ChatGPT and Claude can call; admin tools appear only in the admin and the `homed` CLI. Every tool
has English texts for the model and Russian texts for the admin. Most take an optional `ps5` (id or name), which can be left
out when only one console is set up.

| Tool | Audience | What it does |
|---|---|---|
| `ps5_list` | assistant, inventory | the consoles with their state: `on`, `off` (rest mode), `offline`, `unknown`, `unpaired` |
| `ps5_status` | assistant | on, rest mode or off, and the running game or app |
| `ps5_wake` | assistant | wakes from rest mode and waits until the console is on (up to a minute) |
| `ps5_standby` | assistant | rest mode |
| `ps5_home` | assistant | the home screen |
| `ps5_press` | assistant | controller buttons in order (`buttons`, `repeat`); names: `up down left right cross circle square triangle l1 r1 l2 r2 l3 r3 options create ps touchpad` |
| `ps5_type` | assistant | text into the open on-screen keyboard (`text`, `submit`) |
| `ps5_launch` | assistant | launches a game or app by `name`: wakes the console if needed, opens the search, types the name, picks the first result, checks that it runs, remembers it; says what runs instead when it does not |
| `ps5_apps` | assistant | apps seen or launched on the console, and the games of the linked PSN account |
| `ps5_screenshot` | assistant | a JPEG of the screen |
| `ps5_discover` | admin | consoles on the LAN, on or in rest mode; marks the registered ones |
| `ps5_register` | admin | registers a console; the admin asks for the PIN |
| `ps5_rename`, `ps5_remove` | admin | rename a console; forget it and its credentials |
| `ps5_psn_link` | admin | links a PSN account (asks for the npsso token) |
| `ps5_macro_set` | admin | sets the button path of `ps5_launch` |

### The launch path

`ps5_launch` has no direct "start this title" command: Remote Play cannot do that. It follows a button path through the
console's own search: home, the **search path** (buttons from the home screen that open the search), the on-screen
keyboard with the name typed and submitted, then the **result path** (buttons that start the first result). The default path
is a guess for the current home screen; the console's layout differs between system software versions, so you can tune
it with `ps5_macro_set` without a rebuild: step by step with `homie-ps5 press` and `homie-ps5 screenshot`, then
store the path that works. Calling `ps5_macro_set` without arguments restores the default.

## Screenshots, and what they cannot show

Screenshots are decoded from the Remote Play video stream with **ffmpeg**, which must be installed and on the `PATH`
(`brew install ffmpeg`, `apt install ffmpeg`). Nothing else needs it.

Streaming apps such as Netflix show **no picture over Remote Play**: Sony blocks them. This is Sony's choice, not a bug
of the plugin; the status and the running app are still reported.

## Command line

The binary is also a small tool for trying a console without the hub. It uses the same code as the plugin, against a
data directory (`--data-dir`, default `$HOMIE_DATA_DIR` or `./data`):

```sh
homie-ps5 discover
homie-ps5 psn-link                                     # asks for the npsso on stdin, prints the account ID
homie-ps5 register --host <ip> --account-id <base64>   # asks for the PIN on stdin; --account-id not needed after psn-link
homie-ps5 status | wake | standby | home | apps
homie-ps5 press down down cross
homie-ps5 type "Astro Bot" --submit
homie-ps5 launch "Astro Bot"
homie-ps5 screenshot -o shot.jpg
```

`--ps5 <id|name>` picks a console when several are registered, `-v` turns on debug logs on stderr (protocol steps, never
key material).

## Data and secrets

Everything lives in `ps5.json` in the plugin's data directory (file mode 0600): the registered consoles with their
registration keys, the apps seen, the launch path and the PSN link. Nothing is sent anywhere but to your console and,
for the game list, to PSN. Registration keys and PSN tokens never appear in tool results, errors or logs.

## Development

```sh
make lint    # golangci-lint run ./...
make test    # go test -race ./...
make build
```

The build is pure Go (`CGO_ENABLED=0`), so it cross-compiles to macOS and Linux on amd64 and arm64, and to a Raspberry Pi
(linux/armv7). Tests use fakes only: they never touch the network or a real console.
