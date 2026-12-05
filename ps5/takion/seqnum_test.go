// Ported from chiaki-ng test/seqnum.c and test/keystate.c (AGPL-3.0).

package takion

import "testing"

func TestSeqNum16(t *testing.T) {
	a := uint16(0)
	for {
		b := a + 1
		if !seqNum16Gt(b, a) || seqNum16Gt(a, b) || !seqNum16Lt(a, b) || seqNum16Lt(b, a) {
			t.Fatalf("a=%#x b=%#x", a, b)
		}
		a = b
		if a == 0 {
			break
		}
	}
	for a = 0; ; {
		b := a + 0xfff
		if !seqNum16Gt(b, a) || seqNum16Gt(a, b) || !seqNum16Lt(a, b) || seqNum16Lt(b, a) {
			t.Fatalf("a=%#x b=%#x", a, b)
		}
		a++
		if a == 0 {
			break
		}
	}
	if !seqNum16Gt(1, 0xfff5) || seqNum16Gt(0xfff5, 1) {
		t.Fatal("wrap around 0xfff5")
	}
}

func TestSeqNum32(t *testing.T) {
	if !seqNum32Gt(1, 0) || seqNum32Gt(0, 1) || seqNum32Lt(1, 0) || !seqNum32Lt(0, 1) {
		t.Fatal("1 and 0")
	}
	if !seqNum32Gt(1, 0xfffffff5) || seqNum32Gt(0xfffffff5, 1) {
		t.Fatal("wrap around 0xfffffff5")
	}
}

func TestKeyState(t *testing.T) {
	steps := []struct {
		low  uint32
		want uint64
	}{
		{0, 0},
		{0x1337, 0x1337},
		{0xffff0000, 0xffff0000},
		{0x1337, 0x100001337},
		{0xffff1337, 0xffff1337},
		{0x50000000, 0x150000000},
		{0xb0000000, 0x1b0000000},
		{0x00000000, 0x200000000},
	}
	var ks keyState
	for _, s := range steps {
		if got := ks.requestPos(s.low, true); got != s.want {
			t.Fatalf("requestPos(%#x) = %#x, want %#x", s.low, got, s.want)
		}
	}
}

func TestKeyStateNoCommit(t *testing.T) {
	steps := []struct {
		low  uint32
		want uint64
	}{
		{0, 0},
		{0x1337, 0x1337},
		{0xffff0000, 0xffff0000},
		{0x1337, 0x1337},
		{0xffff1337, 0xffff1337},
		{0x50000000, 0x50000000},
		{0xb0000000, 0xb0000000},
		{0x00000000, 0},
	}
	var ks keyState
	for _, s := range steps {
		if got := ks.requestPos(s.low, false); got != s.want {
			t.Fatalf("requestPos(%#x) = %#x, want %#x", s.low, got, s.want)
		}
	}
}
