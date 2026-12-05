// Ported from pyremoteplay tests/test_register.py (GPL-3.0): the request and response vectors.

package regist

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/devXpro/homie-ps5/ps5"
	"github.com/devXpro/homie-ps5/ps5/ddp"
	"github.com/devXpro/homie-ps5/ps5/ddp/ddptest"
	"github.com/devXpro/homie-ps5/ps5/rpcrypt"
)

// ps4Variant is the PS4 8.0+ registration (chiaki-ng CHIAKI_TARGET_PS4_10, pyremoteplay TYPE_PS4). Only the tests
// use it, to run pyremoteplay's PS4 vectors through the code the PS5 shares with it.
var ps4Variant = variant{
	target:      rpcrypt.PS4,
	path:        "/sie/ps4/rp/sess/rgst",
	rpVersion:   "10.0",
	search:      "SRC2",
	searchReply: "RES2",
	prefix:      "PS4",
}

// The made-up account and PIN of the fake console.
const (
	accountID = "x3HEK6t1aw8="
	pin       = "2468 1357"
	pinValue  = 24681357
)

func unhex(s string) []byte {
	b, err := hex.DecodeString(s)
	if err != nil {
		panic(err)
	}
	return b
}

func TestParseAccountID(t *testing.T) {
	want := [8]byte{0xc7, 0x71, 0xc4, 0x2b, 0xab, 0x75, 0x6b, 0x0f}
	for _, s := range []string{"x3HEK6t1aw8=", "x3HEK6t1aw8", " x3HEK6t1aw8=\n"} {
		got, err := ParseAccountID(s)
		if err != nil || got != want {
			t.Errorf("ParseAccountID(%q) = %x, %v; want %x", s, got, err, want)
		}
	}
	// These bytes are "+/+/..." in the standard alphabet and "-_-_..." in the URL-safe one.
	urlID := [8]byte{0xfb, 0xff, 0xbf, 0x00, 0x01, 0x02, 0x03, 0x04}
	for _, s := range []string{base64.URLEncoding.EncodeToString(urlID[:]), base64.StdEncoding.EncodeToString(urlID[:])} {
		if got, err := ParseAccountID(s); err != nil || got != urlID {
			t.Errorf("ParseAccountID(%q) = %x, %v; want %x", s, got, err, urlID)
		}
	}
	for _, s := range []string{"", "abc", "AAAAAAAAAAAAAAAA", "x3HEK6t1aw8==", "1234567890123456789", "x3HEK6t1aw8=x"} {
		_, err := ParseAccountID(s)
		var ue *ps5.UserError
		if !errors.As(err, &ue) {
			t.Errorf("ParseAccountID(%q) error = %v, want a *ps5.UserError", s, err)
		}
	}
}

func TestParsePIN(t *testing.T) {
	for s, want := range map[string]uint32{
		"12345678":   12345678,
		"1234 5678":  12345678,
		"1234-5678":  12345678,
		" 01234567 ": 1234567,
		"00000000":   0,
		"99999999":   99999999,
	} {
		if got, err := ParsePIN(s); err != nil || got != want {
			t.Errorf("ParsePIN(%q) = %d, %v; want %d", s, got, err, want)
		}
	}
	for _, s := range []string{"", "1234567", "123456789", "1234567a", "abcdefgh", "1234_5678", "１２３４５６７８"} {
		_, err := ParsePIN(s)
		var ue *ps5.UserError
		if !errors.As(err, &ue) {
			t.Errorf("ParsePIN(%q) error = %v, want a *ps5.UserError", s, err)
		}
	}
}

