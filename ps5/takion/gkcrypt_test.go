// Ported from chiaki-ng test/gkcrypt.c and test/takion.c (AGPL-3.0); the pyremoteplay vectors come from its
// tests/test_crypt.py.

package takion

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"os"
	"strings"
	"testing"
)

// mustHex decodes hex with optional spaces.
func mustHex(t testing.TB, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(strings.Join(strings.Fields(s), ""))
	if err != nil {
		t.Fatalf("bad hex %q: %v", s, err)
	}
	return b
}

func mustGKCrypt(t testing.TB, index uint8, handshakeKey, secret []byte) *gkCrypt {
	t.Helper()
	g, err := newGKCrypt(index, handshakeKey, secret)
	if err != nil {
		t.Fatal(err)
	}
	return g
}

func TestGKCryptKeyStream(t *testing.T) {
	g := mustGKCrypt(t, 42,
		mustHex(t, "83cf931a6aa769a6c4485d19c15ccc52"),
		mustHex(t, "73c8d549c4d9db502ec044ea33648c6ac9f36c41b6a0504fe093defb619b0973"))
	if want := mustHex(t, "08816fa2e5558961d5a286d90eec5b8c"); !bytes.Equal(g.keyBase[:], want) {
		t.Fatalf("key %x, want %x", g.keyBase, want)
	}
	if want := mustHex(t, "2ae1bb3d84dc9aa9c352a4cf3ffb8b72"); !bytes.Equal(g.iv[:], want) {
		t.Fatalf("iv %x, want %x", g.iv, want)
	}
	want := mustHex(t, "0f6d89855ba786745ba1fe5c81196cd554c41ccaf6e934a4892698b06212b31a")
	if got := g.keyStream(0x30, 0x20); !bytes.Equal(got, want) {
		t.Fatalf("key stream %x, want %x", got, want)
	}
	want = mustHex(t, "14319ff8be0817a4fc28490b1e5f7b7efae914dec6dfe75dd69c753f9462d52c")
	if got := g.keyStream(1<<32+0x420, 0x20); !bytes.Equal(got, want) {
		t.Fatalf("high key stream %x, want %x", got, want)
	}
}

func TestGKCryptEnDecrypt(t *testing.T) {
	g := mustGKCrypt(t, 42,
		mustHex(t, "14f1e6946c5dcea8b7aa4850f64d21ac"),
		mustHex(t, "0ceb7709834d7afc50b8468cc63c1e7c4e4a88934280c128e61ee9d41b8c6936"))
	if want := mustHex(t, "277aa51dacd15f0e5412face0dc4636a"); !bytes.Equal(g.keyBase[:], want) {
		t.Fatalf("key %x", g.keyBase)
	}
	if want := mustHex(t, "ef2040c2153c0266321f42bbf450344d"); !bytes.Equal(g.iv[:], want) {
		t.Fatalf("iv %x", g.iv)
	}
	plain := mustHex(t, "4e619f945d4b8ebd2a154d036acd49569cc75ce3e700179a38d9695345f90cb58c05650f70")
	for _, c := range []struct {
		keyPos uint64
		want   string
	}{
		{0x11, "23f48dd8aaf9589bb1944fad2b8daa8d2588faf8b6d417f45f78ecf54e3720b0768107679a"},
		{1<<32 + 0x420, "2b9ee983274408b117f537a0d9c2c6059578b278fd178c52f4179dee3f62e63001614cf4a1"},
	} {
		want := mustHex(t, c.want)
		buf := bytes.Clone(plain)
		g.encrypt(c.keyPos, buf)
		if !bytes.Equal(buf, want) {
			t.Fatalf("encrypt at %#x: %x, want %x", c.keyPos, buf, want)
		}
		buf = bytes.Clone(plain)
		g.decrypt(c.keyPos, buf)
		if !bytes.Equal(buf, want) {
			t.Fatalf("decrypt at %#x: %x, want %x", c.keyPos, buf, want)
		}
	}
}

// gmacTestCrypt is chiaki's test setup for GMAC: a zeroed GKCrypt with only the current GMAC key and the IV set, so
// a key index above 0 derives its key from an all-zero base.
func gmacTestCrypt(t *testing.T, key, iv string) *gkCrypt {
	t.Helper()
	g := &gkCrypt{}
	copy(g.keyGMACCurrent[:], mustHex(t, key))
	copy(g.iv[:], mustHex(t, iv))
	return g
}

