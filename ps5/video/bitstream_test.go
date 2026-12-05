package video

import (
	"bytes"
	"slices"
	"testing"
)

func TestNALUnits(t *testing.T) {
	b := []byte{
		9, 9, // before the first start code
		0, 0, 0, 1, 0x67, 1, 2,
		0, 0, 1, 0x68, 3,
		0, 0, 0, 0, 1, 0x65, 4, 0, 0, 3, 0, 5, // trailing_zero_8bits before the start code; an escaped 00 00 00
	}
	got := nalUnits(b)
	want := [][]byte{{0x67, 1, 2}, {0x68, 3}, {0x65, 4, 0, 0, 3, 0, 5}}
	if !slices.EqualFunc(got, want, bytes.Equal) {
		t.Fatalf("%x, want %x", got, want)
	}
	if len(nalUnits([]byte{1, 2, 3})) != 0 || len(nalUnits(nil)) != 0 {
		t.Fatal("NAL units without a start code")
	}
}

func TestDetectCodec(t *testing.T) {
	h264, _ := fixture(t, "testsrc.264", codecH264)
	hevc, _ := fixture(t, "testsrc.265", codecHEVC)
	if c, ok := detectCodec(h264); !ok || c != codecH264 {
		t.Fatalf("H.264 header: %v %v", c, ok)
	}
	if c, ok := detectCodec(hevc); !ok || c != codecHEVC {
		t.Fatalf("HEVC header: %v %v", c, ok)
	}
	// the video header of a console's STREAMINFO, recorded by pyremoteplay (pyRemoteData1 in ps5/takion's tests)
	recorded := []byte{
		0x00, 0x00, 0x00, 0x01, 0x67, 0x4d, 0x40, 0x28, 0x91, 0x8a, 0x01, 0x40, 0x16, 0xec, 0x05, 0xa8,
		0x08, 0x08, 0x0a, 0x00, 0x00, 0x0f, 0xa4, 0x00, 0x07, 0x53, 0x01, 0x13, 0x43, 0xc7, 0xc5, 0x40,
		0x00, 0x00, 0x00, 0x01, 0x68, 0xee, 0x3c, 0x80,
	}
	if c, ok := detectCodec(recorded); !ok || c != codecH264 {
		t.Fatalf("recorded header: %v %v", c, ok)
	}
	if c, ok := detectCodec([]byte{0, 0, 0, 1, 0x27, 0x4d, 0, 0x32}); !ok || c != codecH264 {
		t.Fatalf("H.264 SPS with nal_ref_idc 1: %v %v", c, ok)
	}
	if _, ok := detectCodec([]byte{0, 0, 0, 1, 0x68, 1}); ok {
		t.Fatal("a PPS alone told the codec")
	}
	if codecH264.ffmpegFormat() != "h264" || codecHEVC.ffmpegFormat() != "hevc" {
		t.Fatal("ffmpeg formats")
	}
}

// bitWriter writes Exp-Golomb codes for slice headers.
type bitWriter struct {
	b []byte
	n int
}

func (w *bitWriter) bit(v uint64) {
	if w.n%8 == 0 {
		w.b = append(w.b, 0)
	}
	if v != 0 {
		w.b[len(w.b)-1] |= 0x80 >> (w.n % 8)
	}
	w.n++
}

func (w *bitWriter) ue(v uint32) {
	x := uint64(v) + 1
	bits := 0
	for y := x; y > 1; y >>= 1 {
		bits++
	}
	for range bits {
		w.bit(0)
	}
	for i := bits; i >= 0; i-- {
		w.bit(x >> i & 1)
	}
}

// escape adds the emulation prevention bytes of a NAL unit.
func escape(rbsp []byte) []byte {
	var out []byte
	zeros := 0
	for _, c := range rbsp {
		if zeros >= 2 && c <= 3 {
			out = append(out, 3)
			zeros = 0
		}
		out = append(out, c)
		if c == 0 {
			zeros++
		} else {
			zeros = 0
		}
	}
	return out
}

// h264Slice is a non-IDR slice NAL unit with a start code and the first two fields of its header.
func h264Slice(firstMB, sliceType uint32) []byte {
	var w bitWriter
	w.ue(firstMB)
	w.ue(sliceType)
	w.bit(1) // something after it
	return append([]byte{0, 0, 0, 1, 0x61}, escape(w.b)...)
}

func TestIsKeyframeH264(t *testing.T) {
	_, idr := fixture(t, "testsrc.264", codecH264)
	frames := framesOf(realPackets(t))
	cases := []struct {
		name  string
		frame []byte
		want  bool
	}{
		{"fixture IDR", idr, true},
		{"recorded IDR", sourceFrame(frames[1]), true},
		{"recorded P-frame", sourceFrame(frames[2]), false},
		{"I slice, not IDR", h264Slice(0, 7), true},
		{"I slices", slices.Concat(h264Slice(0, 2), h264Slice(1800, 2)), true},
		{"SI slice", h264Slice(0, 9), true},
		{"I and P slices", slices.Concat(h264Slice(0, 7), h264Slice(1800, 0)), false},
		{"P slice", h264Slice(0, 5), false},
		{"B slice", h264Slice(0, 6), false},
		// first_mb_in_slice 2^24-1 is 24 zero bits, a one and 24 zero bits: the NAL unit needs emulation prevention
		{"escaped I slice", h264Slice(1<<24-1, 7), true},
		{"escaped P slice", h264Slice(1<<24-1, 5), false},
		{"no slice", []byte{0, 0, 0, 1, 0x67, 1, 0, 0, 1, 0x68, 2}, false},
		{"cut slice header", []byte{0, 0, 0, 1, 0x41, 0}, false},
	}
	for _, c := range cases {
		if got := isKeyframe(codecH264, c.frame); got != c.want {
			t.Errorf("%s: %v, want %v (%x)", c.name, got, c.want, c.frame)
		}
	}
	if !bytes.Contains(h264Slice(1<<24-1, 7), []byte{0, 0, 3}) {
		t.Fatal("the escaped case has no emulation prevention byte")
	}
}

func TestIsKeyframeHEVC(t *testing.T) {
	_, idr := fixture(t, "testsrc.265", codecHEVC)
	nal := func(typ byte) []byte { return []byte{0, 0, 0, 1, typ << 1, 1, 0xaf} }
	cases := []struct {
		name  string
		frame []byte
		want  bool
	}{
		{"fixture IDR_N_LP", idr, true},
		{"TRAIL_R", nal(1), false},
		{"BLA_W_LP", nal(16), true},
		{"IDR_W_RADL", nal(19), true},
		{"CRA", nal(21), true},
		{"reserved IRAP 22", nal(22), false},
		{"parameter sets", slices.Concat(nal(32), nal(33), nal(34)), false},
	}
	for _, c := range cases {
		if got := isKeyframe(codecHEVC, c.frame); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}
