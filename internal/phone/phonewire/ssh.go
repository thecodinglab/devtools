package phonewire

import (
	"errors"
	"fmt"
	"strings"
)

// A login of a phone may run one program, the forced command of its key
// line, and that reads what the app asked for from SSH_ORIGINAL_COMMAND.
// The app opens one ssh session channel per command and asks for no
// terminal; the words are never given to a shell.
//
//	bridge            the server protocol (remote.Bridge)
//	relay <id>        the ai.* protocol of the host of a conversation
//	call <method>     one request and its reply (call.go)
//	enroll            a pairing, with the throwaway key only (enroll.go)
const (
	WordBridge = "bridge"
	WordRelay  = "relay"
	WordCall   = "call"
	WordEnroll = "enroll"
)

// EnvCommand names the variable in which sshd hands over what the login
// asked for.
const EnvCommand = "SSH_ORIGINAL_COMMAND"

// MaxCommand bounds what of EnvCommand is looked at, in bytes; a longer one
// is refused.
const MaxCommand = 256

// Command is what a login asked for: one of the Words, and its argument.
type Command struct {
	Word string
	Arg  string // the conversation of a relay, the method of a call; else ""
}

// ErrCommand is the error of a command that is none of the four.
var ErrCommand = errors.New("not a command of devtools phone: bridge, relay <id> or call <method>")

// ParseCommand reads EnvCommand. The words are separated by one space each
// and hold lower case letters, digits, '.' and '-' only; anything else is
// ErrCommand. It does not check that the id is one of a conversation
// (store.Valid) or that the method exists.
func ParseCommand(s string) (Command, error) {
	if s == "" || len(s) > MaxCommand {
		return Command{}, ErrCommand
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !('a' <= c && c <= 'z' || '0' <= c && c <= '9' || c == '.' || c == '-' || c == ' ') {
			return Command{}, ErrCommand
		}
	}
	w := strings.Split(s, " ")
	switch {
	case len(w) == 1 && (w[0] == WordBridge || w[0] == WordEnroll):
		return Command{Word: w[0]}, nil
	case len(w) == 2 && (w[0] == WordRelay || w[0] == WordCall) && w[1] != "":
		return Command{Word: w[0], Arg: w[1]}, nil
	}
	return Command{}, ErrCommand
}

// String is the command as the app sends it.
func (c Command) String() string {
	if c.Arg == "" {
		return c.Word
	}
	return c.Word + " " + c.Arg
}

// The first line of a channel, ended by one line feed. ReadyLine says that
// the channel is open and that what follows are framed messages
// (proto.ReadMsg); an error line that it is not, and the program ends with
// status 1:
//
//	devtools-phone-ready 1
//	devtools-phone-error <code> <text>
//
// The text is one line without control characters, at most MaxErrorText
// bytes. The app skips what comes before, the output of a shell profile:
// at most MaxBanner bytes. A bridge channel goes on, after the ready line,
// with the line of devtools bridge itself, unchanged.
const (
	ReadyPrefix  = "devtools-phone-ready "
	ErrorPrefix  = "devtools-phone-error "
	MaxErrorText = 512
	MaxBanner    = 64 << 10
)

// ReadyLine is the ready line of this version, without its line feed.
var ReadyLine = fmt.Sprintf("%s%d", ReadyPrefix, Version)

// ErrorLine is the error line of code and text, without its line feed. The
// text's control characters become spaces.
func ErrorLine(code, text string) string {
	text = strings.Map(func(r rune) rune {
		if r < 0x20 || r >= 0x7f && r <= 0x9f {
			return ' '
		}
		return r
	}, strings.ToValidUTF8(text, "\uFFFD"))
	for len(text) > MaxErrorText {
		text = text[:len(text)-1]
	}
	return ErrorPrefix + code + " " + strings.ToValidUTF8(text, "")
}

// The codes of an error line. The app takes one it does not know as
// ErrInternal.
const (
	ErrUsage         = "usage"          // the login asked for something else than the words
	ErrRevoked       = "revoked"        // the device was removed: the app says so and forgets the machine's data
	ErrUnknownDevice = "unknown-device" // the device is not in devices.json
	ErrNoHost        = "no-host"        // relay: no host runs the conversation; read it with items
	ErrNoEndpoint    = "no-endpoint"    // relay: a host runs it and cannot be reached, or stops just now
	ErrInvalid       = "invalid"        // relay: not the id of a conversation
	ErrExpired       = "expired"        // enroll: the pairing is over, by time, by a no or by another try
	ErrBusy          = "busy"           // the device has MaxChannels channels open
	ErrInternal      = "internal"
)

// MaxChannels bounds the channels of one device that run at once on a
// machine: twice what the app opens (eight), so that those of a connection
// that died unseen do not lock the next one out.
const MaxChannels = 16

// RelaySilenceSeconds is how long a relay goes on without a byte from the
// app. The ai.* protocol has no ping, so the app sends ai.turn every
// RelayKeepaliveSeconds.
const (
	RelaySilenceSeconds   = 60
	RelayKeepaliveSeconds = 20
)
