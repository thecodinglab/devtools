package phonewire

import (
	"bytes"
	"crypto/sha256"
	_ "embed"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"strings"
	"time"
)

// A pairing (docs/mobile-protocol.md, section 4). The code on the terminal
// carries what the app needs to log in once with a throwaway key and to
// know the machine; over that login the two exchange their public keys,
// the machine sends a challenge, the app signs it, and both show three
// words that depend on all of it.

// PairingSeconds is how long a pairing code can be used.
const PairingSeconds = 5 * 60

// The prefixes of the three codes. A code is its prefix and the base64url
// of its bytes, without padding, on one line; the last four bytes are the
// start of the SHA-256 of those before them, so that a code cut short by a
// paste is told from another. The app removes blanks and line breaks before
// it reads one.
const (
	PairingPrefix = "devtools-pair-1."    // machine to app: the QR code of devtools pair
	KeysPrefix    = "devtools-keys-1."    // app to machine, by hand: devtools pair --key
	MachinePrefix = "devtools-machine-1." // machine to app, after --key
)

// The bounds of a code.
const (
	MaxAddresses = 8   // of a machine
	MaxAddress   = 255 // bytes: a host name, an IPv4 or an IPv6 address without brackets
	MaxUser      = 64  // bytes
	MaxName      = 64  // bytes: of a machine or a device, as shown
	MaxCode      = 4 << 10
)

// The lengths of the keys, in bytes: raw Ed25519 and X25519 keys and
// seeds, and an uncompressed P-256 point (X9.63, first byte 4).
const (
	KeyLen      = 32
	SSHKeyLen   = 65
	PairingLen  = 16
	DeviceLen   = 16
	challengeLn = 32
)

// ErrCode is the error of a code that cannot be read.
var ErrCode = errors.New("not a whole code of devtools pair")

// PairingCode is what the QR code of devtools pair says. Its bytes, every
// integer big-endian, a string as one byte of its length and its UTF-8:
//
//	1   version, 1
//	16  Pairing
//	4   Expires, unix seconds
//	32  HostKey
//	32  Throwaway
//	2   Port
//	    User, Machine
//	1   the number of addresses, 1 to MaxAddresses, and each as a string
//	4   checksum
type PairingCode struct {
	Pairing   [PairingLen]byte
	Expires   time.Time
	HostKey   [KeyLen]byte // the machine's raw ed25519 host key, which the app pins
	Throwaway [KeyLen]byte // the seed of the throwaway ed25519 key
	Port      uint16
	User      string
	Machine   string   // the machine's name, for display
	Addresses []string // in the order to try them
}

// String is the code as text.
func (c PairingCode) String() string {
	var b codeWriter
	b.bytes([]byte{Version})
	b.bytes(c.Pairing[:])
	b.u32(uint32(c.Expires.Unix()))
	b.bytes(c.HostKey[:])
	b.bytes(c.Throwaway[:])
	b.u16(c.Port)
	b.str(c.User)
	b.str(c.Machine)
	b.strs(c.Addresses)
	return b.code(PairingPrefix)
}

// ParsePairingCode reads a pairing code. It does not look at the clock.
func ParsePairingCode(s string) (PairingCode, error) {
	r, err := readCode(s, PairingPrefix)
	if err != nil {
		return PairingCode{}, err
	}
	var c PairingCode
	r.bytes(c.Pairing[:])
	c.Expires = time.Unix(int64(r.u32()), 0).UTC()
	r.bytes(c.HostKey[:])
	r.bytes(c.Throwaway[:])
	c.Port = r.u16()
	c.User, c.Machine, c.Addresses = r.str(MaxUser), r.str(MaxName), r.strs()
	return c, r.end()
}

// KeysCode is what the app shows for devtools pair --key, where Nix owns
// authorized_keys: 1 byte version, 65 SSHKey, 32 PushKey, Name, checksum.
type KeysCode struct {
	SSHKey  [SSHKeyLen]byte
	PushKey [KeyLen]byte
	Name    string // the device's name for itself
}

// String is the code as text.
func (c KeysCode) String() string {
	var b codeWriter
	b.bytes([]byte{Version})
	b.bytes(c.SSHKey[:])
	b.bytes(c.PushKey[:])
	b.str(c.Name)
	return b.code(KeysPrefix)
}

// ParseKeysCode reads the code of an app's keys. That the point is on the
// curve is the caller's to check.
func ParseKeysCode(s string) (KeysCode, error) {
	r, err := readCode(s, KeysPrefix)
	if err != nil {
		return KeysCode{}, err
	}
	var c KeysCode
	r.bytes(c.SSHKey[:])
	r.bytes(c.PushKey[:])
	c.Name = r.str(MaxName)
	if c.SSHKey[0] != 4 {
		return KeysCode{}, ErrCode
	}
	return c, r.end()
}

