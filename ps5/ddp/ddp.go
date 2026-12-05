// Ported from chiaki-ng lib/src/discovery.c and lib/src/discoveryservice.c (AGPL-3.0).

// Package ddp is the PS5's device discovery protocol over UDP 9302: find consoles on the LAN, read one console's
// state and running app, and wake one from rest mode.
//
// A client sends "SRCH * HTTP/1.1" with device-discovery-protocol-version 00030010 to port 9302; a console answers
// "HTTP/1.1 200 Ok" when it is on or "HTTP/1.1 620 Server Standby" in rest mode, followed by host-id, host-name,
// host-type, host-request-port, system-version and, while a game or app runs, running-app-titleid and
// running-app-name. A switched-off console does not answer. "WAKEUP * HTTP/1.1" with the user credential (the
// registration key read as a hex number, see [UserCredential]) wakes a console from rest mode; nothing answers it, so
// [Client.WaitOn] polls until the console answers 200.
//
// Messages are sent with their trailing NUL, from local port 9303 (else 9304..9319, else any), as chiaki-ng does;
// pyremoteplay also binds 9303 and notes that a PS5 needs it.
package ddp

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/devXpro/homie-ps5/ps5"
)

const (
	// Port is the PS5's DDP port (chiaki-ng CHIAKI_DISCOVERY_PORT_PS5).
	Port = 9302
	// ProtocolVersion is the PS5's device-discovery-protocol-version (CHIAKI_DISCOVERY_PROTOCOL_VERSION_PS5).
	ProtocolVersion = "00030010"

	// DefaultTimeout bounds Discover and Status: chiaki-ng's CLI waits 2 s, pyremoteplay 3 s.
	DefaultTimeout = 3 * time.Second
	// DefaultInterval is how often a search is repeated while waiting, chiaki-ng's discovery ping.
	DefaultInterval = 500 * time.Millisecond
)

// defaultLocalPorts are tried in order for the local socket: chiaki-ng CHIAKI_DISCOVERY_PORT_LOCAL_MIN..MAX, then
// any port.
var defaultLocalPorts = func() []int {
	ports := make([]int, 0, 18)
	for p := 9303; p <= 9319; p++ {
		ports = append(ports, p)
	}
	return append(ports, 0)
}()

// Client talks DDP. The zero value is ready for real consoles; the fields exist for tests and odd networks.
type Client struct {
	// Port is the console's DDP port. 0 means Port (9302).
	Port int
	// LocalAddr is the local address to bind. The zero value means every interface, which a broadcast needs.
	LocalAddr netip.Addr
	// LocalPorts are tried in order to bind the local socket; 0 means any port. nil means 9303..9319, then any.
	LocalPorts []int
	// Broadcast is where Discover sends its search. nil means 255.255.255.255 and the broadcast address of every
	// IPv4 interface that is up.
	Broadcast []netip.Addr
	// Timeout bounds Discover and Status. 0 means DefaultTimeout.
	Timeout time.Duration
	// Interval is how often a search is repeated until an answer comes. 0 means DefaultInterval.
	Interval time.Duration
	// Log gets the protocol steps at DEBUG. nil means no logging.
	Log *slog.Logger
}

var defaultClient Client

// Discover finds the consoles on the LAN with the zero Client.
func Discover(ctx context.Context) ([]ps5.Host, error) { return defaultClient.Discover(ctx) }

// Status asks one console for its state with the zero Client.
func Status(ctx context.Context, addr string) (ps5.Host, error) {
	return defaultClient.Status(ctx, addr)
}

// Wake sends a WAKEUP to one console with the zero Client.
func Wake(ctx context.Context, addr, registKey string) error {
	return defaultClient.Wake(ctx, addr, registKey)
}

// WaitOn polls one console until it is on, with the zero Client.
func WaitOn(ctx context.Context, addr string) (ps5.Host, error) {
	return defaultClient.WaitOn(ctx, addr)
}

// Discover broadcasts a search, repeats it every Interval until Timeout, and returns every console that answered,
// sorted by address. Consoles in rest mode answer too (StateStandby). When ctx ends early it returns what it found
// with ctx's error.
func (c *Client) Discover(ctx context.Context) ([]ps5.Host, error) {
	targets := c.broadcastTargets()
	var hosts []ps5.Host
	index := map[string]int{}
	err := c.probe(ctx, targets, time.Now().Add(c.timeout()), func(h ps5.Host) bool {
		key := h.HostID
		if key == "" {
			key = h.Addr
		}
		if i, ok := index[key]; ok {
			hosts[i] = h
		} else {
			index[key] = len(hosts)
			hosts = append(hosts, h)
		}
		return false
	})
	slices.SortFunc(hosts, func(a, b ps5.Host) int { return cmp.Compare(a.Addr, b.Addr) })
	return hosts, err
}

