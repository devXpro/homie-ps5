// Package session is a Remote Play session with a PS5: everything between registration and a running stream, and
// the commands that ride on it. It is a port of chiaki-ng lib/src/session.c and lib/src/ctrl.c (with
// pyremoteplay session.py as a second reference), PS5 on the LAN only.
//
// # The flow of Open
//
//  1. Session init: "GET /sie/ps5/rp/sess/init" over TCP 9295 with the registration key (RP-Registkey) and
//     Rp-Version 1.0. The console answers 200 with RP-Nonce, or an error with RP-Application-Reason (another device
//     uses Remote Play, Remote Play crashed, a version mismatch, an unknown registration).
//  2. The session cipher: rpcrypt.NewAuthCipher(PS5, nonce, RP-Key of the registration).
//  3. The ctrl channel: a second TCP connection to 9295, "GET /sie/ps5/rp/sess/ctrl" whose RP-Auth (the
//     registration key), RP-Did (a random device ID), RP-OSType, RP-StartBitrate and RP-StreamingType are encrypted
//     with the session cipher at local counters 0 to 4. The console answers 200 with RP-Server-Type, encrypted at
//     remote counter 0. The connection then carries ctrl messages: an 8-byte header (payload size, uint32; type,
//     uint16; zero, uint16; all big endian) and a payload encrypted with the next local counter (what the client
//     sends) or the next remote counter (what it receives); a message without payload uses no counter.
//  4. The console sends the session ID (or asks for the login passcode of its user first). The client answers with
//     the features chiaki-ng's GUI enables: DualSense, the microphone state, the display devices (not the keyboard,
//     see below). It answers every heartbeat request (about every 5 s) at once; the console ends a session whose
//     heartbeats go unanswered for 30 s.
//  5. The stream: takion.Dial with the session ID and the session cipher (package takion). Open returns when the
//     console streams.
//
// # Commands
//
// Buttons go over the stream (Session.Tap, Session.Press). Going home (GO_HOME) and rest mode (GOTO_BED) go over
// the ctrl channel of the running session, as chiaki-ng sends them. Session.Stream is the stream for the video of a
// screenshot. When either channel ends the session ends (Session.Done, Session.Err).
//
// Standby (the function) puts a console to rest mode over ctrl alone, without a stream, as playactor does: session
// init, ctrl, GOTO_BED at once. It is the cheap way when no session runs.
//
// The on-screen keyboard rides on ctrl too: the console says when it opens one (KEYBOARD_OPEN, Session.WaitKeyboard),
// the client sets the text (TEXT_CHANGE_REQ, Session.SetText) and accepts or cancels it (CLOSE_REQ, Session.Submit
// and Session.CancelKeyboard). chiaki-ng has the keyboard messages but its GUI never enables them, and a PS5 has
// been seen to end the stream right after KEYBOARD_ENABLE; so a session sends KEYBOARD_ENABLE only on the first
// WaitKeyboard, and says plainly when the console ends the session over it. Whether a PS5 opens its keyboard to a
// Remote Play client at all is for a live console to show.
//
// # Errors
//
// What a person can fix comes back as a *ps5.UserError that says what to do: Remote Play busy with another device,
// the console asleep or off, a registration the console no longer knows, a login passcode, no keyboard open.
// ErrRefused and ErrNoAnswer are also in the chain of a failed connect, so a caller that just woke the console can
// try again; ErrBusy is in the chain of an "in use" refusal, which a PS5 also gives for about ten seconds after any
// session ends.
//
// # Secrets
//
// The registration key, RP-Key, nonce, the encrypted headers, the session ID, the login passcode and typed text are
// never logged and never part of an error. DEBUG logs show the protocol steps: message types and sizes.
//
// # What is not ported
//
// PS4 targets and the RP-Version fallback (a PS5 knows only 1.0), PSN (internet) sessions over RUDP and holepunch,
// Senkusha (see package takion), the microphone and video/audio receivers.
package session