// pyremoteplay test_regist_payload (REGIST_PAYLOAD), test_encrypt_payload (ENC_PAYLOAD) and
// test_get_regist_headers (HEADERS): PS4 8.0+, a zero nonce (the ambassador), PIN 12345678, account "x3HEK6t1aw8=".
func TestBuildRequestPyremoteplay(t *testing.T) {
	id, err := ParseAccountID("x3HEK6t1aw8=")
	if err != nil {
		t.Fatal(err)
	}
	req, err := buildRequest(ps4Variant, [16]byte{}, id, 12345678)
	if err != nil {
		t.Fatal(err)
	}
	wantPayload := strings.Repeat("41", 199) + "d757dbaea0028090" + strings.Repeat("41", 401-207) +
		"88152924bede7176" + strings.Repeat("41", 480-409) +
		"51cdfb337df88b1a62cc0c6feca0cb88bb07dbf3569a2cd47a9991546cd3a28aa927b021c0410540e1a69740676cd62b336baab7fea" +
		"70f85fab7cf310c4612df741154fcb053c643386af83599c4e57f33a664269d6ac5b4bfef074a82018cfd7cc1cc8600df2d22258ce5"
	if got := hex.EncodeToString(req.payload); got != wantPayload {
		t.Errorf("payload:\n got %s\nwant %s", got, wantPayload)
	}
	wantHeader := "POST /sie/ps4/rp/sess/rgst HTTP/1.1\r\n HTTP/1.1\r\nHOST: 10.0.2.15\r\nUser-Agent: remoteplay Windows\r\n" +
		"Connection: close\r\nContent-Length: 587\r\nRP-Version: 10.0\r\n\r\n"
	if string(req.header) != wantHeader {
		t.Errorf("header:\n got %q\nwant %q", req.header, wantHeader)
	}
}

// The PS5 request has the same layout with the PS5 tables, path and RP-Version (chiaki-ng request_path_ps5,
// chiaki_rp_version_string(CHIAKI_TARGET_PS5_1)).
func TestBuildRequestPS5(t *testing.T) {
	ambassador := [16]byte(unhex("000102030405060708090a0b0c0d0e0f"))
	id := [8]byte{1, 2, 3, 4, 5, 6, 7, 8}
	req, err := buildRequest(ps5Variant, ambassador, id, pinValue)
	if err != nil {
		t.Fatal(err)
	}
	wantHeader := "POST /sie/ps5/rp/sess/rgst HTTP/1.1\r\n HTTP/1.1\r\nHOST: 10.0.2.15\r\nUser-Agent: remoteplay Windows\r\n" +
		"Connection: close\r\nContent-Length: 587\r\nRP-Version: 1.0\r\n\r\n"
	if string(req.header) != wantHeader {
		t.Errorf("header:\n got %q\nwant %q", req.header, wantHeader)
	}
	if len(req.payload) != 587 {
		t.Fatalf("payload is %d bytes, want 587", len(req.payload))
	}
	aeropause, err := rpcrypt.Aeropause(rpcrypt.PS5, 8, ambassador[:])
	if err != nil {
		t.Fatal(err)
	}
	filler := bytes.Clone(req.payload[:0x1e0])
	if !bytes.Equal(filler[0xc7:0xcf], aeropause[8:]) || !bytes.Equal(filler[0x191:0x199], aeropause[:8]) {
		t.Errorf("the aeropause halves are not at 0xc7 and 0x191")
	}
	copy(filler[0xc7:0xcf], "AAAAAAAA")
	copy(filler[0x191:0x199], "AAAAAAAA")
	if !bytes.Equal(filler, bytes.Repeat([]byte{'A'}, 0x1e0)) {
		t.Errorf("the filler is not all 'A' outside the aeropause")
	}
	c, err := rpcrypt.NewRegistCipher(rpcrypt.PS5, ambassador[:], 1, pinValue)
	if err != nil {
		t.Fatal(err)
	}
	wantInner := "Client-Type: dabfa2ec873de5839bee8d3f4c0239c4282c07c25c6077a2931afcf0adc0d34f\r\n" +
		"Np-AccountId: AQIDBAUGBwg=\r\n"
	if got := string(c.Decrypt(0, req.payload[0x1e0:])); got != wantInner {
		t.Errorf("inner header %q, want %q", got, wantInner)
	}
	if !bytes.Equal(req.cipher.Encrypt(0, []byte(wantInner)), req.payload[0x1e0:]) {
		t.Errorf("the request's cipher is not the one that encrypted the payload")
	}
}

