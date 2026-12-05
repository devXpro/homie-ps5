// Ported from chiaki-ng test/rpcrypt.c and test/regist.c (AGPL-3.0) and pyremoteplay tests/test_register.py
// (GPL-3.0).

package rpcrypt

import (
	"bytes"
	"crypto/aes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"testing"
)

func unhex(s string) []byte {
	b, err := hex.DecodeString(s)
	if err != nil {
		panic(err)
	}
	return b
}

func eq(t *testing.T, what string, got []byte, want string) {
	t.Helper()
	if g := hex.EncodeToString(got); g != want {
		t.Errorf("%s:\n got %s\nwant %s", what, g, want)
	}
}

// TestTableDigests pins every table to the SHA-256 of the same table in chiaki-ng lib/src/rpcrypt.c (computed from
// the reference text; pyremoteplay keys.py has identical bytes).
func TestTableDigests(t *testing.T) {
	for _, tc := range []struct {
		name  string
		table []byte
		size  int
		sum   string
	}{
		{"keys_a_ps4", keysAPS4[:], 0x70 * 0x20, "2966fd3c1ba2fdd1fdeb8db5fbd9ef6fa41e4b4b351a724a36e653ffcd786696"},
		{"keys_a_ps5", keysAPS5[:], 0x70 * 0x20, "1db53dc52e9259b87d3b4e6c93ed008eb3aeed3a05d8dbeb27ce12c92511beb9"},
		{"keys_b_ps4", keysBPS4[:], 0x70 * 0x20, "42a65bb3ca48909313574cd37805bf0435f78cfc884538f828dffb343042286e"},
		{"keys_b_ps5", keysBPS5[:], 0x70 * 0x20, "22f6776ae81cc9bf2e562abee4618e3a32557875af5cd346145a5f2a5d81009b"},
		{"ps4_keys_1", keys1PS4[:], 512, "4aacf71fe36d53b46faa277a04c73e3c115eb3d4b4ae7732e919a6d1b35f5f54"},
		{"ps5_keys_1", keys1PS5[:], 512, "3299d292a30e9be23c16a79bdd1a7cf8862a973ead751fd20d6d7c48154edeb0"},
		{"ps4_keys_0", keys0PS4[:], 512, "e7d94548c4b9dba6076a89ba1dfb466cf7b635fcbc4e9efc8ec844d946c6df75"},
		{"ps5_keys_0", keys0PS5[:], 512, "53b11608360076562655967ca89d6bd5e9b8c05220644075bb49876c95cd3965"},
	} {
		if len(tc.table) != tc.size {
			t.Errorf("%s: %d bytes, want %d", tc.name, len(tc.table), tc.size)
		}
		sum := sha256.Sum256(tc.table)
		eq(t, tc.name+" sha256", sum[:], tc.sum)
	}
	// The 16-byte constants, as written in chiaki-ng (and pyremoteplay for the HMAC keys).
	eq(t, "echo_a", echoA[:], "0149879b65398b394b3a8d48c30aef51")
	eq(t, "echo_b", echoB[:], "e1ec9c3addbd0885fc0e1d789032c004")
	eq(t, "regist_aes_key", registAESKeyPS4Pre10[:], "3f1cc4b6dcbb3ecc50baedef9734c7c9")
	eq(t, "hmac_key_ps5", hmacKeyPS5[:], "464687b349ca8ce859c5270f5d7a69d6")
	eq(t, "hmac_key_ps4", hmacKeyPS4[:], "20d66f5904ea7c14e557ffc52e488ac8")
	eq(t, "hmac_key_ps4_pre10", hmacKeyPS4Pre10[:], "ac078883c83a1fe811463af39ee3e377")
}

