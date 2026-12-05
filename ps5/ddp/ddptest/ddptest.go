// Package ddptest is a fake PS5 that answers DDP on 127.0.0.1, for tests of code that discovers, polls or wakes a
// console. It never touches a real network.
package ddptest

import (
	"bytes"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/devXpro/homie-ps5/ps5"
)

// Console answers SRCH with its Host (nothing while StateOff), and a WAKEUP whose user-credential matches turns it
// from StateStandby to StateOn after the wake delay.
type Console struct {
	conn       *net.UDPConn
	credential uint64

	mu        sync.Mutex
	host      ps5.Host
	wakeDelay time.Duration
	wakeups   [][]byte
	searches  [][]byte
	done      chan struct{}
}

// New starts a fake console on 127.0.0.1 at a free port. host.State is the starting state; credential is the
// user-credential a WAKEUP must carry (ddp.UserCredential of the registration key).
func New(host ps5.Host, credential uint64) (*Console, error) {
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		return nil, fmt.Errorf("ddptest: %w", err)
	}
	c := &Console{conn: conn, credential: credential, host: host, done: make(chan struct{})}
	go c.serve()
	return c, nil
}

// Addr is the console's address, "127.0.0.1".
func (c *Console) Addr() string { return "127.0.0.1" }

// Port is the UDP port the console listens on; give it to ddp.Client.Port.
func (c *Console) Port() int { return c.conn.LocalAddr().(*net.UDPAddr).Port }

// SetState changes what the console answers.
func (c *Console) SetState(s ps5.State) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.host.State = s
}

// SetHost replaces everything the console answers, state included.
func (c *Console) SetHost(h ps5.Host) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.host = h
}

// SetWakeDelay sets how long a matching WAKEUP takes to turn the console on.
func (c *Console) SetWakeDelay(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.wakeDelay = d
}

// Wakeups returns every WAKEUP message received, as sent.
func (c *Console) Wakeups() [][]byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	return clonePackets(c.wakeups)
}

// Searches returns every SRCH message received, as sent.
func (c *Console) Searches() [][]byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	return clonePackets(c.searches)
}

// Close stops the console.
func (c *Console) Close() error {
	err := c.conn.Close()
	<-c.done
	return err
}

func (c *Console) serve() {
	defer close(c.done)
	buf := make([]byte, 2048)
	for {
		n, from, err := c.conn.ReadFromUDP(buf)
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			continue
		}
		packet := bytes.Clone(buf[:n])
		switch {
		case bytes.HasPrefix(packet, []byte("SRCH * HTTP/1.1\n")):
			c.mu.Lock()
			c.searches = append(c.searches, packet)
			host := c.host
			c.mu.Unlock()
			if host.State == ps5.StateOn || host.State == ps5.StateStandby {
				_, _ = c.conn.WriteToUDP(Answer(host), from)
			}
		case bytes.HasPrefix(packet, []byte("WAKEUP * HTTP/1.1\n")):
			c.wakeup(packet)
		}
	}
}

func (c *Console) wakeup(packet []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.wakeups = append(c.wakeups, packet)
	credential, ok := field(packet, "user-credential")
	if !ok || credential != strconv.FormatUint(c.credential, 10) || c.host.State != ps5.StateStandby {
		return
	}
	turnOn := func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.host.State == ps5.StateStandby {
			c.host.State = ps5.StateOn
		}
	}
	if c.wakeDelay <= 0 {
		c.host.State = ps5.StateOn
		return
	}
	time.AfterFunc(c.wakeDelay, turnOn)
}

// Answer formats a console's answer to SRCH the way a PS5 does: a status line and "key:value" lines, each ending in
// "\n". StateOn is 200, anything else 620.
func Answer(h ps5.Host) []byte {
	var b strings.Builder
	if h.State == ps5.StateOn {
		b.WriteString("HTTP/1.1 200 Ok\n")
	} else {
		b.WriteString("HTTP/1.1 620 Server Standby\n")
	}
	line := func(k, v string) {
		if v != "" {
			b.WriteString(k + ":" + v + "\n")
		}
	}
	line("host-id", h.HostID)
	line("host-type", h.Type)
	line("host-name", h.Name)
	if h.RequestPort != 0 {
		line("host-request-port", strconv.Itoa(h.RequestPort))
	}
	line("device-discovery-protocol-version", "00030010")
	line("system-version", h.SystemVersion)
	line("running-app-titleid", h.RunningAppTitleID)
	line("running-app-name", h.RunningAppName)
	return []byte(b.String())
}

func field(packet []byte, key string) (string, bool) {
	for line := range strings.SplitSeq(string(bytes.TrimRight(packet, "\x00")), "\n") {
		if v, ok := strings.CutPrefix(line, key+":"); ok {
			return v, true
		}
	}
	return "", false
}

func clonePackets(in [][]byte) [][]byte {
	out := make([][]byte, len(in))
	for i, p := range in {
		out[i] = bytes.Clone(p)
	}
	return out
}
