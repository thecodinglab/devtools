package phonewire

import (
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/hpke"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"unicode/utf8"
)

// What Apple's service is sent (docs/mobile-protocol.md, section 9). A
// notification carries a sentence that is the same for every event, an id
// that says nothing, and the encrypted Payload. An update of a live
// activity carries a ContentState in clear.

// APNsBody is the JSON body of a notification, at most MaxAPNsBody bytes.
type APNsBody struct {
	APS     APNsAlert `json:"aps"`
	Version int       `json:"v"` // Version
	Event   string    `json:"e"` // Payload.Event: 32 lower case hex digits
	Enc     []byte    `json:"k"` // HPKE's encapsulated key, 32 bytes
	Sealed  []byte    `json:"c"` // HPKE's ciphertext
}

// APNsAlert is the member Apple reads.
type APNsAlert struct {
	Alert          AlertText `json:"alert"`
	MutableContent int       `json:"mutable-content"` // 1: the extension is run
	Sound          string    `json:"sound"`           // "default"
	Category       string    `json:"category"`        // CategoryEvent
}

// AlertText is what is shown when the extension cannot read the payload.
type AlertText struct {
	Title string `json:"title"`
	Body  string `json:"body"`
}

// The clear parts of every notification, whatever it tells.
const (
	AlertTitle    = "devtools"
	AlertBody     = "An agent needs you"
	CategoryEvent = "event" // the extension sets another one with buttons
	MaxAPNsBody   = 4096    // Apple's bound
)

// NewAPNsBody is the body for a sealed payload.
func NewAPNsBody(event string, enc, sealed []byte) APNsBody {
	return APNsBody{
		APS:     APNsAlert{Alert: AlertText{Title: AlertTitle, Body: AlertBody}, MutableContent: 1, Sound: "default", Category: CategoryEvent},
		Version: Version, Event: event, Enc: enc, Sealed: sealed,
	}
}

// Payload is what a notification says, the plain text of Sealed.
//
// The extension shows it only when the signature is that of a machine it is
// paired with, Device its own enrolment id there, Event the "e" outside and
// not among the last MaxSeen it showed, and At at most MaxPushAge old and
// not more than MaxPushAhead in the future. Otherwise it shows the generic
// sentence, its own and not the one that came, and keeps nothing.
type Payload struct {
	Version  int    `json:"v"`
	Device   string `json:"device"` // the enrolment id the push is for
	Event    string `json:"event"`  // EventID
	At       int64  `json:"at"`     // unix ms of when it was sent
	Kind     string `json:"kind"`   // a Kind constant
	Machine  string `json:"machine"`
	Project  string `json:"project,omitempty"`
	Worktree string `json:"worktree,omitempty"`
	Title    string `json:"title,omitempty"`
	// Conversation is "" for a Claude or Codex without devtools ai, which
	// the app finds by Pane.
	Conversation string `json:"conversation,omitempty"`
	Pane         string `json:"pane,omitempty"`
	// Waits is how many agents of the machine wait for the user, for the
	// badge.
	Waits    int              `json:"waits"`
	Question *PayloadQuestion `json:"question,omitempty"` // KindQuestion, when the host told it
	Final    string           `json:"final,omitempty"`    // KindDone: the start of the final message
	Error    string           `json:"error,omitempty"`    // KindFailed
	Cut      bool             `json:"cut,omitempty"`      // some text was cut to fit
}

// PayloadQuestion is the open request. Buttons are possible when it has
// Options, no Multi and no More: an answer is then that of the question ID
// with the label of the option, sent with Token.
type PayloadQuestion struct {
	Request string `json:"request"`
	Token   string `json:"token,omitempty"`
	// ID is the id of the question, "" for an approval or an elicitation,
	// whose Options are its decisions.
	ID      string   `json:"id,omitempty"`
	Text    string   `json:"text"`
	Options []string `json:"options,omitempty"` // labels, whole; none when one would have to be cut
	// Details says what each of Options means, one short line for each, ""
	// for one that says nothing; none when none does, or when there is no
	// room for them.
	Details []string `json:"details,omitempty"`
	Multi   bool     `json:"multi,omitempty"`
	More    bool     `json:"more,omitempty"` // there are further questions, options or fields
}

