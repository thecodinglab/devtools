package phone

import (
	"context"
	"io"

	"devtools/internal/phone/phonewire"
	"devtools/internal/proto"
)

// Caller is what a method of devtools phone call is given. Device is the
// device that logged in, found in devices.json when the channel began. In
// is what follows the request on the channel (the bytes of image.put) and
// Out takes what follows the ok (those of image.get); a method that has no
// file leaves both alone.
type Caller struct {
	Device phonewire.Device
	In     io.Reader
	Out    io.Writer
}

// Handler answers one method: m is the request. It returns the ok, a value
// that encodes as a JSON object, and, for image.get, what to write after
// it; or an error, which is told as a CallError or else as
// proto.CodeInternal. ctx ends after the method's Seconds
// (phonewire.Methods), never because the app went away.
type Handler func(ctx context.Context, c Caller, m proto.Msg) (ok any, after func(io.Writer) error, err error)

// CallError is an error with the code it is answered with.
type CallError struct {
	Code string // a code of proto or phonewire
	Text string // one sentence for the user
}

func (e *CallError) Error() string { return e.Text }

// Sender posts one push to Apple's service. The one of the program runs
// curl through internal/platform with the token, the headers and the body
// on its standard input; tests give another. Status is Apple's HTTP
// status, 0 with err when none came; reason is the "reason" of its answer,
// "" for a 200.
//
// A status of 410, or 400 with BadDeviceToken, is the end of the token: it
// is forgotten until the next push.set. 429 and 5xx, and no status, are
// tried again, three times within two minutes in all.
type Sender func(ctx context.Context, p Push) (status int, reason string, err error)

// Push is one request to Apple's service (phonewire/push.go).
type Push struct {
	Target   phonewire.PushTarget // its Token is that of the device or the activity
	Activity bool                 // apns-push-type liveactivity, else alert
	Priority int                  // PriorityNow, PriorityLater
	ID       string               // apns-id
	Expires  int64                // unix s
	Body     []byte               // at most MaxAPNsBody
}

// Agents tells which agents work, or wait for an answer, in one of the
// directories dirs or below, for worktree.plan and worktree.merge: those of
// the server's state (panes and outside hosts) and the hosts of the run
// files, each once. An error means that it cannot be known, which blocks a
// merge too (phonewire.BlockUnknown); a machine without a server is asked
// for its run files alone and is no error.
type Agents func(ctx context.Context, dirs []string) ([]phonewire.Blocker, error)