// MachineCode is what devtools pair --key answers with: 1 byte version, 16
// Device, 32 HostKey, 32 SignKey, 2 Port, User, Machine, the addresses,
// checksum. It holds nothing secret.
type MachineCode struct {
	Device    [DeviceLen]byte // the enrolment id
	HostKey   [KeyLen]byte
	SignKey   [KeyLen]byte // the machine's raw ed25519 key that signs its pushes
	Port      uint16
	User      string
	Machine   string
	Addresses []string
}

// String is the code as text.
func (c MachineCode) String() string {
	var b codeWriter
	b.bytes([]byte{Version})
	b.bytes(c.Device[:])
	b.bytes(c.HostKey[:])
	b.bytes(c.SignKey[:])
	b.u16(c.Port)
	b.str(c.User)
	b.str(c.Machine)
	b.strs(c.Addresses)
	return b.code(MachinePrefix)
}

// ParseMachineCode reads the code of a machine.
func ParseMachineCode(s string) (MachineCode, error) {
	r, err := readCode(s, MachinePrefix)
	if err != nil {
		return MachineCode{}, err
	}
	var c MachineCode
	r.bytes(c.Device[:])
	r.bytes(c.HostKey[:])
	r.bytes(c.SignKey[:])
	c.Port = r.u16()
	c.User, c.Machine, c.Addresses = r.str(MaxUser), r.str(MaxName), r.strs()
	return c, r.end()
}

// The messages of an enrolment, framed as every message, after the ready
// line of the enroll channel:
//
//	app      enroll.keys   (id 1)
//	machine  ok            EnrollChallenge
//	app      enroll.proof  (id 2)
//	machine  ok            both sides show the words now
//	machine  enroll.done   no id, once the user has confirmed on the machine
//
// Whatever goes wrong is an err of the request, or, once the words are
// shown, enroll.refused without an id; either ends the channel, and with it
// the pairing: the user starts again with a new code. Codes: ErrExpired;
// ErrInvalid (a key or a signature that is none); CodeRefused (a no on the
// machine); ErrInternal.
const (
	TypeEnrollKeys    = "enroll.keys"
	TypeEnrollProof   = "enroll.proof"
	TypeEnrollDone    = "enroll.done"
	TypeEnrollRefused = "enroll.refused"
)

// CodeRefused: the user said no on the machine.
const CodeRefused = "refused"

// EnrollKeys is enroll.keys: the public halves of the app's keys. A []byte
// is base64 in JSON, everywhere in this package.
type EnrollKeys struct {
	SSHKey  []byte `json:"ssh_key"`  // SSHKeyLen bytes, X9.63
	PushKey []byte `json:"push_key"` // KeyLen bytes, X25519
	Name    string `json:"name"`     // the device's name for itself: "iPhone"
	App     string `json:"app"`      // the app's version, for the log
}

// EnrollChallenge is the ok of enroll.keys.
type EnrollChallenge struct {
	Challenge []byte `json:"challenge"` // 32 bytes of crypto/rand, new for this enrolment
	SignKey   []byte `json:"sign_key"`  // the machine's ed25519 key that signs its pushes
}

// EnrollProof is enroll.proof: the signature of Transcript.ProofInput with
// the app's ssh key, ECDSA P-256 with SHA-256, as r and s of 32 bytes each.
type EnrollProof struct {
	Signature []byte `json:"signature"`
}

// EnrollDone is enroll.done: the device is in devices.json and its key line
// is written. An app that never got it finds out by logging in with its own
// key: info names the device.
type EnrollDone struct {
	Device string `json:"device"` // the enrolment id, 32 lower case hex digits
	Name   string `json:"name"`   // the name devtools pair gave the device: "iphone"
}

// EnrollRefused is enroll.refused.
type EnrollRefused struct {
	Code string `json:"code"`
	Text string `json:"text"`
}

func (EnrollKeys) Type() string    { return TypeEnrollKeys }
func (EnrollProof) Type() string   { return TypeEnrollProof }
func (EnrollDone) Type() string    { return TypeEnrollDone }
func (EnrollRefused) Type() string { return TypeEnrollRefused }

// Transcript is all an enrolment depends on. Both sides build it from what
// they themselves sent, received and read from the code.
type Transcript struct {
	Pairing   [PairingLen]byte
	HostKey   [KeyLen]byte // the app: the key sshd showed, which it checked against the code
	Throwaway [KeyLen]byte // the public half of the throwaway key
	SSHKey    [SSHKeyLen]byte
	PushKey   [KeyLen]byte
	SignKey   [KeyLen]byte
	Challenge [challengeLn]byte
	Name      string // EnrollKeys.Name
}

const (
	transcriptLabel = "devtools-enroll-1"
	proofLabel      = "devtools-enroll-proof-1"
)

