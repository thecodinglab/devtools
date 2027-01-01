package phonewire

import (
	"bytes"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"math/big"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"devtools/internal/testkit/golden"
)

// The vectors of testdata/vectors, which the app's tests read too. Every
// key is fixed and none is used anywhere. ECDSA and HPKE are random by
// nature, so what they made is written once, under -update, and a test
// checks that it still verifies and opens.

func sha256Hex(b []byte) string { h := sha256.Sum256(b); return hex.EncodeToString(h[:]) }

// seq is n bytes that count up from first.
func seq(n int, first byte) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = first + byte(i)
	}
	return b
}

// enrollVector is enroll.json; every member but the codes, the name and
// the words is hex.
type enrollVector struct {
	PairingID       string    `json:"pairing_id"`
	Expires         int64     `json:"expires"` // unix s
	HostKey         string    `json:"host_key"`
	ThrowawaySeed   string    `json:"throwaway_seed"`
	ThrowawayPublic string    `json:"throwaway_public"`
	SSHPrivate      string    `json:"ssh_private"` // the scalar, 32 bytes
	SSHPublic       string    `json:"ssh_public"`
	PushPrivate     string    `json:"push_private"`
	PushPublic      string    `json:"push_public"`
	SignPublic      string    `json:"sign_public"`
	Challenge       string    `json:"challenge"`
	Name            string    `json:"name"`
	Device          string    `json:"device"`
	User            string    `json:"user"`
	Port            int       `json:"port"`
	Machine         string    `json:"machine"`
	Addresses       []string  `json:"addresses"`
	PairingCode     string    `json:"pairing_code"`
	KeysCode        string    `json:"keys_code"`
	MachineCode     string    `json:"machine_code"`
	Transcript      string    `json:"transcript"`
	Hash            string    `json:"hash"`
	Words           [3]string `json:"words"`
	ProofInput      string    `json:"proof_input"`
	Signature       string    `json:"signature"` // recorded
}

func exPairing() PairingCode {
	c := PairingCode{
		Expires: time.Unix(exAt/1000, 0).UTC(), Port: 22, User: "me", Machine: "atlas",
		Addresses: []string{"atlas.example", "100.64.0.7", "fd7a::7"},
	}
	copy(c.Pairing[:], seq(16, 0x10))
	copy(c.HostKey[:], ed25519.NewKeyFromSeed(seq(32, 0x20)).Public().(ed25519.PublicKey))
	copy(c.Throwaway[:], seq(32, 0x40))
	return c
}

func exSSHKey() *ecdsa.PrivateKey {
	k, err := ecdsa.ParseRawPrivateKey(elliptic.P256(), seq(32, 0x60))
	if err != nil {
		panic(err)
	}
	return k
}

func exPushKey() *ecdh.PrivateKey {
	k, err := ecdh.X25519().NewPrivateKey(seq(32, 0x80))
	if err != nil {
		panic(err)
	}
	return k
}

func exSignKey() ed25519.PrivateKey { return ed25519.NewKeyFromSeed(seq(32, 0xa0)) }

func exTranscript() Transcript {
	p := exPairing()
	t := Transcript{Pairing: p.Pairing, HostKey: p.HostKey, Name: "iPhone"}
	copy(t.Throwaway[:], ed25519.NewKeyFromSeed(p.Throwaway[:]).Public().(ed25519.PublicKey))
	pub, err := exSSHKey().PublicKey.Bytes()
	if err != nil {
		panic(err)
	}
	copy(t.SSHKey[:], pub)
	copy(t.PushKey[:], exPushKey().PublicKey().Bytes())
	copy(t.SignKey[:], exSignKey().Public().(ed25519.PublicKey))
	copy(t.Challenge[:], seq(32, 0xc0))
	return t
}

