// Package phonewire is the contract between the app on a phone and
// devtools phone on a machine (docs/mobile-protocol.md, which has the same
// in words): the words a login may ask for and the lines a channel begins
// with (ssh.go), the bytes of a pairing (enroll.go), the requests of
// devtools phone call (call.go, worktree.go), the files under
// <state>/phone (files.go), and what a push carries (push.go).
//
// It holds types, bounds and the encodings both sides must make alike,
// byte for byte, and starts nothing, opens nothing and logs nothing. The
// examples and vectors under testdata are written from it by go test
// -update, and the Swift module Wire of ios/DevtoolsKit is tested against
// the same files.
//
// It imports the standard library, internal/proto, internal/ai/conv and
// internal/ai/harness only (import rule 19). The server, which may import
// none of the last two, shares its part of the push with devtools phone
// through internal/proto (proto/phone.go).
package phonewire

// Version is the version of this contract: the number of the ready line
// and of every code and payload that names one. A member may be added
// without a new version; a receiver ignores what it does not know.
const Version = 1
