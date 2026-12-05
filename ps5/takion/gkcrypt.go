// Ported from chiaki-ng lib/src/gkcrypt.c (AGPL-3.0).

package takion

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/sha256"
	"errors"
	"fmt"
	"sync"
)

// GKCrypt constants (chiaki gkcrypt.h).
const (
	gkBlockSize              = 0x10
	gkGMACSize               = 4
	gkGMACKeyRefreshKeyPos   = 45000
	gkGMACKeyRefreshIVOffset = 44910
	ecdhSecretSize           = 32
)

// GKCrypt indexes: the client encrypts and signs what it sends with index 2 and checks what the console sends
// with index 3 (streamconnection.c).
const (
	gkIndexLocal  = 2
	gkIndexRemote = 3
)

// gkCrypt is the stream cipher of one direction of the stream connection (chiaki ChiakiGKCrypt): an AES-128 key
// stream addressed by a byte position ("key_pos") and 4-byte GMAC tags over whole packets. chiaki-ng fills a key
// stream buffer in a thread ahead of time; this port computes the blocks on demand, which gives the same bytes.
type gkCrypt struct {
	index   uint8
	keyBase [gkBlockSize]byte
	iv      [gkBlockSize]byte
	block   cipher.Block // AES-128 with keyBase

	mu              sync.Mutex // guards the GMAC key state below
	keyGMACBase     [gkBlockSize]byte
	keyGMACCurrent  [gkBlockSize]byte
	keyGMACIndexCur uint64
	gcm             cipher.AEAD // GCM with keyGMACCurrent, built on first use
}

// newGKCrypt derives the key and IV of the given index from the handshake key and the ECDH secret
// (chiaki_gkcrypt_init).
func newGKCrypt(index uint8, handshakeKey, ecdhSecret []byte) (*gkCrypt, error) {
	if len(handshakeKey) != HandshakeKeySize {
		return nil, fmt.Errorf("takion: handshake key must be %d bytes", HandshakeKeySize)
	}
	if len(ecdhSecret) != ecdhSecretSize {
		return nil, fmt.Errorf("takion: ECDH secret must be %d bytes", ecdhSecretSize)
	}
	data := make([]byte, 0, 3+HandshakeKeySize+2)
	data = append(data, 1, index, 0)
	data = append(data, handshakeKey...)
	data = append(data, 1, 0)
	mac := hmac.New(sha256.New, ecdhSecret)
	mac.Write(data)
	sum := mac.Sum(nil)

	g := &gkCrypt{index: index}
	copy(g.keyBase[:], sum[:gkBlockSize])
	copy(g.iv[:], sum[gkBlockSize:])
	if err := g.init(); err != nil {
		return nil, err
	}
	g.keyGMACBase = genGMACKey(0, g.keyBase[:], g.iv[:])
	g.keyGMACCurrent = g.keyGMACBase
	g.keyGMACIndexCur = 0
	return g, nil
}

func (g *gkCrypt) init() error {
	block, err := aes.NewCipher(g.keyBase[:])
	if err != nil {
		return fmt.Errorf("takion: gkcrypt AES: %w", err)
	}
	g.block = block
	return nil
}

// counterAdd writes base + v to out, reading the 16 bytes as a little-endian number (chiaki counter_add).
func counterAdd(out *[gkBlockSize]byte, base []byte, v uint64) {
	i := 0
	for {
		r := uint64(base[i]) + v
		out[i] = byte(r & 0xff)
		v = r >> 8
		i++
		if i >= gkBlockSize || v == 0 {
			break
		}
	}
	copy(out[i:], base[i:gkBlockSize])
}

// genGMACKey derives the GMAC key of a refresh index (chiaki_gkcrypt_gen_gmac_key).
func genGMACKey(index uint64, keyBase, iv []byte) [gkBlockSize]byte {
	var data [0x20]byte
	copy(data[:gkBlockSize], keyBase)
	var ctr [gkBlockSize]byte
	counterAdd(&ctr, iv, index*gkGMACKeyRefreshIVOffset)
	copy(data[gkBlockSize:], ctr[:])
	md := sha256.Sum256(data[:])
	var out [gkBlockSize]byte
	for i := range out {
		out[i] = md[i] ^ md[i+gkBlockSize]
	}
	return out
}

