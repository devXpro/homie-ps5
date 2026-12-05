package ddp

import (
	"net"
	"net/netip"
	"slices"
	"testing"
)

func TestDefaultLocalPorts(t *testing.T) {
	want := []int{9303, 9304, 9305, 9306, 9307, 9308, 9309, 9310, 9311, 9312, 9313, 9314, 9315, 9316, 9317, 9318, 9319, 0}
	if !slices.Equal(defaultLocalPorts, want) {
		t.Errorf("defaultLocalPorts = %v, want %v", defaultLocalPorts, want)
	}
}

// listen moves on to the next port when one is taken, like chiaki_discovery_init.
func TestListenFallback(t *testing.T) {
	taken, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer taken.Close()
	takenPort := taken.LocalAddr().(*net.UDPAddr).Port

	c := &Client{LocalAddr: netip.MustParseAddr("127.0.0.1"), LocalPorts: []int{takenPort, 0}}
	conn, err := c.listen()
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if p := conn.LocalAddr().(*net.UDPAddr).Port; p == takenPort || p == 0 {
		t.Errorf("bound port %d with %d taken", p, takenPort)
	}

	c.LocalPorts = []int{takenPort}
	if conn, err := c.listen(); err == nil {
		_ = conn.Close()
		t.Error("listen succeeded on a taken port")
	}
}

func TestLooksLikeHostName(t *testing.T) {
	for name, want := range map[string]bool{
		"localhost":             true,
		"ps5.example":           true,
		"living-room_ps5.local": true,
		"":                      false,
		"192.0.2.300":           false,
		"192.0.2.10:9302":       false,
		"2001:db8::zz":          false,
		"not a host name":       false,
		"ps5.example/":          false,
		"12345":                 false,
	} {
		if got := looksLikeHostName(name); got != want {
			t.Errorf("looksLikeHostName(%q) = %v, want %v", name, got, want)
		}
	}
}

func TestBroadcastTargets(t *testing.T) {
	c := &Client{}
	targets := c.broadcastTargets()
	if len(targets) == 0 || !targets[0].IP.Equal(net.IPv4bcast) || targets[0].Port != Port {
		t.Fatalf("broadcastTargets()[0] = %v, want 255.255.255.255:9302", targets)
	}
	for _, target := range targets {
		if target.IP.To4() == nil || target.Port != Port {
			t.Errorf("target %v is not IPv4 on port %d", target, Port)
		}
	}

	c = &Client{Port: 1234, Broadcast: []netip.Addr{netip.MustParseAddr("192.0.2.255"), netip.MustParseAddr("192.0.2.255")}}
	targets = c.broadcastTargets()
	if len(targets) != 1 || targets[0].String() != "192.0.2.255:1234" {
		t.Errorf("broadcastTargets() = %v, want [192.0.2.255:1234]", targets)
	}
}
