// Ported from chiaki-ng lib/src/launchspec.c (AGPL-3.0): chiakiLaunchSpecFmt is its format string, copied literal
// by literal.

package takion

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

const chiakiLaunchSpecFmt = "{" +
	"\"sessionId\":\"sessionId4321\"," +
	"\"streamResolutions\":[" +
	"{" +
	"\"resolution\":" +
	"{" +
	"\"width\":%d," +
	"\"height\":%d" +
	"}," +
	"\"maxFps\":%d," +
	"\"score\":10" +
	"}" +
	"]," +
	"\"network\":{" +
	"\"bwKbpsSent\":%d," +
	"\"bwLoss\":0.001000," +
	"\"mtu\":%d," +
	"\"rtt\":%d," +
	"\"ports\":[53,2053]" +
	"}," +
	"\"slotId\":1," +
	"\"appSpecification\":{" +
	"\"minFps\":30," +
	"\"minBandwidth\":0," +
	"\"extTitleId\":\"ps3\"," +
	"\"version\":1," +
	"\"timeLimit\":1," +
	"\"startTimeout\":100," +
	"\"afkTimeout\":100," +
	"\"afkTimeoutDisconnect\":100" +
	"}," +
	"\"konan\":{" +
	"\"ps3AccessToken\":\"accessToken\"," +
	"\"ps3RefreshToken\":\"refreshToken\"" +
	"},\"requestGameSpecification\":{" +
	"\"model\":\"bravia_tv\"," +
	"\"platform\":\"android\"," +
	"\"audioChannels\":\"5.1\"," +
	"\"language\":\"sp\"," +
	"\"acceptButton\":\"X\"," +
	"\"connectedControllers\":[\"xinput\",\"ds3\",\"ds4\"]," +
	"\"yuvCoefficient\":\"bt601\"," +
	"\"videoEncoderProfile\":\"hw4.1\"," +
	"\"audioEncoderProfile\":\"audio1\"" +
	"%s" +
	"}," +
	"\"userProfile\":{" +
	"\"onlineId\":\"psnId\"," +
	"\"npId\":\"npId\"," +
	"\"region\":\"US\"," +
	"\"languagesUsed\":[\"en\",\"jp\"]" +
	"}," +
	"%s" +
	"%s" +
	"\"handshakeKey\":\"%s\"" +
	"}"

// The extras chiaki_launchspec_format adds for a PS5 with H.264 and SDR.
const (
	chiakiExtraPS5     = ",\"adaptiveStreamMode\": \"resize\""
	chiakiExtraAVC     = "\"videoCodec\":\"avc\","
	chiakiExtraSDR     = "\"dynamicRange\":\"SDR\","
	testHandshakeKeyHx = "000102030405060708090a0b0c0d0e0f"
)

func TestLaunchSpecFormat(t *testing.T) {
	hk := mustHex(t, testHandshakeKeyHx)
	l := launchSpec{mtu: 1454, rtt: 1, handshakeKey: hk, width: 1280, height: 720, maxFPS: 30, bitrateKbps: 5000}
	want := fmt.Sprintf(chiakiLaunchSpecFmt, 1280, 720, 30, 5000, 1454, 1,
		chiakiExtraPS5, chiakiExtraAVC, chiakiExtraSDR, "AAECAwQFBgcICQoLDA0ODw==")
	got := l.format()
	if got != want {
		t.Fatalf("launch spec\n%s\nwant\n%s", got, want)
	}
	if !json.Valid([]byte(got)) {
		t.Fatal("the launch spec is not JSON")
	}
	if len(got)+1 > launchSpecSizeMax {
		t.Fatalf("the default launch spec is %d bytes", len(got))
	}
}

// xorCipher stands in for the session cipher: a key stream that depends on the counter and the position.
func xorCipher(counter uint64, plaintext []byte) []byte {
	out := make([]byte, len(plaintext))
	for i := range plaintext {
		out[i] = plaintext[i] ^ byte((counter+uint64(i)*7+3)&0xff)
	}
	return out
}

func TestEncryptLaunchSpec(t *testing.T) {
	enc, err := encryptLaunchSpec(`{"a":1}`, xorCipher)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := base64.StdEncoding.DecodeString(enc)
	if err != nil {
		t.Fatal(err)
	}
	// the JSON and its NUL, XORed with the cipher's output for zeros at counter 0
	plain := xorCipher(0, raw)
	if !bytes.Equal(plain, []byte("{\"a\":1}\x00")) {
		t.Fatalf("decrypted %q", plain)
	}
}

func TestEncryptLaunchSpecLimits(t *testing.T) {
	if _, err := encryptLaunchSpec(strings.Repeat("x", launchSpecSizeMax-1), xorCipher); err != nil {
		t.Fatalf("1023 bytes: %v", err)
	}
	if _, err := encryptLaunchSpec(strings.Repeat("x", launchSpecSizeMax), xorCipher); err == nil {
		t.Fatal("1024 bytes and the NUL accepted")
	}
	short := func(_ uint64, p []byte) []byte { return p[1:] }
	if _, err := encryptLaunchSpec("{}", short); err == nil {
		t.Fatal("a cipher returning too few bytes accepted")
	}
}