// The kinds of a Payload.
const (
	KindQuestion = "question"
	KindFailed   = "failed"
	KindDone     = "done"
	KindTest     = "test"
)

// The rules of the extension.
const (
	MaxSeen      = 512
	MaxPushAge   = 60 * 60 // seconds
	MaxPushAhead = 5 * 60  // seconds
)

// MaxPayload bounds the JSON of a Payload, in bytes, so that the APNsBody
// around it, in base64, stays within MaxAPNsBody: 4096 less 300 for the
// clear part and 44 for Enc leaves 3752 digits, 2814 bytes, of which 64 are
// the signature and 16 HPKE's tag.
const MaxPayload = 2700

// EventID is the id of a notice (proto.AIHostNotice.Notice) for one
// device: the first 32 hex digits of the SHA-256 of the notice, a NUL and
// the enrolment id. It tells Apple nothing that two devices share.
func EventID(notice, device string) string {
	h := sha256.Sum256([]byte(notice + "\x00" + device))
	return hex.EncodeToString(h[:16])
}

// PushInfo is HPKE's info and the label of the signature.
const PushInfo = "devtools-push-1"

// The errors of Open.
var (
	ErrSealed    = errors.New("the push cannot be decrypted")
	ErrSignature = errors.New("the push is not signed by the machine")
)

// SignInput is what the machine signs with its ed25519 key: PushInfo, a
// line feed and the JSON of the payload, as sent.
func SignInput(payload []byte) []byte { return append([]byte(PushInfo+"\n"), payload...) }

// Encode is the payload's JSON with its texts cut until it is at most
// MaxPayload bytes. What the answers mean goes first and the question's
// text last; options that do not fit are dropped with More set.
func (p Payload) Encode() []byte {
	enc := func() []byte {
		b, err := json.Marshal(p)
		if err != nil {
			panic("phonewire: a payload does not encode: " + err.Error())
		}
		return b
	}
	b := enc()
	if len(b) <= MaxPayload {
		return b
	}
	p.Cut = true
	if p.Question != nil {
		q := *p.Question
		q.Details = nil
		p.Question = &q
	}
	// Halving a text ends for every input: at 0 the field is empty.
	shrink := func(s *string, keep int) {
		for b = enc(); len(b) > MaxPayload && len(*s) > keep; b = enc() {
			*s = cutUTF8(*s, max(keep, len(*s)/2))
		}
	}
	shrink(&p.Final, 200)
	shrink(&p.Error, 200)
	if q := p.Question; q != nil {
		shrink(&q.Text, 400)
		if len(b) > MaxPayload && len(q.Options) > 0 {
			q.Options, q.More = nil, true
		}
		shrink(&q.Text, 0)
	}
	for _, s := range []*string{&p.Title, &p.Final, &p.Error, &p.Worktree, &p.Project, &p.Machine} {
		shrink(s, 0)
	}
	if len(b) > MaxPayload {
		// Ids of the harness that pass every bound: the kind is told
		// without the question.
		p.Question = nil
		b = enc()
	}
	return b
}

