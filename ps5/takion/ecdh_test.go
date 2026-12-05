// Ported from chiaki-ng test/gkcrypt.c, test_ecdh (AGPL-3.0).

package takion

import (
	"bytes"
	"testing"
)

func TestECDH(t *testing.T) {
	e, err := newECDHFromKey(ecdhLocalPrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	key, sig := e.publicKey(ecdhHandshakeKey)
	if !bytes.Equal(key, ecdhLocalPublicKey) {
		t.Fatalf("public key %x, want %x", key, ecdhLocalPublicKey)
	}
	if !bytes.Equal(sig, ecdhLocalPublicKeySig) {
		t.Fatalf("signature %x, want %x", sig, ecdhLocalPublicKeySig)
	}
	secret, err := e.secret(ecdhRemotePublicKey)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(secret, ecdhSecret) {
		t.Fatalf("secret %x, want %x", secret, ecdhSecret)
	}
	// the console signs its key the same way (pyremoteplay's test_ecdh checks it)
	if !ecdhVerify(ecdhHandshakeKey, ecdhRemotePublicKey, ecdhRemotePublicKeySig) {
		t.Fatal("the console's signature does not verify")
	}
	if ecdhVerify(ecdhHandshakeKey, ecdhRemotePublicKey, ecdhLocalPublicKeySig) {
		t.Fatal("a wrong signature verifies")
	}
}

func TestECDHBadKeys(t *testing.T) {
	if _, err := newECDHFromKey(make([]byte, 31)); err == nil {
		t.Fatal("31-byte private key accepted")
	}
	if _, err := newECDHFromKey(make([]byte, 32)); err == nil {
		t.Fatal("zero private key accepted")
	}
	e, err := newECDH()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.secret([]byte{4, 1, 2, 3}); err == nil {
		t.Fatal("malformed console key accepted")
	}
	// two fresh key pairs agree on the secret
	f, err := newECDH()
	if err != nil {
		t.Fatal(err)
	}
	ek, _ := e.publicKey(ecdhHandshakeKey)
	fk, _ := f.publicKey(ecdhHandshakeKey)
	s1, err := e.secret(fk)
	if err != nil {
		t.Fatal(err)
	}
	s2, err := f.secret(ek)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(s1, s2) || len(s1) != ecdhSecretSize {
		t.Fatalf("secrets differ or have the wrong size: %d bytes", len(s1))
	}
}
