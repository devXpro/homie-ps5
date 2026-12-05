// Ported from chiaki-ng lib/src/fec.c (AGPL-3.0).

package video

import "errors"

// The FEC units of a video frame are a Reed-Solomon erasure code over GF(2^8): k source units and m FEC units, the
// FEC units made with the Cauchy matrix of Jerasure's cauchy_original_coding_matrix(k, m, 8). chiaki-ng gets the
// code from Jerasure 2 and gf-complete (BSD-3-Clause, James S. Plank et al.); this is the part of it chiaki_fec_decode
// uses, written out for Go: the field of gf-complete's default polynomial for w = 8, the matrix, and
// jerasure_matrix_decode's way of solving for the lost source units from the first k units that arrived. The
// decoded bytes do not depend on how the linear system is solved, only on the matrix and the field, and those are
// checked against chiaki-ng's recorded FEC frames (fec_test.go).

// gfPoly is gf-complete's default primitive polynomial for w = 8: x^8 + x^4 + x^3 + x^2 + 1.
const gfPoly = 0x11d

// gfExp holds the powers of 2, twice, so that gfExp[log a + log b] needs no reduction; gfLog is its inverse.
var gfExp, gfLog = gfTables()

func gfTables() (exp [510]byte, log [256]byte) {
	x := 1
	for i := range 255 {
		exp[i] = byte(x)
		exp[i+255] = byte(x)
		log[x] = byte(i)
		x <<= 1
		if x&0x100 != 0 {
			x ^= gfPoly
		}
	}
	return exp, log
}

func gfMul(a, b byte) byte {
	if a == 0 || b == 0 {
		return 0
	}
	return gfExp[int(gfLog[a])+int(gfLog[b])]
}

// gfInv is 1/a for a in 1..255 (galois_single_divide(1, a, 8)).
func gfInv(a int) byte {
	return gfExp[255-int(gfLog[a])]
}

// cauchyMatrix is Jerasure's cauchy_original_coding_matrix(k, m, 8): m rows of k columns, row i column j is
// 1 / (i xor (m + j)). k + m must not exceed 256.
func cauchyMatrix(k, m int) [][]byte {
	rows := make([][]byte, m)
	for i := range rows {
		rows[i] = make([]byte, k)
		for j := range k {
			rows[i][j] = gfInv(i ^ (m + j))
		}
	}
	return rows
}

var errFEC = errors.New("video: FEC cannot restore the frame")

// fecDecode restores the lost source units of a frame in place (chiaki_fec_decode). units are the k source units
// followed by the m FEC units, all of the same size; lost marks the units that did not arrive. It fails when more
// than m units are lost. Lost FEC units stay as they are: nothing reads them.
func fecDecode(units [][]byte, k, m int, lost []bool) error {
	if k < 1 || m < 1 || k+m > 256 || len(units) != k+m || len(lost) != k+m {
		return errFEC
	}
	// the first k units that arrived, in index order, as jerasure_make_decoding_matrix picks them
	ids := make([]int, 0, k)
	for i := 0; i < k+m && len(ids) < k; i++ {
		if !lost[i] {
			ids = append(ids, i)
		}
	}
	if len(ids) < k {
		return errFEC
	}
	if ids[k-1] == k-1 {
		return nil // every source unit arrived
	}

	// the rows of the generator matrix (identity over the Cauchy matrix) for the units that arrived
	coding := cauchyMatrix(k, m)
	rows := make([][]byte, k)
	for r, id := range ids {
		if id < k {
			rows[r] = make([]byte, k)
			rows[r][id] = 1
		} else {
			rows[r] = coding[id-k]
		}
	}
	dec, err := gfInvert(rows)
	if err != nil {
		return err
	}
	for i := range k {
		if !lost[i] {
			continue
		}
		dst := units[i]
		clear(dst)
		for r, id := range ids {
			if c := dec[i][r]; c != 0 {
				gfMulAdd(dst, units[id], c)
			}
		}
	}
	return nil
}

// gfMulAdd adds c * src to dst, byte by byte.
func gfMulAdd(dst, src []byte, c byte) {
	var mul [256]byte
	for x := 1; x < 256; x++ {
		mul[x] = gfMul(c, byte(x))
	}
	for i, s := range src[:len(dst)] {
		dst[i] ^= mul[s]
	}
}

// gfInvert returns the inverse of the square matrix a by Gauss-Jordan elimination (jerasure_invert_matrix); it
// works on copies of the rows.
func gfInvert(a [][]byte) ([][]byte, error) {
	n := len(a)
	m := make([][]byte, n)
	inv := make([][]byte, n)
	for i := range a {
		m[i] = append([]byte(nil), a[i]...)
		inv[i] = make([]byte, n)
		inv[i][i] = 1
	}
	for col := range n {
		p := col
		for p < n && m[p][col] == 0 {
			p++
		}
		if p == n {
			return nil, errFEC // singular: cannot happen with a Cauchy matrix
		}
		m[col], m[p] = m[p], m[col]
		inv[col], inv[p] = inv[p], inv[col]
		if c := m[col][col]; c != 1 {
			ci := gfInv(int(c))
			for j := range n {
				m[col][j] = gfMul(m[col][j], ci)
				inv[col][j] = gfMul(inv[col][j], ci)
			}
		}
		for r := range n {
			f := m[r][col]
			if r == col || f == 0 {
				continue
			}
			for j := range n {
				m[r][j] ^= gfMul(f, m[col][j])
				inv[r][j] ^= gfMul(f, inv[col][j])
			}
		}
	}
	return inv, nil
}