func cutUTF8(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

func suite() (hpke.KDF, hpke.AEAD) { return hpke.HKDFSHA256(), hpke.ChaCha20Poly1305() }

// Seal signs payload, the bytes of Payload.Encode, with the machine's key
// and encrypts the signature, 64 bytes, and payload after it, to the
// device's X25519 key: HPKE (RFC 9180) in base mode with
// DHKEM(X25519, HKDF-SHA256), HKDF-SHA256 and ChaCha20-Poly1305, PushInfo
// as info and event as additional data. In CryptoKit this is
// HPKE.Recipient with Curve25519_SHA256_ChachaPoly.
func Seal(machine ed25519.PrivateKey, device *ecdh.PublicKey, event string, payload []byte) (enc, sealed []byte, err error) {
	pk, err := hpke.NewDHKEMPublicKey(device)
	if err != nil {
		return nil, nil, err
	}
	kdf, aead := suite()
	enc, s, err := hpke.NewSender(pk, kdf, aead, []byte(PushInfo))
	if err != nil {
		return nil, nil, err
	}
	plain := append(ed25519.Sign(machine, SignInput(payload)), payload...)
	sealed, err = s.Seal([]byte(event), plain)
	return enc, sealed, err
}

// Open is what the extension does: it decrypts and checks the signature.
// Every rule of Payload beyond that is the caller's.
func Open(machine ed25519.PublicKey, device *ecdh.PrivateKey, event string, enc, sealed []byte) (payload []byte, err error) {
	sk, err := hpke.NewDHKEMPrivateKey(device)
	if err != nil {
		return nil, ErrSealed
	}
	kdf, aead := suite()
	r, err := hpke.NewRecipient(enc, sk, kdf, aead, []byte(PushInfo))
	if err != nil {
		return nil, ErrSealed
	}
	plain, err := r.Open([]byte(event), sealed)
	if err != nil || len(plain) < ed25519.SignatureSize {
		return nil, ErrSealed
	}
	sig, payload := plain[:ed25519.SignatureSize], plain[ed25519.SignatureSize:]
	if !ed25519.Verify(machine, SignInput(payload), sig) {
		return nil, ErrSignature
	}
	return payload, nil
}

// ActivityBody is the body of an update of a live activity.
type ActivityBody struct {
	APS ActivityAPS `json:"aps"`
}

// ActivityAPS is the member Apple reads. StaleDate is StaleSeconds after
// Timestamp: a machine that fell asleep does not leave "working" on the
// screen. A conversation that ends sends Event ActivityEnd.
type ActivityAPS struct {
	Timestamp int64        `json:"timestamp"` // unix s; Apple drops one older than the last
	Event     string       `json:"event"`     // ActivityUpdate, ActivityEnd
	State     ContentState `json:"content-state"`
	StaleDate int64        `json:"stale-date,omitempty"` // unix s
	// DismissalDate is when an ended activity leaves the Lock Screen.
	DismissalDate int64 `json:"dismissal-date,omitempty"`
	// Alert is set when the conversation begins to need the user, when its
	// turn failed, and when it is done and the device follows it
	// (PushSet.Follow): the activity then sounds, and no notification is
	// sent.
	Alert *ActivityAlert `json:"alert,omitempty"`
}

// ActivityAlert is the alert of an update, with the clear words of any
// notification.
type ActivityAlert struct {
	Title string `json:"title"`
	Body  string `json:"body"`
	Sound string `json:"sound"`
}

// ContentState is what the activity draws that can change, the
// ContentState of the app's ActivityAttributes. Apple reads it.
type ContentState struct {
	State string `json:"state"` // an Activity constant
	Since int64  `json:"since"` // unix s of when State began
	ID    string `json:"id"`    // PushActivity.ID
}

// The events and states of a live activity.
const (
	ActivityUpdate = "update"
	ActivityEnd    = "end"

	ActivityWorking  = "working"
	ActivityNeedsYou = "needs-you"
	ActivityDone     = "done"
	ActivityFailed   = "failed"
	ActivityEnded    = "ended" // the conversation no longer runs
)

// The times of a live activity: an update is stale after StaleSeconds, and
// while the conversation works the server has one sent every
// RefreshSeconds, so that a long turn is not drawn as stale.
const (
	StaleSeconds   = 30 * 60
	RefreshSeconds = 20 * 60
)

// The request to Apple's service: POST https://<host>/3/device/<token> over
// HTTP/2, with the headers authorization ("bearer " and a JWT), apns-id (a
// lower case UUID, the same for every try of one push), apns-topic,
// apns-push-type, apns-priority and apns-expiration (now and
// ExpireSeconds).
const (
	HostProduction    = "api.push.apple.com"
	HostDevelopment   = "api.sandbox.push.apple.com"
	TypeAlert         = "alert"
	TypeLiveActivity  = "liveactivity"
	LiveActivityTopic = ".push-type.liveactivity" // after the bundle id, for TypeLiveActivity
	PriorityNow       = 10                        // of an alert, and of an update with an Alert
	PriorityLater     = 5                         // of any other update of an activity
	ExpireSeconds     = 60 * 60
)
