// Ported from chiaki-ng lib/src/rpcrypt.c (AGPL-3.0).

// Package rpcrypt is the Remote Play key derivation and AES cipher that protect registration, session init and the
// ctrl channel (chiaki-ng ChiakiRPCrypt, pyremoteplay SessionCipher).
//
// Every key, nonce and IV is [KeySize] (16) bytes. A [Cipher] holds two of them: bright, the AES-128 key, and
// ambassador, the seed of the IVs. The IV for a counter value is the first 16 bytes of
// HMAC-SHA256(key of the target, ambassador || counter as 8 big-endian bytes), and a message is AES-128-CFB-128
// under bright with that IV. Each call starts a fresh stream, so the counter is the whole state; the caller keeps it.
//
// The exported API:
//
//   - [NewAuthCipher](target, nonce, morning) is the session cipher (chiaki_rpcrypt_init_auth). nonce is the
//     base64-decoded RP-Nonce of the console's session answer, morning the RP-Key from registration
//     (ps5.Credentials.RPKey). chiaki-ng encrypts RP-Auth (the 16-byte regist key, see ps5.DecodeRegistKey), RP-Did,
//     RP-OSType, RP-StartBitrate and RP-StreamingType of the ctrl request with local counters 0, 1, 2, 3, 4; the ctrl
//     channel then goes on with that local counter for what it sends and a remote counter, from 0, for what it
//     receives. The launch spec is the counter-0 key stream (Encrypt(0, zeros)) XORed with the JSON.
//   - [NewRegistCipher](target, ambassador, key0Off, pin) is the registration cipher (chiaki_rpcrypt_init_regist):
//     the client's random ambassador and the PIN shown by the console. The request and the answer both use counter 0.
//   - [Aeropause](target, key1Off, ambassador) is the 16 bytes a registration request carries so that the console
//     can recover the ambassador (chiaki_rpcrypt_aeropause).
//   - [BrightAmbassador](target, nonce, morning) is the derivation behind NewAuthCipher
//     (chiaki_rpcrypt_bright_ambassador).
//   - [Cipher.IV], [Cipher.Encrypt] and [Cipher.Decrypt] are chiaki_rpcrypt_generate_iv, chiaki_rpcrypt_encrypt and
//     chiaki_rpcrypt_decrypt. A Cipher is safe for concurrent use.
//
// [Target] selects the tables and constants. [PS5] covers every PS5 and PS5 Pro (chiaki-ng CHIAKI_TARGET_PS5_1,
// RP-Version 1.0). homie-ps5 talks to a PS5 only; [PS4] and [PS4Pre10] are here because the reference test vectors
// for the code the PS5 shares with them are PS4 ones.
//
// Not ported: the PSN (internet) variants chiaki_rpcrypt_init_regist_psn, chiaki_rpcrypt_aeropause_psn and
// chiaki_rpcrypt_ambassador_from_aeropause.
package rpcrypt

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
)

// KeySize is the size of every Remote Play key, nonce, ambassador and IV.
const KeySize = 16

// Target selects the key tables and constants of a console generation.
type Target int

// Targets.
const (
	// PS4Pre10 is a PS4 on system software older than 8.0 (chiaki-ng CHIAKI_TARGET_PS4_8 and CHIAKI_TARGET_PS4_9).
	PS4Pre10 Target = iota + 1
	// PS4 is a PS4 on system software 8.0 or newer (CHIAKI_TARGET_PS4_10).
	PS4
	// PS5 is a PS5 or PS5 Pro (CHIAKI_TARGET_PS5_1).
	PS5
)

// String names the target.
func (t Target) String() string {
	switch t {
	case PS4Pre10:
		return "PS4 before 8.0"
	case PS4:
		return "PS4"
	case PS5:
		return "PS5"
	default:
		return fmt.Sprintf("Target(%d)", int(t))
	}
}

// keyTableStride is the distance between two bytes of one key in the 512-byte key 0 and key 1 tables; the offset
// (0..0x1f) picks the column.
const keyTableStride = 0x20

// sessionKeyStride is the distance between two keys in the bright/ambassador tables (keys_a, keys_b).
const sessionKeyStride = 0x70

