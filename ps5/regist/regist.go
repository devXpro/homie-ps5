// Ported from chiaki-ng lib/src/regist.c (AGPL-3.0).

// Package regist registers this client with a PS5: the PS5 shows an 8-digit PIN under Settings > System >
// Remote Play > Link Device, and registration with that PIN and the PSN account ID of a user on the PS5 returns the
// keys that wake and session need ([ps5.Credentials]).
//
// The steps, as chiaki-ng does them for CHIAKI_TARGET_PS5_1:
//
//  1. a DDP status (package ddp) for the console's host-id and name, and to tell "off" and "rest mode" apart;
//  2. "SRC3" plus a NUL over UDP to port 9295; a PS5 showing the PIN answers "RES3";
//  3. after 100 ms, over TCP to the address that answered: "POST /sie/ps5/rp/sess/rgst" with RP-Version 1.0 and a
//     payload of 0x1e0 filler bytes that carry the aeropause of a random ambassador, followed by
//     "Client-Type: ...\r\nNp-AccountId: <base64>\r\n" encrypted with the registration cipher (package rpcrypt:
//     key 0 column 1 XOR the PIN, counter 0);
//  4. the answer, "HTTP/1.1 200 OK" and Content-Length bytes encrypted with the same cipher and counter, holds
//     "Key: value" lines: PS5-RegistKey, RP-Key, RP-KeyType, PS5-Mac, PS5-Nickname, AP-Ssid, AP-Bssid, AP-Key,
//     AP-Name. Any other status carries RP-Application-Reason, such as 80108b09 for a wrong PIN.
//
// What a person can fix (wrong PIN, Link Device not open, console off or asleep, wrong account ID, bad input) comes
// back as a *ps5.UserError that says what to do.
package regist

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/devXpro/homie-ps5/ps5"
	"github.com/devXpro/homie-ps5/ps5/ddp"
	"github.com/devXpro/homie-ps5/ps5/rpcrypt"
)

const (
	// Port is the PS5's registration port, UDP for the search and TCP for the request (chiaki-ng REGIST_PORT).
	Port = 9295
	// DefaultTimeout bounds the wait for the search answer, the connect and the response, each (chiaki-ng's
	// REGIST_SEARCH_TIMEOUT_MS and its response timeout, both 3000 ms).
	DefaultTimeout = 3 * time.Second

	// searchToRequest is chiaki-ng's SEARCH_REQUEST_SLEEP_MS: the console does not take the request at once.
	searchToRequest = 100 * time.Millisecond
	// searchResend is how often the search goes out again while the console does not answer: chiaki-ng sends it
	// once, but one lost UDP datagram should not fail a registration.
	searchResend = 500 * time.Millisecond

	// clientType is chiaki-ng's client_type for the account ID registration (PS4 8.0+ and PS5).
	clientType = "dabfa2ec873de5839bee8d3f4c0239c4282c07c25c6077a2931afcf0adc0d34f"
	// registHost is chiaki-ng's stand-in local address for the HOST header ("random local addr").
	registHost = "10.0.2.15"
	userAgent  = "remoteplay Windows"

	// The payload layout of chiaki_regist_request_payload_format: innerHeaderOff filler bytes ('A'), with the second
	// half of the aeropause at aeropauseHighOff and the first half at aeropauseLowOff; the key 0 column comes from
	// the byte at key0OffByte, the key 1 column from the first byte.
	innerHeaderOff   = 0x1e0
	aeropauseHighOff = 0xc7
	aeropauseLowOff  = 0x191
	key0OffByte      = 0x18d
	filler           = 'A'

	// maxResponse caps what is read from the console; chiaki-ng reads into 1500 bytes.
	maxResponse = 64 << 10
)

// Application reasons of a refused registration (chiaki-ng session.h CHIAKI_RP_APPLICATION_REASON_*).
const (
	reasonRegistFailed = 0x80108b09 // "Regist failed, probably invalid PIN"
	reasonInvalidPSNID = 0x80108b02
	reasonInUse        = 0x80108b10
	reasonRPVersion    = 0x80108b11
	reasonCrash        = 0x80108b15
)

