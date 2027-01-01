package phonewire

import "time"

// The files of devtools phone in <state>/phone (proto.PhoneDirName), a
// directory of mode 0700 with files of mode 0600. Only programs of the
// machine read them, and the app never sees one; the server reads
// proto.PushWantedName and no other. Whoever changes one holds LockFile
// exclusively and replaces the file whole; a file that cannot be read is an
// error, never taken as empty.
const (
	LockFile       = "lock"            // flock: devices.json, push.json, wanted.json, merges.json, channels, and both files of keys
	DevicesFile    = "devices.json"    // Devices
	PushFile       = "push.json"       // PushState
	MergesFile     = "merges.json"     // Merges
	SignKeyFile    = "sign.key"        // the machine's ed25519 seed, 32 raw bytes, made at the first pairing and never replaced
	TokenFile      = "apns.json"       // ProviderToken
	KeysFile       = "authorized_keys" // the second file of sshd, where Nix owns the first
	PairSocket     = "pair.sock"       // devtools pair listens here while a pairing runs
	LogFile        = "log"             // one line for each channel and each push, never content; at most MaxPhoneFile, the older half dropped
	ChannelsDir    = "channels"        // one <pid>.json (Channel) for each running devtools phone
	MaxPhoneFile   = 1 << 20           // bytes of any of them that are read
	MaxDevices     = 32
	MaxRevoked     = 1024
	MaxMergesKept  = 32
	DevicesVersion = 1
)

// Devices is devices.json: the devices that may use this machine. A login
// whose device is not in it is refused, whatever authorized_keys says.
type Devices struct {
	Version int      `json:"version"` // DevicesVersion; another one is an error
	Devices []Device `json:"devices"`
	// Revoked keeps the ids of removed devices for good, the oldest out
	// first beyond MaxRevoked; an id that is in neither list is refused
	// too, with ErrUnknownDevice.
	Revoked []Revoked `json:"revoked,omitempty"`
}

// Device is one paired device.
type Device struct {
	ID      string `json:"id"`       // the enrolment id: 32 lower case hex digits of crypto/rand
	Name    string `json:"name"`     // unique among Devices: [a-z0-9-], at most MaxName bytes
	SSHKey  []byte `json:"ssh_key"`  // SSHKeyLen bytes
	PushKey []byte `json:"push_key"` // KeyLen bytes
	Paired  int64  `json:"paired"`   // unix ms
}

// Revoked is a device that was removed.
type Revoked struct {
	ID string `json:"id"`
	At int64  `json:"at"` // unix ms
	// Name is what it was called here. KeyHash is the hex SHA-256 of its ssh
	// key, by which another machine knows it whatever its name there; ""
	// when another pairing of the same phone took the place of this one.
	Name    string `json:"name,omitempty"`
	KeyHash string `json:"key_hash,omitempty"`
	// Machines are the other machines that have not confirmed yet that they
	// removed it too, of those devtools pair remove --machines was to ask.
	Machines []string `json:"machines,omitempty"`
}

// Channel is the file of a running devtools phone. It is written under
// LockFile after the device was found in devices.json under the same lock,
// before anything else is done, and removed at the end. devtools pair
// remove, which holds the lock while it revokes, then ends every process
// whose file names a device that is not paired, after it checked Start, so
// that a pid used again is left alone. The file stays while it cannot be
// told whether its process runs.
type Channel struct {
	Device  string `json:"device"`
	Start   int64  `json:"start"`   // platform.StartTime of the process, as in store.RunFile
	Command string `json:"command"` // Command.String
	Pid     int    `json:"pid"`
	At      int64  `json:"at"` // unix ms
}

// PushState is push.json: what each device asked for with push.set, and
// how the last pushes to it went. proto.PushWanted is made from it.
type PushState struct {
	Devices map[string]PushDevice `json:"devices"` // by enrolment id
}

// PushDevice is the part of one device.
type PushDevice struct {
	Set          PushSet   `json:"set"`
	Last         *Delivery `json:"last,omitempty"`
	LastActivity *Delivery `json:"last_activity,omitempty"`
}

// ProviderToken is the cached JWT for Apple's service, made again once it
// is TokenLife old, or when the key it was made with is another.
type ProviderToken struct {
	KeyID  string `json:"key_id"`
	TeamID string `json:"team_id"`
	Token  string `json:"token"`
	Made   int64  `json:"made"` // unix s, its iat
}

// TokenLife is how long a provider token is used. Apple refuses one older
// than an hour, and one renewed more often than every 20 minutes.
const TokenLife = 45 * time.Minute

// Merges is merges.json: the last MaxMergesKept merges that were done, the
// newest last, so that a repeat of a request whose reply was lost gets it.
type Merges struct {
	Merges []MergeDone `json:"merges"`
}

// MergeDone is one merge: the request, without its message, and its reply.
type MergeDone struct {
	At    int64              `json:"at"` // unix ms
	Path  string             `json:"path"`
	Head  string             `json:"head"`
	Main  string             `json:"main"`
	Style string             `json:"style"`
	Reply WorktreeMergeReply `json:"reply"`
}