// chiaki-ng test/rpcrypt.c: bright_ambassador_ps4_pre10 and bright_ambassador (CHIAKI_TARGET_PS4_10).
func TestBrightAmbassador(t *testing.T) {
	for _, tc := range []struct {
		target                     Target
		nonce, morning             string
		wantBright, wantAmbassador string
	}{
		{
			PS4Pre10, "430967ae364b1c452662377abf3fe939", "d2789f5185a799a24452779c2b83cf07",
			"a44e2a165e20d30faa118bc77ca7dc11", "1da8b91f6e26642ebc088b004f015b52",
		},
		{
			PS4, "ae92e764882651ef89018cfa696c6938", "74a59c9693c2083ba6a84ba050fa8e5a",
			"67408c5e65665ad291a832ebe2d90abb", "92bee219b9d5b1abc6494577a421e9bd",
		},
	} {
		bright, ambassador, err := BrightAmbassador(tc.target, unhex(tc.nonce), unhex(tc.morning))
		if err != nil {
			t.Fatal(err)
		}
		eq(t, tc.target.String()+" bright", bright[:], tc.wantBright)
		eq(t, tc.target.String()+" ambassador", ambassador[:], tc.wantAmbassador)
	}
}

// chiaki-ng test/rpcrypt.c: iv_ps4_pre10. The IV depends on the counter only, not on earlier calls.
func TestIVPS4Pre10(t *testing.T) {
	c, err := NewAuthCipher(PS4Pre10, unhex("430967ae364b1c452662377abf3fe939"), unhex("d2789f5185a799a24452779c2b83cf07"))
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		iv := c.IV(0)
		eq(t, "iv(0)", iv[:], "0629be04e9911c48b45c026db7b78846")
		iv = c.IV(0x0102030405060708)
		eq(t, "iv(0x0102030405060708)", iv[:], "3fd0830ac730fc56752dbeb82c68a704")
	}
}