// pyremoteplay test_parse_response: RESPONSE_HEADER (note the padded Content-Length) and RESPONSE, the decrypted
// answer with PS4 key names; INFO is the expected result.
func TestPyremoteplayResponse(t *testing.T) {
	header := "HTTP/1.1 200 OK\r\nConnection: close\r\nContent-Length:" + strings.Repeat(" ", 8) + "239\r\n\r\n"
	plain := "AP-Ssid: 3030303030303030\r\nAP-Bssid: 000000000000\r\nAP-Key: 3939393939393939\r\n" +
		"AP-Name: PLAYSTATION(R)4\r\nPS4-Mac: 000000000000\r\nPS4-RegistKey: 0000000000000000\r\n" +
		"PS4-Nickname: PS4-306\r\nRP-KeyType: 2\r\nRP-Key: 00000000000000000000000000000000\r\n"
	if len(plain) != 239 {
		t.Fatalf("RESPONSE is %d bytes, want 239", len(plain))
	}
	resp, err := readResponse(bufio.NewReader(strings.NewReader(header+plain+"trailing bytes")), noDeadline)
	if err != nil {
		t.Fatal(err)
	}
	if resp.code != 200 || string(resp.body) != plain || resp.headers["connection"] != "close" {
		t.Fatalf("readResponse = %d %q %v", resp.code, resp.body, resp.headers)
	}
	got, err := parseResult(slog.New(slog.DiscardHandler), ps4Variant, resp.body)
	if err != nil {
		t.Fatal(err)
	}
	want := ps5.Credentials{
		HostName:  "PS4-306",
		ServerMAC: "000000000000",
		RegistKey: "0000000000000000",
		RPKeyType: 2,
		RPKey:     make([]byte, 16),
		APSSID:    "3030303030303030",
		APBSSID:   "000000000000",
		APKey:     "3939393939393939",
		APName:    "PLAYSTATION(R)4",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("parseResult:\n got %+v\nwant %+v", got, want)
	}
}

func noDeadline() error { return nil }

func TestReadResponse(t *testing.T) {
	for name, tc := range map[string]struct {
		raw     string
		code    int
		body    string
		wantErr bool
	}{
		"ok":            {raw: "HTTP/1.1 200 OK\r\nContent-Length: 3\r\n\r\nabcdef", code: 200, body: "abc"},
		"lf only":       {raw: "HTTP/1.1 200 OK\nContent-Length: 3\n\nabc", code: 200, body: "abc"},
		"no length":     {raw: "HTTP/1.1 200 OK\r\nConnection: close\r\n\r\nall of it", code: 200, body: "all of it"},
		"header spaces": {raw: "HTTP/1.1 200 OK\r\n  Content-Length  :   2  \r\n\r\nxy", code: 200, body: "xy"},
		"refused":       {raw: "HTTP/1.1 403 Forbidden\r\nRP-Application-Reason: 80108b09\r\n\r\n", code: 403},
		"short body":    {raw: "HTTP/1.1 200 OK\r\nContent-Length: 30\r\n\r\nabc", wantErr: true},
		"bad length":    {raw: "HTTP/1.1 200 OK\r\nContent-Length: -1\r\n\r\nabc", wantErr: true},
		"zero length":   {raw: "HTTP/1.1 200 OK\r\nContent-Length: 0\r\n\r\n", wantErr: true},
		"huge length":   {raw: "HTTP/1.1 200 OK\r\nContent-Length: 99999999\r\n\r\n", wantErr: true},
		"not http":      {raw: "RTSP/1.0 200 OK\r\n\r\n", wantErr: true},
		"no code":       {raw: "HTTP/1.1 OK\r\n\r\n", wantErr: true},
		"cut header":    {raw: "HTTP/1.1 200 OK\r\nContent-Len", wantErr: true},
		"empty":         {raw: "", wantErr: true},
	} {
		resp, err := readResponse(bufio.NewReader(strings.NewReader(tc.raw)), noDeadline)
		if tc.wantErr {
			if err == nil {
				t.Errorf("%s: no error, got %+v", name, resp)
			}
			continue
		}
		if err != nil || resp.code != tc.code || string(resp.body) != tc.body {
			t.Errorf("%s: %d %q %v; want %d %q", name, resp.code, resp.body, err, tc.code, tc.body)
		}
	}
	deadlineErr := errors.New("deadline")
	_, err := readResponse(bufio.NewReader(strings.NewReader("HTTP/1.1 200 OK\r\n\r\n")), func() error { return deadlineErr })
	if !errors.Is(err, deadlineErr) {
		t.Errorf("a failing deadline gave %v", err)
	}
}

