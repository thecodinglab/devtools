package phone

import (
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"testing"
)

// appKeys are the keys an app makes.
type appKeys struct {
	key  *ecdsa.PrivateKey
	push *ecdh.PrivateKey
}

func newAppKeys(t *testing.T) *appKeys {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	p, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return &appKeys{k, p}
}

func (k *appKeys) ssh() []byte {
	b, err := k.key.PublicKey.Bytes()
	if err != nil {
		panic(err)
	}
	return b
}

// sign is the proof of an enrolment.
func (k *appKeys) sign(input []byte) []byte {
	h := sha256.Sum256(input)
	r, s, err := ecdsa.Sign(rand.Reader, k.key, h[:])
	if err != nil {
		panic(err)
	}
	sig := make([]byte, 64)
	r.FillBytes(sig[:32])
	s.FillBytes(sig[32:])
	return sig
}