// BrightAmbassador derives the session AES key (bright) and IV seed (ambassador) from the console's nonce and the
// registration key, morning (chiaki_rpcrypt_bright_ambassador). Both inputs are KeySize bytes.
func BrightAmbassador(t Target, nonceSlice, morningSlice []byte) (bright, ambassador [KeySize]byte, err error) {
	if err := checkLen("nonce", nonceSlice); err != nil {
		return bright, ambassador, err
	}
	if err := checkLen("morning", morningSlice); err != nil {
		return bright, ambassador, err
	}
	nonce, morning := [KeySize]byte(nonceSlice), [KeySize]byte(morningSlice)
	switch t {
	case PS4Pre10:
		// bright_ambassador_ps4_pre10
		for i := byte(0); i < KeySize; i++ {
			v := nonce[i]
			v -= i
			v -= 0x27
			v ^= echoA[i]
			ambassador[i] = v
		}
		for i := byte(0); i < KeySize; i++ {
			v := morning[i]
			v -= i
			v += 0x34
			v ^= echoB[i]
			v ^= nonce[i]
			bright[i] = v
		}
	case PS4, PS5:
		keysA, keysB := keysAPS4[:], keysBPS4[:]
		if t == PS5 {
			keysA, keysB = keysAPS5[:], keysBPS5[:]
		}
		key := keysA[int(nonce[0]>>3)*sessionKeyStride:]
		for i := byte(0); i < KeySize; i++ {
			v := nonce[i]
			if t == PS5 {
				v -= 0x2d
				v -= i
			} else {
				v += 0x36
				v += i
			}
			v ^= key[i]
			ambassador[i] = v
		}
		key = keysB[int(nonce[7]>>3)*sessionKeyStride:]
		for i := byte(0); i < KeySize; i++ {
			var v byte
			if t == PS5 {
				v = morning[i]
				v += 0x18
				v += i
				v ^= nonce[i]
				v ^= key[i]
			} else {
				v = key[i] ^ morning[i]
				v += 0x21
				v += i
				v ^= nonce[i]
			}
			bright[i] = v
		}
	default:
		return bright, ambassador, errTarget(t)
	}
	return bright, ambassador, nil
}

// Aeropause derives the 16 bytes a registration request carries from the client's random ambassador
// (chiaki_rpcrypt_aeropause). key1Off (0..0x1f) is the column of the key 1 table; a registration request uses 8.
// For PS4Pre10 it is chiaki_rpcrypt_aeropause_ps4_pre10 and key1Off is ignored.
func Aeropause(t Target, key1Off int, ambassador []byte) ([KeySize]byte, error) {
	var out [KeySize]byte
	if err := checkLen("ambassador", ambassador); err != nil {
		return out, err
	}
	switch t {
	case PS4Pre10:
		for i := byte(0); i < KeySize; i++ {
			v := ambassador[i]
			v -= i
			v -= 0x29
			v ^= echoB[i]
			out[i] = v
		}
	case PS4, PS5:
		if err := checkOffset("key 1", key1Off); err != nil {
			return out, err
		}
		keys1, wurzelbert := keys1PS4[:], byte(0x29)
		if t == PS5 {
			keys1, wurzelbert = keys1PS5[:], 0xd3 // -0x2d
		}
		for i := byte(0); i < KeySize; i++ {
			k := keys1[int(i)*keyTableStride+key1Off]
			out[i] = (ambassador[i] ^ k) + wurzelbert + i
		}
	default:
		return out, errTarget(t)
	}
	return out, nil
}

// Cipher is a bright (AES key) and ambassador (IV seed) pair, chiaki-ng's ChiakiRPCrypt.
type Cipher struct {
	target     Target
	bright     [KeySize]byte
	ambassador [KeySize]byte
	block      cipher.Block
}

// NewAuthCipher returns the session cipher for the console's nonce and the registration key, morning
// (chiaki_rpcrypt_init_auth).
func NewAuthCipher(t Target, nonce, morning []byte) (*Cipher, error) {
	bright, ambassador, err := BrightAmbassador(t, nonce, morning)
	if err != nil {
		return nil, err
	}
	return newCipher(t, bright, ambassador)
}