// Status asks the console at addr (an IPv4 address or a host name) for its state, repeating the search every Interval
// until it answers or Timeout passes. A console that does not answer is StateOff, which is not an error. A malformed
// address is a *ps5.UserError.
func (c *Client) Status(ctx context.Context, addr string) (ps5.Host, error) {
	target, err := c.resolve(ctx, addr)
	if err != nil {
		return ps5.Host{}, err
	}
	host := ps5.Host{Addr: target.IP.String(), State: ps5.StateOff}
	answered := false
	err = c.probe(ctx, []*net.UDPAddr{target}, time.Now().Add(c.timeout()), func(h ps5.Host) bool {
		if h.Addr != host.Addr {
			return false
		}
		host, answered = h, true
		return true
	})
	if !answered {
		c.log().DebugContext(ctx, "ddp: no answer", "addr", host.Addr)
	}
	return host, err
}

// WaitOn repeats the search to the console at addr every Interval until it answers 200 (on) and returns that answer.
// Only ctx bounds it; when ctx ends it returns the last answer (StateOff if none) with ctx's error.
func (c *Client) WaitOn(ctx context.Context, addr string) (ps5.Host, error) {
	target, err := c.resolve(ctx, addr)
	if err != nil {
		return ps5.Host{}, err
	}
	host := ps5.Host{Addr: target.IP.String(), State: ps5.StateOff}
	err = c.probe(ctx, []*net.UDPAddr{target}, time.Time{}, func(h ps5.Host) bool {
		if h.Addr != host.Addr {
			return false
		}
		host = h
		return h.State == ps5.StateOn
	})
	return host, err
}

// Wake sends one WAKEUP with the user credential of registKey (ps5.Credentials.RegistKey) to the console at addr.
// Nothing answers it; follow with WaitOn. A console wakes only if registKey comes from a registration with it.
func (c *Client) Wake(ctx context.Context, addr, registKey string) error {
	credential, err := UserCredential(registKey)
	if err != nil {
		return err
	}
	target, err := c.resolve(ctx, addr)
	if err != nil {
		return err
	}
	conn, err := c.listen()
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err := conn.WriteToUDP(WakeMessage(credential), target); err != nil {
		return fmt.Errorf("ddp: send wakeup to %s: %w", target, err)
	}
	c.log().DebugContext(ctx, "ddp: wakeup sent", "addr", target.String(), "local", conn.LocalAddr().String())
	return nil
}

// probe sends a search to every target every Interval and hands each answer to onAnswer until onAnswer returns true,
// the deadline passes (a zero deadline never does) or ctx ends (then it returns ctx's error).
func (c *Client) probe(ctx context.Context, targets []*net.UDPAddr, deadline time.Time, onAnswer func(ps5.Host) bool) error {
	conn, err := c.listen()
	if err != nil {
		return err
	}
	defer conn.Close()
	// Wake a blocked read as soon as ctx ends; every read also has a deadline of at most one interval.
	stop := context.AfterFunc(ctx, func() { _ = conn.SetReadDeadline(time.Now()) })
	defer stop()

	log := c.log()
	log.DebugContext(ctx, "ddp: searching", "targets", len(targets), "local", conn.LocalAddr().String())
	msg := SearchMessage()
	buf := make([]byte, 2048)
	interval := c.interval()
	var next time.Time
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		now := time.Now()
		if !deadline.IsZero() && !now.Before(deadline) {
			return nil
		}
		if !now.Before(next) {
			for _, t := range targets {
				if _, err := conn.WriteToUDP(msg, t); err != nil {
					// An unreachable console or a missing route is the same as no answer.
					log.DebugContext(ctx, "ddp: search not sent", "to", t.String(), "err", err)
				}
			}
			next = now.Add(interval)
		}
		readUntil := next
		if !deadline.IsZero() && deadline.Before(readUntil) {
			readUntil = deadline
		}
		if err := conn.SetReadDeadline(readUntil); err != nil {
			return fmt.Errorf("ddp: %w", err)
		}
		// ctx may have ended since the check above, its AfterFunc's deadline replaced by this one
		if err := ctx.Err(); err != nil {
			return err
		}
		n, from, err := conn.ReadFromUDP(buf)
		if err != nil {
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				continue
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			// A stray ICMP error on some systems; wait for the next round instead of spinning.
			log.DebugContext(ctx, "ddp: receive failed", "err", err)
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Until(readUntil)):
			}
			continue
		}
		host, err := ParseAnswer(buf[:n])
		if err != nil {
			log.DebugContext(ctx, "ddp: ignored a packet", "from", from.String(), "err", err)
			continue
		}
		host.Addr = from.IP.String()
		log.DebugContext(ctx, "ddp: answer", "addr", host.Addr, "state", string(host.State), "host_id", host.HostID,
			"name", host.Name, "type", host.Type, "running", host.RunningAppTitleID)
		if onAnswer(host) {
			return nil
		}
	}
}