// keyStream returns the key stream for the block-aligned key_pos (chiaki_gkcrypt_gen_key_stream): AES-ECB of the
// IV plus the block counter.
func (g *gkCrypt) keyStream(keyPos uint64, size int) []byte {
	buf := make([]byte, size)
	counter := keyPos / gkBlockSize
	var ctr [gkBlockSize]byte
	for off := 0; off < size; off += gkBlockSize {
		counterAdd(&ctr, g.iv[:], counter)
		counter++
		g.block.Encrypt(buf[off:off+gkBlockSize], ctr[:])
	}
	return buf
}

// decrypt XORs buf in place with the key stream at keyPos (chiaki_gkcrypt_decrypt). Encryption is the same
// operation.
func (g *gkCrypt) decrypt(keyPos uint64, buf []byte) {
	pre := keyPos % gkBlockSize
	full := (int(pre) + len(buf) + gkBlockSize - 1) / gkBlockSize * gkBlockSize
	ks := g.keyStream(keyPos-pre, full)
	for i := range buf {
		buf[i] ^= ks[int(pre)+i]
	}
}

func (g *gkCrypt) encrypt(keyPos uint64, buf []byte) { g.decrypt(keyPos, buf) }

// gmac returns the 4-byte tag of buf at keyPos (chiaki_gkcrypt_gmac): AES-128-GCM with a 16-byte IV, buf as the
// additional data, no plaintext, the tag cut to 4 bytes. The GMAC key changes every 45000 bytes of key_pos.
func (g *gkCrypt) gmac(keyPos uint64, buf []byte) ([gkGMACSize]byte, error) {
	var iv [gkBlockSize]byte
	counterAdd(&iv, g.iv[:], keyPos/0x10)

	var keyIndex uint64
	if keyPos > 0 {
		keyIndex = (keyPos - 1) / gkGMACKeyRefreshKeyPos
	}

	g.mu.Lock()
	var aead cipher.AEAD
	var err error
	switch {
	case keyIndex > g.keyGMACIndexCur:
		g.keyGMACCurrent = genGMACKey(keyIndex, g.keyGMACBase[:], g.iv[:])
		g.keyGMACIndexCur = keyIndex
		g.gcm = nil
		fallthrough
	case keyIndex == g.keyGMACIndexCur:
		if g.gcm == nil {
			g.gcm, err = newGMAC(g.keyGMACCurrent[:])
		}
		aead = g.gcm
	default: // an older key, for a late packet
		var tmp [gkBlockSize]byte
		if keyIndex != 0 {
			tmp = genGMACKey(keyIndex, g.keyGMACBase[:], g.iv[:])
		} else {
			tmp = g.keyGMACBase
		}
		aead, err = newGMAC(tmp[:])
	}
	g.mu.Unlock()

	var out [gkGMACSize]byte
	if err != nil {
		return out, err
	}
	tag := aead.Seal(nil, iv[:], nil, buf)
	copy(out[:], tag)
	return out, nil
}

func newGMAC(key []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("takion: GMAC AES: %w", err)
	}
	aead, err := cipher.NewGCMWithNonceSize(block, gkBlockSize)
	if err != nil {
		return nil, fmt.Errorf("takion: GMAC GCM: %w", err)
	}
	return aead, nil
}

// keyState turns the 32-bit key_pos of received packets into the full 64-bit position (chiaki ChiakiKeyState).
type keyState struct{ prev uint64 }

// requestPos returns the 64-bit position for low. commit remembers it, which should only happen once the packet
// is authentic.
func (s *keyState) requestPos(low uint32, commit bool) uint64 {
	prevLow := uint32(s.prev & 0xffffffff)
	high := uint32(s.prev >> 32)
	if seqNum32Gt(low, prevLow) && low < prevLow {
		high++
	} else if seqNum32Lt(low, prevLow) && low > prevLow && high != 0 {
		high--
	}
	res := uint64(high)<<32 | uint64(low)
	if commit {
		s.prev = res
	}
	return res
}

func (s *keyState) commit(pos uint64) { s.prev = pos }

var errMACMismatch = errors.New("takion: packet MAC mismatch")
