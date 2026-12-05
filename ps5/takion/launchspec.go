// Ported from chiaki-ng lib/src/launchspec.c (AGPL-3.0).

package takion

import (
	"encoding/base64"
	"fmt"
)

// launchSpecSizeMax is chiaki-ng's buffer for the JSON, its trailing NUL included.
const launchSpecSizeMax = 1024

// launchSpec is what the client asks the console to stream (chiaki ChiakiLaunchSpec), for a PS5 and H.264 SDR.
type launchSpec struct {
	mtu, rtt              int // rtt in milliseconds
	handshakeKey          []byte
	width, height, maxFPS int
	bitrateKbps           int
}

// format returns the launch spec JSON exactly as chiaki_launchspec_format writes it for a PS5 with the H.264 codec,
// including the space in "adaptiveStreamMode": "resize".
func (l *launchSpec) format() string {
	return fmt.Sprintf(`{"sessionId":"sessionId4321","streamResolutions":[{"resolution":{"width":%d,"height":%d},`+
		`"maxFps":%d,"score":10}],"network":{"bwKbpsSent":%d,"bwLoss":0.001000,"mtu":%d,"rtt":%d,`+
		`"ports":[53,2053]},"slotId":1,"appSpecification":{"minFps":30,"minBandwidth":0,"extTitleId":"ps3",`+
		`"version":1,"timeLimit":1,"startTimeout":100,"afkTimeout":100,"afkTimeoutDisconnect":100},`+
		`"konan":{"ps3AccessToken":"accessToken","ps3RefreshToken":"refreshToken"},`+
		`"requestGameSpecification":{"model":"bravia_tv","platform":"android","audioChannels":"5.1",`+
		`"language":"sp","acceptButton":"X","connectedControllers":["xinput","ds3","ds4"],`+
		`"yuvCoefficient":"bt601","videoEncoderProfile":"hw4.1","audioEncoderProfile":"audio1",`+
		`"adaptiveStreamMode": "resize"},"userProfile":{"onlineId":"psnId","npId":"npId","region":"US",`+
		`"languagesUsed":["en","jp"]},"videoCodec":"avc","dynamicRange":"SDR","handshakeKey":"%s"}`,
		l.width, l.height, l.maxFPS, l.bitrateKbps, l.mtu, l.rtt, base64.StdEncoding.EncodeToString(l.handshakeKey))
}

// encryptLaunchSpec turns the JSON into what BIG carries (stream_connection_send_big): the JSON with its trailing
// NUL, XORed with the session cipher's output for as many zero bytes at counter 0, in base64. The cipher is
// AES-CFB, so encrypting zeros yields an OFB key stream; this is not the same as encrypting the JSON.
func encryptLaunchSpec(json string, encrypt func(counter uint64, plaintext []byte) []byte) (string, error) {
	plain := append([]byte(json), 0)
	if len(plain) > launchSpecSizeMax {
		return "", fmt.Errorf("takion: the launch spec is %d bytes, more than %d", len(plain), launchSpecSizeMax)
	}
	key := encrypt(0, make([]byte, len(plain)))
	if len(key) != len(plain) {
		return "", fmt.Errorf("takion: the session cipher returned %d bytes for %d", len(key), len(plain))
	}
	out := make([]byte, len(plain))
	for i := range plain {
		out[i] = plain[i] ^ key[i]
	}
	return base64.StdEncoding.EncodeToString(out), nil
}
