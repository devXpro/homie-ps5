// Package takion is the Remote Play stream connection to a PS5: the Takion transport over UDP 9296, its key
// exchange and encryption, and the controller input that rides on it. It is a port of chiaki-ng (lib/src/takion.c,
// takionsendbuffer.c, reorderqueue.c, gkcrypt.c, ecdh.c, congestioncontrol.c, packetstats.c, feedback.c,
// feedbacksender.c, controller.c, launchspec.c and streamconnection.c), byte for byte where packets are concerned.
//
// # The flow of Dial
//
// Dial runs what chiaki-ng's stream connection runs once the ctrl channel of session init is up:
//
//  1. Takion handshake, like SCTP: INIT, INIT_ACK (the console's tag and a cookie), COOKIE, COOKIE_ACK. Each step is
//     tried three times with a 5 s wait.
//  2. BIG: protocol version 12, the session ID of the ctrl channel, the launch spec (the stream the client wants:
//     H.264, 1280x720, 30 fps and a modest bitrate by default; see [Config]) and the client's secp256k1 public key
//     signed with the handshake key. The launch spec is JSON encrypted with the session init cipher.
//  3. BANG: the console accepts the launch spec and sends its public key. Both sides derive the ECDH secret; from it
//     and the handshake key come the two GKCrypt ciphers (client to console with index 2, the other way with 3).
//     From now on every packet carries a 4-byte GMAC and AV payloads are encrypted.
//  4. STREAMINFO: the resolutions with their video headers and the audio header. The client acknowledges it,
//     announces its controller (a DualSense unless [Config.DualShock4]) and sends its own STREAMINFO for the
//     microphone, as chiaki-ng does. Dial returns here: the stream is up.
//
// While the stream is up, a heartbeat goes out every second and a congestion report every 200 ms, the controller
// state goes out as feedback state (sticks and motion, at least every 200 ms) and feedback history (button and touch
// events, one packet per event, the last one repeated after 20, 50, 100 and 200 ms), and video and audio packets come
// to the handler set with [Stream.SetAVHandler] with their payload decrypted. Close sends DISCONNECT and closes the
// socket; when the console disconnects or the socket fails, [Stream.Done] closes and [Stream.Err] says why. A console
// that vanished without a word only shows by its silence: [Stream.LastReceived].
//
// # Using a Stream
//
//	s, err := takion.Dial(ctx, takion.Config{Addr: addr, SessionID: id, Encrypt: cipher.Encrypt})
//	if err != nil {
//		return err
//	}
//	defer s.Close()
//	s.SetAVHandler(onAV)                                   // video and audio, decrypted
//	err = s.Tap(ctx, ps5.ButtonCross, takion.DefaultTapHold) // press, hold, release
//
// [Stream.SetControllerState] sets the whole controller (buttons, triggers, sticks, touches, motion) and
// [Stream.ControllerState] reads it back; [Stream.RequestIDR] and [Stream.ReportCorruptFrame] are for the video
// decoder. The congestion reports count the video units themselves, whether or not a handler takes the video.
//
// # What the caller supplies
//
// The session layer (session init over HTTP and the ctrl channel) is not here. Dial needs from it:
//
//   - [Config.Addr]: the console's address;
//   - [Config.SessionID]: the session ID the ctrl channel received;
//   - [Config.Encrypt]: the session init cipher, chiaki-ng's chiaki_rpcrypt_encrypt after chiaki_rpcrypt_init_auth
//     with the console's nonce and the registration key ("morning"); it encrypts the launch spec at counter 0.
//
// The handshake key is made here, fresh for every stream, as chiaki-ng does, unless [Config.HandshakeKey] gives one.
//
// # Secrets
//
// The handshake key, the ECDH secret, the GKCrypt keys, the launch spec and the session ID are never logged, at any
// level, and never part of an error.
//
// # What is not ported
//
// Senkusha (the MTU and RTT probe before the stream): the launch spec carries chiaki-ng's fallback values, MTU 1454
// and RTT 1 ms, which pyremoteplay uses as its defaults too. Microphone audio, haptics, rumble and trigger effects
// (received and ignored), PS4 consoles (the protocol 9 packet parser stays for the reference test vectors), PSN
// (internet) connections and the video and audio receivers (frame assembly, FEC, decoding).
package takion

// StreamPort is the UDP port of the stream connection on the console.
const StreamPort = 9296

// ProtocolVersionPS5 is the Takion protocol version a PS5 speaks.
const ProtocolVersionPS5 = 12

// HandshakeKeySize is the size of the handshake key.
const HandshakeKeySize = 16