func TestRefusal(t *testing.T) {
	for reason, wantWord := range map[string]string{
		"80108b09":   "did not accept the PIN",
		"0x80108B09": "did not accept the PIN",
		"80108b02":   "account ID",
		"80108b10":   "busy",
		"80108b11":   "version",
		"80108b15":   "crashed",
		"80108bff":   "HTTP 403",
		"":           "HTTP 403",
		"garbage":    "HTTP 403",
	} {
		err := refusal(response{code: 403, headers: map[string]string{"rp-application-reason": reason}})
		var ue *ps5.UserError
		if !errors.As(err, &ue) || !strings.Contains(ue.Msg, wantWord) {
			t.Errorf("refusal(%q) = %v, want a *ps5.UserError about %q", reason, err, wantWord)
		}
	}
}

func TestParseResultErrors(t *testing.T) {
	good := map[string]string{
		"PS5-RegistKey": "3265626635333964",
		"RP-Key":        "00112233445566778899aabbccddeeff",
		"PS5-Mac":       "0a1b2c3d4e5f",
		"RP-KeyType":    "2",
	}
	build := func(override map[string]string, drop string) []byte {
		var b strings.Builder
		for _, k := range []string{"PS5-RegistKey", "RP-Key", "PS5-Mac", "RP-KeyType"} {
			if k == drop {
				continue
			}
			v := good[k]
			if o, ok := override[k]; ok {
				v = o
			}
			b.WriteString(k + ": " + v + "\r\n")
		}
		return []byte(b.String())
	}
	c, err := parseResult(slog.New(slog.DiscardHandler), ps5Variant, append(build(nil, ""), 0, 'x'))
	if err != nil || c.RPKeyType != 2 || c.RegistKey != good["PS5-RegistKey"] || c.ServerMAC != good["PS5-Mac"] ||
		!bytes.Equal(c.RPKey, unhex(good["RP-Key"])) {
		t.Fatalf("parseResult(good) = %+v, %v", c, err)
	}
	if c, err := parseResult(slog.New(slog.DiscardHandler), ps5Variant, build(map[string]string{"RP-KeyType": "0x10"}, "")); err != nil || c.RPKeyType != 16 {
		t.Errorf("RP-KeyType 0x10 (strtoul base 0) = %d, %v", c.RPKeyType, err)
	}
	// What is no number is 0, as chiaki-ng's strtoul makes it, and the registration goes on.
	if c, err := parseResult(slog.New(slog.DiscardHandler), ps5Variant, build(map[string]string{"RP-KeyType": "two"}, "")); err != nil || c.RPKeyType != 0 {
		t.Errorf("RP-KeyType two = %d, %v; want 0 and no error", c.RPKeyType, err)
	}
	for name, plain := range map[string][]byte{
		"no regist key":   build(nil, "PS5-RegistKey"),
		"no rp key":       build(nil, "RP-Key"),
		"no mac":          build(nil, "PS5-Mac"),
		"odd regist key":  build(map[string]string{"PS5-RegistKey": "326"}, ""),
		"long regist key": build(map[string]string{"PS5-RegistKey": strings.Repeat("31", 17)}, ""),
		"short rp key":    build(map[string]string{"RP-Key": "0011"}, ""),
		"hex rp key":      build(map[string]string{"RP-Key": strings.Repeat("zz", 16)}, ""),
		"short mac":       build(map[string]string{"PS5-Mac": "0a1b"}, ""),
		"ps4 names":       []byte("PS4-RegistKey: 3132\r\nRP-Key: 00112233445566778899aabbccddeeff\r\nPS4-Mac: 0a1b2c3d4e5f\r\n"),
		"garbage":         []byte("\x8f\x01\xfe random bytes from a wrong key"),
	} {
		_, err := parseResult(slog.New(slog.DiscardHandler), ps5Variant, plain)
		if err == nil {
			t.Errorf("%s: no error", name)
			continue
		}
		for _, secret := range []string{good["PS5-RegistKey"], good["RP-Key"], "zzzz"} {
			if strings.Contains(err.Error(), secret) {
				t.Errorf("%s: error %q leaks a value", name, err)
			}
		}
	}
}

