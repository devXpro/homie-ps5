// Ported from chiaki-ng lib/include/chiaki/seqnum.h (AGPL-3.0).

package takion

// Serial number arithmetic after RFC 1982, as chiaki-ng does it for 16 and 32 bit sequence numbers.

func seqNum16Lt(a, b uint16) bool {
	if a == b {
		return false
	}
	d := int32(b) - int32(a)
	return (a < b && d < 1<<15) || (a > b && -d > 1<<15)
}

func seqNum16Gt(a, b uint16) bool {
	if a == b {
		return false
	}
	d := int32(b) - int32(a)
	return (a < b && d > 1<<15) || (a > b && -d < 1<<15)
}

func seqNum32Lt(a, b uint32) bool {
	if a == b {
		return false
	}
	d := int64(b) - int64(a)
	return (a < b && d < 1<<31) || (a > b && -d > 1<<31)
}

func seqNum32Gt(a, b uint32) bool {
	if a == b {
		return false
	}
	d := int64(b) - int64(a)
	return (a < b && d > 1<<31) || (a > b && -d < 1<<31)
}
