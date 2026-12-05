package video

import (
	"bufio"
	"encoding/base64"
	"encoding/binary"
	"io/fs"
	"math"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/devXpro/homie-ps5/ps5/takion"
)

// The keyframe fixtures were made once with ffmpeg's test pattern, without the encoder's SEI:
//
//	ffmpeg -f lavfi -i testsrc=size=640x360:rate=30 -frames:v 1 -c:v libx264 -preset veryslow -crf 24 \
//	  -pix_fmt yuv420p -bsf:v filter_units=remove_types=6 -f h264 testsrc.264
//	ffmpeg -f lavfi -i testsrc=size=640x360:rate=30 -frames:v 1 -c:v libx265 -x265-params log-level=error \
//	  -preset veryslow -crf 24 -pix_fmt yuv420p -bsf:v filter_units=remove_types=39 -f hevc testsrc.265
//
// testsrc.264 is SPS, PPS and one IDR slice; testsrc.265 is VPS, SPS, PPS and one IDR_N_LP slice.

// fixture returns a keyframe fixture split as the console sends it: the codec header (STREAMINFO) and the frame.
func fixture(t *testing.T, name string, c codec) (header, frame []byte) {
	t.Helper()
	b, err := fs.ReadFile(os.DirFS("testdata"), name)
	if err != nil {
		t.Fatal(err)
	}
	return splitHeader(t, b, c)
}

// splitHeader cuts an Annex-B stream at the start code of its first slice.
func splitHeader(t *testing.T, b []byte, c codec) (header, frame []byte) {
	t.Helper()
	for i := 0; i+3 < len(b); i++ {
		if b[i] != 0 || b[i+1] != 0 || b[i+2] != 1 {
			continue
		}
		start := i
		if start > 0 && b[start-1] == 0 {
			start--
		}
		h := b[i+3]
		vcl := h&0x1f >= 1 && h&0x1f <= 5
		if c == codecHEVC {
			vcl = hevcNALType(b[i+3:]) < 32
		}
		if vcl {
			return b[:start], b[start:]
		}
	}
	t.Fatal("no slice in the stream")
	return nil, nil
}

// framePackets splits a frame into the packets of one video frame as the console sends them: source units of at
// most unitSize bytes, each with the big-endian size of its cut-off padding in front, then m FEC units of unitSize
// bytes made from the padded source units.
func framePackets(frame []byte, index, firstPacket uint16, unitSize, m int) []takion.AVPacket {
	chunk := unitSize - 2
	k := (len(frame) + chunk - 1) / chunk
	units := make([][]byte, k+m)
	sizes := make([]int, k+m)
	for i := range units {
		units[i] = make([]byte, unitSize)
		sizes[i] = unitSize
	}
	for i := range k {
		part := frame[i*chunk : min((i+1)*chunk, len(frame))]
		sizes[i] = 2 + len(part)
		binary.BigEndian.PutUint16(units[i], u16(unitSize-sizes[i]))
		copy(units[i][2:], part)
	}
	fecEncode(units, k, m)
	pkts := make([]takion.AVPacket, k+m)
	for i := range pkts {
		pkts[i] = takion.AVPacket{
			Video:       true,
			PacketIndex: firstPacket + u16(i),
			FrameIndex:  index,
			UnitIndex:   u16(i),
			UnitsTotal:  u16(k + m),
			UnitsFEC:    u16(m),
			Data:        units[i][:sizes[i]],
		}
	}
	return pkts
}

// u16 converts a test value that must fit 16 bits.
func u16(n int) uint16 {
	if n < 0 || n > math.MaxUint16 {
		panic("value beyond 16 bits")
	}
	return uint16(n)
}

// realPackets returns the video packets of chiaki-ng's recorded stream (testdata/real_units.txt).
func realPackets(t *testing.T) []takion.AVPacket {
	t.Helper()
	f, err := os.Open("testdata/real_units.txt")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var pkts []takion.AVPacket
	sc := bufio.NewScanner(f)
	sc.Buffer(nil, 1<<20)
	for sc.Scan() {
		line := sc.Text()
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 6 {
			t.Fatalf("bad line %q", line)
		}
		var n [5]uint16
		for i := range n {
			v, err := strconv.ParseUint(fields[i], 10, 16)
			if err != nil {
				t.Fatal(err)
			}
			n[i] = uint16(v)
		}
		data, err := base64.StdEncoding.DecodeString(fields[5])
		if err != nil {
			t.Fatal(err)
		}
		pkts = append(pkts, takion.AVPacket{
			Video: true, PacketIndex: n[0], FrameIndex: n[1], UnitIndex: n[2], UnitsTotal: n[3], UnitsFEC: n[4],
			Data: data,
		})
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	return pkts
}

// framesOf groups packets by frame index, in order.
func framesOf(pkts []takion.AVPacket) map[uint16][]takion.AVPacket {
	m := map[uint16][]takion.AVPacket{}
	for _, p := range pkts {
		m[p.FrameIndex] = append(m[p.FrameIndex], p)
	}
	return m
}

// sourceFrame is what a whole frame comes out as: the source units without their padding size.
func sourceFrame(pkts []takion.AVPacket) []byte {
	var b []byte
	for _, p := range pkts {
		if int(p.UnitIndex) < int(p.UnitsTotal-p.UnitsFEC) {
			b = append(b, p.Data[2:]...)
		}
	}
	return b
}