func TestDefaults(t *testing.T) {
	var r Registrar
	if r.port() != 9295 || r.timeout() != 3*time.Second || r.discovery() == nil || r.log() == nil {
		t.Errorf("zero Registrar: port %d, timeout %v", r.port(), r.timeout())
	}
}

// knobs set how the fake console behaves; they are fixed before it starts.
type knobs struct {
	silent bool   // ignore the search, as a PS5 does when Link Device is not open
	lose   int    // ignore this many searches first, as if they were lost on the way
	mute   bool   // take the request and never answer
	result string // the plaintext of the 200 answer; "" means fakeResult
}

// fakeResult is the answer of the fake console. Its nickname differs from the DDP name of livingRoom so that the
// tests see which one Register uses.
const fakeResult = "AP-Ssid: 4c6976696e6720726f6f6d\r\n" +
	"AP-Bssid: 0a1b2c3d4e60\r\n" +
	"AP-Key: 3132333435363738\r\n" +
	"AP-Name: PS5-AP\r\n" +
	"PS5-Mac: 0a1b2c3d4e5f\r\n" +
	"PS5-RegistKey: 3265626635333964\r\n" +
	"PS5-Nickname: Living room\r\n" +
	"RP-KeyType: 2\r\n" +
	"RP-Key: 00112233445566778899aabbccddeeff\r\n" +
	"RP-SupportCmd: 7\r\n"

// fakeRegist is a PS5 showing the Link Device PIN on 127.0.0.1. It answers the search, takes the request and reads
// it the way the console must (the key offsets and the ambassador from the payload alone, then key 0 with its own
// PIN), and answers with the encrypted result, or with a refusal when the inner header does not decrypt.
type fakeRegist struct {
	t    *testing.T
	k    knobs
	udp  *net.UDPConn
	tcp  *net.TCPListener
	port int
	wg   sync.WaitGroup

	mu       sync.Mutex
	searches [][]byte
	requests int
}

func newFakeRegist(t *testing.T, k knobs) *fakeRegist {
	t.Helper()
	if k.result == "" {
		k.result = fakeResult
	}
	f := &fakeRegist{t: t, k: k}
	// The search (UDP) and the request (TCP) share one port number, as on the PS5.
	for range 50 {
		tcp, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			t.Fatal(err)
		}
		port := tcp.Addr().(*net.TCPAddr).Port
		udp, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: port})
		if err != nil {
			_ = tcp.Close()
			continue
		}
		f.tcp, f.udp, f.port = tcp, udp, port
		break
	}
	if f.tcp == nil {
		t.Fatal("no port free for both UDP and TCP")
	}
	f.wg.Add(2)
	go f.serveSearch()
	go f.serveRequests()
	t.Cleanup(func() {
		_ = f.udp.Close()
		_ = f.tcp.Close()
		f.wg.Wait()
	})
	return f
}

func (f *fakeRegist) searchLog() [][]byte {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.searches
}

func (f *fakeRegist) requestCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.requests
}

func (f *fakeRegist) serveSearch() {
	defer f.wg.Done()
	buf := make([]byte, 512)
	for {
		n, from, err := f.udp.ReadFromUDP(buf)
		if err != nil {
			return
		}
		f.mu.Lock()
		f.searches = append(f.searches, bytes.Clone(buf[:n]))
		lost := len(f.searches) <= f.k.lose
		f.mu.Unlock()
		if string(buf[:n]) == "SRC3\x00" && !f.k.silent && !lost {
			_, _ = f.udp.WriteToUDP([]byte("RES3\x00\x01\x02"), from)
		}
	}
}