// variant is what differs between console generations. Only the PS5 is registered; the tests add a PS4 one to
// check the shared code against pyremoteplay's PS4 vectors.
type variant struct {
	target      rpcrypt.Target
	path        string // request_path
	rpVersion   string // chiaki_rp_version_string
	search      string // regist_search src
	searchReply string // regist_search res
	prefix      string // of the RegistKey, Mac and Nickname answer keys
}

var ps5Variant = variant{
	target:      rpcrypt.PS5,
	path:        "/sie/ps5/rp/sess/rgst",
	rpVersion:   "1.0",
	search:      "SRC3",
	searchReply: "RES3",
	prefix:      "PS5",
}

// Registrar registers this client with consoles. The zero value is ready for real consoles; the fields exist for
// tests.
type Registrar struct {
	// Port is the console's registration port. 0 means Port (9295).
	Port int
	// Discovery is the DDP client for the status check. nil means a default ddp.Client that logs to Log.
	Discovery *ddp.Client
	// Timeout bounds each network step. 0 means DefaultTimeout.
	Timeout time.Duration
	// Log gets the protocol steps at DEBUG, never the PIN, the account ID or a key. nil means no logging.
	Log *slog.Logger
}

// Register registers with the zero Registrar.
func Register(ctx context.Context, addr, accountID, pin string) (ps5.Credentials, error) {
	var r Registrar
	return r.Register(ctx, addr, accountID, pin)
}

// Register registers this client with the PS5 at addr (an IPv4 address or a host name) for the PSN account ID
// (base64 of 8 bytes) with the 8-digit PIN the PS5 shows under Settings > System > Remote Play > Link Device.
func (r *Registrar) Register(ctx context.Context, addr, accountID, pin string) (ps5.Credentials, error) {
	id, err := ParseAccountID(accountID)
	if err != nil {
		return ps5.Credentials{}, err
	}
	pinValue, err := ParsePIN(pin)
	if err != nil {
		return ps5.Credentials{}, err
	}
	log := r.log()

	host, err := r.discovery().Status(ctx, addr)
	if err != nil {
		return ps5.Credentials{}, err
	}
	switch host.State {
	case ps5.StateOff:
		return ps5.Credentials{}, &ps5.UserError{Msg: fmt.Sprintf("The console at %s did not answer: check the "+
			"address and that the PS5 is on and on this network, then try again.", host.Addr)}
	case ps5.StateStandby:
		return ps5.Credentials{}, &ps5.UserError{Msg: fmt.Sprintf("The PS5 at %s is in rest mode: turn it on, open "+
			"Settings > System > Remote Play > Link Device and register with the PIN it shows.", host.Addr)}
	}
	if host.Type != "" && !strings.EqualFold(host.Type, "PS5") {
		return ps5.Credentials{}, &ps5.UserError{Msg: fmt.Sprintf("The console at %s is a %s; homie-ps5 works "+
			"with a PS5 only.", host.Addr, host.Type)}
	}
	log.DebugContext(ctx, "regist: console found", "addr", host.Addr, "host_id", host.HostID, "name", host.Name)

	peer, err := r.search(ctx, host.Addr)
	if err != nil {
		return ps5.Credentials{}, err
	}
	if err := sleep(ctx, searchToRequest); err != nil {
		return ps5.Credentials{}, err
	}

	var ambassador [rpcrypt.KeySize]byte
	if _, err := rand.Read(ambassador[:]); err != nil {
		return ps5.Credentials{}, fmt.Errorf("regist: random ambassador: %w", err)
	}
	req, err := buildRequest(ps5Variant, ambassador, id, pinValue)
	if err != nil {
		return ps5.Credentials{}, err
	}
	body, err := r.post(ctx, peer, req)
	if err != nil {
		return ps5.Credentials{}, err
	}
	creds, err := parseResult(r.log(), ps5Variant, req.cipher.Decrypt(0, body))
	if err != nil {
		return ps5.Credentials{}, err
	}
	creds.HostID = host.HostID
	if creds.HostName == "" {
		creds.HostName = host.Name
	}
	creds.AccountID = base64.StdEncoding.EncodeToString(id[:])
	log.DebugContext(ctx, "regist: registered", "addr", host.Addr, "host_id", creds.HostID, "name", creds.HostName,
		"rp_key_type", creds.RPKeyType)
	return creds, nil
}