// newEnrollVector is enroll.json without what is random.
func newEnrollVector() enrollVector {
	p, tr := exPairing(), exTranscript()
	h := tr.Hash()
	keys := KeysCode{SSHKey: tr.SSHKey, PushKey: tr.PushKey, Name: tr.Name}
	m := MachineCode{HostKey: p.HostKey, SignKey: tr.SignKey, Port: p.Port, User: p.User, Machine: p.Machine, Addresses: p.Addresses}
	id, _ := hex.DecodeString(exDevice)
	copy(m.Device[:], id)
	return enrollVector{
		PairingID: hexOf(p.Pairing[:]), Expires: p.Expires.Unix(), HostKey: hexOf(p.HostKey[:]),
		ThrowawaySeed: hexOf(p.Throwaway[:]), ThrowawayPublic: hexOf(tr.Throwaway[:]),
		SSHPrivate: hexOf(seq(32, 0x60)), SSHPublic: hexOf(tr.SSHKey[:]),
		PushPrivate: hexOf(exPushKey().Bytes()), PushPublic: hexOf(tr.PushKey[:]), SignPublic: hexOf(tr.SignKey[:]),
		Challenge: hexOf(tr.Challenge[:]), Name: tr.Name, Device: exDevice,
		User: p.User, Port: int(p.Port), Machine: p.Machine, Addresses: p.Addresses,
		PairingCode: p.String(), KeysCode: keys.String(), MachineCode: m.String(),
		Transcript: hexOf(tr.Bytes()), Hash: hexOf(h[:]), Words: tr.Words(), ProofInput: hexOf(tr.ProofInput()),
	}
}

func readVector(t *testing.T, name string, v any) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "vectors", name))
	if err != nil {
		t.Fatalf("%v (go test -update writes it)", err)
	}
	if err := json.Unmarshal(b, v); err != nil {
		t.Fatal(err)
	}
}

func writeVector(t *testing.T, name string, v any) {
	t.Helper()
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	check(t, filepath.Join("testdata", "vectors", name), append(b, '\n'))
}

func unhex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestTheEnrolmentVector(t *testing.T) {
	want := newEnrollVector()
	digest := sha256.Sum256(exTranscript().ProofInput())
	if golden.Updating() {
		r, s, err := ecdsa.Sign(rand.Reader, exSSHKey(), digest[:])
		if err != nil {
			t.Fatal(err)
		}
		raw := make([]byte, 64)
		r.FillBytes(raw[:32])
		s.FillBytes(raw[32:])
		v := want
		v.Signature = hexOf(raw)
		writeVector(t, "enroll.json", v)
	}
	var got enrollVector
	readVector(t, "enroll.json", &got)
	sig := unhex(t, got.Signature)
	got.Signature = ""
	if !reflect.DeepEqual(got, want) {
		t.Errorf("enroll.json is\n%+v\nwant\n%+v", got, want)
	}
	if len(sig) != 64 || !ecdsa.Verify(&exSSHKey().PublicKey, digest[:], new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:])) {
		t.Error("the recorded signature does not verify")
	}
	if k, err := ParseKeysCode(want.KeysCode); err != nil || k.String() != want.KeysCode || k.Name != "iPhone" {
		t.Errorf("%+v, %v", k, err)
	}
	if m, err := ParseMachineCode(want.MachineCode); err != nil || m.String() != want.MachineCode || hexOf(m.Device[:]) != exDevice {
		t.Errorf("%+v, %v", m, err)
	}
}

func TestEveryPartOfTheTranscriptChangesItsHash(t *testing.T) {
	base := exTranscript().Hash()
	for name, change := range map[string]func(*Transcript){
		"pairing":   func(t *Transcript) { t.Pairing[0]++ },
		"host key":  func(t *Transcript) { t.HostKey[0]++ },
		"throwaway": func(t *Transcript) { t.Throwaway[0]++ },
		"ssh key":   func(t *Transcript) { t.SSHKey[64]++ },
		"push key":  func(t *Transcript) { t.PushKey[0]++ },
		"sign key":  func(t *Transcript) { t.SignKey[0]++ },
		"challenge": func(t *Transcript) { t.Challenge[0]++ },
		"name":      func(t *Transcript) { t.Name += "x" },
	} {
		tr := exTranscript()
		change(&tr)
		if tr.Hash() == base {
			t.Errorf("%s is not in the hash", name)
		}
	}
}