func (f *fakeRegist) serveRequests() {
	defer f.wg.Done()
	for {
		conn, err := f.tcp.Accept()
		if err != nil {
			return
		}
		f.handle(conn)
		_ = conn.Close()
	}
}

func (f *fakeRegist) handle(conn net.Conn) {
	t := f.t
	f.mu.Lock()
	f.requests++
	f.mu.Unlock()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	br := bufio.NewReader(conn)
	var header strings.Builder
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			t.Errorf("fake: read the request header: %v", err)
			return
		}
		header.WriteString(line)
		if line == "\r\n" {
			break
		}
	}
	const prefix = "POST /sie/ps5/rp/sess/rgst HTTP/1.1\r\n HTTP/1.1\r\nHOST: 10.0.2.15\r\n" +
		"User-Agent: remoteplay Windows\r\nConnection: close\r\nContent-Length: "
	rest, ok := strings.CutPrefix(header.String(), prefix)
	lengthText, tail, _ := strings.Cut(rest, "\r\n")
	length, err := strconv.Atoi(lengthText)
	if !ok || err != nil || length <= 0x1e0 || tail != "RP-Version: 1.0\r\n\r\n" {
		t.Errorf("fake: unexpected request header %q", header.String())
		return
	}
	payload := make([]byte, length)
	if _, err := io.ReadFull(br, payload); err != nil {
		t.Errorf("fake: read the %d-byte payload: %v", length, err)
		return
	}
	if f.k.mute {
		_, _ = io.Copy(io.Discard, br) // until the client gives up
		return
	}

	key0Off := int(payload[0x18d] & 0x1f)
	key1Off := int(payload[0] >> 3)
	var aeropause [16]byte
	copy(aeropause[:8], payload[0x191:])
	copy(aeropause[8:], payload[0xc7:])
	ambassador, ok := invertAeropause(key1Off, aeropause)
	if !ok {
		t.Errorf("fake: no ambassador gives this aeropause")
		return
	}
	cipher, err := rpcrypt.NewRegistCipher(rpcrypt.PS5, ambassador[:], key0Off, pinValue)
	if err != nil {
		t.Errorf("fake: %v", err)
		return
	}
	wantInner := "Client-Type: dabfa2ec873de5839bee8d3f4c0239c4282c07c25c6077a2931afcf0adc0d34f\r\n" +
		"Np-AccountId: " + accountID + "\r\n"
	if string(cipher.Decrypt(0, payload[0x1e0:])) != wantInner {
		// A wrong PIN gives another key 0, and the inner header decrypts to noise.
		_, _ = conn.Write([]byte("HTTP/1.1 403 Forbidden\r\nRP-Application-Reason: 80108b09\r\nContent-Length: 0\r\n\r\n"))
		return
	}
	body := cipher.Encrypt(0, []byte(f.k.result))
	_, _ = fmt.Fprintf(conn, "HTTP/1.1 200 OK\r\nConnection: close\r\nContent-Length:        %d\r\n\r\n", len(body))
	_, _ = conn.Write(body)
}

// invertAeropause finds the ambassador behind an aeropause byte by byte: each byte of the aeropause depends on the
// ambassador byte at the same position only.
func invertAeropause(key1Off int, aeropause [16]byte) ([16]byte, bool) {
	var ambassador [16]byte
	for i := range ambassador {
		probe := make([]byte, 16)
		for {
			out, err := rpcrypt.Aeropause(rpcrypt.PS5, key1Off, probe)
			if err != nil {
				return ambassador, false
			}
			if out[i] == aeropause[i] {
				ambassador[i] = probe[i]
				break
			}
			probe[i]++
			if probe[i] == 0 {
				return ambassador, false
			}
		}
	}
	return ambassador, true
}

var livingRoom = ps5.Host{
	HostID:        "0123456789AB",
	Name:          "Living room PS5",
	Type:          "PS5",
	State:         ps5.StateOn,
	SystemVersion: "09400004",
	RequestPort:   997,
}