// ParseAccountID decodes a PSN account ID given as base64 of its 8 bytes ("x3HEK6t1aw8=", padding optional,
// URL-safe alphabet accepted). A malformed one is a *ps5.UserError.
func ParseAccountID(s string) ([8]byte, error) {
	var id [8]byte
	s = strings.TrimSpace(s)
	for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
		if b, err := enc.DecodeString(s); err == nil && len(b) == len(id) {
			copy(id[:], b)
			return id, nil
		}
	}
	return id, &ps5.UserError{Msg: "The account ID must be the PSN account ID in base64: 12 characters ending in " +
		"\"=\" that stand for 8 bytes."}
}

// ParsePIN parses the 8-digit PIN the PS5 shows; spaces and dashes between the digits are allowed. A malformed one
// is a *ps5.UserError.
func ParsePIN(s string) (uint32, error) {
	var pin uint32
	digits := 0
	for _, r := range strings.TrimSpace(s) {
		switch {
		case r >= '0' && r <= '9':
			pin = pin*10 + uint32(r-'0')
			digits++
		case r == ' ' || r == '-':
		default:
			digits = -1
		}
		if digits < 0 || digits > 8 {
			break
		}
	}
	if digits != 8 {
		return 0, &ps5.UserError{Msg: "The PIN must be the 8 digits the PS5 shows under Settings > System > " +
			"Remote Play > Link Device."}
	}
	return pin, nil
}

// request is a registration request and the cipher that also decrypts its answer.
type request struct {
	header  []byte
	payload []byte
	cipher  *rpcrypt.Cipher
}

// buildRequest is chiaki_regist_request_payload_format with an account ID, and request_header_format.
func buildRequest(v variant, ambassador [rpcrypt.KeySize]byte, accountID [8]byte, pin uint32) (request, error) {
	payload := bytes.Repeat([]byte{filler}, innerHeaderOff)
	key0Off := int(payload[key0OffByte] & 0x1f)
	key1Off := int(payload[0] >> 3)
	cipher, err := rpcrypt.NewRegistCipher(v.target, ambassador[:], key0Off, pin)
	if err != nil {
		return request{}, err
	}
	aeropause, err := rpcrypt.Aeropause(v.target, key1Off, ambassador[:])
	if err != nil {
		return request{}, err
	}
	copy(payload[aeropauseHighOff:], aeropause[8:])
	copy(payload[aeropauseLowOff:], aeropause[:8])
	inner := "Client-Type: " + clientType + "\r\n" +
		"Np-AccountId: " + base64.StdEncoding.EncodeToString(accountID[:]) + "\r\n"
	payload = append(payload, cipher.Encrypt(0, []byte(inner))...)
	header := "POST " + v.path + " HTTP/1.1\r\n HTTP/1.1\r\n" +
		"HOST: " + registHost + "\r\n" +
		"User-Agent: " + userAgent + "\r\n" +
		"Connection: close\r\n" +
		"Content-Length: " + strconv.Itoa(len(payload)) + "\r\n" +
		"RP-Version: " + v.rpVersion + "\r\n" +
		"\r\n"
	return request{header: []byte(header), payload: payload, cipher: cipher}, nil
}

