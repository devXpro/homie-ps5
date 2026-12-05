// Ported from chiaki-ng test/http.c (AGPL-3.0).

package session

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"
)

func TestParseResponse(t *testing.T) {
	for name, raw := range map[string]string{
		"crlf": "HTTP/1.1 200 OK\r\n" +
			"Content-type: text/html, text, plain\r\n" +
			"Ultimate Ability: Gamer\r\n" +
			"\r\n",
		"lf": "HTTP/1.1 200 Ok\n" +
			"Content-type: text/html, text, plain\n" +
			"Ultimate Ability:Gamer\n",
	} {
		r, err := parseResponse([]byte(raw))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if r.code != 200 {
			t.Errorf("%s: code %d", name, r.code)
		}
		want := [][2]string{{"Content-type", "text/html, text, plain"}, {"Ultimate Ability", "Gamer"}}
		if len(r.headers) != len(want) {
			t.Fatalf("%s: headers %q", name, r.headers)
		}
		for i := range want {
			if r.headers[i] != want[i] {
				t.Errorf("%s: header %d is %q, want %q", name, i, r.headers[i], want[i])
			}
		}
		if v, ok := r.get("ultimate ability"); !ok || v != "Gamer" {
			t.Errorf("%s: get without case: %q %v", name, v, ok)
		}
	}
}

func TestParseResponseFirstHeaderWins(t *testing.T) {
	r, err := parseResponse([]byte("HTTP/1.1 200 OK\r\nRP-Nonce: first\r\nRP-Nonce: second\r\n\r\n"))
	if err != nil {
		t.Fatal(err)
	}
	if v, _ := r.get("RP-Nonce"); v != "first" {
		t.Errorf("RP-Nonce %q: chiaki-ng's reversed header list makes the first one win", v)
	}
}

func TestParseResponseBad(t *testing.T) {
	for _, raw := range []string{
		"",
		"HTTP/1.0 200 OK\r\n\r\n",
		"RTSP/1.0 200 OK\r\n\r\n",
		"HTTP/1.1 OK\r\n\r\n",
		"HTTP/1.1 0 Nothing\r\n\r\n",
	} {
		if _, err := parseResponse([]byte(raw)); err == nil {
			t.Errorf("parseResponse(%q) accepted it", raw)
		}
	}
	// A header line without a colon or with an empty value is skipped (chiaki-ng fails the whole answer).
	r, err := parseResponse([]byte("HTTP/1.1 403 Forbidden\r\ngarbage\r\nEmpty:\r\nRP-Application-Reason: 80108b10\r\n\r\n"))
	if err != nil {
		t.Fatal(err)
	}
	if v, ok := r.get("RP-Application-Reason"); !ok || v != "80108b10" || len(r.headers) != 1 || r.code != 403 {
		t.Errorf("got %+v", r)
	}
}

// slowReader hands out its parts one Read at a time, as a socket may.
type slowReader struct{ parts []string }

func (s *slowReader) Read(p []byte) (int, error) {
	if len(s.parts) == 0 {
		return 0, io.EOF
	}
	n := copy(p, s.parts[0])
	s.parts[0] = s.parts[0][n:]
	if s.parts[0] == "" {
		s.parts = s.parts[1:]
	}
	return n, nil
}

func TestReadHeaderSplit(t *testing.T) {
	// test_http_recv_header_split: the header arrives over two reads, the body after it stays in rest.
	r := &slowReader{parts: []string{"HTTP/1.1 200 OK\r\n", "Content-Length: 0\r\n\r\nBODY"}}
	header, rest, err := readHeader(r)
	if err != nil {
		t.Fatal(err)
	}
	if string(header) != "HTTP/1.1 200 OK\r\nContent-Length: 0\r\n\r\n" || string(rest) != "BODY" {
		t.Errorf("header %q rest %q", header, rest)
	}
	// The terminator split between reads, and a lone "\r\r\n\r\n" that holds one.
	r = &slowReader{parts: []string{"HTTP/1.1 200 OK\r\nA: b\r", "\n\r", "\nX"}}
	if header, rest, err = readHeader(r); err != nil || string(header) != "HTTP/1.1 200 OK\r\nA: b\r\n\r\n" || string(rest) != "X" {
		t.Errorf("split terminator: %q %q %v", header, rest, err)
	}
	r = &slowReader{parts: []string{"HTTP/1.1 200 OK\r\r\n\r\n"}}
	if header, _, err = readHeader(r); err != nil || len(header) != len("HTTP/1.1 200 OK\r\r\n\r\n") {
		t.Errorf("\\r\\r\\n\\r\\n: %q %v", header, err)
	}
}

func TestReadHeaderTooLongOrCut(t *testing.T) {
	// test_http_recv_header_too_long, with our limit.
	long := strings.Repeat("a", maxHeader+10) + "\r\n\r\n"
	if _, _, err := readHeader(strings.NewReader(long)); err == nil {
		t.Error("a header over the limit was read")
	}
	if _, _, err := readHeader(strings.NewReader("HTTP/1.1 200 OK\r\n")); !errors.Is(err, errClosedEarly) {
		t.Errorf("cut header: %v", err)
	}
	boom := errors.New("boom")
	if _, _, err := readHeader(io.MultiReader(strings.NewReader("HTTP/1.1"), &errReader{boom})); !errors.Is(err, boom) {
		t.Errorf("read error: %v", err)
	}
}

type errReader struct{ err error }

func (e *errReader) Read([]byte) (int, error) { return 0, e.err }

func TestTruncate(t *testing.T) {
	if got := truncate(strings.Repeat("x", 100)); len(got) != 63 || !strings.HasSuffix(got, "...") {
		t.Errorf("truncate: %q", got)
	}
	if got := truncate("  short \r\n"); got != "short" {
		t.Errorf("truncate: %q", got)
	}
}

func TestSleep(t *testing.T) {
	if err := sleep(t.Context(), time.Millisecond); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	start := time.Now()
	if err := sleep(ctx, time.Hour); !errors.Is(err, context.Canceled) || time.Since(start) > time.Second {
		t.Errorf("sleep with an ended ctx: %v after %v", err, time.Since(start))
	}
}