// logBuffer collects the log lines of several goroutines.
type logBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// fixture is a fake console, DDP and registration, and a Registrar that talks to it and logs at DEBUG.
func fixture(t *testing.T, h ps5.Host, k knobs) (*fakeRegist, *ddptest.Console, *Registrar, *logBuffer) {
	t.Helper()
	console, err := ddptest.New(h, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = console.Close() })
	f := newFakeRegist(t, k)
	logs := &logBuffer{}
	log := slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	r := &Registrar{
		Port: f.port,
		Discovery: &ddp.Client{
			Port:       console.Port(),
			LocalAddr:  netip.MustParseAddr("127.0.0.1"),
			LocalPorts: []int{0},
			Timeout:    500 * time.Millisecond,
			Interval:   50 * time.Millisecond,
			Log:        log,
		},
		Timeout: time.Second,
		Log:     log,
	}
	return f, console, r, logs
}

func userError(t *testing.T, err error, words ...string) {
	t.Helper()
	var ue *ps5.UserError
	if !errors.As(err, &ue) {
		t.Fatalf("error = %v, want a *ps5.UserError", err)
	}
	for _, w := range words {
		if !strings.Contains(ue.Msg, w) {
			t.Errorf("%q does not mention %q", ue.Msg, w)
		}
	}
}

func TestRegister(t *testing.T) {
	f, _, r, logs := fixture(t, livingRoom, knobs{})
	creds, err := r.Register(context.Background(), "127.0.0.1", " x3HEK6t1aw8 ", pin)
	if err != nil {
		t.Fatal(err)
	}
	want := ps5.Credentials{
		HostID:    "0123456789AB",
		HostName:  "Living room",
		ServerMAC: "0a1b2c3d4e5f",
		RegistKey: "3265626635333964",
		RPKeyType: 2,
		RPKey:     unhex("00112233445566778899aabbccddeeff"),
		APSSID:    "4c6976696e6720726f6f6d",
		APBSSID:   "0a1b2c3d4e60",
		APKey:     "3132333435363738",
		APName:    "PS5-AP",
		AccountID: accountID,
	}
	if !reflect.DeepEqual(creds, want) {
		t.Errorf("Register:\n got %+v\nwant %+v", creds, want)
	}
	if searches := f.searchLog(); len(searches) != 1 || string(searches[0]) != "SRC3\x00" {
		t.Errorf("the console got searches %q, want one \"SRC3\\x00\"", searches)
	}
	if credential, err := ddp.UserCredential(creds.RegistKey); err != nil || credential != 0x2ebf539d {
		t.Errorf("the registration key wakes with %d, %v", credential, err)
	}
	// The DEBUG log tells the steps and never a secret.
	out := logs.String()
	for _, step := range []string{"regist: console found", "regist: search sent", "regist: search answered",
		"regist: request sent", "regist: response", "regist: registered"} {
		if !strings.Contains(out, step) {
			t.Errorf("the log lacks %q:\n%s", step, out)
		}
	}
	for _, secret := range []string{"24681357", "2468 1357", "x3HEK6t1aw8", "3265626635333964", "2ebf539d",
		"00112233445566778899aabbccddeeff", "3132333435363738"} {
		if strings.Contains(out, secret) {
			t.Errorf("the log contains %q:\n%s", secret, out)
		}
	}
}

// TestRegisterLostSearch: the search goes out again when the first one gets no answer within searchResend.
func TestRegisterLostSearch(t *testing.T) {
	f, _, r, _ := fixture(t, livingRoom, knobs{lose: 1})
	if _, err := r.Register(context.Background(), "127.0.0.1", accountID, pin); err != nil {
		t.Fatal(err)
	}
	if n := len(f.searchLog()); n != 2 {
		t.Errorf("%d searches, want 2", n)
	}
}

func TestRegisterNicknameFallback(t *testing.T) {
	result := strings.Replace(fakeResult, "PS5-Nickname: Living room\r\n", "", 1)
	_, _, r, _ := fixture(t, livingRoom, knobs{result: result})
	creds, err := r.Register(context.Background(), "127.0.0.1", accountID, pin)
	if err != nil {
		t.Fatal(err)
	}
	if creds.HostName != livingRoom.Name {
		t.Errorf("HostName = %q, want the DDP name %q", creds.HostName, livingRoom.Name)
	}
}