// search is regist_search: the search message with its NUL to the registration port over a connected UDP socket,
// then the first packet that starts with the reply. It returns the address that answered; the request goes there.
func (r *Registrar) search(ctx context.Context, ip string) (*net.UDPAddr, error) {
	notWaiting := &ps5.UserError{Msg: "The PS5 is not waiting for a device: open Settings > System > Remote Play " +
		"> Link Device on it (Remote Play must be enabled there) and register while the PIN is on screen."}
	raddr := &net.UDPAddr{IP: net.ParseIP(ip), Port: r.port()}
	conn, err := net.DialUDP("udp4", nil, raddr)
	if err != nil {
		return nil, fmt.Errorf("regist: search socket for %s: %w", raddr, err)
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.SetReadDeadline(time.Now()) })
	defer stop()

	log := r.log()
	deadline := time.Now().Add(r.timeout())
	var next time.Time // when the search goes out again
	buf := make([]byte, 0x100)
	for {
		if now := time.Now(); !now.Before(next) {
			if _, err := conn.Write(append([]byte(ps5Variant.search), 0)); err != nil {
				if errors.Is(err, syscall.ECONNREFUSED) {
					return nil, notWaiting
				}
				return nil, fmt.Errorf("regist: send the search to %s: %w", raddr, err)
			}
			log.DebugContext(ctx, "regist: search sent", "to", raddr.String(), "local", conn.LocalAddr().String())
			next = now.Add(searchResend)
		}
		readUntil := next
		if deadline.Before(readUntil) {
			readUntil = deadline
		}
		if err := conn.SetReadDeadline(readUntil); err != nil {
			return nil, fmt.Errorf("regist: %w", err)
		}
		if ctx.Err() != nil { // ctx's AfterFunc may have set its deadline before the one above
			return nil, ctx.Err()
		}
		n, from, err := conn.ReadFromUDP(buf)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				if time.Now().Before(deadline) {
					continue
				}
				log.DebugContext(ctx, "regist: no search answer", "from", raddr.String())
				return nil, notWaiting
			}
			if errors.Is(err, syscall.ECONNREFUSED) {
				// ICMP port unreachable: nothing listens, the Link Device screen is not open.
				log.DebugContext(ctx, "regist: search refused", "from", raddr.String())
				return nil, notWaiting
			}
			return nil, fmt.Errorf("regist: receive the search answer from %s: %w", raddr, err)
		}
		if bytes.HasPrefix(buf[:n], []byte(ps5Variant.searchReply)) {
			log.DebugContext(ctx, "regist: search answered", "from", from.String())
			return from, nil
		}
		log.DebugContext(ctx, "regist: ignored a packet", "from", from.String(), "bytes", n)
	}
}

// post sends the request over TCP to peer and returns the encrypted body of a 200 answer (regist_request_connect,
// regist_recv_response).
func (r *Registrar) post(ctx context.Context, peer *net.UDPAddr, req request) ([]byte, error) {
	stopped := &ps5.UserError{Msg: "The PS5 stopped waiting for a device: open Settings > System > Remote Play > " +
		"Link Device again and register with the new PIN."}
	log := r.log()
	target := (&net.TCPAddr{IP: peer.IP, Port: peer.Port}).String()
	dialer := net.Dialer{Timeout: r.timeout()}
	conn, err := dialer.DialContext(ctx, "tcp4", target)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		log.DebugContext(ctx, "regist: connect failed", "to", target, "err", err)
		return nil, stopped
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.SetDeadline(time.Now()) })
	defer stop()

	if err := conn.SetDeadline(time.Now().Add(r.timeout())); err != nil {
		return nil, fmt.Errorf("regist: %w", err)
	}
	if _, err := conn.Write(append(bytes.Clone(req.header), req.payload...)); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		log.DebugContext(ctx, "regist: send failed", "to", target, "err", err)
		return nil, stopped
	}
	log.DebugContext(ctx, "regist: request sent", "to", target, "path", ps5Variant.path, "bytes",
		len(req.header)+len(req.payload))

	resp, err := readResponse(bufio.NewReader(io.LimitReader(conn, maxResponse)), func() error {
		return conn.SetReadDeadline(time.Now().Add(r.timeout()))
	})
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		var ne net.Error
		if errors.As(err, &ne) && ne.Timeout() {
			log.DebugContext(ctx, "regist: no response", "from", target)
			return nil, &ps5.UserError{Msg: "The PS5 did not answer the registration: keep Settings > System > " +
				"Remote Play > Link Device open and try again with the PIN it shows."}
		}
		return nil, err
	}
	log.DebugContext(ctx, "regist: response", "code", resp.code, "reason", resp.headers["rp-application-reason"],
		"bytes", len(resp.body))
	if resp.code != 200 {
		return nil, refusal(resp)
	}
	return resp.body, nil
}