// pushVector is push.json. Cases that must not be shown name why: "sealed"
// (it cannot be opened) or "signature".
type pushVector struct {
	MachineSeed   string     `json:"machine_seed"`
	MachinePublic string     `json:"machine_public"`
	DevicePrivate string     `json:"device_private"`
	DevicePublic  string     `json:"device_public"`
	Device        string     `json:"device"`
	Cases         []pushCase `json:"cases"`
}

type pushCase struct {
	Name      string          `json:"name"`
	Payload   string          `json:"payload"`    // the JSON, as it was signed
	SignInput string          `json:"sign_input"` // hex
	Signature string          `json:"signature"`  // hex, deterministic
	Body      json.RawMessage `json:"body"`       // the whole APNsBody, recorded
	Fails     string          `json:"fails,omitempty"`
}

func TestThePushVector(t *testing.T) {
	key, other := exSignKey(), ed25519.NewKeyFromSeed(seq(32, 0x01))
	device := exPushKey()
	type plan struct {
		name, fails, event string
		signer             ed25519.PrivateKey
		payload            Payload
	}
	q := exPayload(KindQuestion)
	plans := []plan{
		{name: "question", signer: key, payload: q, event: q.Event},
		{name: "done", signer: key, payload: exPayload(KindDone), event: q.Event},
		{name: "test", signer: key, payload: exPayload(KindTest), event: exPayload(KindTest).Event},
		{name: "signed by another machine", signer: other, payload: q, event: q.Event, fails: "signature"},
		{name: "another event outside", signer: key, payload: q, event: exPayload(KindTest).Event, fails: "sealed"},
	}
	if golden.Updating() {
		v := pushVector{
			MachineSeed: hexOf(key.Seed()), MachinePublic: hexOf(key.Public().(ed25519.PublicKey)),
			DevicePrivate: hexOf(device.Bytes()), DevicePublic: hexOf(device.PublicKey().Bytes()), Device: exDevice,
		}
		for _, p := range plans {
			b := p.payload.Encode()
			enc, sealed, err := Seal(p.signer, device.PublicKey(), p.payload.Event, b)
			if err != nil {
				t.Fatal(err)
			}
			body, err := json.Marshal(NewAPNsBody(p.event, enc, sealed))
			if err != nil {
				t.Fatal(err)
			}
			v.Cases = append(v.Cases, pushCase{
				Name: p.name, Payload: string(b), SignInput: hexOf(SignInput(b)),
				Signature: hexOf(ed25519.Sign(p.signer, SignInput(b))), Body: body, Fails: p.fails,
			})
		}
		writeVector(t, "push.json", v)
	}
	var v pushVector
	readVector(t, "push.json", &v)
	if len(v.Cases) != len(plans) || v.MachinePublic != hexOf(key.Public().(ed25519.PublicKey)) || v.DevicePublic != hexOf(device.PublicKey().Bytes()) {
		t.Fatalf("push.json is not of these keys: go test -update")
	}
	for i, c := range v.Cases {
		p := plans[i]
		if want := p.payload.Encode(); c.Name != p.name || c.Payload != string(want) || c.Signature != hexOf(ed25519.Sign(p.signer, SignInput(want))) || c.SignInput != hexOf(SignInput(want)) {
			t.Errorf("%s: recorded for another payload: go test -update", c.Name)
		}
		var body APNsBody
		if err := json.Unmarshal(c.Body, &body); err != nil {
			t.Fatal(err)
		}
		got, err := Open(key.Public().(ed25519.PublicKey), device, body.Event, body.Enc, body.Sealed)
		want := map[string]error{"": nil, "sealed": ErrSealed, "signature": ErrSignature}[c.Fails]
		if err != want || err == nil && !bytes.Equal(got, []byte(c.Payload)) {
			t.Errorf("%s: %v, want %v; payload %s", c.Name, err, want, got)
		}
	}
}