// NewRegistCipher returns the registration cipher for the client's random ambassador and the console's PIN
// (chiaki_rpcrypt_init_regist; chiaki_rpcrypt_init_regist_ps4_pre10 for PS4Pre10, where key0Off is ignored).
// key0Off (0..0x1f) is the column of the key 0 table; a registration request uses 1.
func NewRegistCipher(t Target, ambassador []byte, key0Off int, pin uint32) (*Cipher, error) {
	if err := checkLen("ambassador", ambassador); err != nil {
		return nil, err
	}
	var pinBytes [4]byte
	binary.BigEndian.PutUint32(pinBytes[:], pin)
	var bright [KeySize]byte
	switch t {
	case PS4Pre10:
		bright = registAESKeyPS4Pre10
		for i, b := range pinBytes {
			bright[i] ^= b
		}
	case PS4, PS5:
		if err := checkOffset("key 0", key0Off); err != nil {
			return nil, err
		}
		keys0 := keys0PS4[:]
		if t == PS5 {
			keys0 = keys0PS5[:]
		}
		for i := range KeySize {
			bright[i] = keys0[i*keyTableStride+key0Off]
		}
		for i, b := range pinBytes {
			bright[0xc+i] ^= b
		}
	default:
		return nil, errTarget(t)
	}
	return newCipher(t, bright, [KeySize]byte(ambassador))
}

func newCipher(t Target, bright, ambassador [KeySize]byte) (*Cipher, error) {
	block, err := aes.NewCipher(bright[:])
	if err != nil {
		return nil, fmt.Errorf("rpcrypt: %w", err)
	}
	return &Cipher{target: t, bright: bright, ambassador: ambassador, block: block}, nil
}

// IV returns the IV for a counter value: the first 16 bytes of HMAC-SHA256 over the ambassador and the counter as
// 8 big-endian bytes (chiaki_rpcrypt_generate_iv).
func (c *Cipher) IV(counter uint64) [KeySize]byte {
	var msg [KeySize + 8]byte
	copy(msg[:], c.ambassador[:])
	binary.BigEndian.PutUint64(msg[KeySize:], counter)
	mac := hmac.New(sha256.New, c.hmacKey())
	mac.Write(msg[:])
	var iv [KeySize]byte
	copy(iv[:], mac.Sum(nil))
	return iv
}

func (c *Cipher) hmacKey() []byte {
	switch c.target {
	case PS5:
		return hmacKeyPS5[:]
	case PS4Pre10:
		return hmacKeyPS4Pre10[:]
	default:
		return hmacKeyPS4[:]
	}
}

// Encrypt returns plaintext encrypted with the IV of counter (chiaki_rpcrypt_encrypt). Any length works.
func (c *Cipher) Encrypt(counter uint64, plaintext []byte) []byte {
	return cfb128(c.block, c.IV(counter), plaintext, false)
}

// Decrypt returns ciphertext decrypted with the IV of counter (chiaki_rpcrypt_decrypt). Any length works.
func (c *Cipher) Decrypt(counter uint64, ciphertext []byte) []byte {
	return cfb128(c.block, c.IV(counter), ciphertext, true)
}

// cfb128 is AES CFB mode with a 128-bit segment (OpenSSL EVP_aes_128_cfb128, mbedtls_aes_crypt_cfb128) into a new
// slice. The standard library's CFB is deprecated, so it is written out here; NIST SP 800-38A F.3.13 and the
// chiaki-ng vectors test it.
func cfb128(block cipher.Block, iv [KeySize]byte, in []byte, decrypt bool) []byte {
	out := make([]byte, len(in))
	shift := iv
	var stream [KeySize]byte
	for off := 0; off < len(in); off += KeySize {
		block.Encrypt(stream[:], shift[:])
		end := min(off+KeySize, len(in))
		for j := off; j < end; j++ {
			out[j] = in[j] ^ stream[j-off]
		}
		// The next segment is fed back from the ciphertext: the input when decrypting, the output when encrypting.
		if decrypt {
			copy(shift[:], in[off:end])
		} else {
			copy(shift[:], out[off:end])
		}
	}
	return out
}

func checkLen(name string, b []byte) error {
	if len(b) != KeySize {
		return fmt.Errorf("rpcrypt: %s is %d bytes, want %d", name, len(b), KeySize)
	}
	return nil
}

func checkOffset(name string, off int) error {
	if off < 0 || off >= keyTableStride {
		return fmt.Errorf("rpcrypt: %s offset %d is outside 0..%d", name, off, keyTableStride-1)
	}
	return nil
}

func errTarget(t Target) error {
	return fmt.Errorf("rpcrypt: unknown target %v", t)
}