func checkGMAC(t *testing.T, g *gkCrypt, keyPos uint64, buf []byte, want string) {
	t.Helper()
	got, err := g.gmac(keyPos, buf)
	if err != nil {
		t.Fatal(err)
	}
	if w := mustHex(t, want); !bytes.Equal(got[:], w) {
		t.Fatalf("gmac at %#x = %x, want %x", keyPos, got, w)
	}
}

func TestGKCryptGMAC(t *testing.T) {
	const key, iv = "b64b1e653fbba7ab80b31e5a324decc0", "7cc8d0199edfd8c3b50f32ee36336a5a"
	checkGMAC(t, gmacTestCrypt(t, key, iv), 0x69a0, chiakiGMACBuf, "6f811097")
	checkGMAC(t, gmacTestCrypt(t, key, iv), 1<<32+0x420, chiakiGMACBuf, "4a309810")
}

func TestGenGMACKey(t *testing.T) {
	// the same vector is in pyremoteplay's test_get_gmac_key
	got := genGMACKey(1, mustHex(t, "beeba0f03d05707d3ac73cd732b94801"), mustHex(t, "e87187e763e0df463dc2024a2cd29c45"))
	if want := mustHex(t, "e3db92d9ddd36899aefd9b15e1a6878b"); !bytes.Equal(got[:], want) {
		t.Fatalf("gmac key %x, want %x", got, want)
	}
}

func TestGKCryptGMACSplit(t *testing.T) {
	const key, iv = "35958187ebcb63549000d7d5bdf4c5f4", "b8defca448f04c3fd5940e1c046463b1"
	checkGMAC(t, gmacTestCrypt(t, key, iv), 0xadf0, chiakiGMACSplitBuf, "d66a07b7")
	checkGMAC(t, gmacTestCrypt(t, key, iv), 1<<32+0x420, chiakiGMACSplitBuf, "f017953c")
}

func TestGKCryptGMACMultipleOfKeyRefresh(t *testing.T) {
	g := mustGKCrypt(t, 3,
		mustHex(t, "7058375091ead1377158ecb30bea2387"),
		mustHex(t, "3c3af0ecd6331bb16d244f4819de063dc70eac9570ac249286a724d07a375552"))
	checkGMAC(t, g, 0x6b1de0, chiakiGMACRefreshData, "20cca5f1") // 0x6b1de0 is a multiple of the refresh interval
}

// The pyremoteplay key material of tests/test_crypt.py.
const (
	pyHandshakeKey = "fc5d4ba03a353abb6a7fac791b17bb34"
	pySecret       = "b81c6146e749738c9630ca13ff71e59b3bf94198d467a5a2bc7804928143ec1d" //nolint:gosec // G101: a published test vector
)

func TestGKCryptPyremoteplayGMAC(t *testing.T) {
	local := mustGKCrypt(t, gkIndexLocal, mustHex(t, pyHandshakeKey), mustHex(t, pySecret))
	remote := mustGKCrypt(t, gkIndexRemote, mustHex(t, pyHandshakeKey), mustHex(t, pySecret))

	// pyremoteplay advances its key_pos by the data lengths as they are: 0, then 29, then 31
	checkGMAC(t, local, 0, pyLocalData1, "7b06b20a")
	checkGMAC(t, local, uint64(len(pyLocalData1)), pyLocalData2, "05b7af62")
	checkGMAC(t, local, uint64(len(pyLocalData1))+2, pyLocalData3, "8d79a4ee")

	checkGMAC(t, remote, 0, pyRemoteData1, "04405ef4")
	checkGMAC(t, remote, 16, pyRemoteData2, "b95f9f2c")
	checkGMAC(t, remote, 32, pyRemoteData3, "edbaf761")
}

