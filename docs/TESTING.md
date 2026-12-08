# Testing homie-ps5

## Unit tests

```sh
go test -race ./...
golangci-lint run ./...
```

Everything runs against fakes on 127.0.0.1: a fake console for discovery, registration, session init, the ctrl
channel and the Takion stream, a fake video source, and `httptest` fakes of the PSN endpoints. The crypto is
checked with the test vectors of chiaki-ng and pyremoteplay. Three screenshot tests need `ffmpeg` on `PATH` and
skip without it.

## Live tests on a real PS5

No test touches a console by itself. Run these by hand, in this order, from a computer on the same network as the
console. Each step builds on the one before; when one fails, stop and send its `-v` output (it never contains key
material, the PIN or tokens).

### Before you start

On the PS5:

- **Settings → System → Remote Play → Enable Remote Play**: on.
- **Settings → System → Power Saving → Features Available in Rest Mode**: *Stay Connected to the Internet* and
  *Enable Turning On PS5 from Network*: on.
- No login passcode on the user, or set `HOMIE_PS5_LOGIN_PASSCODE` for the CLI.
- Close PS Remote Play on phones and computers: the console takes one Remote Play client at a time.

On the computer: Go 1.26 to build, `ffmpeg` for screenshots (`brew install ffmpeg`).

```sh
go build -o bin/homie-ps5 ./cmd/homie-ps5
export HOMIE_DATA_DIR=/tmp/ps5-live   # a scratch dir; ps5.json with the keys lands here
mkdir -p $HOMIE_DATA_DIR
```

### 1. Discovery and status (read-only)

```sh
bin/homie-ps5 discover -v
```

Expect your console with its address, `PS5`, and `on` or `standby`. While a game runs, check whether the line shows
the running app (PS5 firmware may or may not report it; `launch` relies on it to verify).

### 2. PSN account ID

Sign in at playstation.com in a browser, then open `https://ca.account.sony.com/api/v1/ssocookie` and copy the
`npsso` value.

```sh
bin/homie-ps5 psn-link -v        # paste the npsso when asked
```

It prints the account ID (base64). Under the hub, the admin tool *Link PlayStation account* does the same.

### 3. Registration

On the PS5: **Settings → System → Remote Play → Link Device**. It shows an 8-digit PIN for a few minutes.

```sh
bin/homie-ps5 register --host <console ip> --name "Living room PS5" -v   # paste the PIN when asked
```

`--account-id <base64>` is needed only when step 2 was skipped.

### 4. Rest mode and wake

```sh
bin/homie-ps5 standby -v     # the console goes to rest mode in ~10 s
bin/homie-ps5 status
bin/homie-ps5 wake -v        # returns once the console answers "on"
```

### 5. The session

```sh
bin/homie-ps5 home -v
```

Expect, in order: session init 200, ctrl 200, a session ID, the stream handshake, `session: up`, and the home
screen on the TV. A second command right after the first waits ~11 s: the console answers "busy" for a few
seconds after a session ends, and the CLI opens a new session per command.

### 6. Buttons and pacing

```sh
bin/homie-ps5 press down down cross -v
bin/homie-ps5 press up up up up up up left left left left left left right right --screenshot -o path.jpg -v
```

The second command should end with the focus on the search icon (top right) from wherever the focus was. In the `-v`
log every press without a `wait_ms` has a `session: press` line with `verdict` (`changed`, `unchanged`, `no signal`),
`threshold_bytes`, `peak_bytes` and `after`. Send a few of these lines: they show whether the frame sizes tell a
press apart on your console, which tunes `session.Pacing`. Moves that clamp at an edge (the extra `up`s) should say
`unchanged` or `no signal` and take about 450 ms; real moves should say `changed` and go faster.

### 7. Search with the on-screen keyboard

```sh
bin/homie-ps5 search "Fortnite" -o search.jpg -v
bin/homie-ps5 search "Ведьмак 3" -o search-ru.jpg -v
bin/homie-ps5 search "netflix" --tab apps -o search-apps.jpg -v
```

Watch the TV. Expect: home, the search screen, the tab, the keyboard, the old text cleared, the text typed key by key,
Done, results with the focus on the first one. Check on the screenshots:

1. the tab: "Игры" for the first two, "Мультимедиа" for the third. The tool switches with `l1` twice (and `r1` for
   apps), assuming `l1` stops at the first tab; if it goes round instead, say so;
2. the text in the field, letter by letter (a lost or doubled press shows here; `session: the press did not show,
   pressing it again` in the log marks a repeat);
3. that 24 squares cleared the text the field kept from the search before;
4. "Ведьмак 3": the digit comes from the lowercase Russian layout, which is assumed to show after the first letter.

### 8. YouTube and Netflix (blind; the TV is the eyes)

```sh
bin/homie-ps5 youtube "lofi hip hop" -o yt.jpg -v
bin/homie-ps5 press cross -v              # only when yt.jpg shows the focus on "Место поиска: YouTube"
bin/homie-ps5 press cross -v              # about 5 s later: plays the first video
```

Then close Netflix if it runs (home tile or search result → `options` → "Закрыть приложение"), and:

```sh
bin/homie-ps5 netflix "stranger" --profile 1 --profiles 5 -v
```

Expect on the TV: Netflix starts, the profile list, the chosen profile, Netflix search, "stranger" typed, the first
suggestion, the first result, its page with the focus on Play/Resume, and nothing playing. If a TV plugin with
`tv_screenshot` is in the hub, its screenshot of the TV shows each step (the TV's HDMI capture is not blocked).
Say where it went off: the waits (8-10 s for Netflix and a profile) and the profile route (the list opens on the
last profile) are the likely ones. Also try `homie-ps5 netflix` while Netflix runs and the console reports it in
`status`: it must refuse and press nothing.

### 9. Screenshot

```sh
bin/homie-ps5 screenshot -o shot.jpg -v
```

Expect a JPEG of the screen (720p, 50–150 KB). On a streaming app (Netflix and the like) the console sends no
picture over Remote Play by Sony's design (or a black one): the command says so. The TV's own screenshot
(`tv_screenshot` of a TV plugin, on the TV the PS5 is connected to) does show it.

### 10. Under the hub

Add the plugin to a **scratch** hub (never your live data dir), as in Homie's PLUGINS.md, then try the same
through `homed tool call`, and check that the session is reused between calls and closes after 5 minutes idle.
