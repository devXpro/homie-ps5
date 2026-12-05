// Ported from chiaki-ng lib/src/http.c (AGPL-3.0).

package session

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
)

// maxHeader bounds the HTTP answer header of session init and ctrl. chiaki-ng reads it into 512 bytes and fails
// beyond; a little more room costs nothing.
const maxHeader = 4096

var headerEnd = []byte("\r\n\r\n")

// readHeader reads an HTTP answer up to and including its empty line, within conn's deadline
// (chiaki_recv_http_header). It returns the header and what came after it in the same reads: on the ctrl channel
// that is the start of the first messages.
func readHeader(conn io.Reader) (header, rest []byte, err error) {
	buf := make([]byte, 0, 1024)
	chunk := make([]byte, 1024)
	for {
		n, err := conn.Read(chunk)
		buf = append(buf, chunk[:n]...)
		// chiaki-ng's state machine stops at the first "\r\n\r\n", as Index does.
		end := bytes.Index(buf, headerEnd)
		if end >= 0 {
			end += len(headerEnd)
		}
		if end > maxHeader || end < 0 && len(buf) > maxHeader {
			return nil, nil, fmt.Errorf("the answer header is longer than %d bytes", maxHeader)
		}
		if end >= 0 {
			return buf[:end], buf[end:], nil
		}
		if errors.Is(err, io.EOF) {
			return nil, nil, errClosedEarly
		}
		if err != nil {
			return nil, nil, err
		}
	}
}

var errClosedEarly = errors.New("the console closed the connection before the end of its answer")

// response is a parsed HTTP answer.
type response struct {
	code    int
	headers [][2]string // key and value, in the order they came
}

// get returns the value of the first header with this key, ignoring case. chiaki-ng compares RP-Version without
// case and the other keys with it; a console sends them as written here either way.
func (r response) get(key string) (string, bool) {
	for _, h := range r.headers {
		if strings.EqualFold(h[0], key) {
			return h[1], true
		}
	}
	return "", false
}

// parseResponse parses an HTTP answer header (chiaki_http_response_parse, chiaki_http_header_parse): the status
// line must start with "HTTP/1.1 " and carry a code; header lines are "Key: value". Where chiaki-ng fails on a line
// without a colon or with an empty value, this skips the line.
func parseResponse(header []byte) (response, error) {
	var r response
	rest, ok := strings.CutPrefix(string(header), "HTTP/1.1 ")
	if !ok {
		return r, fmt.Errorf("the console answered %q instead of HTTP/1.1", truncate(string(header)))
	}
	status, rest, _ := strings.Cut(rest, "\n")
	codeText, _, _ := strings.Cut(strings.TrimSpace(status), " ")
	code, err := strconv.Atoi(codeText)
	if err != nil || code == 0 {
		return r, fmt.Errorf("the console answered with the status line %q", truncate(status))
	}
	r.code = code
	for line := range strings.SplitSeq(rest, "\n") {
		key, value, ok := strings.Cut(strings.TrimRight(line, "\r"), ":")
		key, value = strings.TrimSpace(key), strings.TrimSpace(value)
		if ok && key != "" && value != "" {
			r.headers = append(r.headers, [2]string{key, value})
		}
	}
	return r, nil
}

// truncate keeps what a console sent short enough for an error.
func truncate(s string) string {
	const limit = 60
	s = strings.TrimSpace(s)
	if len(s) > limit {
		return s[:limit] + "..."
	}
	return s
}
