# homie-ps5

A [Homie](https://github.com/devXpro/homie) plugin for the PlayStation 5 and PS5 Pro. Tell ChatGPT or Claude *"turn on the
PlayStation"*, *"find Astro Bot"* or *"what is on the PS5 screen?"* and it happens. The hub starts homie-ps5 and speaks MCP
to it over stdio; homie-ps5 talks to the console on your home network over Sony's Remote Play protocol. No cloud
service is involved, except PSN when you choose to link an account for the game list.

It can:

- find consoles on the LAN and register Homie with the console's PIN;
- show the state (on, rest mode, off) and the running game or app;
- wake a console from rest mode, put it to rest mode, go to the home screen;
- press controller buttons, and type into the on-screen keyboard with the D-pad;
- search for a game or app, find a video on YouTube, open a film or series in Netflix (calibrated button steps that
  return screenshots for the assistant to check);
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
| `ps5_press` | assistant | controller buttons in order (`buttons`, `repeat`, `screenshot`); names: `up down left right cross circle square triangle l1 r1 l2 r2 l3 r3 options create ps touchpad` |
| `ps5_search` | assistant | opens the search from anywhere, types `text` with the D-pad on the on-screen keyboard (`tab`: `games` or `apps`), presses Done and returns a screenshot of the results |
| `ps5_youtube` | assistant | step 1 of a YouTube video: the `query` in the apps search, down to "Место поиска: YouTube", a screenshot; step 2 is a `ps5_press` the description spells out |
| `ps5_netflix` | assistant | opens a `title` in Netflix blind (launch, `profile`, Netflix search, first suggestion, first result) and stops on its Play button |
| `ps5_apps` | assistant | apps seen on the console, and the games of the linked PSN account |
| `ps5_screenshot` | assistant | a JPEG of the screen |
| `ps5_discover` | admin | consoles on the LAN, on or in rest mode; marks the registered ones |
| `ps5_register` | admin | registers a console; the admin asks for the PIN |
| `ps5_rename`, `ps5_remove` | admin | rename a console; forget it and its credentials |
| `ps5_psn_link` | admin | links a PSN account (asks for the npsso token) |

### Steps, not magic

Remote Play has no "start this title" command, and it cannot hand text to a PS5 (the console ends the session when
the keyboard messages of the protocol are used). So the tools work like a person with a controller: fixed, calibrated
button sequences through the console's own screens (see [docs/CALIBRATION.md](docs/CALIBRATION.md)), and text typed on
the on-screen keyboard by moving the focus with the D-pad to each key. There is no AI in the plugin: the assistant that
calls the tools looks at the screenshots they return, decides the next step and corrects with `ps5_press`.

- **Typing.** Latin text goes on the keyboard's ABC layout, Russian text on its Russian layout, digits and spaces too;
  one alphabet per call, punctuation becomes a space. Every route is exact and never presses past the edge of the
  keyboard (up from its top row would close it). Netflix has its own keyboard (Latin letters and digits).
- **Paced by the picture.** A press can get lost when presses come fast. Without a fixed `wait_ms`, every press waits
  until the video stream shows the picture changed and settled (frame sizes from the stream's packet headers, nothing
  decoded), so presses go as fast as the console takes them. A keyboard press that does not show is pressed once more,
  but only when the stream proved on this session that presses show. When the picture gives no signal, a press waits
  350 ms, the pace that lost nothing on a real console. The knobs are in `session.Pacing`.
- **Searching.** `ps5_search` clamps its way from wherever the focus is to the search icon, so it does not depend on
  where the home screen left the focus. It cannot see which tab the search screen remembered: the screenshot shows it.

## Screenshots, and what they cannot show

Screenshots are decoded from the Remote Play video stream with **ffmpeg**, which must be installed and on the `PATH`
(`brew install ffmpeg`, `apt install ffmpeg`). Nothing else needs it.

Streaming apps such as YouTube and Netflix show **a black picture over Remote Play**: Sony blocks them. This is Sony's
choice, not a bug of the plugin; the status and the running app are still reported, and the tools say which steps are
blind. When a TV plugin with a TV screenshot runs in the same hub (homie-tv's `tv_screenshot`, on the TV the PS5 is
connected to), the assistant can look there: the TV's own capture of the HDMI input shows the picture, Netflix
included. The tool descriptions point the assistant to it; the plugins do not depend on each other.
## Command line

The binary is also a small tool for trying a console without the hub. It uses the same code as the plugin, against a
data directory (`--data-dir`, default `$HOMIE_DATA_DIR` or `./data`):

```sh
homie-ps5 discover
homie-ps5 psn-link                                     # asks for the npsso on stdin, prints the account ID
homie-ps5 register --host <ip> --account-id <base64>   # asks for the PIN on stdin; --account-id not needed after psn-link
homie-ps5 status | wake | standby | home | apps
homie-ps5 press down down cross --screenshot -o shot.jpg
homie-ps5 search "Astro Bot"                         # --tab apps for apps; saves the results screenshot
homie-ps5 youtube "lofi hip hop"
homie-ps5 netflix "Stranger Things" --profile 1 --profiles 5
homie-ps5 screenshot -o shot.jpg
```

`--ps5 <id|name>` picks a console when several are registered, `-v` turns on debug logs on stderr (protocol steps, never
key material).

## Data and secrets

Everything lives in `ps5.json` in the plugin's data directory (file mode 0600): the registered consoles with their
registration keys, the apps seen and the PSN link. Nothing is sent anywhere but to your console and,
for the game list, to PSN. Registration keys and PSN tokens never appear in tool results, errors or logs.

## Development

```sh
make lint    # golangci-lint run ./...
make test    # go test -race ./...
make build
```

The build is pure Go (`CGO_ENABLED=0`), so it cross-compiles to macOS and Linux on amd64 and arm64, and to a Raspberry Pi
(linux/armv7). Tests use fakes only: they never touch the network or a real console.