func TestGKCryptPyremoteplayEncryptDecrypt(t *testing.T) {
	g := mustGKCrypt(t, 42, mustHex(t, pyHandshakeKey), mustHex(t, pySecret))
	if want := mustHex(t, "016e1babd03c00060d7ea98e97dde369"); !bytes.Equal(g.keyBase[:], want) {
		t.Fatalf("key %x", g.keyBase)
	}
	if want := mustHex(t, "bcb7037b7b3de03d6229475614ae854c"); !bytes.Equal(g.iv[:], want) {
		t.Fatalf("iv %x", g.iv)
	}
	data := mustHex(t, "4e619f945d4b8ebd2a154d036acd49569cc75ce3e700179a38d9695345f90cb58c05650f70")
	enc := mustHex(t, "368dd4214bbe40ccea92fe77e4672c315889566f6cb45f1831a7a52e38ba3725675c1353b0")
	// pyremoteplay's key_pos 1 is chiaki-ng's 1 + 16: chiaki skips the first key stream block of a payload
	buf := bytes.Clone(data)
	g.encrypt(1+gkBlockSize, buf)
	if !bytes.Equal(buf, enc) {
		t.Fatalf("encrypt %x, want %x", buf, enc)
	}
	g.decrypt(1+gkBlockSize, buf)
	if !bytes.Equal(buf, data) {
		t.Fatalf("decrypt %x, want %x", buf, data)
	}
}

func TestGKCryptPyremoteplayEncryptFeedbackState(t *testing.T) {
	local := mustGKCrypt(t, gkIndexLocal, mustHex(t, pyHandshakeKey), mustHex(t, pySecret))
	// the plaintext is the idle feedback state of protocol 9
	payload := mustHex(t, "a0ff7fff7fff7fff7f9999ff7ffef7ef1f0000000000000000")
	state := IdleControllerState()
	formatted := make([]byte, feedbackStateSizeV9)
	formatFeedbackStateV9(formatted, &state)
	if !bytes.Equal(formatted, payload) {
		t.Fatalf("idle feedback state %x, want %x", formatted, payload)
	}
	local.encrypt(0xa3+gkBlockSize, payload)
	if want := mustHex(t, "852060f226be5a09799366b54b47c1a444d00769f0164ff829"); !bytes.Equal(payload, want) {
		t.Fatalf("encrypted %x, want %x", payload, want)
	}
}

func TestTakionFormatCongestion(t *testing.T) {
	g := mustGKCrypt(t, 2,
		mustHex(t, "54654c345cac56b8eae6152ade1ce2e8"),
		mustHex(t, "0034f821c7d9dea9e911ca5ad67d11ce4f02b1ce1ee7c38d5439fa64e3dbd80d"))
	const keyPos = 0x1e5
	buf := formatCongestion(congestionPacket{word0: 0x42, received: 26, lost: 10}, keyPos)
	if want := mustHex(t, "050042001a000a0000000000 0001e5"); !bytes.Equal(buf, want) {
		t.Fatalf("congestion %x, want %x", buf, want)
	}
	if _, _, err := packetMAC(g, buf, keyPos); err != nil {
		t.Fatal(err)
	}
	if want := mustHex(t, "050042001a000a648a7c74 000001e5"); !bytes.Equal(buf, want) {
		t.Fatalf("congestion with MAC %x, want %x", buf, want)
	}
}

// TestAVPacketParseRealVideo decrypts 24 video packets of a real stream (chiaki-ng's
// takion_av_packet_parse_real_video.inl, protocol 9) with one key state, as a stream does.
func TestAVPacketParseRealVideo(t *testing.T) {
	g := mustGKCrypt(t, 3,
		mustHex(t, "b3148857b046059662 37e055b560c406"),
		mustHex(t, "aabc10460d6ded4b583388dbdb0286db2dd8915237eb593742acb75d5d5e82b4"))
	f, err := os.Open("testdata/real_video.txt")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()

	var ks keyState
	n := 0
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 64*1024)
	for sc.Scan() {
		line := sc.Text()
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 2 {
			t.Fatalf("line %q", line)
		}
		packet, err := base64.StdEncoding.DecodeString(fields[0])
		if err != nil {
			t.Fatal(err)
		}
		nalu, err := base64.StdEncoding.DecodeString(fields[1])
		if err != nil {
			t.Fatal(err)
		}
		p, err := parseAVPacket(false, packet, &ks)
		if err != nil {
			t.Fatalf("packet %d: %v", n, err)
		}
		if !p.Video || len(p.Data) != len(nalu) {
			t.Fatalf("packet %d: video %v, %d bytes, want %d", n, p.Video, len(p.Data), len(nalu))
		}
		g.decrypt(p.KeyPos+gkBlockSize, p.Data)
		if !bytes.Equal(p.Data, nalu) {
			t.Fatalf("packet %d: decrypted payload differs", n)
		}
		n++
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	if n != 24 {
		t.Fatalf("%d packets, want 24", n)
	}
}