// response is the console's HTTP answer. headers has lowercase keys and trimmed values.
type response struct {
	code    int
	headers map[string]string
	body    []byte
}

// readResponse reads the status line, the headers and, for a 200, the Content-Length bytes of body
// (chiaki_recv_http_header, chiaki_http_response_parse). Without a Content-Length it reads to the end; chiaki-ng
// refuses that. extend renews the read deadline before the header and before the body, like chiaki-ng's two waits.
func readResponse(r *bufio.Reader, extend func() error) (response, error) {
	resp := response{headers: map[string]string{}}
	if err := extend(); err != nil {
		return resp, fmt.Errorf("regist: %w", err)
	}
	status, err := readLine(r)
	if err != nil {
		return resp, err
	}
	codeText, ok := strings.CutPrefix(status, "HTTP/1.1 ")
	if !ok {
		return resp, fmt.Errorf("regist: the PS5 answered %q instead of HTTP/1.1", truncate(status))
	}
	codeText, _, _ = strings.Cut(codeText, " ")
	if resp.code, err = strconv.Atoi(codeText); err != nil || resp.code == 0 {
		return resp, fmt.Errorf("regist: bad status line %q", truncate(status))
	}
	for {
		line, err := readLine(r)
		if err != nil {
			return resp, err
		}
		if line == "" {
			break
		}
		if key, value, ok := strings.Cut(line, ":"); ok {
			resp.headers[strings.ToLower(strings.TrimSpace(key))] = strings.TrimSpace(value)
		}
	}
	if resp.code != 200 {
		return resp, nil
	}
	if err := extend(); err != nil {
		return resp, fmt.Errorf("regist: %w", err)
	}
	lengthText, ok := resp.headers["content-length"]
	if !ok {
		resp.body, err = io.ReadAll(r)
		if err != nil {
			return resp, fmt.Errorf("regist: read the answer: %w", err)
		}
		return resp, nil
	}
	length, err := strconv.Atoi(lengthText)
	if err != nil || length <= 0 || length > maxResponse {
		return resp, fmt.Errorf("regist: bad Content-Length %q in the answer", truncate(lengthText))
	}
	resp.body = make([]byte, length)
	if _, err := io.ReadFull(r, resp.body); err != nil {
		return resp, fmt.Errorf("regist: read %d bytes of answer: %w", length, err)
	}
	return resp, nil
}

func readLine(r *bufio.Reader) (string, error) {
	line, err := r.ReadString('\n')
	if err != nil {
		if errors.Is(err, io.EOF) {
			return "", errors.New("regist: the PS5 closed the connection in the middle of its answer")
		}
		return "", fmt.Errorf("regist: read the answer: %w", err)
	}
	return strings.TrimRight(line, "\r\n"), nil
}

// refusal turns a non-200 answer into an error by its RP-Application-Reason (hex, as chiaki-ng reads it).
func refusal(resp response) error {
	reasonText := resp.headers["rp-application-reason"]
	reason, err := strconv.ParseUint(strings.TrimPrefix(strings.ToLower(reasonText), "0x"), 16, 32)
	if err != nil {
		reason = 0
	}
	switch reason {
	case reasonRegistFailed:
		return &ps5.UserError{Msg: "The PS5 did not accept the PIN: open Settings > System > Remote Play > Link " +
			"Device and enter the 8 digits it shows; the PIN changes every time that screen opens."}
	case reasonInvalidPSNID:
		return &ps5.UserError{Msg: "The PS5 did not accept the account ID: give the PSN account ID (base64) of a " +
			"user signed in on that PS5."}
	case reasonInUse:
		return &ps5.UserError{Msg: "Remote Play on the PS5 is busy with another device: end that session and try " +
			"again."}
	case reasonRPVersion:
		return &ps5.UserError{Msg: "The PS5 refused this Remote Play version: update the PS5's system software and " +
			"try again."}
	case reasonCrash:
		return &ps5.UserError{Msg: "Remote Play on the PS5 crashed: restart the PS5 and try again."}
	default:
		return &ps5.UserError{Msg: fmt.Sprintf("The PS5 refused the registration (HTTP %d, reason %q): open Settings "+
			"> System > Remote Play > Link Device again and register with the new PIN.", resp.code, truncate(reasonText))}
	}
}

