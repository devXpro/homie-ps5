// Ported from chiaki-ng lib/src/bitstream.c (AGPL-3.0): the NAL header and the start of the H.264 slice header.

package video

import "bytes"

// codec is the video codec of a stream, as its codec header shows it.
type codec int

const (
	codecH264 codec = iota
	codecHEVC
)

// ffmpegFormat is the name of ffmpeg's raw Annex-B demuxer for the codec.
func (c codec) ffmpegFormat() string {
	if c == codecHEVC {
		return "hevc"
	}
	return "h264"
}

func (c codec) String() string {
	if c == codecHEVC {
		return "HEVC"
	}
	return "H.264"
}

// H.264 and HEVC NAL unit types this file looks at.
const (
	h264NALSlice    = 1
	h264NALIDRSlice = 5
	h264NALSPS      = 7

	hevcNALIRAPFirst = 16 // BLA_W_LP
	hevcNALIRAPLast  = 21 // CRA_NUT; 19 and 20 are IDR_W_RADL and IDR_N_LP
	hevcNALVPS       = 32
	hevcNALSPS       = 33
)

var startCode = []byte{0, 0, 1}

// nalUnits splits an Annex-B byte stream into its NAL units, without start codes. Bytes before the first start code
// are skipped; the zero bytes before a start code belong to it.
func nalUnits(b []byte) [][]byte {
	var nals [][]byte
	start := -1
	for i := 0; ; {
		j := bytes.Index(b[i:], startCode)
		if j < 0 {
			break
		}
		j += i
		if start >= 0 {
			end := j
			for end > start && b[end-1] == 0 {
				end--
			}
			nals = append(nals, b[start:end])
		}
		start = j + 3
		i = start
	}
	if start >= 0 && start < len(b) {
		nals = append(nals, b[start:])
	}
	return nals
}

// detectCodec tells H.264 from HEVC by the parameter sets in a codec header: an H.264 SPS has NAL type 7, an HEVC
// VPS or SPS has NAL type 32 or 33. ok is false when there is neither.
func detectCodec(header []byte) (c codec, ok bool) {
	for _, nal := range nalUnits(header) {
		if len(nal) == 0 || nal[0]&0x80 != 0 {
			continue
		}
		if nal[0]&0x1f == h264NALSPS {
			return codecH264, true
		}
		if t := hevcNALType(nal); len(nal) >= 2 && (t == hevcNALVPS || t == hevcNALSPS) {
			return codecHEVC, true
		}
	}
	return codecH264, false
}

func hevcNALType(nal []byte) int { return int(nal[0]>>1) & 0x3f }

// isKeyframe reports whether an access unit can be decoded on its own. H.264: it has an IDR slice, or all its slices
// are I or SI slices (chiaki-ng resumes after an IDR request on an I slice too). HEVC: it has an IRAP picture (BLA,
// IDR or CRA, NAL types 16 to 21).
func isKeyframe(c codec, frame []byte) bool {
	slices, intra := 0, 0
	for _, nal := range nalUnits(frame) {
		if len(nal) == 0 || nal[0]&0x80 != 0 {
			continue
		}
		if c == codecHEVC {
			if t := hevcNALType(nal); t >= hevcNALIRAPFirst && t <= hevcNALIRAPLast {
				return true
			}
			continue
		}
		switch nal[0] & 0x1f {
		case h264NALIDRSlice:
			return true
		case h264NALSlice:
			slices++
			if h264IntraSlice(nal[1:]) {
				intra++
			}
		}
	}
	return slices > 0 && intra == slices
}

// h264IntraSlice reads first_mb_in_slice and slice_type from a slice header (slice_h264) and reports whether the
// slice is an I or SI slice (slice_type 2, 4, 7 or 9).
func h264IntraSlice(rbsp []byte) bool {
	r := bitReader{b: rbsp}
	if _, ok := r.ue(); !ok { // first_mb_in_slice
		return false
	}
	t, ok := r.ue()
	return ok && (t%5 == 2 || t%5 == 4)
}

// bitReader reads the bits of a NAL unit payload, dropping the emulation prevention bytes (the 3 in 00 00 03).
type bitReader struct {
	b     []byte
	pos   int // next byte
	zeros int // zero bytes just read
	cur   byte
	left  int // bits left in cur
}

func (r *bitReader) bit() (uint32, bool) {
	if r.left == 0 {
		if r.pos >= len(r.b) {
			return 0, false
		}
		c := r.b[r.pos]
		r.pos++
		if r.zeros >= 2 && c == 3 {
			r.zeros = 0
			if r.pos >= len(r.b) {
				return 0, false
			}
			c = r.b[r.pos]
			r.pos++
		}
		if c == 0 {
			r.zeros++
		} else {
			r.zeros = 0
		}
		r.cur, r.left = c, 8
	}
	r.left--
	return uint32(r.cur>>r.left) & 1, true
}

// ue reads an unsigned Exp-Golomb code, ue(v).
func (r *bitReader) ue() (uint32, bool) {
	zeros := 0
	for {
		b, ok := r.bit()
		if !ok {
			return 0, false
		}
		if b == 1 {
			break
		}
		if zeros++; zeros > 31 {
			return 0, false
		}
	}
	v := uint32(1)
	for range zeros {
		b, ok := r.bit()
		if !ok {
			return 0, false
		}
		v = v<<1 | b
	}
	return v - 1, true
}
