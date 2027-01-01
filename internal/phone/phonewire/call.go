package phonewire

import (
	"slices"
	"strings"

	"devtools/internal/ai/conv"
	"devtools/internal/ai/harness"
)

// devtools phone call <method>: after the ready line the app sends one
// framed message, whose "t" is the method and whose id is 1, and the
// machine answers with one, "ok" or "err" (proto.OKReply, ErrReply), and
// exits. Two methods carry a file: the bytes of image.put follow the
// request, those of image.get follow the ok, raw and as many as Size says.
// A frame is at most proto.MaxMessage.
//
// The end of the app's input does not cancel a call: one that changes
// something runs to its end, whether or not anybody still reads the answer,
// and may be asked again. It ends within its Seconds, but for a merge that
// is moving main by then: that is waited for, and answered as it ended. The
// app gives up CallGraceSeconds after them.
const (
	MethodInfo          = "info"
	MethodItems         = "items"
	MethodPushSet       = "push.set"
	MethodPushTest      = "push.test"
	MethodPushStatus    = "push.status"
	MethodAIStart       = "ai.start"
	MethodWorktreeAdd   = "worktree.add"
	MethodImagePut      = "image.put"
	MethodImageGet      = "image.get"
	MethodWorktreeDiff  = "worktree.diff"
	MethodWorktreePlan  = "worktree.plan"
	MethodWorktreeMerge = "worktree.merge"
)

// Method is one method and how long the machine works on it at most, in
// seconds.
type Method struct {
	Name    string
	Seconds int
}

// Methods lists every method of this contract. info names those a build
// has (Info.Methods), and one it has not is an err CodeUnsupported.
var Methods = []Method{
	{MethodInfo, 25},
	{MethodItems, 20},
	{MethodPushSet, 20},
	{MethodPushTest, 40},
	{MethodPushStatus, 10},
	{MethodAIStart, 40},
	{MethodWorktreeAdd, 60},
	{MethodImagePut, 120},
	{MethodImageGet, 120},
	{MethodWorktreeDiff, 30},
	{MethodWorktreePlan, 60},
	{MethodWorktreeMerge, 300},
}

// CallGraceSeconds is how much longer than Method.Seconds the app waits.
const CallGraceSeconds = 10

// The codes of an err, beside proto.CodeUnsupported, CodeInvalid,
// CodeNoDir, CodeLimit and CodeInternal. The app shows the text of a code
// it does not know.
const (
	CodeNoConversation = "no-conversation" // no record of the id on this machine
	CodeNoItem         = "no-item"         // items, image.get: the log does not hold it
	CodeNoWorktree     = "no-worktree"     // the path is no worktree of a configured root, or gone
	CodeNoServer       = "no-server"       // no devtools server runs, or it is too old for what was asked
	CodeNoKey          = "no-key"          // push.test: the config names no key for Apple's service
	CodeNoToken        = "no-token"        // push.test: the device gave no notification token
	CodeExists         = "exists"          // worktree.add: the directory exists and is not that worktree
	CodeNoBranch       = "no-branch"       // worktree.add: From names no commit
	CodeCallBusy       = "busy"            // another merge into this project runs; try again

	// of worktree.merge
	CodeMoved    = "moved"    // a head is not the expected one: ask for a new plan
	CodeBlocked  = "blocked"  // something stands in the way (WorktreePlan.Blockers): ask for a new plan
	CodeConflict = "conflict" // the commits do not apply to main
	CodeHook     = "hook"     // a hook of the repository refused
	CodeSign     = "sign"     // a commit could not be signed
)

// Info is the request info. Probe asks for the harnesses with their models
// too, which starts each harness once and may take 20 s; without it only
// their names come, at once.
type Info struct {
	Probe bool `json:"probe,omitempty"`
}

// InfoReply is the ok of info.
type InfoReply struct {
	Protocol  int           `json:"protocol"` // Version
	Version   string        `json:"version"`  // of the devtools that answers
	Machine   string        `json:"machine"`  // its host name
	OS        string        `json:"os"`       // "darwin" or "linux"
	Device    DeviceInfo    `json:"device"`
	Methods   []string      `json:"methods"`
	Harnesses []HarnessInfo `json:"harnesses"`
	Server    ServerInfo    `json:"server"`
	// Notifies says that this machine can send notifications: a key is
	// configured and a server runs that reports what to send. Otherwise
	// NotifiesNot says why, a NotifiesNot constant.
	Notifies    bool   `json:"notifies"`
	NotifiesNot string `json:"notifies_not,omitempty"`
}

// The reasons a machine sends no notifications.
const (
	NotifiesNoKey     = "no-key"     // the config has no phone-push line, or its key cannot be read
	NotifiesNoServer  = "no-server"  // no devtools server runs
	NotifiesOldServer = "old-server" // the server that runs is older than ai.notice
)

