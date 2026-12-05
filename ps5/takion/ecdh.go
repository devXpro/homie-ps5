// Ported from chiaki-ng lib/src/ecdh.c (AGPL-3.0).

package takion

import (
	"crypto/hmac"
	"crypto/sha256"
	"errors"
	"fmt"

	"github.com/decred/dcrd/dcrec/secp256k1/v4"
)

// ecdh is the client's secp256k1 key pair of one stream connection (chiaki ChiakiECDH).
type ecdh struct {
	priv *secp256k1.PrivateKey
}

// newECDH generates a fresh key pair (chiaki_ecdh_init).
func newECDH() (*ecdh, error) {
	priv, err := secp256k1.GeneratePrivateKey()
	if err != nil {
		return nil, fmt.Errorf("takion: generate ECDH key: %w", err)
	}
	return &ecdh{priv: priv}, nil
}

// newECDHFromKey uses a known private key (chiaki_ecdh_set_local_key; tests).
func newECDHFromKey(priv []byte) (*ecdh, error) {
	if len(priv) != 32 {
		return nil, errors.New("takion: ECDH private key must be 32 bytes")
	}
	k := secp256k1.PrivKeyFromBytes(priv)
	if k.Key.IsZero() {
		return nil, errors.New("takion: ECDH private key is zero")
	}
	return &ecdh{priv: k}, nil
}

// publicKey returns the uncompressed public key (65 bytes, 0x04 || X || Y) and its signature, HMAC-SHA256 of
// the key with the handshake key (chiaki_ecdh_get_local_pub_key).
func (e *ecdh) publicKey(handshakeKey []byte) (key, sig []byte) {
	key = e.priv.PubKey().SerializeUncompressed()
	return key, ecdhSign(handshakeKey, key)
}

func ecdhSign(handshakeKey, key []byte) []byte {
	mac := hmac.New(sha256.New, handshakeKey)
	mac.Write(key)
	return mac.Sum(nil)
}

// ecdhVerify reports whether sig is the console's HMAC-SHA256 of its key with the handshake key. chiaki-ng never
// checks it; pyremoteplay does.
func ecdhVerify(handshakeKey, key, sig []byte) bool {
	return hmac.Equal(ecdhSign(handshakeKey, key), sig)
}

// secret returns the 32-byte shared secret with the console's public key: the X coordinate of the shared point,
// what OpenSSL's ECDH_compute_key gives without a KDF (chiaki_ecdh_derive_secret).
func (e *ecdh) secret(remoteKey []byte) ([]byte, error) {
	pub, err := secp256k1.ParsePubKey(remoteKey)
	if err != nil {
		return nil, fmt.Errorf("takion: console ECDH key: %w", err)
	}
	return secp256k1.GenerateSharedSecret(e.priv, pub), nil
}
