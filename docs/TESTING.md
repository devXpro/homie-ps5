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

### 6. Buttons

```sh
bin/homie-ps5 press down down cross -v
bin/homie-ps5 press triangle cross -v      # from the home screen: should open search
```

### 7. Typing

Open the search (step 6), then:

```sh
bin/homie-ps5 type "astro" -v
```

One of three things happens; tell which:

1. `ctrl: keyboard open` and the text appears on the TV — typing works;
2. "No on-screen keyboard is open" — the console does not report its keyboard to Remote Play;
3. "typing does not work over Remote Play" — the console closed the session when the keyboard was enabled.

Cases 2 and 3 mean `launch` needs another path (the game library instead of search).

### 8. Launch

```sh
bin/homie-ps5 launch "Astro Bot" -v
```

Note what the TV shows after each step of the macro. If it stops on the search results, the result path needs
another `cross`; tune it with the admin tool *Launch macro* (`ps5_macro_set`). Search results mix installed games
with PlayStation Store items, so keep the result path short: a single `cross` opens a Store page at worst, a
second one could land on *Purchase*. `ps5_macro_set` refuses more than two `cross` in the result path, and `launch`
presses it one button at a time and stops when the console reports the PlayStation Store. Whether a PS5 reports the
Store at all is not confirmed: open a Store page by hand and run `bin/homie-ps5 status -v`; send the running app's
name and title ID it shows (the check expects `NPXS40047` or a name with "PlayStation Store").

### 9. Screenshot

```sh
bin/homie-ps5 screenshot -o shot.jpg -v
```

Expect a JPEG of the screen (720p, 50–150 KB). On a streaming app (Netflix and the like) the console sends no
picture over Remote Play by Sony's design: the command says so.

### 10. Under the hub

Add the plugin to a **scratch** hub (never your live data dir), as in Homie's PLUGINS.md, then try the same
through `homed tool call`, and check that the session is reused between calls and closes after 5 minutes idle.
