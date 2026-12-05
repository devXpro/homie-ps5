// Ported from chiaki-ng test/fec.c (AGPL-3.0).

package video

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"math/rand/v2"
	"os"
	"strconv"
	"strings"
	"testing"
)

// fecCase is one case of chiaki-ng test/fec_test_cases.inl.
type fecCase struct {
	k, m     int
	erasures []int
	units    [][]byte
}

func loadFECCases(t *testing.T) []fecCase {
	t.Helper()
	f, err := os.Open("testdata/fec_cases.txt")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var cases []fecCase
	sc := bufio.NewScanner(f)
	sc.Buffer(nil, 1<<20)
	for sc.Scan() {
		line := sc.Text()
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 5 {
			t.Fatalf("bad line %q", line)
		}
		var c fecCase
		c.k, _ = strconv.Atoi(fields[0])
		c.m, _ = strconv.Atoi(fields[1])
		for _, e := range strings.Split(fields[2], ",") {
			n, err := strconv.Atoi(e)
			if err != nil {
				t.Fatal(err)
			}
			c.erasures = append(c.erasures, n)
		}
		data, err := base64.StdEncoding.DecodeString(fields[4])
		if err != nil {
			t.Fatal(err)
		}
		size := len(data) / (c.k + c.m)
		if size*(c.k+c.m) != len(data) || size == 0 {
			t.Fatalf("case %d: %d bytes for %d units", len(cases), len(data), c.k+c.m)
		}
		for i := range c.k + c.m {
			c.units = append(c.units, data[i*size:(i+1)*size])
		}
		cases = append(cases, c)
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	return cases
}

// TestFECChiakiCases decodes the recorded frames of chiaki-ng's FEC test: the console made the FEC units, so this is
// the proof that the matrix and the field are the console's.
func TestFECChiakiCases(t *testing.T) {
	cases := loadFECCases(t)
	if len(cases) != 64 {
		t.Fatalf("%d cases, want 64", len(cases))
	}
	for n, c := range cases {
		units := make([][]byte, len(c.units))
		lost := make([]bool, len(c.units))
		for i, u := range c.units {
			units[i] = bytes.Clone(u)
		}
		for _, e := range c.erasures {
			lost[e] = true
			for i := range units[e] {
				units[e][i] = 0x42 // garbage over the erasures, as the C test writes
			}
		}
		if err := fecDecode(units, c.k, c.m, lost); err != nil {
			t.Fatalf("case %d (k %d, m %d, erasures %v): %v", n, c.k, c.m, c.erasures, err)
		}
		for i := range c.k {
			if !bytes.Equal(units[i], c.units[i]) {
				t.Fatalf("case %d (k %d, m %d, erasures %v): unit %d is\n%x\nwant\n%x", n, c.k, c.m, c.erasures, i,
					units[i], c.units[i])
			}
		}
	}
}

// fecEncode makes the FEC units from the source units (chiaki_fec_encode, jerasure_matrix_encode).
func fecEncode(units [][]byte, k, m int) {
	coding := cauchyMatrix(k, m)
	for i := range m {
		dst := units[k+i]
		clear(dst)
		for j := range k {
			gfMulAdd(dst, units[j], coding[i][j])
		}
	}
}

func TestFECRoundTrip(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 2)) //nolint:gosec // G404: seeded, so that a failure can be replayed
	bytesOf := rand.NewChaCha8([32]byte{1})
	for range 300 {
		k := 1 + rng.IntN(40)
		m := 1 + rng.IntN(8)
		size := 1 + rng.IntN(300)
		orig := make([][]byte, k+m)
		for i := range orig {
			orig[i] = make([]byte, size)
			if i < k {
				_, _ = bytesOf.Read(orig[i])
			}
		}
		fecEncode(orig, k, m)
		units := make([][]byte, k+m)
		for i := range units {
			units[i] = bytes.Clone(orig[i])
		}
		lost := make([]bool, k+m)
		for _, i := range rng.Perm(k + m)[:rng.IntN(m+1)] {
			lost[i] = true
			_, _ = bytesOf.Read(units[i]) // garbage where the unit was lost
		}
		if err := fecDecode(units, k, m, lost); err != nil {
			t.Fatalf("k %d m %d lost %v: %v", k, m, lost, err)
		}
		for i := range k {
			if !bytes.Equal(units[i], orig[i]) {
				t.Fatalf("k %d m %d lost %v: unit %d differs", k, m, lost, i)
			}
		}
	}
}

func TestFECTooManyLost(t *testing.T) {
	units := [][]byte{{1}, {2}, {3}, {0}, {0}}
	fecEncode(units, 3, 2)
	if err := fecDecode(units, 3, 2, []bool{true, false, true, false, true}); err == nil {
		t.Fatal("3 of 5 units lost with 2 FEC units, decoded anyway")
	}
	if err := fecDecode(make([][]byte, 257), 200, 57, make([]bool, 257)); err == nil {
		t.Fatal("k+m > 256 accepted")
	}
}

func TestCauchyMatrix(t *testing.T) {
	// worked out by hand: 1/1 = 1, 1/2 = 0x8e (2 * 0x8e = 0x11c, reduced by 0x11d to 1), 1/3 = 0xf4
	if got := cauchyMatrix(1, 1); got[0][0] != 1 {
		t.Fatalf("k 1 m 1: %x", got)
	}
	got := cauchyMatrix(2, 1) // 1/(0^1), 1/(0^2)
	if got[0][0] != 1 || got[0][1] != 0x8e {
		t.Fatalf("k 2 m 1: %x", got)
	}
	got = cauchyMatrix(1, 2) // 1/(0^2), 1/(1^2)
	if got[0][0] != 0x8e || got[1][0] != 0xf4 {
		t.Fatalf("k 1 m 2: %x", got)
	}
	seen := map[byte]bool{}
	for _, a := range gfExp[:255] { // the powers of 2: every non-zero element once
		seen[a] = true
		if gfMul(a, gfInv(int(a))) != 1 {
			t.Fatalf("%#x * 1/%#x != 1", a, a)
		}
	}
	if len(seen) != 255 || seen[0] {
		t.Fatalf("2 generates %d elements", len(seen))
	}
}