// listen binds the local UDP socket on the first free port of LocalPorts.
func (c *Client) listen() (*net.UDPConn, error) {
	ip := net.IPv4zero
	if c.LocalAddr.IsValid() {
		ip = net.IP(c.LocalAddr.AsSlice())
	}
	ports := c.LocalPorts
	if ports == nil {
		ports = defaultLocalPorts
	}
	err := errors.New("no local port configured")
	for _, p := range ports {
		var conn *net.UDPConn
		conn, err = net.ListenUDP("udp4", &net.UDPAddr{IP: ip, Port: p})
		if err == nil {
			return conn, nil
		}
	}
	return nil, fmt.Errorf("ddp: bind a local UDP port: %w", err)
}

// resolve turns addr into the console's DDP address. A name is looked up; the result must be IPv4.
func (c *Client) resolve(ctx context.Context, addr string) (*net.UDPAddr, error) {
	name := strings.TrimSpace(addr)
	bad := &ps5.UserError{Msg: fmt.Sprintf("%q is not a console address: give the PS5's IPv4 address, as discover "+
		"shows it or as the PS5 shows it under Settings > Network > Connection Status.", addr)}
	if name == "" {
		return nil, bad
	}
	ip, err := netip.ParseAddr(name)
	if err != nil {
		if !looksLikeHostName(name) {
			return nil, bad
		}
		ips, lerr := net.DefaultResolver.LookupNetIP(ctx, "ip4", name)
		if lerr != nil || len(ips) == 0 {
			return nil, bad
		}
		ip = ips[0]
	}
	ip = ip.Unmap()
	if !ip.Is4() {
		return nil, bad
	}
	return &net.UDPAddr{IP: ip.AsSlice(), Port: c.port()}, nil
}

// looksLikeHostName keeps typos such as "192.0.2.10:9302" or "192.0.2.300" away from the resolver, which on macOS
// would ask the network about them: a host name has letters and only letters, digits, '-', '.' and '_'.
func looksLikeHostName(name string) bool {
	const letters = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ"
	return strings.Trim(name, letters+"0123456789-._") == "" && strings.ContainsAny(name, letters)
}

// broadcastTargets is Broadcast, or 255.255.255.255 plus the broadcast address of every IPv4 interface that is up:
// on a host with several interfaces the limited broadcast leaves through one of them only.
func (c *Client) broadcastTargets() []*net.UDPAddr {
	addrs := c.Broadcast
	if addrs == nil {
		addrs = append([]netip.Addr{netip.AddrFrom4([4]byte{255, 255, 255, 255})}, interfaceBroadcasts()...)
	}
	targets := make([]*net.UDPAddr, 0, len(addrs))
	seen := map[netip.Addr]bool{}
	for _, a := range addrs {
		if seen[a] {
			continue
		}
		seen[a] = true
		targets = append(targets, &net.UDPAddr{IP: a.AsSlice(), Port: c.port()})
	}
	return targets
}

func interfaceBroadcasts() []netip.Addr {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil
	}
	var out []netip.Addr
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagBroadcast == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			ipnet, ok := a.(*net.IPNet)
			if !ok {
				continue
			}
			ip4 := ipnet.IP.To4()
			mask := ipnet.Mask
			if len(mask) == net.IPv6len {
				mask = mask[12:]
			}
			if ip4 == nil || len(mask) != net.IPv4len {
				continue
			}
			if ones, _ := mask.Size(); ones >= 31 {
				continue
			}
			var b [4]byte
			for i := range b {
				b[i] = ip4[i] | ^mask[i]
			}
			out = append(out, netip.AddrFrom4(b))
		}
	}
	return out
}