func TestRegisterWrongPIN(t *testing.T) {
	_, _, r, _ := fixture(t, livingRoom, knobs{})
	_, err := r.Register(context.Background(), "127.0.0.1", accountID, "8765 4321")
	userError(t, err, "did not accept the PIN")
}

func TestRegisterNotWaiting(t *testing.T) {
	f, _, r, _ := fixture(t, livingRoom, knobs{silent: true})
	start := time.Now()
	_, err := r.Register(context.Background(), "127.0.0.1", accountID, pin)
	userError(t, err, "Link Device")
	if d := time.Since(start); d > 3*time.Second {
		t.Errorf("gave up after %v with a 1 s timeout", d)
	}
	if f.requestCount() != 0 {
		t.Errorf("a request was sent without a search answer")
	}
}

func TestRegisterNothingListens(t *testing.T) {
	_, _, r, _ := fixture(t, livingRoom, knobs{})
	r.Port = freePort(t) // no UDP and no TCP there: refused or silent, both mean Link Device is not open
	_, err := r.Register(context.Background(), "127.0.0.1", accountID, pin)
	userError(t, err, "Link Device")
}

func TestRegisterConnectRefused(t *testing.T) {
	f, _, r, _ := fixture(t, livingRoom, knobs{})
	_ = f.tcp.Close() // the search is answered, the request is refused
	_, err := r.Register(context.Background(), "127.0.0.1", accountID, pin)
	userError(t, err, "Link Device", "new PIN")
}

func TestRegisterNoResponse(t *testing.T) {
	_, _, r, _ := fixture(t, livingRoom, knobs{mute: true})
	start := time.Now()
	_, err := r.Register(context.Background(), "127.0.0.1", accountID, pin)
	userError(t, err, "did not answer")
	if d := time.Since(start); d > 3*time.Second {
		t.Errorf("gave up after %v with a 1 s timeout", d)
	}
}

func TestRegisterConsoleStates(t *testing.T) {
	for name, tc := range map[string]struct {
		state ps5.State
		typ   string
		words []string
	}{
		"off":     {ps5.StateOff, "PS5", []string{"did not answer"}},
		"standby": {ps5.StateStandby, "PS5", []string{"rest mode", "Link Device"}},
		"ps4":     {ps5.StateOn, "PS4", []string{"PS4", "PS5 only"}},
	} {
		t.Run(name, func(t *testing.T) {
			h := livingRoom
			h.State, h.Type = tc.state, tc.typ
			f, _, r, _ := fixture(t, h, knobs{})
			_, err := r.Register(context.Background(), "127.0.0.1", accountID, pin)
			userError(t, err, tc.words...)
			if len(f.searchLog()) != 0 || f.requestCount() != 0 {
				t.Errorf("the registration went on")
			}
		})
	}
}

func TestRegisterBadInput(t *testing.T) {
	f, console, r, _ := fixture(t, livingRoom, knobs{})
	for _, in := range [][3]string{
		{"127.0.0.1", "not base64!", pin},
		{"127.0.0.1", accountID, "1234"},
		{"not an address", accountID, pin},
	} {
		_, err := r.Register(context.Background(), in[0], in[1], in[2])
		userError(t, err)
	}
	if n := len(console.Searches()); n != 0 || len(f.searchLog()) != 0 || f.requestCount() != 0 {
		t.Errorf("bad input reached the console: %d DDP searches", n)
	}
}

func TestRegisterCanceled(t *testing.T) {
	_, _, r, _ := fixture(t, livingRoom, knobs{silent: true})
	r.Timeout = time.Minute
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	time.AfterFunc(700*time.Millisecond, cancel) // after the status, during the search
	start := time.Now()
	_, err := r.Register(ctx, "127.0.0.1", accountID, pin)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want context.Canceled", err)
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Errorf("returned %v after the start", d)
	}
}

// freePort returns a 127.0.0.1 port that nothing listens on.
func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	return port
}