// DeviceInfo is the device as the machine knows it.
type DeviceInfo struct {
	ID     string `json:"id"`     // the enrolment id
	Name   string `json:"name"`   // as devtools pair gave it
	Paired int64  `json:"paired"` // unix ms
}

// HarnessInfo is one harness. Without Info.Probe only Harness and Available
// (the program is found) are set. With it Available says that it answered,
// and Error why it did not.
type HarnessInfo struct {
	Harness   harness.Name `json:"harness"`
	Available bool         `json:"available"`
	Version   string       `json:"version,omitempty"`
	LoggedIn  bool         `json:"logged_in,omitempty"`
	Models    []ModelInfo  `json:"models,omitempty"`
	Error     string       `json:"error,omitempty"`
}

// ModelInfo is one model, with the reasoning efforts it accepts.
type ModelInfo struct {
	ID      string   `json:"id"`
	Efforts []string `json:"efforts,omitempty"`
}

// ServerInfo is the devtools server of the machine.
type ServerInfo struct {
	Running bool   `json:"running"`
	Version string `json:"version,omitempty"`
}

// The bounds of items.
const (
	ItemsDefault      = 60
	ItemsMax          = 200
	ItemsDefaultBytes = 1 << 20
	ItemsMaxBytes     = 3 << 20
)

// Items is the request items: a part of the log of a conversation, whether
// or not a host runs it. The log holds the finished items, one that was
// written twice as it was last, in the order they were first written.
//
// Without Item: the Limit items before the item Before, or the last ones
// without it, fewer when they pass Bytes (at least one comes). An item
// larger than that, or than 64 KiB (wire.StateItemMax), comes cut
// (conv.Fit) and is named in Cut. With Item: that item alone, whole unless
// it passes a frame.
type Items struct {
	Conversation string `json:"conversation"`
	Before       string `json:"before,omitempty"`
	Limit        int    `json:"limit,omitempty"` // 0: ItemsDefault; at most ItemsMax
	Bytes        int    `json:"bytes,omitempty"` // 0: ItemsDefaultBytes; at most ItemsMaxBytes
	Item         string `json:"item,omitempty"`
}

// ItemsReply is the ok of items. A Before or an Item the log does not hold
// is an err CodeNoItem: a rewind dropped it, or, for Before, the item has
// not finished; the app then asks without Before.
type ItemsReply struct {
	Items []harness.Item `json:"items"`
	// First is the place of the first of Items among all of the log, from
	// 0: that many are older.
	First int      `json:"first"`
	Cut   []string `json:"cut,omitempty"`
	// Segments are those Items touch, AtItem being the place among Items of
	// the first item of the segment, 0 for one that began before.
	Segments     []conv.Segment   `json:"segments,omitempty"`
	Conversation ConversationInfo `json:"conversation"`
}

// ConversationInfo is a conversation as its record has it.
type ConversationInfo struct {
	ID       string       `json:"id"`
	Title    string       `json:"title"`
	Cwd      string       `json:"cwd"`
	Project  string       `json:"project,omitempty"`
	Worktree string       `json:"worktree,omitempty"`
	Harness  harness.Name `json:"harness"`
	Model    string       `json:"model,omitempty"`
	Status   conv.Status  `json:"status"`  // ended when no host runs, whatever the record says
	Updated  int64        `json:"updated"` // unix ms
	Live     bool         `json:"live"`    // a host runs it
	Parent   string       `json:"parent,omitempty"`
	LastTurn *LastTurn    `json:"last_turn,omitempty"`
}

// LastTurn is the outcome of the last turn that ended (store.LastTurn).
type LastTurn struct {
	Ref       harness.TurnRef    `json:"ref"`
	Ended     bool               `json:"ended,omitempty"` // the harness ended before the turn did
	Status    harness.TurnStatus `json:"status,omitempty"`
	Err       string             `json:"err,omitempty"`
	Final     string             `json:"final,omitempty"`
	Truncated bool               `json:"truncated,omitempty"`
}

// The bounds of ai.start.
const (
	MaxPrompt        = 256 << 10
	MaxTitle         = 256
	MaxModel         = 256
	StartWaitSeconds = 20 // for the hello of the host
)

// AIStart is the request ai.start: a new conversation, or, with the
// conversation alone, one that exists is resumed in the directory of its
// record. Conversation is a new version 4 UUID in lower case the app makes,
// as store.Valid wants it; it is what makes a repeat safe: one that finds the conversation running,
// or its pane, starts nothing again, and the members of a repeat are not
// looked at.
//
// Cwd is a worktree of a configured root or a directory in one, else
// CodeNoWorktree; Images are paths image.put gave, at most
// harness.MaxImages.
type AIStart struct {
	Conversation string       `json:"conversation"`
	Cwd          string       `json:"cwd,omitempty"`
	Harness      harness.Name `json:"harness,omitempty"`
	Model        string       `json:"model,omitempty"`
	Effort       string       `json:"effort,omitempty"`
	Prompt       string       `json:"prompt,omitempty"`
	Images       []string     `json:"images,omitempty"`
	Title        string       `json:"title,omitempty"`
}

