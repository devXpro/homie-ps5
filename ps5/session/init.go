// Ported from chiaki-ng lib/src/session.c (AGPL-3.0).

package session

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"strconv"
	"syscall"
	"time"

	"github.com/devXpro/homie-ps5/ps5/rpcrypt"
)

// The constants of session init and ctrl requests (chiaki-ng session.c, ctrl.c; pyremoteplay const.py).
const (
	initPath  = "/sie/ps5/rp/sess/init"
	ctrlPath  = "/sie/ps5/rp/sess/ctrl"
	rpVersion = "1.0" // chiaki_rp_version_string(CHIAKI_TARGET_PS5_1)
	userAgent = "remoteplay Windows"
	osType    = "Win10.0.0" // SESSION_OSTYPE
)

// registKeyHex is the RP-Registkey value: the registration key bytes up to the first zero, as hex. chiaki-ng's
// format_hex turns a nibble above 9 into a wrong letter ('a' + v), but the key bytes are ASCII hex digits, whose
// nibbles never pass 9, so its output is plain hex.
func registKeyHex(key [rpcrypt.KeySize]byte) string {
	n := bytes.IndexByte(key[:], 0)
	if n < 0 {
		n = len(key)
	}
	return hex.EncodeToString(key[:n])
}

// initRequest is the session init request (session_request_fmt), byte for byte. host is the console's numeric
// address, port the session port.
func initRequest(host string, port int, registKeyHex string) []byte {
	return fmt.Appendf(nil, "GET %s HTTP/1.1\r\n"+
		"Host: %s:%d\r\n"+
		"User-Agent: %s\r\n"+
		"Connection: close\r\n"+
		"Content-Length: 0\r\n"+
		"RP-Registkey: %s\r\n"+
		"Rp-Version: %s\r\n"+
		"\r\n", initPath, host, port, userAgent, registKeyHex, rpVersion)
}

// requestSession runs session init (session_thread_request_session): it connects to the session port, sends the
// request, and returns the console's nonce and the address it connected to, which ctrl and the stream use too.
func (o *opener) requestSession(ctx context.Context) (nonce []byte, ip net.IP, err error) {
	conn, err := o.connect(ctx, "session init")
	if err != nil {
		return nil, nil, err
	}
	defer conn.Close()
	tcp, ok := conn.RemoteAddr().(*net.TCPAddr)
	if !ok {
		return nil, nil, fmt.Errorf("session: init: connected to %v, not a TCP address", conn.RemoteAddr())
	}
	ip = tcp.IP
	stop := context.AfterFunc(ctx, func() { _ = conn.SetDeadline(aLongTimeAgo) })
	defer stop()

	req := initRequest(ip.String(), o.port, registKeyHex(o.registKey))
	if err := o.send(ctx, conn, req); err != nil {
		return nil, nil, o.netError(ctx, "session init", err)
	}
	o.log.DebugContext(ctx, "session: init request sent", "addr", ip.String(), "port", o.port, "path", initPath)
	header, _, err := o.receive(ctx, conn)
	if err != nil {
		return nil, nil, o.netError(ctx, "session init", err)
	}
	r, err := parseResponse(header)
	if err != nil {
		return nil, nil, fmt.Errorf("session: init: %w", err)
	}
	nonceText, haveNonce := r.get("RP-Nonce")
	o.log.DebugContext(ctx, "session: init answer", "code", r.code, "nonce", haveNonce)
	// parse_session_response: a success is 200 with a nonce.
	if r.code != 200 || !haveNonce {
		return nil, nil, refusal(o.addr, "session init", r)
	}
	nonce, err = decodeBase64(nonceText)
	if err != nil || len(nonce) != rpcrypt.KeySize {
		return nil, nil, errors.New("session: init: the console sent a nonce that is not 16 bytes of base64")
	}
	return nonce, ip, nil
}

// decodeBase64 decodes standard base64, with or without its padding (chiaki_base64_decode stops at the first '=').
func decodeBase64(s string) ([]byte, error) {
	if b, err := base64.StdEncoding.DecodeString(s); err == nil {
		return b, nil
	}
	return base64.RawStdEncoding.DecodeString(s)
}

// send writes b within the step timeout. The caller has an AfterFunc of ctx that moves the deadline into the past.
func (o *opener) send(ctx context.Context, conn net.Conn, b []byte) error {
	if err := within(ctx, conn, o.timeout); err != nil {
		return err
	}
	_, err := conn.Write(b)
	return err
}

// receive reads an answer header within the step timeout, like send.
func (o *opener) receive(ctx context.Context, conn net.Conn) (header, rest []byte, err error) {
	if err := within(ctx, conn, o.timeout); err != nil {
		return nil, nil, err
	}
	return readHeader(conn)
}

// within gives conn's next step timeout from now. When ctx has already ended it moves the deadline into the past
// instead: the AfterFunc of ctx may have run before this call and its deadline must not be lost.
func within(ctx context.Context, conn net.Conn, timeout time.Duration) error {
	if err := conn.SetDeadline(time.Now().Add(timeout)); err != nil {
		return err
	}
	if ctx.Err() != nil {
		return conn.SetDeadline(aLongTimeAgo)
	}
	return nil
}

// connect opens a TCP connection to the session port within the step timeout. A refusal or silence is a
// *ps5.UserError with ErrRefused or ErrNoAnswer in its chain.
func (o *opener) connect(ctx context.Context, what string) (net.Conn, error) {
	d := net.Dialer{Timeout: o.timeout}
	conn, err := d.DialContext(ctx, "tcp", net.JoinHostPort(o.addr, strconv.Itoa(o.port)))
	if err != nil {
		return nil, o.netError(ctx, what, err)
	}
	o.log.DebugContext(ctx, "session: connected", "step", what, "to", conn.RemoteAddr().String())
	return conn, nil
}

// netError words a failed connect, send or answer. The caller's ctx ending is its own error.
func (o *opener) netError(ctx context.Context, what string, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	o.log.DebugContext(ctx, "session: network error", "step", what, "err", err)
	cause := fmt.Errorf("session: %s: %w", what, err)
	if errors.Is(err, syscall.ECONNREFUSED) {
		return userError(errors.Join(ErrRefused, cause), "The PS5 at %s refused Remote Play: it is in rest mode, "+
			"still waking up, or Remote Play is off (Settings > System > Remote Play > Enable Remote Play).", o.addr)
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return userError(errors.Join(ErrNoAnswer, cause), "The PS5 at %s did not answer: check that it is on and on "+
			"this network, then try again.", o.addr)
	}
	if errors.Is(err, errClosedEarly) {
		return userError(cause, "The PS5 at %s closed the Remote Play connection while it was starting: try again; "+
			"restart the PS5 if this keeps happening.", o.addr)
	}
	var oe *net.OpError
	if errors.As(err, &oe) && oe.Op == "dial" {
		return userError(errors.Join(ErrNoAnswer, cause), "The PS5 at %s cannot be reached: check that it is on and "+
			"on this network, then try again.", o.addr)
	}
	return cause
}