// Bytes is the transcript as it is hashed: the label "devtools-enroll-1",
// Pairing, HostKey, Throwaway, SSHKey, PushKey, SignKey, Challenge and
// Name, each as its length in four bytes, big-endian, and its bytes.
func (t Transcript) Bytes() []byte {
	var b bytes.Buffer
	for _, p := range [][]byte{[]byte(transcriptLabel), t.Pairing[:], t.HostKey[:], t.Throwaway[:], t.SSHKey[:], t.PushKey[:], t.SignKey[:], t.Challenge[:], []byte(t.Name)} {
		binary.Write(&b, binary.BigEndian, uint32(len(p)))
		b.Write(p)
	}
	return b.Bytes()
}

// Hash is the SHA-256 of Bytes.
func (t Transcript) Hash() [32]byte { return sha256.Sum256(t.Bytes()) }

// ProofInput is what the app signs: "devtools-enroll-proof-1", a line feed
// and Hash. ECDSA hashes it with SHA-256 once more.
func (t Transcript) ProofInput() []byte {
	h := t.Hash()
	return append([]byte(proofLabel+"\n"), h[:]...)
}

// Words are the three words both screens show: the first 33 bits of Hash,
// eleven for each word, the most significant first, as an index into
// WordList.
func (t Transcript) Words() [3]string {
	h := t.Hash()
	n := binary.BigEndian.Uint64(h[:8]) >> (64 - 33)
	list := WordList()
	return [3]string{list[n>>22], list[n>>11&2047], list[n&2047]}
}

// wordsText is the English word list of BIP-39, unchanged: 2,048 words of
// three to eight letters, no two of which begin with the same four
// (THIRD_PARTY_NOTICES.md).
//
//go:embed words.txt
var wordsText string

// WordList returns the 2,048 words, in order.
func WordList() []string { return strings.Fields(wordsText) }

// codeWriter builds the bytes of a code.
type codeWriter struct{ b bytes.Buffer }

func (w *codeWriter) bytes(p []byte) { w.b.Write(p) }
func (w *codeWriter) u16(n uint16)   { binary.Write(&w.b, binary.BigEndian, n) }
func (w *codeWriter) u32(n uint32)   { binary.Write(&w.b, binary.BigEndian, n) }

// str writes a string of at most 255 bytes; every bound of a code is below
// that, and a longer one is a programming error.
func (w *codeWriter) str(s string) {
	if len(s) > 255 {
		panic(fmt.Sprintf("phonewire: a string of %d bytes in a code", len(s)))
	}
	w.b.WriteByte(byte(len(s)))
	w.b.WriteString(s)
}

func (w *codeWriter) strs(ss []string) {
	w.b.WriteByte(byte(len(ss)))
	for _, s := range ss {
		w.str(s)
	}
}

func (w *codeWriter) code(prefix string) string {
	sum := sha256.Sum256(w.b.Bytes())
	return prefix + base64.RawURLEncoding.EncodeToString(append(w.b.Bytes(), sum[:4]...))
}

// codeReader reads the bytes of a code; the first thing that does not fit
// makes end return ErrCode.
type codeReader struct {
	b   []byte
	bad bool
}

func readCode(s, prefix string) (*codeReader, error) {
	s = strings.Join(strings.Fields(s), "")
	enc, ok := strings.CutPrefix(s, prefix)
	if !ok || len(s) > MaxCode {
		return nil, ErrCode
	}
	b, err := base64.RawURLEncoding.Strict().DecodeString(enc)
	if err != nil || len(b) < 5 {
		return nil, ErrCode
	}
	body := b[:len(b)-4]
	if sum := sha256.Sum256(body); !bytes.Equal(sum[:4], b[len(b)-4:]) || body[0] != Version {
		return nil, ErrCode
	}
	return &codeReader{b: body[1:]}, nil
}

func (r *codeReader) bytes(p []byte) {
	if len(r.b) < len(p) {
		r.bad, r.b = true, nil
		return
	}
	copy(p, r.b)
	r.b = r.b[len(p):]
}

func (r *codeReader) u16() uint16 {
	var b [2]byte
	r.bytes(b[:])
	return binary.BigEndian.Uint16(b[:])
}

func (r *codeReader) u32() uint32 {
	var b [4]byte
	r.bytes(b[:])
	return binary.BigEndian.Uint32(b[:])
}

// str reads a string of 1 to max bytes without control characters.
func (r *codeReader) str(max int) string {
	var n [1]byte
	r.bytes(n[:])
	b := make([]byte, n[0])
	r.bytes(b)
	s := string(b)
	if len(s) == 0 || len(s) > max || strings.ToValidUTF8(s, "") != s || strings.ContainsFunc(s, func(c rune) bool { return c < 0x20 || c >= 0x7f && c <= 0x9f }) {
		r.bad = true
		return ""
	}
	return s
}

func (r *codeReader) strs() []string {
	var n [1]byte
	r.bytes(n[:])
	if n[0] == 0 || n[0] > MaxAddresses {
		r.bad = true
		return nil
	}
	out := make([]string, 0, n[0])
	for range n[0] {
		out = append(out, r.str(MaxAddress))
	}
	return out
}

func (r *codeReader) end() error {
	if r.bad || len(r.b) != 0 {
		return ErrCode
	}
	return nil
}
