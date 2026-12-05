# F: fixes from the independent review

Status: DONE, not committed. `go mod tidy` (no change), gofmt clean, `golangci-lint run ./...` 0 issues,
`go test -race ./...` green, `CGO_ENABLED=0 go build ./...` and `GOOS=linux GOARCH=arm GOARM=7 go build ./...` OK.
Nothing touched a LAN, a console or a Sony endpoint.

| # | Fix | Files | Test |
|---|-----|-------|------|
| 1 | `Console` remembers per address when a wake (by `Wake` or by `ensureOn`) brought the console up; `ensureOn` reports `woke=true` for an `On` console within `readyTimeout` of that, so `Home` after `ps5_wake`/`ps5_launch`'s wake still retries refusals | `internal/console/console.go` | `TestWakeThenHome` |
| 2 | MAC mismatches are counted per connection, one WARN per stream (packet type, key_pos), the count goes into the "no BANG/STREAMINFO within" error | `ps5/takion/takion.go`, `ps5/takion/stream.go` | `TestDialWrongMAC` |
| 3 | ffmpeg gets its own `decodeTimeout` (10 s) from the moment the keyframe is there (`WithoutCancel` + `WithTimeout`; a cancel of ctx still stops it); `captureTimeout` bounds only the wait for the picture; a keyframe that is there when ctx ends is taken | `ps5/video/video.go`, `internal/console/console.go` (comment) | `TestCaptureLateKeyframe`, `TestCaptureKeyframeAtDeadline`; `TestCaptureBrokenFFmpeg` "too slow" now runs on `decodeTimeout` |
| 4 | `-flags2 +showall` before `-i` | `ps5/video/ffmpeg.go` | `TestDecodeJPEGIntraFrame`: a non-IDR all-I frame (libx264 open GOP) gives no picture without the flag even on ffmpeg 9.0.2, a JPEG with it; the other real-ffmpeg tests pass with it |
| 5 | The result path is pressed one button at a time; between presses `launch` asks the status and stops with a sentence when the console shows the PlayStation Store (title ID `NPXS40047` from the community PS5 Dev Wiki, or a name "Store" / containing "PlayStation Store", any case, ™ ignored; what a PS5 really reports is unconfirmed, TESTING.md step 8 asks to check). `ps5_macro_set` refuses more than 2 `cross` in the result path (`store.MaxResultCross`). `sameTitle` finds a name inside another only from 3 letters/digits on, shorter names must match whole | `internal/tools/launch.go`, `internal/store/macro.go`, `docs/TESTING.md` | `TestLaunchFailures/the Store opens`, `.../a custom macro` (now one press per step), `TestMacro` "three crosses", `TestSameTitle` (GT vs GT7) |
| 6 | `takion.Stream.LastReceived()` (any datagram); the session's watch ends a session whose stream stays silent > 5 s (`silenceTimeout`, checked every 1 s) with "The PS5 stopped answering…", so the console reopens on the next command | `ps5/takion/takion.go`, `ps5/takion/stream.go`, `ps5/takion/doc.go`, `ps5/session/session.go` | `TestSessionEnds/console goes silent`; `TestCongestionCountsVideo` checks LastReceived moves |
| 7 | A malformed `RP-KeyType` is 0 with a DEBUG line, as chiaki-ng's strtoul; `parseResult` takes the logger | `ps5/regist/regist.go` | `TestParseResultErrors` ("two" → 0, no error) |
| 8 | `Home`/`Press` wake with an own limit (`wakeTimeout`, 60 s) and the same sentence as `ps5_wake` (Enable Turning on PS5 from Network) | `internal/console/console.go` | `TestHomeWakeBounded` |
| 9a | Answers with codes other than 200/620 are kept as `ps5.StateUnknown` ("unknown"); `ps5_list` shows "unknown"/"not known", status and discover have their words, the console says it answers with an unknown state instead of "does not answer" | `ps5/ps5.go`, `ps5/ddp/ddp.go`, `internal/tools/handlers.go`, `internal/tools/admin.go`, `internal/console/console.go` | `TestParseAnswer` (404), `TestListStates` |
| 9b | `probe` checks ctx after setting the read deadline, so a cancel whose AfterFunc ran just before is not lost for an interval | `ps5/ddp/ddp.go` | `TestDiscoverCanceledBeforeRead` (cancels from the log between send and read; fails without the fix) |
| 9c | The registration search goes out again every 500 ms within the 3 s window (same ctx-after-deadline check) | `ps5/regist/regist.go` | `TestRegisterLostSearch` |
| 10 | takion counts the units of each video frame itself (pushed when the next frame starts, as chiaki-ng), whether or not an AV handler is set; `Stream.ReportFrameStats` and video's reporting are gone, so nothing counts twice | `ps5/takion/stream.go`, `ps5/video/video.go` | `TestCongestionCountsVideo`, `TestCaptureKeyframe` (no reports from video) |
| 11 | Attribution line on `ps5/video/video.go`; every other ported file already had one | `ps5/video/video.go` | n/a |
| 12 | CLI `psn-link`: asks for the npsso on stderr, reads it from stdin, runs `ps5_psn_link`, prints the result with the account ID | `cmd/homie-ps5/cli.go`, `cmd/homie-ps5/main.go`, `README.md` | `TestCLIPSNLink` |

Also: `GOOS=linux GOARCH=arm GOARM=7 go build ./...` failed at HEAD: `ps5/session/ctrl.go` masked an `int` with
`0xffffffff`, which overflows `int` on 32-bit. Now a plain `uint32(len(...))` with a G115 nolint.

Open: the npsso typed into `psn-link` is echoed by the terminal (as the PIN is); hiding it needs `golang.org/x/term`.