// chiaki-ng test/rpcrypt.c: iv_regist_ps4, iv_regist_ps5, bright_regist_ps4, bright_regist_ps5.
func TestRegistCipher(t *testing.T) {
	ivAmbassador := unhex("3e7e7a825973adab2f694346bd44dab5")
	for _, tc := range []struct {
		target Target
		want   string
	}{
		{PS4, "ac489977f92ac55bb9093c33b6113c46"},
		{PS5, "9044408273f8044dca767b5a16394d64"},
	} {
		c, err := NewRegistCipher(tc.target, ivAmbassador, 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		iv := c.IV(0)
		eq(t, tc.target.String()+" regist iv", iv[:], tc.want)
	}

	brightAmbassador := unhex("dca1c84dfe50d65722da09654231e7c2")
	for _, tc := range []struct {
		target Target
		want   string
	}{
		{PS4, "edfc1dc5a2fe2d7f09198575336c1316"},
		{PS5, "e29d644c141b9d617431a56d34cfc17f"},
	} {
		c, err := NewRegistCipher(tc.target, brightAmbassador, 0x1e, 78703893)
		if err != nil {
			t.Fatal(err)
		}
		eq(t, tc.target.String()+" regist bright", c.bright[:], tc.want)
		eq(t, tc.target.String()+" regist ambassador", c.ambassador[:], hex.EncodeToString(brightAmbassador))
	}
}

// chiaki-ng test/rpcrypt.c: encrypt_ps4_pre10 and decrypt_ps4_pre10: shorter than a block, one block, between one
// and two blocks, two blocks.
func TestEncryptDecryptPS4Pre10(t *testing.T) {
	c, err := NewAuthCipher(PS4Pre10, unhex("430967ae364b1c452662377abf3fe939"), unhex("d2789f5185a799a24452779c2b83cf07"))
	if err != nil {
		t.Fatal(err)
	}
	const counter = 0x0102030405060708
	for _, tc := range []struct{ plain, cipher string }{
		{"1337c0ffee", "404863ebb4"},
		{"dfa8a3d26ad7f34c4f874ceb8c57fb3f", "8cd700c630253a181520eb26f7edab15"},
		{"080d80c7b22b9ff3e2d7c8a5b092d5008de6d774", "5b7223d3e8d956a7b8706f68cb28852a06a5d2e0"},
		{
			"a106911b4974e07303e84742084d834ef326147bde2df67d47968c3b66957e5d",
			"f279320f13862927594fe08f73f7d3649d807e90d1f5d818e7be1629fb482bf8",
		},
	} {
		in := unhex(tc.plain)
		eq(t, "encrypt "+tc.plain, c.Encrypt(counter, in), tc.cipher)
		eq(t, "input untouched", in, tc.plain)
	}
	for _, tc := range []struct{ cipher, plain string }{
		{"8dd21dfb", "deadbeef"},
		{"eb224eb773946a316edde58729dcd56b", "b85deda32966a365347a424a52668541"},
		{"2bd81d86390e2dd7de2db5bcba5ee978eec93b18", "78a7be9263fce483848a1271c1e4b952f2bbcd39"},
		{
			"2b80daa05e8d2e1de19516b1edd2c38ab8cc6c42578dc57df15c044297253a91",
			"78ff79b4047fe749bb32b17c966893a086a65638792aa803679bf2822d1a0829",
		},
	} {
		eq(t, "decrypt "+tc.cipher, c.Decrypt(counter, unhex(tc.cipher)), tc.plain)
	}
}

// chiaki-ng test/regist.c: aeropause_ps4_pre10, pin_bright_ps4_pre10 and request_payload_ps4_pre10. The PS4 before
// 8.0 request (online ID, aeropause at 0x11c) is not implemented by package regist, so the payload is put together
// here from the rpcrypt primitives the way chiaki_regist_request_payload_format does.
func TestRegistPS4Pre10(t *testing.T) {
	ambassador := unhex("1337deadbeefc0ffee42636869616b69")
	const pin = 13374201
	aeropause, err := Aeropause(PS4Pre10, 0, ambassador)
	if err != nil {
		t.Fatal(err)
	}
	eq(t, "aeropause", aeropause[:], "0be12fbb4c7c994a411e2d4ca419f435")

	c, err := NewRegistCipher(PS4Pre10, ambassador, 0, pin)
	if err != nil {
		t.Fatal(err)
	}
	eq(t, "bright", c.bright[:], "3fd0d64fdcbb3ecc50baedef9734c7c9")

	payload := bytes.Repeat([]byte{'A'}, 0x1e0)
	copy(payload[0x11c:], aeropause[:])
	payload = append(payload, c.Encrypt(0, []byte("Client-Type: Windows\r\nNp-Online-Id: ChiakiNanami1337\r\n"))...)
	want := strings.Repeat("41", 0x11c) + "0be12fbb4c7c994a411e2d4ca419f435" + strings.Repeat("41", 0x1e0-0x11c-16) +
		"f2fd4ddc8621da3d9f35f3df825865086fb5eed11eddddaa5ace28df2f139c0c666fec1c5dd19f0815dd5c6157e6ad696012672d4b64"
	eq(t, "payload", payload, want)
}

// pyremoteplay tests/test_register.py: test_key_0 (PIN 12345678 at the fixed key 0 column 1), the KEY_1 of
// REGIST_PAYLOAD (key 1 column 8 over a zero nonce) and test_encrypt_payload (ENC_PAYLOAD), all PS4 8.0+.
func TestPyremoteplayRegistVectors(t *testing.T) {
	zeros := make([]byte, KeySize)
	c, err := NewRegistCipher(PS4, zeros, 1, 12345678)
	if err != nil {
		t.Fatal(err)
	}
	eq(t, "KEY_0", c.bright[:], "cebcb640080776047b85e85bf350f52d")

	key1, err := Aeropause(PS4, 8, zeros)
	if err != nil {
		t.Fatal(err)
	}
	eq(t, "KEY_1", key1[:], "88152924bede7176d757dbaea0028090")

	inner := "Client-Type: dabfa2ec873de5839bee8d3f4c0239c4282c07c25c6077a2931afcf0adc0d34f\r\nNp-AccountId: x3HEK6t1aw8=\r\n"
	eq(t, "ENC_PAYLOAD", c.Encrypt(0, []byte(inner)),
		"51cdfb337df88b1a62cc0c6feca0cb88bb07dbf3569a2cd47a9991546cd3a28aa927b021c0410540e1a69740676cd62b336baab7fea"+
			"70f85fab7cf310c4612df741154fcb053c643386af83599c4e57f33a664269d6ac5b4bfef074a82018cfd7cc1cc8600df2d22258ce5")
}

// NIST SP 800-38A F.3.13 (CFB128-AES128.Encrypt) and F.3.14 (Decrypt), and prefixes of it: CFB never needs a whole
// block.
func TestCFB128NIST(t *testing.T) {
	block, err := aes.NewCipher(unhex("2b7e151628aed2a6abf7158809cf4f3c"))
	if err != nil {
		t.Fatal(err)
	}
	iv := [KeySize]byte(unhex("000102030405060708090a0b0c0d0e0f"))
	plain := unhex("6bc1bee22e409f96e93d7e117393172aae2d8a571e03ac9c9eb76fac45af8e51" +
		"30c81c46a35ce411e5fbc1191a0a52eff69f2445df4f9b17ad2b417be66c3710")
	cipherText := "3b3fd92eb72dad20333449f8e83cfb4ac8a64537a0b3a93fcde3cdad9f1ce58b" +
		"26751f67a3cbb140b1808cf187a4f4dfc04b05357c5d1c0eeac4c66f9ff7f2e6"
	for _, n := range []int{0, 1, 5, 15, 16, 17, 31, 32, 33, 50, 64} {
		eq(t, fmt.Sprintf("encrypt %d bytes", n), cfb128(block, iv, plain[:n], false), cipherText[:2*n])
		eq(t, fmt.Sprintf("decrypt %d bytes", n), cfb128(block, iv, unhex(cipherText[:2*n]), true),
			hex.EncodeToString(plain[:n]))
	}
}

// The PS5 code paths have no published vector for the session derivation, so they are checked against
// pyremoteplay's own formulation (session.py _get_rp_nonce and _get_aes_key, register.py _gen_key_0 and _gen_key_1),
// written here in its integer arithmetic over the same tables, for many inputs.
func TestPyremoteplayFormulas(t *testing.T) {
	mod := func(v int) byte { return byte(((v % 256) + 256) % 256) }
	sessionKeys := map[Target][2][]byte{PS4: {keysAPS4[:], keysBPS4[:]}, PS5: {keysAPS5[:], keysBPS5[:]}}
	regKeys := map[Target][2][]byte{PS4: {keys0PS4[:], keys1PS4[:]}, PS5: {keys0PS5[:], keys1PS5[:]}}

	rpNonce := func(target Target, nonce []byte) []byte { // _get_rp_nonce
		key := sessionKeys[target][0][int(nonce[0]>>3)*112:]
		out := make([]byte, KeySize)
		for i := range KeySize {
			var shift int
			if target == PS5 {
				shift = int(nonce[i]) - 45 - i
			} else {
				shift = int(nonce[i]) + 54 + i
			}
			out[i] = mod(shift) ^ key[i]
		}
		return out
	}
	aesKey := func(target Target, nonce, rpKey []byte) []byte { // _get_aes_key
		key := sessionKeys[target][1][int(nonce[7]>>3)*112:]
		out := make([]byte, KeySize)
		for i := range KeySize {
			if target == PS5 {
				out[i] = mod(int(rpKey[i])+24+i) ^ nonce[i] ^ key[i]
			} else {
				out[i] = mod(int(key[i]^rpKey[i])+33+i) ^ nonce[i]
			}
		}
		return out
	}
	genKey0 := func(target Target, pin uint32) []byte { // _gen_key_0
		key := make([]byte, KeySize)
		for i := range KeySize {
			key[i] = regKeys[target][0][i*32+1]
		}
		for shift, i := 0, 12; i < KeySize; i, shift = i+1, shift+1 {
			key[i] ^= byte(pin >> (24 - shift*8) & 255)
		}
		return key
	}
	genKey1 := func(target Target, nonce []byte) []byte { // _gen_key_1
		offset := 41
		if target == PS5 {
			offset = -45
		}
		key := make([]byte, KeySize)
		for i := range KeySize {
			key[i] = mod(int(nonce[i]^regKeys[target][1][i*32+8]) + offset + i)
		}
		return key
	}

	input := func(label string, i int) []byte {
		s := sha256.Sum256(fmt.Appendf(nil, "%s %d", label, i))
		return s[:KeySize]
	}
	for _, target := range []Target{PS4, PS5} {
		for i := range 300 {
			nonce, morning := input("nonce", i), input("morning", i)
			bright, ambassador, err := BrightAmbassador(target, nonce, morning)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(ambassador[:], rpNonce(target, nonce)) || !bytes.Equal(bright[:], aesKey(target, nonce, morning)) {
				t.Fatalf("%v: BrightAmbassador disagrees with pyremoteplay for nonce %x", target, nonce)
			}

			key1, err := Aeropause(target, 8, nonce)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(key1[:], genKey1(target, nonce)) {
				t.Fatalf("%v: Aeropause disagrees with pyremoteplay _gen_key_1 for %x", target, nonce)
			}

			pin := uint32(i) * 3331 % 100000000
			c, err := NewRegistCipher(target, nonce, 1, pin)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(c.bright[:], genKey0(target, pin)) {
				t.Fatalf("%v: NewRegistCipher disagrees with pyremoteplay _gen_key_0 for PIN %d", target, pin)
			}
		}
	}
}

func TestRoundTripPS5(t *testing.T) {
	c, err := NewAuthCipher(PS5, unhex("00112233445566778899aabbccddeeff"), unhex("0f1e2d3c4b5a69788796a5b4c3d2e1f0"))
	if err != nil {
		t.Fatal(err)
	}
	msg := []byte("Remote Play keeps one counter per direction; every value restarts the stream.")
	for n := range len(msg) + 1 {
		for _, counter := range []uint64{0, 1, 7, 1 << 40} {
			enc := c.Encrypt(counter, msg[:n])
			if got := c.Decrypt(counter, enc); !bytes.Equal(got, msg[:n]) {
				t.Fatalf("round trip of %d bytes with counter %d: %q", n, counter, got)
			}
		}
	}
	if bytes.Equal(c.Encrypt(0, msg), c.Encrypt(1, msg)) {
		t.Error("counters 0 and 1 give the same ciphertext")
	}
	if c.IV(0) == c.IV(1) {
		t.Error("counters 0 and 1 give the same IV")
	}
}

func TestErrors(t *testing.T) {
	k := make([]byte, KeySize)
	if _, _, err := BrightAmbassador(PS5, k[:15], k); err == nil {
		t.Error("BrightAmbassador accepted a 15-byte nonce")
	}
	if _, _, err := BrightAmbassador(PS5, k, append(k, 0)); err == nil {
		t.Error("BrightAmbassador accepted a 17-byte morning")
	}
	if _, _, err := BrightAmbassador(Target(0), k, k); err == nil {
		t.Error("BrightAmbassador accepted target 0")
	}
	if _, err := NewAuthCipher(Target(9), k, k); err == nil {
		t.Error("NewAuthCipher accepted target 9")
	}
	for _, off := range []int{-1, 0x20} {
		if _, err := NewRegistCipher(PS5, k, off, 0); err == nil {
			t.Errorf("NewRegistCipher accepted key 0 offset %d", off)
		}
		if _, err := Aeropause(PS5, off, k); err == nil {
			t.Errorf("Aeropause accepted key 1 offset %d", off)
		}
	}
	if _, err := NewRegistCipher(PS5, k[:8], 1, 0); err == nil {
		t.Error("NewRegistCipher accepted an 8-byte ambassador")
	}
	if _, err := Aeropause(Target(0), 8, k); err == nil {
		t.Error("Aeropause accepted target 0")
	}
	if _, err := NewRegistCipher(Target(0), k, 1, 0); err == nil {
		t.Error("NewRegistCipher accepted target 0")
	}
	if got := Target(42).String(); got != "Target(42)" {
		t.Errorf("Target(42).String() = %q", got)
	}
}