func (c *Client) port() int {
	if c.Port != 0 {
		return c.Port
	}
	return Port
}

func (c *Client) timeout() time.Duration {
	if c.Timeout > 0 {
		return c.Timeout
	}
	return DefaultTimeout
}

func (c *Client) interval() time.Duration {
	if c.Interval > 0 {
		return c.Interval
	}
	return DefaultInterval
}

func (c *Client) log() *slog.Logger {
	if c.Log != nil {
		return c.Log
	}
	return slog.New(slog.DiscardHandler)
}

// SearchMessage is the SRCH message with its trailing NUL, byte for byte as chiaki-ng sends it
// (chiaki_discovery_packet_fmt and chiaki_discovery_send).
func SearchMessage() []byte {
	return []byte("SRCH * HTTP/1.1\ndevice-discovery-protocol-version:" + ProtocolVersion + "\n\x00")
}

// WakeMessage is the WAKEUP message for a user credential with its trailing NUL, byte for byte as chiaki-ng sends it.
func WakeMessage(credential uint64) []byte {
	return []byte("WAKEUP * HTTP/1.1\n" +
		"client-type:vr\n" +
		"auth-type:R\n" +
		"model:w\n" +
		"app-type:r\n" +
		"user-credential:" + strconv.FormatUint(credential, 10) + "\n" +
		"device-discovery-protocol-version:" + ProtocolVersion + "\n\x00")
}

// UserCredential is the WAKEUP user-credential of a registration key (ps5.Credentials.RegistKey): its bytes, up to
// the first zero, are hex digits (at most 8, as chiaki-ng requires), read as a number. chiaki-ng
// DiscoveryManager::SendWakeup and pyremoteplay format_regist_key compute the same. The error never contains the key.
func UserCredential(registKey string) (uint64, error) {
	key, err := ps5.DecodeRegistKey(registKey)
	if err != nil {
		return 0, err
	}
	digits := key[:]
	if i := bytes.IndexByte(digits, 0); i >= 0 {
		digits = digits[:i]
	}
	if len(digits) == 0 || len(digits) > 8 {
		return 0, errors.New("the registration key holds no wake credential; register the console again")
	}
	v, err := strconv.ParseUint(string(digits), 16, 64)
	if err != nil {
		return 0, errors.New("the registration key holds no wake credential; register the console again")
	}
	return v, nil
}

// ParseAnswer parses a console's answer to a search (chiaki_discovery_srch_response_parse). Addr is left empty: the
// caller knows where the packet came from. It fails on anything that is not an "HTTP/1.1 <code>" answer, such as
// another client's SRCH; a code other than 200 or 620 is ps5.StateUnknown.
func ParseAnswer(packet []byte) (ps5.Host, error) {
	var host ps5.Host
	if i := bytes.IndexByte(packet, 0); i >= 0 {
		packet = packet[:i]
	}
	status, rest, _ := strings.Cut(string(packet), "\n")
	status = strings.TrimSuffix(status, "\r")
	codeText, ok := strings.CutPrefix(status, "HTTP/1.1 ")
	if !ok {
		return host, errors.New("ddp: not a DDP answer")
	}
	codeText, _, _ = strings.Cut(codeText, " ")
	code, err := strconv.Atoi(codeText)
	if err != nil {
		return host, fmt.Errorf("ddp: bad status line %q", status)
	}
	switch code {
	case 200:
		host.State = ps5.StateOn
	case 620:
		host.State = ps5.StateStandby
	default:
		host.State = ps5.StateUnknown // chiaki-ng keeps such a host as CHIAKI_DISCOVERY_HOST_STATE_UNKNOWN
	}
	for line := range strings.SplitSeq(rest, "\n") {
		line = strings.TrimSuffix(line, "\r")
		key, value, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		value = strings.TrimPrefix(value, " ") // chiaki-ng skips one space after the colon
		switch strings.ToLower(key) {
		case "host-id":
			host.HostID = value
		case "host-name":
			host.Name = value
		case "host-type":
			host.Type = value
		case "system-version":
			host.SystemVersion = value
		case "host-request-port":
			host.RequestPort, _ = strconv.Atoi(strings.TrimSpace(value))
		case "running-app-titleid":
			host.RunningAppTitleID = value
		case "running-app-name":
			host.RunningAppName = value
		}
	}
	return host, nil
}