// parseResult reads the decrypted answer (regist_parse_response_payload). RegistKey, RP-Key and Mac are required,
// as in chiaki-ng. Error messages name keys, never values.
func parseResult(log *slog.Logger, v variant, plain []byte) (ps5.Credentials, error) {
	var c ps5.Credentials
	var haveRegistKey, haveRPKey, haveMAC bool
	if i := bytes.IndexByte(plain, 0); i >= 0 {
		plain = plain[:i]
	}
	for line := range strings.SplitSeq(string(plain), "\n") {
		line = strings.TrimSuffix(line, "\r")
		key, value, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		value = strings.TrimPrefix(value, " ") // chiaki-ng skips one space after the colon
		switch key {
		case "AP-Ssid":
			c.APSSID = value
		case "AP-Bssid":
			c.APBSSID = value
		case "AP-Key":
			c.APKey = value
		case "AP-Name":
			c.APName = value
		case v.prefix + "-Nickname":
			c.HostName = value
		case v.prefix + "-RegistKey":
			value = strings.TrimSpace(value)
			if _, err := ps5.DecodeRegistKey(value); err != nil {
				return c, fmt.Errorf("regist: the PS5's %s-RegistKey is malformed", v.prefix)
			}
			c.RegistKey, haveRegistKey = value, true
		case "RP-KeyType":
			// chiaki-ng reads it with strtoul(value, NULL, 0) and goes on with 0 when it is no number
			t, err := strconv.ParseUint(strings.TrimSpace(value), 0, 32)
			if err != nil {
				log.Debug("regist: the PS5's RP-KeyType is no number, taking 0")
				t = 0
			}
			c.RPKeyType = int(t)
		case "RP-Key":
			b, err := hexBytes(value, rpcrypt.KeySize)
			if err != nil {
				return c, errors.New("regist: the PS5's RP-Key is malformed")
			}
			c.RPKey, haveRPKey = b, true
		case v.prefix + "-Mac":
			value = strings.TrimSpace(value)
			if _, err := hexBytes(value, 6); err != nil {
				return c, fmt.Errorf("regist: the PS5's %s-Mac is malformed", v.prefix)
			}
			c.ServerMAC, haveMAC = value, true
		}
	}
	switch {
	case !haveRegistKey:
		return c, fmt.Errorf("regist: the PS5's answer has no %s-RegistKey", v.prefix)
	case !haveRPKey:
		return c, errors.New("regist: the PS5's answer has no RP-Key")
	case !haveMAC:
		return c, fmt.Errorf("regist: the PS5's answer has no %s-Mac", v.prefix)
	}
	return c, nil
}

func hexBytes(s string, size int) ([]byte, error) {
	s = strings.TrimSpace(s)
	if len(s) != 2*size {
		return nil, errors.New("wrong length")
	}
	b := make([]byte, size)
	for i := range size {
		hi, ok1 := nibble(s[2*i])
		lo, ok2 := nibble(s[2*i+1])
		if !ok1 || !ok2 {
			return nil, errors.New("not hex")
		}
		b[i] = hi<<4 | lo
	}
	return b, nil
}

func nibble(c byte) (byte, bool) {
	switch {
	case c >= '0' && c <= '9':
		return c - '0', true
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10, true
	case c >= 'A' && c <= 'F':
		return c - 'A' + 10, true
	}
	return 0, false
}

func truncate(s string) string {
	const limit = 64
	if len(s) > limit {
		return s[:limit] + "..."
	}
	return s
}

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func (r *Registrar) port() int {
	if r.Port != 0 {
		return r.Port
	}
	return Port
}

func (r *Registrar) timeout() time.Duration {
	if r.Timeout > 0 {
		return r.Timeout
	}
	return DefaultTimeout
}

func (r *Registrar) discovery() *ddp.Client {
	if r.Discovery != nil {
		return r.Discovery
	}
	return &ddp.Client{Log: r.Log}
}

func (r *Registrar) log() *slog.Logger {
	if r.Log != nil {
		return r.Log
	}
	return slog.New(slog.DiscardHandler)
}