// AIStartReply is the ok of ai.start. Started: the host answered its hello,
// and the app can open a relay. Otherwise Why says what happened, a Why
// constant, and Text, for people, more of it; the pane, whose terminal may
// show it, is named all the same, since the app can offer it.
type AIStartReply struct {
	Pane    string `json:"pane,omitempty"` // "" when the conversation runs outside a pane
	Started bool   `json:"started"`
	Why     string `json:"why,omitempty"`
	Text    string `json:"text,omitempty"`

	// First is what the app has to know of the first message, a First
	// constant; "" says that the message of the request is the one that was
	// or will be sent. It is set whether the host answered or not, and the
	// last reply counts.
	First string `json:"first,omitempty"`

	// Unsent says of a conversation that is not Started that nothing of it
	// was sent, nothing may have been, and nothing will be before the next
	// ai.start: another one can be started in its place. A machine of before
	// never says so.
	Unsent bool `json:"unsent,omitempty"`
}

// What became of a first message that did not simply go.
const (
	FirstUncertain = "uncertain" // it may have been sent; nothing sends it again
	FirstOther     = "other"     // the conversation began with another message; this one was not sent
)

// Why no host answered.
const (
	WhyTimeout = "timeout" // not within StartWaitSeconds; it may still come
	WhyFailed  = "failed"  // the harness did not start; Text is its error
	WhyShell   = "shell"   // the pane fell back to a shell or ended
)

// WorktreeAdd is the request worktree.add: a worktree of the project for
// Branch, which is made from From (the project's main branch without it)
// unless it exists. No checkout that exists is touched.
type WorktreeAdd struct {
	// Root is one of the configured roots, as the catalog names them; ""
	// for the only one that has the project.
	Root    string `json:"root,omitempty"`
	Project string `json:"project"`
	Branch  string `json:"branch"`
	From    string `json:"from,omitempty"`
}

// WorktreeAddReply is its ok. Created false: the worktree was there, with
// that branch, as after a repeat.
type WorktreeAddReply struct {
	Path    string `json:"path"`
	Branch  string `json:"branch"`
	Created bool   `json:"created"`
}

// MaxImage bounds an image of image.put and image.get, in bytes.
const MaxImage = 20 << 20

// ImagePut is the request image.put; Size bytes of the file follow it. The
// file must be a PNG, JPEG, GIF or WebP by its first bytes; else
// CodeInvalid. The reply names where it lies, for ai.send and ai.start; it
// is removed after half a day (store.ImageLife).
type ImagePut struct {
	Name string `json:"name"` // a plain file name
	Size int64  `json:"size"` // 1 to MaxImage
}

// ImagePutReply is its ok.
type ImagePutReply struct {
	Path string `json:"path"`
}

// ImageGet is the request image.get: an image of an item, by its place in
// harness.Item.ImagePaths. The machine takes the path from the item of the log
// or of the running host, never from the app.
type ImageGet struct {
	Conversation string `json:"conversation"`
	Item         string `json:"item"`
	Index        int    `json:"index"`
}

// ImageGetReply is its ok; Size bytes follow it. CodeNoItem: no such item
// or image, or the file has gone.
type ImageGetReply struct {
	Name      string `json:"name"`
	MediaType string `json:"media_type"` // image/png, image/jpeg, image/gif or image/webp
	Size      int64  `json:"size"`
}

// The bounds of push.set.
const (
	MaxFollow     = 256 // conversations; proto.MaxPushFollow
	MaxActivities = 8   // proto.MaxPushActivities
	MaxTokenHex   = 512 // digits of a device or activity token
	MaxTopic      = 200 // bytes of the app's bundle id
)

// PushSet is the request push.set: all the device wants from this machine,
// which replaces what it said before. Revision orders two requests that
// overtake each other: the unix time in ms the app made it at, always above
// the one before; a lower one than that kept changes nothing.
type PushSet struct {
	Revision int64 `json:"revision"`
	// Notifications is nil while the user allows none.
	Notifications *PushTarget `json:"notifications,omitempty"`
	// Follow lists the conversations whose done the device wants to be
	// told; questions and failures always are.
	Follow     []string       `json:"follow,omitempty"`
	Activities []PushActivity `json:"activities,omitempty"`
}

// PushTarget is where notifications of the device go.
type PushTarget struct {
	Token       string `json:"token"`       // lower case hexadecimal (ValidToken)
	Environment string `json:"environment"` // EnvProduction, EnvDevelopment
	Topic       string `json:"topic"`       // the app's bundle id (ValidTopic)
}

// The environments of Apple's push service: a build signed for development
// gets tokens of the one, any other build of the other.
const (
	EnvProduction  = "production"
	EnvDevelopment = "development"
)

// PushActivity is a live activity on the device that follows a
// conversation. Token is that activity's own. Topic is
// the bundle id of the app; the machine adds LiveActivityTopic to it.
type PushActivity struct {
	ID           string `json:"id"` // random, 32 lower case hex digits: ContentState.ID
	Conversation string `json:"conversation"`
	Token        string `json:"token"`
	Environment  string `json:"environment"`
	Topic        string `json:"topic"`
}

// PushSetReply is the ok of push.set. Applied false: Revision was older
// than what is kept. Notifies and NotifiesNot are as in InfoReply.
type PushSetReply struct {
	Applied     bool   `json:"applied"`
	Notifies    bool   `json:"notifies"`
	NotifiesNot string `json:"notifies_not,omitempty"`
}

// ValidToken reports whether s can be a token of Apple's: an even number of
// lower case hex digits, 2 to MaxTokenHex. Nothing else gets near the
// configuration of curl.
func ValidToken(s string) bool {
	return len(s) >= 2 && len(s) <= MaxTokenHex && len(s)%2 == 0 && strings.Trim(s, "0123456789abcdef") == ""
}

// ValidTopic reports whether s can be a bundle id: letters, digits, '-' and
// '.', 1 to MaxTopic.
func ValidTopic(s string) bool {
	return s != "" && len(s) <= MaxTopic && !strings.ContainsFunc(s, func(r rune) bool {
		return !('a' <= r && r <= 'z' || 'A' <= r && r <= 'Z' || '0' <= r && r <= '9' || r == '-' || r == '.')
	})
}

// Check reports whether p can be kept: its tokens, topics and environments
// are valid and its lists within bounds. The form of the conversations' ids
// is the caller's to check (store.Valid).
func (p PushSet) Check() bool {
	env := func(e string) bool { return e == EnvProduction || e == EnvDevelopment }
	if n := p.Notifications; n != nil && !(ValidToken(n.Token) && env(n.Environment) && ValidTopic(n.Topic)) {
		return false
	}
	return p.Revision > 0 && len(p.Follow) <= MaxFollow && len(p.Activities) <= MaxActivities &&
		!slices.ContainsFunc(p.Activities, func(a PushActivity) bool {
			return !(ValidID(a.ID) && ValidToken(a.Token) && env(a.Environment) && ValidTopic(a.Topic))
		})
}

// ValidID reports whether s is a random id of this contract, of a device,
// a pairing, an event or an activity: 32 lower case hex digits.
func ValidID(s string) bool {
	return len(s) == 32 && strings.Trim(s, "0123456789abcdef") == ""
}

// PushTest is the request push.test: one notification to this device, of
// the kind KindTest. The ok, a PushTestReply, comes once Apple took it.
type PushTest struct{}

// PushTestReply is its ok. A push Apple refused is an ok with the Delivery
// that says so.
type PushTestReply struct {
	Delivery Delivery `json:"delivery"`
}

// PushStatus is the request push.status.
type PushStatus struct{}

// PushStatusReply is its ok: whether this machine notifies, as in
// InfoReply, and the last delivery to this device of each kind.
type PushStatusReply struct {
	Notifies     bool      `json:"notifies"`
	NotifiesNot  string    `json:"notifies_not,omitempty"`
	Last         *Delivery `json:"last,omitempty"`          // of a notification
	LastActivity *Delivery `json:"last_activity,omitempty"` // of an update of a live activity
}

// Delivery is one push as it went: State DeliverySent or DeliveryFailed.
// Status is Apple's HTTP status, 0 when none came; Reason Apple's word
// ("BadDeviceToken") or, without a status, what failed here.
type Delivery struct {
	At       int64  `json:"at"` // unix ms of the last try
	State    string `json:"state"`
	Status   int    `json:"status,omitempty"`
	Reason   string `json:"reason,omitempty"`
	Attempts int    `json:"attempts"`
}

// The states of a Delivery.
const (
	DeliverySent   = "sent"
	DeliveryFailed = "failed"
)

func (Info) Type() string        { return MethodInfo }
func (Items) Type() string       { return MethodItems }
func (AIStart) Type() string     { return MethodAIStart }
func (WorktreeAdd) Type() string { return MethodWorktreeAdd }
func (ImagePut) Type() string    { return MethodImagePut }
func (ImageGet) Type() string    { return MethodImageGet }
func (PushSet) Type() string     { return MethodPushSet }
func (PushTest) Type() string    { return MethodPushTest }
func (PushStatus) Type() string  { return MethodPushStatus }
