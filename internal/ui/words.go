package ui

// Every visible word of the chrome, the hub and the messages printed before
// the client starts (5a.14, 5.3.9), and the timings of the look (5a.7.3).
// This file is a contract (6.2, P4-00 a). A text that is not produced here
// does not appear on screen. An unknown kind in Notice, Message, Empty and
// Busy panics, and so does a call with too few arguments for its kind: both
// are programming errors that a test of the caller finds at once.
//
// Rules of the words (5a.14): sentence case; a full stop after a sentence,
// none after a label, a count or a hint; what happened first, what to type
// second; "session", never "workspace"; "machine", never "host" or "peer".

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/charmbracelet/x/ansi"
)

// The timings of 5a.7.3.
const (
	Slow       = 150 * time.Millisecond // a loading text or the switching row appears only after this
	NoticeLife = 8 * time.Second        // a notice leaves by itself
)

// The minimum size of the window (5a.6.8).
const (
	MinCols = 20
	MinRows = 6
)

// Problem is why a machine is not usable: the fields of hub.Problem.
// Reason is a remote.Reason value or "lost"; Retry is "", "retrying",
// "next-open", "in-30s" or "login".
type Problem struct{ Reason, Text, Retry string }

// StartHint is the command a person runs to start the devtools server, the
// second line of the noserver words. internal/ui imports no devtools
// package, so the command that prints the words sets it from
// platform.StartHint() first; the value here is the one of a Linux machine
// with the default service name, the example of 5a.9.3.
var StartHint = "systemctl --user start devtools-server"

// Fixed labels of 5a.14.1.
const (
	// mode blocks
	ModePrefix    = "prefix"
	ModeSwitching = "switching"
	ModeCopy      = "copy"
	ModeScrolled  = "scrolled"

	// the switching row: "to {machine} {session}…"
	SwitchingTo = "to"

	// the copy row
	Selecting      = "selecting"
	SelectingLines = "selecting lines"
	SelectingBlock = "selecting block"
	AnyKeyReturns  = "any key returns"

	// the fleet strip: "{m} retrying", "{m} off", and "↑ update" while
	// this machine's server waits for a restart to run an installed update
	FleetRetrying = "retrying"
	FleetOff      = "off"
	FleetUpdate   = "update"

	// the scope bar
	ScopeAll      = "all"
	ScopeSessions = "sessions"
	ScopeAgents   = "agents"

	// hint labels of the status row that no binding carries: "esc cancel",
	// "? more", and the hints of copy mode "v select", "y copy", "q leave"
	HintCancel = "cancel"
	HintMore   = "more"
	HintSelect = "select"
	HintCopy   = "copy"
	HintLeave  = "leave"

	// the hint of the update mark at the end of the hint strip: "↑ update
	// installed, run devtools server restart"
	HintUpdate = "update installed, run devtools server restart"

	// hub hints: "⏎ switch", "⏎ create", "⏎ jump to pane", "⏎ merge",
	// "⌃N new feature", "⌃G merge into main", "tab {next scope}",
	// "esc close", "esc clear", "esc cancel"
	HubSwitch     = "switch"
	HubCreate     = "create"
	HubJump       = "jump to pane"
	HubMerge      = "merge"
	HubNewFeature = "new feature"
	HubMergeMain  = "merge into main"
	HubClose      = "close"
	HubClear      = "clear"
	HubCancel     = "cancel"
)

// Fixed texts of 5a.14.2 to 5a.14.5.
const (
	// appended to the machine phrase in the banner (5a.6.4)
	BannerPaused = "Typing is paused."

	// the footer of the hub when the selected row cannot be acted on here
	CreateNotHere = "A feature can only be created on this machine."
	MergeNotHere  = "Only a feature worktree on this machine can be merged into main."

	// the confirm of closing a pane: "⏎ close pane", "esc cancel"
	ConfirmClosePane = "close pane"
	ConfirmCancel    = "cancel"

	// the second line of the pane message
	PressEnter = "Press enter to start it again."

	// the window is smaller than MinCols by MinRows
	TooSmall     = "Window too small"
	TooSmallNeed = "20 by 6 needed"
)

// need returns args[i] and panics when the kind was called with too few.
func need(fn, kind string, args []string, i int) string {
	if i >= len(args) {
		panic(fmt.Sprintf("ui.%s(%q) needs %d arguments, got %d", fn, kind, i+1, len(args)))
	}
	return args[i]
}

// count formats n, which is a decimal number, as Number does; any other
// text is returned as it is.
func count(n string) string {
	v, err := strconv.ParseInt(n, 10, 64)
	if err != nil {
		return n
	}
	return Number(v)
}

// plural is "{n} {one}" or "{n} {many}".
func plural(n, one, many string) string {
	if n == "1" {
		return n + " " + one
	}
	return count(n) + " " + many
}

// MachinePhrase is the phrase after a machine's name in the hub heading,
// the banner and, shortened to its reason word, the fleet strip (5a.14.2).
// state is a fleet.MachineState.State: "off", "connecting", "online",
// "retrying" or "attention". listing is true while an online machine is
// still sending its rows. failed reports whether the phrase is preceded by
// the failed mark. The phrase starts in lower case because it continues the
// machine's name; online with a complete list has no phrase.
func MachinePhrase(name, state string, p Problem, listing bool) (phrase string, failed bool) {
	switch state {
	case "online":
		if listing {
			return "listing…", false
		}
		return "", false
	case "connecting":
		return "connecting…", false
	}
	switch p.Reason {
	case "":
		if state == "off" {
			return "not connected.", false
		}
		return unreachable(state, p.Retry), false
	case "unreachable", "lost":
		return unreachable(state, p.Retry), false
	case "login":
		return "needs a new ssh login. Open the hub to log in.", false
	case "auth":
		return "ssh could not log in. Open the hub to try again.", true
	case "host-key":
		return "host key not accepted. Run ssh " + name + " once and check it.", true
	case "no-devtools":
		return "devtools is not installed there.", true
	case "no-server":
		return "the devtools server is not running there.", true
	case "incompatible":
		return "incompatible. Update devtools on " + name + ".", true
	case "protocol":
		return "unexpected answer: " + ansi.Truncate(oneLine(p.Text), 60, ""), true
	}
	// a reason this table does not know yet: said in its own words
	return ReasonWord(p.Reason) + ".", true
}

// BuildPhrase is what the hub heading of an online machine says of the
// build of its server: its version, when the hub shows it because it is
// another than the one of this machine's server ("" leaves it out), and
// "update installed, restart pending" while an update installed there waits
// for a restart of the server. "" when there is nothing to say.
func BuildPhrase(version string, pending bool) string {
	parts := []string{}
	if version != "" {
		parts = append(parts, oneLine(version))
	}
	if pending {
		parts = append(parts, "update installed, restart pending")
	}
	return strings.Join(parts, ", ")
}

// WithBuild puts the build phrase before the machine phrase, a comma
// between them when both say something.
func WithBuild(build, phrase string) string {
	switch {
	case build == "":
		return phrase
	case phrase == "":
		return build
	}
	return build + ", " + phrase
}

// skipPhrase is why devtools ai list --machines skipped a machine, by
// the reason of internal/ai/peers, with the one line of detail the
// reason came with; the phrase continues "<machine> skipped: ".
func skipPhrase(machine, reason, detail string) string {
	detail = oneLine(detail)
	switch reason {
	case "no-index":
		return "its devtools cannot search conversations. Update devtools on " + oneLine(machine) + "."
	case "login":
		return "it needs a new ssh login."
	case "unreachable":
		return "not reachable: " + detail
	case "no-devtools":
		return "devtools is not installed there."
	case "no-server":
		return "the devtools server is not running there."
	case "incompatible":
		return "incompatible. Update devtools on " + oneLine(machine) + "."
	case "auth":
		return "ssh could not log in: " + detail
	case "host-key":
		return "host key not accepted. Run ssh " + oneLine(machine) + " once and check it."
	case "protocol":
		return "unexpected answer: " + detail
	case "refused":
		return "the search was refused: " + detail
	case "timeout":
		return detail + "."
	case "cancelled":
		return "the search was stopped."
	}
	// a reason this table does not know yet: said in its own words
	return ReasonWord(oneLine(reason)) + ": " + detail
}

// unreachable is the phrase of a machine that did not answer.
func unreachable(state, retry string) string {
	if retry == "next-open" || (retry == "" && state == "off") {
		return "not reachable. Opening the hub again retries."
	}
	return "not reachable. Retrying."
}

// oneLine replaces every control character of s by a space, so a text from
// another machine cannot move the cursor or start a new line.
func oneLine(s string) string {
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r < 0xa0) {
			return ' '
		}
		return r
	}, s)
}

// LocalPhrase is the phrase of this machine: "older" when the server is
// older than the client, "stopped" when the server stopped (banner only).
func LocalPhrase(kind string) string {
	switch kind {
	case "older":
		return "server is older than this client. Run devtools server restart."
	case "stopped":
		return "the devtools server stopped. Reconnecting."
	}
	panic("ui.LocalPhrase: unknown kind " + strconv.Quote(kind))
}

// ListPhrase is the phrase of a machine whose list is not whole: "cut" at
// 2,000 rows, or "incomplete" when the scan did not finish.
func ListPhrase(kind string) string {
	switch kind {
	case "cut":
		return "list cut at 2,000 rows. Type to narrow it."
	case "incomplete":
		return "scan did not finish. Some worktrees may be missing."
	}
	panic("ui.ListPhrase: unknown kind " + strconv.Quote(kind))
}

// ReasonWord is the reason of a failed machine in the fleet strip:
// "host-key" gives "host key", "no-devtools" "no devtools".
func ReasonWord(reason string) string {
	return strings.ReplaceAll(reason, "-", " ")
}

// AgentWord is the word of an agent state in the hub: "blocked" gives
// "needs you"; a session without an agent ("" or "unknown") is "open".
func AgentWord(status string) string {
	switch status {
	case "blocked":
		return "needs you"
	case "done":
		return "done"
	case "working":
		return "working"
	case "idle":
		return "idle"
	}
	return "open"
}

// RollupWord is the word after a count in the roll-up: "needs you" for one
// blocked agent, "need you" for several, "done". Working and idle get no
// word.
func RollupWord(status string, n int) string {
	switch status {
	case "blocked":
		if n == 1 {
			return "needs you"
		}
		return "need you"
	case "done":
		return "done"
	}
	return ""
}

// UrgentPlace is where the most urgent agent is, after its count in the
// roll-up: "in {place}", or "first in {place}" when the count is above one.
func UrgentPlace(place string, n int) string {
	if n > 1 {
		return "first in " + place
	}
	return "in " + place
}

// Placeholder is the text of the hub's empty input, by scope ("all",
// "sessions", "agents"), or the one of a new feature.
func Placeholder(scope string, creating bool) string {
	if creating {
		return "Name the new feature"
	}
	switch scope {
	case ScopeAll:
		return "Switch to a worktree, or name a new feature"
	case ScopeSessions:
		return "Switch to an open session"
	case ScopeAgents:
		return "Jump to an agent"
	}
	panic("ui.Placeholder: unknown scope " + strconv.Quote(scope))
}

// CreateRow is the create row of the hub after its mark, in three parts
// that are drawn in three styles: "New feature ", the branch, and
// " in {project}, from {base}".
func CreateRow(branch, project, base string) [3]string {
	return [3]string{"New feature ", branch, " in " + project + ", from " + base}
}

// MergeQuestion is the question above the footer while a merge waits for
// enter.
func MergeQuestion(worktree string) string {
	return "Merge " + worktree + " into main, then remove its worktree and branch?"
}

// OutsideDevtools is the footer of the hub when a conversation of devtools
// ai that runs outside devtools is picked: it has no pane to jump to, so
// the words say how to attach to it, "Runs outside devtools: devtools ai
// resume {id}." on this machine (machine ""), and "Runs outside devtools
// on {machine}: devtools ai resume {id} there." on another one.
func OutsideDevtools(machine, id string) string {
	if machine == "" {
		return "Runs outside devtools: " + ResumeCommand(id) + "."
	}
	return "Runs outside devtools on " + oneLine(machine) + ": " + ResumeCommand(id) + " there."
}

// ResumeCommand is the command that resumes the conversation id,
// "devtools ai resume {id}": the part of OutsideDevtools that the hub keeps
// whole when the words are too wide for its footer.
func ResumeCommand(id string) string { return "devtools ai resume " + oneLine(id) }

// Empty is the text of an empty or loading list (5a.14.3). Kinds:
// projects, sessions, agents, machine (arg: the machine), query (arg: the
// query), name, loading, loading-sessions.
func Empty(kind, arg string) string {
	switch kind {
	case "projects":
		return "No projects yet. Clone one with devtools clone <url>."
	case "sessions":
		return "No open sessions. Press shift+tab to list every worktree."
	case "agents":
		return "No agents running. Start claude or codex in a pane."
	case "machine":
		return "Nothing on " + arg + " yet. Run devtools clone <url> there."
	case "query":
		return "Nothing matches " + arg + "."
	case "name":
		return "Type a name for the feature first."
	case "loading":
		return "Loading worktrees…"
	case "loading-sessions":
		return "Loading open sessions…"
	}
	panic("ui.Empty: unknown kind " + strconv.Quote(kind))
}

// Busy is the footer of the hub while it waits (5a.14.4). Kinds and
// arguments: open (session), open-remote (session, machine), create
// (branch, project), merge (worktree).
func Busy(kind string, args ...string) string {
	switch kind {
	case "open":
		return "Opening " + need("Busy", kind, args, 0) + "…"
	case "open-remote":
		return "Opening " + need("Busy", kind, args, 0) + " on " + need("Busy", kind, args, 1) + "…"
	case "create":
		return "Creating " + need("Busy", kind, args, 0) + " in " + need("Busy", kind, args, 1) + "…"
	case "merge":
		return "Merging " + need("Busy", kind, args, 0) + " into main…"
	}
	panic("ui.Busy: unknown kind " + strconv.Quote(kind))
}

// hints is the hint strip of 5a.11.2: action, argument and label, in the
// order of the strip.
var hints = [][3]string{
	{"hub", "", "hub"},
	{"hub", "sessions", "sessions"},
	{"hub", "agents", "agents"},
	{"hub", "new", "new feature"},
	{"tab-new", "", "new tab"},
	{"tab-next", "", "next tab"},
	{"tab-prev", "", "previous tab"},
	{"tab-select", "", "tab"}, // stands for tab-select 1 to 9, the keys shown as 1-9
	{"split-right", "", "split right"},
	{"split-down", "", "split down"},
	{"pane-close", "", "close pane"},
	{"zoom", "", "zoom"},
	{"copy-mode", "", "copy"},
	{"session-prev", "", "session"}, // stands for session-prev and session-next, the keys shown as ( )
	{"detach", "", "detach"},
}

// HintOrder is the action and argument of every hint of the strip, in the
// order of 5a.11.2. "esc cancel" comes before them and "? more" after them;
// both are built in and have no action. The entry tab-select stands for
// tab-select 1 to 9 and session-prev for the pair session-prev and
// session-next.
func HintOrder() [][2]string {
	order := make([][2]string, len(hints))
	for i, h := range hints {
		order[i] = [2]string{h[0], h[1]}
	}
	return order
}

// HintLabel is the label of a hint of the strip; "" for an action that is
// not in the strip.
func HintLabel(action, arg string) string {
	if action == "session-next" {
		action = "session-prev"
	}
	if action == "tab-select" {
		arg = ""
	}
	for _, h := range hints {
		if h[0] == action && h[1] == arg {
			return h[2]
		}
	}
	return ""
}

// Notice is a line of the status row that leaves by itself (5a.14.4). Its
// text is at most 50 cells with a machine name of seven letters, except
// where a server's text or a machine's long name is part of it; the status
// row cuts what is longer. Kinds and arguments: copied (count), unbound
// (key), no-answer (machine), still-connecting (machine), machine (machine,
// reason, and for the reason protocol the text), refused (machine, the
// server's text), keys-dropped, restarted (machine), upgraded (machine,
// version), closed-idle (machine),
// self (machine), older-server, bad-frame (machine), not-pasted (the
// reason), sending (the size, machine).
func Notice(kind string, args ...string) string {
	arg := func(i int) string { return need("Notice", kind, args, i) }
	switch kind {
	case "copied":
		return "Copied " + plural(arg(0), "character", "characters")
	case "unbound":
		return "No binding for " + arg(0)
	case "no-answer":
		return arg(0) + " did not answer"
	case "still-connecting":
		return "still connecting to " + arg(0)
	case "machine":
		p := Problem{Reason: arg(1), Retry: "retrying"}
		if len(args) > 2 {
			p.Text = args[2]
		}
		phrase, _ := MachinePhrase(arg(0), "retrying", p, false)
		return arg(0) + " " + firstSentence(phrase)
	case "refused":
		return arg(0) + ": " + oneLine(arg(1))
	case "keys-dropped":
		return "Some keys typed during the switch were dropped"
	case "restarted":
		return arg(0) + " restarted. Its shells are new."
	case "upgraded":
		return arg(0) + " upgraded to " + arg(1) + "."
	case "closed-idle":
		return arg(0) + " closed after 10 min idle"
	case "self":
		return arg(0) + " is this machine and is left out"
	case "older-server":
		return "Server is older. Run devtools server restart."
	case "bad-frame":
		return arg(0) + " sent an unreadable frame. Reconnecting."
	case "not-pasted":
		return "Not pasted: " + oneLine(arg(0))
	case "sending":
		return "Sending " + arg(0) + " to " + arg(1) + "…"
	}
	panic("ui.Notice: unknown kind " + strconv.Quote(kind))
}

// firstSentence is s up to and including its first full stop that ends a
// sentence, or s when it has none.
func firstSentence(s string) string {
	if i := strings.Index(s, ". "); i >= 0 {
		return s[:i+1]
	}
	return s
}

// Upgrade is what devtools server restart says about a live upgrade.
// Kinds and arguments: upgrading (from, to, programs), upgraded (to,
// programs), current (programs), incompatible (the reason), busy (the
// reason), failed (the reason), fallback (the reason), cold (the reason),
// pending, unknown, not-the-service (pid), no-answer (the reason),
// other-server (pid), no-service (the reason).
func Upgrade(kind string, args ...string) string {
	arg := func(i int) string { return need("Upgrade", kind, args, i) }
	switch kind {
	case "upgrading":
		return "Upgrading the devtools server from " + arg(0) + " to " + arg(1) + "; " + plural(arg(2), "program keeps", "programs keep") + " running."
	case "upgraded":
		return "The devtools server runs " + arg(0) + " now; " + plural(arg(1), "program", "programs") + " kept running."
	case "current":
		return "The server already runs the installed build; nothing to upgrade.\n" +
			"devtools server restart --cold restarts it and ends " + plural(arg(0), "program", "programs") + "."
	case "incompatible":
		return "The installed devtools cannot take over the running programs: " + oneLine(arg(0)) + "."
	case "busy":
		return "The devtools server cannot upgrade now: " + oneLine(arg(0)) + ". Try again."
	case "failed":
		return "The upgrade failed and the server goes on with the old build; every program still runs: " + oneLine(arg(0)) + "."
	case "fallback":
		return "The new build could not take over, so the old build runs again; every program still runs: " + oneLine(arg(0)) + "."
	case "cold":
		return "The upgrade failed and the server started cold; the programs of the panes were restarted: " + oneLine(arg(0)) + "."
	case "pending":
		return "The upgrade is still in progress; devtools server status shows how it ends."
	case "unknown":
		return "The outcome of the upgrade is unknown; devtools server status shows it."
	case "not-the-service":
		return "This server (pid " + arg(0) + ") is not the one the service runs; restart it yourself."
	case "no-answer":
		return "The devtools server does not answer (" + oneLine(arg(0)) + "); nothing was restarted. It may be upgrading: try again in a moment."
	case "other-server":
		return "No server answers at this socket, and the service runs another one (pid " + arg(0) + "); nothing was restarted."
	case "no-service":
		return "No server answers, and the service manager does not say whether it runs one; nothing was started: " + oneLine(arg(0)) + "."
	}
	panic("ui.Upgrade: unknown kind " + strconv.Quote(kind))
}

// ConfirmClose is the question of the confirm of closing a pane: 0 the
// whole question, 1 "Close {program}?", 2 "Close?" (5a.14.5, 5a.6.3).
func ConfirmClose(program string, short int) string {
	switch short {
	case 0:
		return "Close this pane? " + program + " is still running."
	case 1:
		return "Close " + program + "?"
	}
	return "Close?"
}

// CopyPosition is the position in the copy and scrolled rows: 0 "line {n}
// of {total}", 1 "line {n}", 2 "{n}" (the cut rules of 5a.6.3).
func CopyPosition(n, total int64, short int) string {
	switch short {
	case 0:
		return "line " + Number(n) + " of " + Number(total)
	case 1:
		return "line " + Number(n)
	}
	return Number(n)
}

// PaneKilled is the first line of the pane message of a program ended by a
// signal.
func PaneKilled(program string, signal int) string {
	return program + " was killed (signal " + strconv.Itoa(signal) + ")."
}

// PaneNotStarted is the first line of the pane message of a program that
// could not be started.
func PaneNotStarted(program, text string) string {
	return program + " could not be started: " + oneLine(text)
}

// Date is the date of the status row: "Tue 17 Nov".
func Date(t time.Time) string { return t.Format("Mon 2 Jan") }

// Clock is the time of the status row, 24 hours: "14:32".
func Clock(t time.Time) string { return t.Format("15:04") }

// unsupportedPhrases is what a backend cannot do, by capability (5a.14.6).
// The capability names are the ones of internal/mux (5.3.10), written out
// here because internal/ui imports no devtools package.
var unsupportedPhrases = map[string]string{
	"machines":      "show sessions on other machines",
	"agent-status":  "list agents",
	"window":        "show devtools key bindings",
	"pane-focus":    "move the pane focus for devtools",
	"layout":        "list sessions and panes as JSON",
	"detached-open": "open a session without showing it",
}

// Message is what a command prints on the normal screen, without colour,
// before or instead of starting a client (5a.9.3, 5a.14.6). Lines are
// separated by "\n"; there is no newline after the last one. Backends are
// passed as their program names in lower case (devtools, tmux, herdr) and
// capabilities as their names in internal/mux. Kinds and arguments:
//
//	noserver     none, or "tmux" when tmux is installed (a third line names it)
//	nested       backend, host, and optionally the chord of "hub" (default "ctrl+space o")
//	othermux     backend, where (tmux)
//	unknown      none (the terminal could not be asked)
//	notty        optionally the command ("attach" gives "devtools attach needs a terminal.")
//	generation   the number of panes the restart ends
//	drift        the server's version, the installed version ("unknown" when not known)
//	otherbuild   the server's version, this devtools' version
//	restart      the number of panes, the number of sessions
//	no-client    none
//	opened-only  the session's name
//	unsupported  backend, capability
//	mismatch     asked, inside
//	unavailable  backend (tmux or herdr; for devtools the kind is noserver)
//	ambiguous    a, b
//
// noserver's second line names StartHint.
func Message(kind string, args ...string) string {
	arg := func(i int) string { return need("Message", kind, args, i) }
	switch kind {
	case "noserver":
		text := "The devtools server is not running.\nStart it with: " + StartHint
		if len(args) == 0 {
			return text
		}
		if args[0] != "tmux" || len(args) > 1 {
			panic(fmt.Sprintf("ui.Message(%q) takes no argument or the one word tmux, got %q", kind, args))
		}
		return text + "\nTo use tmux for now, put DEVTOOLS_MULTIPLEXER=tmux before the command."
	case "nested":
		backend, host := arg(0), arg(1)
		first := "This terminal is a devtools pane on " + host + "."
		if backend != "devtools" {
			return first + "\n" + backend + " was not started, because it would run inside that pane."
		}
		chord := "ctrl+space o"
		if len(args) > 2 {
			chord = args[2]
		}
		return first + "\nOpen the hub with " + chord + " to switch there."
	case "othermux":
		backend, where := arg(0), arg(1)
		return backend + " does not start inside " + where + ". Detach from " + where + " first."
	case "unknown":
		return "devtools could not ask this terminal what it is, so it did not start."
	case "notty":
		if len(args) > 0 && args[0] != "" {
			return "devtools " + args[0] + " needs a terminal."
		}
		return "devtools needs a terminal."
	case "generation":
		return "The devtools server is from another version of devtools.\n" +
			"Restart it with: devtools server restart (this ends " + plural(arg(0), "pane", "panes") + ")"
	case "drift":
		installed := "another build"
		if v := arg(1); v != "" && v != "unknown" {
			installed = v
		}
		return "The server runs " + arg(0) + ", but " + installed + " is installed.\n" +
			"Run devtools server restart to start the installed one."
	case "otherbuild":
		return "The server runs " + arg(0) + ", and this devtools is " + arg(1) + "."
	case "restart":
		return "Restart the devtools server? This ends " + plural(arg(0), "pane", "panes") +
			" in " + plural(arg(1), "session", "sessions") + ". [y/N]"
	case "no-client":
		return "No window shows this pane."
	case "opened-only":
		return "Opened " + arg(0) + ". No window shows this pane, so nothing was switched."
	case "unsupported":
		backend, capability := arg(0), arg(1)
		phrase, ok := unsupportedPhrases[capability]
		if !ok {
			panic("ui.Message(\"unsupported\"): unknown capability " + strconv.Quote(capability))
		}
		text := backend + " cannot " + phrase + "."
		if capability != "detached-open" {
			text += " A devtools window can."
		}
		return text
	case "mismatch":
		asked, inside := arg(0), arg(1)
		return "DEVTOOLS_MULTIPLEXER is set to " + asked + ", but this terminal is inside " + inside + ".\n" +
			"Unset it, or detach from " + inside + " first."
	case "unavailable":
		return arg(0) + " is not installed on this machine."
	case "ambiguous":
		return "This terminal looks like it is inside both " + arg(0) + " and " + arg(1) + ".\n" +
			"devtools cannot tell which one, so it did nothing."
	}
	panic("ui.Message: unknown kind " + strconv.Quote(kind))
}

// The words of devtools ai (section 8 of docs/ai-plan.md): the TUI of
// internal/ai/tui and the messages of devtools ai before and after it.
// Harness names, models, tool names, paths, decisions and questions are the
// harness's own text and are drawn as they come, without their control
// characters; every word devtools adds around them is here. The process
// that runs a conversation is never called a host in these words.

// AI is a text of devtools ai. Kinds and arguments:
//
//	placeholder, placeholder-busy, placeholder-ended   the empty composer
//	placeholder-lost none: the composer of a view whose connection to the conversation was lost
//	mode           the mode of the keys: insert, normal, transcript or visual: its word at the left of the status bar
//	harness        the harness's name (claude, codex)
//	effort         the reasoning effort
//	context        the percentage of the context window used
//	queued         the number of messages queued
//	status-ended   none: the status of an ended conversation
//	activity-thinking, activity-writing   none: what a running turn does, in the status bar, while no tool of it runs
//	new-below      the number of rows that came below the part of the transcript in view: the pill over the composer
//	ended-crash    the harness's name, the reason ("" when the harness gave none): the last row of a conversation whose harness ended unexpectedly
//	ended-clean, ended-lost   none: the last row of a conversation that ended, and of a view whose connection to it was lost
//	thinking, compacted, plan                           transcript labels
//	compacting, compact-failed, compact-interrupted     the divider of a compaction that runs, failed or was cut
//	compact-skipped  none: the divider of a compaction the harness skipped (a hook blocked it)
//	compacted-how  the trigger (manual, auto or none), the tokens before (a decimal number, "" or 0 when unknown): the divider of a compaction done
//	continued-from, forked-from   the reference of the conversation continued (source:id): the divider that opens a conversation spawned to continue another, with its turns carried or its session forked
//	omitted        the number of earlier items not shown
//	tool-command, tool-add, tool-update, tool-delete, tool-move, tool-search, tool-agent
//	more-files     the number of files a card does not name
//	interrupted, declined, failed                       the end of a tool card
//	exit           the exit code of a command
//	more-lines     the number of lines a card does not show
//	item-cut, item-loading   none: the line of a card whose item the connection cut, and of one whose whole item loads
//	not-loaded     the reason: the notice of a whole item that could not be loaded
//	question, other, other-hint, answer                 the question card
//	question-of    the number of the question, the number of questions
//	approval       the harness's name
//	elicitation    the name of the MCP server that asks
//	card-agent     the agent's title: who asks the question of a card
//	card-subagent  none: a question one of the agents asks, which the conversation does not name
//	card-waiting   the number of requests that wait behind the card's
//	fold-steps     the number of steps a closed fold hides: the fold line of a turn, under its prompt
//	fold-more      the number of changed files the fold line of a turn does not name
//	fold-read, fold-commands, fold-tools, fold-web, fold-agents, fold-failed   a number of cards of a turn: files read or searched, commands, other tools, web searches, agents, failed ones
//	fold-files     the number of files a turn changed
//	fold-lines     the lines added, the lines removed: of a file, or of the files of a turn
//	interrupted-turn, queue-dropped, ended              notices
//	turn-failed, not-sent, not-answered, not-interrupted    notices: the reason ("" for a turn that failed without one); turn-failed is also the row at the end of a failed turn
//	lost           the conversation's id: the connection of a view to a conversation was lost, which may go on
//	provisional, unreadable                             notices: the harness's name
//	harness-notice the harness's name, its text
//	title          none: the window title of a conversation without a title
//	resume-hint    the conversation's id
//	not-an-id      the argument
//	busy, no-record                                     the conversation's id
//	busy-no-endpoint the conversation's id: open in a devtools ai that cannot be attached to
//	goes-on        the conversation's id: a view of a running conversation closed, the conversation goes on
//	no-harness     the name asked for
//	not-started    the harness's name, the reason
//	switched       the harness taking over, its model ("" when not known): the divider
//	switched-carried the harness, its model, then what the switch carried: the turns, the turns summarized, the turns dropped, the tokens carried, the budget in tokens, "1" when the summary failed: the divider of a switch that carried turns
//	model-set      the model, its effort ("" when none is reported): the note of a model or effort set in the middle of a segment
//	summarizing    the number of turns: the notice of a switch that asks the outgoing harness for a summary of them
//	status-summarizing none: the status bar while that summary is asked for
//	summary-failed the reason: the notice of a summary for a switch that failed
//	child-waits    the child's title ("" for none): the toast of a spawned conversation that started to wait on the user
//	agent-waits    the agent's title ("" when not known): the toast of a request of one of the conversation's agents
//	picker-title, picker-default, picker-last, picker-current, picker-listing   the harness picker
//	ask-title      the harness switched to: the dialog of a switch while a turn runs
//	ask-text, ask-wait, ask-interrupt                                           that dialog
//	switching      the harness switched to: the notice of a switch that began
//	not-switched, no-models                             notices: the reason
//	same-harness   the harness's name: the notice of a switch to the harness that runs
//	switching-already, harness-usage                    notices
//	rewind-confirm, rewind-how, rewound, rewind-usage, fork-usage   notices of rewinding and forking
//	cut-agent, cut-ended, cut-nested, cut-no-message, cut-busy, cut-unsupported   notices of a rewind or a fork refused
//	not-rewound, not-forked                             notices: the reason
//	resume-title, resume-placeholder, searching   the conversation picker
//	archive-title  none: the conversation picker showing the archive
//	pick-archived, pick-unarchived, pick-archive-remote, no-archive   the picker: what ctrl+x did, or why it did nothing
//	pick-delete-confirm   the title: the picker asks for alt+x again to delete a conversation
//	pick-deleted, pick-delete-remote, pick-delete-foreign, pick-delete-live, no-delete   the picker: what alt+x did, or why it did nothing
//	not-deleted    the reason a delete in the picker failed
//	preview-none, preview-loading, preview-empty, preview-you, preview-agent   none: the preview pane of the picker
//	preview-failed   the reason the preview could not be read
//	bad-days       the most days: the refusal of devtools ai cleanup --days past them
//	machines-archive, no-cleanup                        refusals of devtools ai list --archived and devtools ai cleanup
//	archived, unarchived                                the number of conversations devtools ai archive or unarchive changed
//	not-archived, not-cleaned                           the reason the archive or a cleanup failed
//	cleaned, would-clean                                the number of conversations a cleanup removed (or would), its days
//	cleanup-busy   the number of running conversations a cleanup kept
//	scope          the scope's kind: worktree, project, directory, all or machines
//	remote-pick    the machine, the conversation's devtools id: the notice of a conversation of another machine chosen in the picker
//	remote-pick-on the machine: the first part of remote-pick, where
//	remote-pick-run the conversation's devtools id: the second part of remote-pick, the command
//	badge          the harness's name: its badge in the picker
//	found          the number of conversations the picker lists
//	found-more     the number shown when more matched
//	more-notices   the number of notices the picker has no room for
//	resume-usage, no-search                             notices of /resume
//	children-title none: the heading of the children in the sidebar
//	children-more  the number of children the sidebar has no room for
//	children-failed the reason: the notice of a listing of the children that failed
//	not-attached   the reason: the notice of a child that could not be opened
//	no-attach      none: that reason when children cannot be opened in the view
//	not-attachable the child's id: that reason when the child has no endpoint
//	child-title    the child's title: the header of a child shown in place
//	child-of       the parent's title: the header of a child shown in place
//	tool-workflow  none: the tool of the card of a workflow
//	agent-title    the agent's type, its task: the argument of a subagent's card and its title
//	agent-tools    the number of tools an agent called: the tail of its card
//	agent-background none: the tail of the card of an agent that runs in the background
//	agent-open     none: the affordance at the right of a card that opens the agent's view
//	agents-title   none: the heading of the agents in the sidebar
//	agent-running, agent-done, agent-failed, agent-interrupted   the state of an agent, in the sidebar and the bar of its view
//	agent-done-in  the duration: the bar of the view of an agent that finished
//	agent-failed-with the error: the bar of the view of an agent that failed
//	agent-missing, agent-unsupported, agent-empty, workflow-empty   the view of an agent without a transcript to show
//	agent-unreadable the reason: the view of an agent whose transcript could not be read
//	phase-count    the number of agents of a phase that ended, of all: a phase of a workflow's view
//	agent-of       the number of the agent among its siblings, of all: the header of an agent's view
//	needs-you      none: the header of a view shown in place while a conversation above it waits for an answer
//	copied         the number of lines: the notice of a copy of the transcript's selection
//	copy-cut, nothing-selected                          notices of a copy: cut to 1 MiB, nothing to copy
//	search-label, search-placeholder                    the search bar of the transcript
//	search-count   the number of the current match and of all: where the search is
//	search-count-more the same while the search goes on through the transcript
//	search-none    none: the search found nothing
//	palette-harness, palette-model, palette-compact, palette-rewind, palette-fork, palette-resume, palette-title   the palette: what the view's own commands do
//	palette-harness-args, palette-model-args, palette-title-args   the palette: the arguments those commands take
//	title-is       the conversation's title: the notice of /title alone
//	title-none, titled, title-unsupported               notices of /title: no title yet, renamed, a host too old for it
//	not-titled     the reason: the notice of a /title that failed
//	palette-copy-ref none: the palette: what /copy-ref does
//	ref-copied     the conversation's reference: the notice of /copy-ref
//	copy-ref-usage none: the notice of a /copy-ref with arguments
//	palette-keys, palette-quit   none: the palette: what /keys and /q do
//	palette-none   none: the palette: no command matches
//	keys-title     none: the title of the list of every key (? and f1, /keys)
//	keys-group     the group: modes, insert, normal, transcript, folds, search, agents, questions, pickers or commands: its heading in that list
//	keys-modes, keys-insert, keys-normal, keys-transcript, keys-folds, keys-search, keys-agents, keys-questions, keys-pickers, keys-commands   none: the keys of those groups of that list
//	keys-usage     none: the notice of /keys with arguments
//	model-title    the harness's name: the model picker of /model
//	model-current, model-none                           that picker: the model in use, no model listed
//	model-usage, compact-usage                          notices of /model and /compact with the wrong arguments
//	no-model       the harness's name, the model asked for: the notice of a model the harness did not list
//	no-effort      the model, the effort asked for, the efforts it takes (joined): the notice of an effort it does not take
//	not-set, not-compacted                              notices: the reason a /model or a /compact failed
//	not-offered    the harness's name, the command: the notice of a command the harness does not offer
//	compact-busy   the harness's name: the notice of a /compact refused while a turn runs
//	status-compacting none: the status bar while a compaction is asked for or runs
//	queue-queued, queue-steered                         the list above the composer: a queued and a steered message
//	queue-more     the number of messages the list has no room for
//	retrying       the harness's name, the attempt and the most attempts ("" when not known), its text: the toast of a retry
//	turn-failed-hint the hint of the failure's kind: the row at the end of a failed turn whose kind is known, and its notice
//	hint-auth      the harness's name: the hint of a turn that failed for the login
//	hint-limit     the time the usage limit resets ("" when not known): the hint of a turn that failed for it
//	hint-overloaded, hint-context, hint-network         none: the hints of a turn that failed for an overloaded API, a full context, the network
//	limit-until    the time the usage limit resets ("" when not known): the status bar while it is reached
//	limit-used     the share of the usage limit used, in percent ("" when only the harness says it is high): the status bar while it is high
//	limit-reset    the harness's name: the notice of a usage limit whose reset has come
//	not-installed  the harness's name: a harness that could not be started because its program is not on PATH
//	too-old        the harness's name, its version and the oldest supported ("" when not known): a harness that could not be started because it is too old
//	no-completion  the harness's name: the notice of a harness that does not complete paths
//	not-completed  the reason: the notice of a completion of paths that failed
//	image-chip     the image's file name: the chip of an attached image in the composer
//	image-limit    the most images a message takes: the notice of an image past them
//	image-too-large the most MiB an image may have: the notice of a clipboard image past them
//	no-clipboard, clipboard-empty, clipboard-no-image   notices of ctrl+v
//	clipboard-failed the reason: the notice of a clipboard that could not be read
//	mcp-failed     the harness's name, its reason: the notice of a devtools MCP server that did not start
//	mcp-local      the reason: the note before a result of devtools ai mcp that ran without its conversation
//	mcp-no-endpoint none: that reason when the conversation has no endpoint
//	mcp-no-write   the tool and the reason: a tool that is not read-only (a spawn, a send, an interrupt) refused by devtools ai mcp that cannot reach its conversation
//	no-view        the conversation's id: the first line devtools ai host writes to its log
func AI(kind string, args ...string) string {
	arg := func(i int) string { return need("AI", kind, args, i) }
	if hs, ok := aiHints[kind]; ok {
		return JoinHints(hs)
	}
	switch kind {
	case "placeholder":
		return "Write a message"
	case "placeholder-busy":
		return "Queue a message for after this turn"
	case "placeholder-ended":
		return "The conversation has ended."
	case "placeholder-lost":
		return "The connection to the conversation was lost."
	case "mode":
		switch arg(0) {
		case "insert":
			return "insert"
		case "normal":
			return "normal"
		case "transcript":
			return "transcript"
		case "visual":
			return "visual"
		}
		panic("ui.AI: unknown mode " + strconv.Quote(arg(0)))
	case "harness":
		return harnessName(arg(0))
	case "effort":
		return oneLine(arg(0)) + " effort"
	case "context":
		return arg(0) + "% context"
	case "queued":
		return count(arg(0)) + " queued"
	case "status-ended":
		return "ended"
	case "activity-thinking":
		return "thinking"
	case "activity-writing":
		return "writing"
	case "new-below":
		return count(arg(0)) + " new"
	case "ended-crash":
		if r := strings.TrimSpace(oneLine(arg(1))); r != "" {
			return harnessName(arg(0)) + " exited unexpectedly: " + r
		}
		return harnessName(arg(0)) + " exited unexpectedly"
	case "ended-clean":
		return "The conversation ended here."
	case "ended-lost":
		return "The connection to the conversation was lost here."
	case "thinking":
		return "Thinking"
	case "compacted":
		return "Conversation compacted"
	case "compacting":
		return "Compacting the conversation…"
	case "compact-failed":
		return "Compacting the conversation failed"
	case "compact-interrupted":
		return "Compacting the conversation was interrupted"
	case "compact-skipped":
		return "Conversation not compacted"
	case "compacted-how":
		var parts []string
		switch arg(0) {
		case "manual":
			parts = append(parts, "manual")
		case "auto":
			parts = append(parts, "automatic")
		}
		if n, err := strconv.ParseInt(arg(1), 10, 64); err == nil && n > 0 {
			parts = append(parts, AITokens(n)+" before")
		}
		if len(parts) == 0 {
			return "Conversation compacted"
		}
		return "Conversation compacted (" + strings.Join(parts, ", ") + ")"
	case "continued-from":
		return "Continues " + oneLine(arg(0))
	case "forked-from":
		return "Forked from " + oneLine(arg(0))
	case "note-from-devtools":
		// The label of a message devtools queued into the conversation
		// itself: the note of a spawned conversation's finished turn.
		return "Note from devtools"
	case "plan":
		return "Plan"
	case "omitted":
		if arg(0) == "1" {
			return "1 earlier item is not shown"
		}
		return count(arg(0)) + " earlier items are not shown"
	case "tool-command":
		return "Run"
	case "tool-add":
		return "Write"
	case "tool-update":
		return "Edit"
	case "tool-delete":
		return "Delete"
	case "tool-move":
		return "Move"
	case "tool-search":
		return "Search"
	case "tool-agent":
		return "Agent"
	case "more-files":
		return "and " + count(arg(0)) + " more"
	case "interrupted":
		return "interrupted"
	case "declined":
		return "declined"
	case "failed":
		return "failed"
	case "exit":
		return "exit " + arg(0)
	case "more-lines":
		return plural(arg(0), "more line", "more lines")
	case "question":
		return "Question"
	case "question-of":
		return "Question " + arg(0) + " of " + arg(1)
	case "other":
		return "Other"
	case "other-hint":
		return "Type your own answer"
	case "answer":
		return "Answer"
	case "approval":
		return harnessName(arg(0)) + " asks for approval"
	case "approval-agent":
		return harnessName(arg(0)) + " asks for approval in " + oneLine(arg(1))
	case "approval-subagent":
		return harnessName(arg(0)) + " asks for approval in a subagent"
	case "elicitation":
		return oneLine(arg(0)) + " asks for input"
	case "card-agent":
		return "in " + oneLine(arg(0))
	case "card-subagent":
		return "in a subagent"
	case "card-waiting":
		return "+" + count(arg(0)) + " waiting"
	case "card-decline":
		return "Decline"
	case "card-decline-hint":
		return "Why, optional; the model reads it"
	case "card-decline-ask":
		return "Decline this request? The turn goes on."
	case "card-no-decline":
		return "This request offers no way to decline it"
	case "card-gone-exited":
		return harnessName(arg(0)) + " exited; this request can no longer be answered."
	case "card-gone-ended":
		return "The conversation has ended; this request can no longer be answered."
	case "card-gone":
		return "This request can no longer be answered: " + oneLine(arg(0))
	case "fold-steps":
		return plural(arg(0), "step", "steps")
	case "fold-more":
		return "+" + count(arg(0)) + " more"
	case "fold-read":
		return count(arg(0)) + " read"
	case "fold-commands":
		return plural(arg(0), "command", "commands")
	case "fold-tools":
		return plural(arg(0), "tool", "tools")
	case "fold-web":
		return plural(arg(0), "web search", "web searches")
	case "fold-agents":
		return plural(arg(0), "agent", "agents")
	case "fold-failed":
		return count(arg(0)) + " failed"
	case "fold-files":
		return plural(arg(0), "file", "files")
	case "fold-lines":
		return "+" + count(arg(0)) + " −" + count(arg(1))
	case "item-cut":
		return "Cut to fit the connection"
	case "item-loading":
		return "Loading the whole card…"
	case "not-loaded":
		return "Not loaded whole: " + oneLine(arg(0))
	case "interrupted-turn":
		return "Interrupted"
	case "queue-dropped":
		return "Interrupted, and the queued messages were dropped"
	case "command-dropped":
		return "Not run: " + oneLine(arg(0)) + " was queued for the harness before the switch, and only that harness runs it."
	case "ended":
		return "The conversation has ended."
	case "turn-failed":
		if r := strings.TrimSpace(oneLine(arg(0))); r != "" {
			return "The turn failed: " + r
		}
		return "The turn failed"
	case "not-sent":
		return "Not sent: " + oneLine(arg(0))
	case "not-answered":
		return "Not answered: " + oneLine(arg(0))
	case "not-interrupted":
		return "Not interrupted: " + oneLine(arg(0))
	case "stalled":
		return "No output from " + harnessName(arg(0)) + " for " + arg(1) + "; ctrl+c to interrupt"
	case "retry-stalled":
		return harnessName(arg(0)) + " has been retrying for " + arg(1) + " and may never get through; ctrl+c to interrupt"
	case "status-stalled":
		return "no output for " + arg(0)
	case "status-retry-stalled":
		return "retrying for " + arg(0)
	case "interrupt-stuck":
		return harnessName(arg(0)) + " did not stop; ctrl+c again to end it"
	case "resumed":
		// The harness, and how it ended: its exit code, or else the
		// signal that ended it, either "" when not known.
		switch {
		case arg(1) != "":
			return harnessName(arg(0)) + " exited (code " + oneLine(arg(1)) + "); resumed the session"
		case arg(2) != "":
			return harnessName(arg(0)) + " exited (" + oneLine(arg(2)) + "); resumed the session"
		}
		return harnessName(arg(0)) + " exited; resumed the session"
	case "restarted":
		return "Ended " + harnessName(arg(0)) + "; resumed the session"
	case "cut-back":
		return oneLine(arg(0)) + ". What it was working on is back in the composer, not sent again."
	case "provisional":
		return harnessName(arg(0)) + " is newer than devtools was tested with; some things may not show."
	case "unreadable":
		return harnessName(arg(0)) + " sent something devtools could not read."
	case "harness-notice":
		return harnessName(arg(0)) + ": " + oneLine(arg(1))
	case "title":
		return "devtools ai"
	case "resume-hint":
		return "Resume this conversation with devtools ai resume " + arg(0)
	case "no-view":
		return "Conversation " + arg(0) + " goes on without a view. devtools ai resume " + arg(0) + " shows it."
	case "not-an-id":
		return oneLine(arg(0)) + " is not a conversation id."
	case "busy":
		return "Conversation " + arg(0) + " is open in another devtools ai. Close it there first."
	case "busy-no-endpoint":
		return "Conversation " + arg(0) + " is open in another devtools ai, which cannot be attached to: " +
			"its socket path would be too long. Close it there first."
	case "goes-on":
		return "Conversation " + arg(0) + " goes on without this view."
	case "lost":
		return "The connection to conversation " + arg(0) + " was lost; it may go on without this view."
	case "no-record":
		return "There is no conversation " + arg(0) + " on this machine."
	case "no-harness":
		return "There is no harness " + oneLine(arg(0)) + ". Use claude or codex."
	case "not-started":
		return harnessName(arg(0)) + " could not be started: " + oneLine(arg(1))
	case "switched":
		if m := oneLine(arg(1)); m != "" {
			return harnessName(arg(0)) + " takes over with " + m
		}
		return harnessName(arg(0)) + " takes over"
	case "switched-carried":
		// The divider, then what the switch carried: the turns whole,
		// those a summary stands for, those left out, the size of the
		// carried text against its budget in tokens, and whether the
		// summary failed ("1" or "").
		parts := []string{AI("switched", arg(0), arg(1)), "carried " + plural(arg(2), "turn", "turns")}
		var more []string
		if n, _ := strconv.Atoi(arg(3)); n > 0 {
			more = append(more, count(arg(3))+" summarized")
		}
		if n, _ := strconv.Atoi(arg(4)); n > 0 {
			more = append(more, count(arg(4))+" dropped")
		}
		if len(more) > 0 {
			parts[1] += " (" + strings.Join(more, ", ") + ")"
		}
		tokens, _ := strconv.ParseInt(arg(5), 10, 64)
		if budget, _ := strconv.ParseInt(arg(6), 10, 64); budget > 0 {
			parts = append(parts, strings.TrimSuffix(AITokens(tokens), " tokens")+" of "+AITokens(budget))
		}
		if arg(7) != "" {
			parts = append(parts, "the summary failed")
		}
		return strings.Join(parts, " · ")
	case "model-set":
		// The note of a /model in the middle of a segment: the model, and
		// its effort ("" when the harness reports none).
		if e := oneLine(arg(1)); e != "" {
			return oneLine(arg(0)) + ", " + e + " effort from here on"
		}
		return oneLine(arg(0)) + " from here on"
	case "summarizing":
		return "Summarizing the " + plural(arg(0), "oldest turn", "oldest turns") + " for the switch…"
	case "status-summarizing":
		return "summarizing for the switch"
	case "summary-failed":
		return "No summary for the switch, so the oldest turns are dropped: " + oneLine(arg(0))
	case "child-waits":
		if t := oneLine(arg(0)); t != "" {
			return "The spawned conversation " + t + " waits for you"
		}
		return "A spawned conversation waits for you"
	case "agent-waits":
		if t := oneLine(arg(0)); t != "" {
			return "The agent " + t + " waits for you"
		}
		return "An agent waits for you"
	case "picker-title":
		return "Switch harness"
	case "picker-default":
		return "its default model"
	case "picker-last":
		return "the model it used last"
	case "picker-current":
		return "runs now"
	case "picker-listing":
		return "Listing the models…"
	case "ask-title":
		return "Switch to " + harnessName(arg(0))
	case "ask-text":
		return "A turn is running. Wait for it to end, or interrupt it?"
	case "ask-wait":
		return "Wait for the turn"
	case "ask-interrupt":
		return "Interrupt it"
	case "switching":
		return "Switching to " + harnessName(arg(0)) + "…"
	case "not-switched":
		return "Not switched: " + oneLine(arg(0))
	case "no-models":
		return "The models could not be listed: " + oneLine(arg(0))
	case "same-harness":
		return "The conversation runs on " + harnessName(arg(0)) + " already."
	case "switching-already":
		return "A switch of harness is running already."
	case "rewind-confirm":
		return "Press r again to rewind to before this message; it and every turn after it leave the conversation."
	case "rewind-how":
		return "Move to a message and press r twice to rewind to before it, or f to fork there."
	case "rewound":
		return "Rewound. The files the turns changed stay as they are."
	case "not-rewound":
		return "Not rewound: " + oneLine(arg(0))
	case "not-forked":
		return "Not forked: " + oneLine(arg(0))
	case "rewind-usage":
		return "Use /rewind alone, then choose the message."
	case "fork-usage":
		return "Use /fork alone to fork the whole conversation, or f on a message to fork before it."
	case "cut-agent":
		return "An agent's conversation cannot be rewound or forked here."
	case "cut-ended":
		return "The conversation has ended; resume it to rewind or fork it."
	case "cut-nested":
		return "Go back to the conversation to rewind or fork it."
	case "cut-no-message":
		return "There is no message of yours here."
	case "cut-busy":
		return "A turn runs; wait for it, or interrupt it first."
	case "cut-unsupported":
		return "This conversation cannot be rewound or forked."
	case "harness-usage":
		return "Use /harness to choose, or /harness claude|codex [model]."
	case "resume-title":
		return "Resume a conversation"
	case "resume-placeholder":
		return "Type to search the titles and messages"
	case "searching":
		return "Searching…"
	case "scope":
		switch arg(0) {
		case "worktree", "project", "directory", "all", "machines":
			return arg(0)
		}
		panic("ui.AI: unknown scope " + strconv.Quote(arg(0)))
	case "remote-pick":
		// Read and resume stay on the machine that has the conversation:
		// devtools ai resume takes the id of the conversation there.
		// The picker of devtools ai resume shows the two parts
		// on lines of their own, so that a wrap keeps the command whole.
		return AI("remote-pick-on", arg(0)) + " " + AI("remote-pick-run", arg(1))
	case "remote-pick-on":
		return "On " + oneLine(arg(0)) + ", run there:"
	case "remote-pick-run":
		return "devtools ai resume " + oneLine(arg(0))
	case "badge":
		switch arg(0) {
		case "claude", "codex":
			return arg(0)
		}
		return oneLine(arg(0))
	case "found":
		return plural(arg(0), "conversation", "conversations")
	case "found-more":
		return "The newest " + count(arg(0)) + " are shown; type to narrow the search."
	case "found-next":
		return "The newest " + count(arg(0)) + " are shown; going down past the last shows more."
	case "loading-more":
		return "Loading more…"
	case "resume-usage":
		return "Use /resume alone, then choose the conversation."
	case "no-search":
		return "Conversations cannot be searched here."
	case "children-title":
		return "Spawned"
	case "children-more":
		return "and " + count(arg(0)) + " more"
	case "children-failed":
		return "The spawned conversations could not be listed: " + oneLine(arg(0))
	case "not-attached":
		return "The conversation could not be opened: " + oneLine(arg(0))
	case "no-attach":
		return "spawned conversations cannot be opened here"
	case "not-attachable":
		return "conversation " + arg(0) + " is not running, or cannot be attached to"
	case "child-title":
		return oneLine(arg(0))
	case "child-of":
		return "spawned by " + oneLine(arg(0))
	case "tool-workflow":
		return "Workflow"
	case "agent-title":
		// The type of an agent, when it has one, before its task.
		switch {
		case strings.TrimSpace(arg(0)) == "":
			return oneLine(arg(1))
		case strings.TrimSpace(arg(1)) == "":
			return oneLine(arg(0))
		}
		return oneLine(arg(0)) + ": " + oneLine(arg(1))
	case "agent-tools":
		return plural(arg(0), "tool", "tools")
	case "agent-background":
		return "background"
	case "agent-open":
		return "open"
	case "agents-title":
		return "Agents"
	case "agent-running":
		return "running"
	case "agent-done":
		return "done"
	case "agent-failed":
		return "failed"
	case "agent-interrupted":
		return "interrupted"
	case "agent-done-in":
		return "done in " + arg(0)
	case "agent-failed-with":
		return "failed: " + oneLine(arg(0))
	case "agent-missing":
		return "The transcript of this agent cannot be found yet, or is gone."
	case "agent-unsupported":
		return "This conversation cannot show what its agents did."
	case "agent-unreadable":
		return "The agent's transcript could not be read: " + oneLine(arg(0))
	case "agent-empty":
		return "The agent has not done anything yet."
	case "workflow-empty":
		return "No agent of this workflow has started yet."
	case "phase-count", "agent-of":
		return arg(0) + " of " + arg(1)
	case "needs-you":
		return "needs you"
	case "copied":
		return "Copied " + plural(arg(0), "line", "lines")
	case "ref-copied":
		return "Copied " + arg(0) + ". Paste it into a message to another conversation."
	case "copy-ref-usage":
		return "Use /copy-ref alone to copy a reference to this conversation."
	case "copy-cut":
		return "The selection is over 1 MiB: only its first 1 MiB was copied."
	case "nothing-selected":
		return "Nothing is selected."
	case "search-label":
		return "Find"
	case "search-placeholder":
		return "type to search the transcript"
	case "search-count":
		return count(arg(0)) + " of " + count(arg(1))
	case "search-count-more":
		return count(arg(0)) + " of " + count(arg(1)) + " so far"
	case "search-none":
		return "no matches"
	// devtools ai list, search and read
	case "col-title":
		return "title"
	case "col-harnesses":
		return "harness"
	case "col-updated":
		return "updated"
	case "col-place":
		return "place"
	case "col-ref":
		return "ref"
	case "col-machine":
		return "machine"
	case "untitled":
		return "(untitled)"
	case "none-found":
		return "No conversations found."
	case "more-found":
		return "Only the newest " + count(arg(0)) + " are shown; --limit shows up to " + count(arg(1)) + "."
	case "source":
		if arg(0) == "devtools" {
			return "devtools ai"
		}
		return harnessName(arg(0))
	case "notice-failed":
		return "The conversations of " + AI("source", arg(0)) + " could not be listed: " + oneLine(arg(1))
	case "notice-cut":
		return "Some conversations of " + AI("source", arg(0)) + " may be missing: " + oneLine(arg(1))
	case "notice-skipped":
		return "The conversations of " + AI("source", arg(0)) + " were not searched."
	case "machine-skipped":
		return oneLine(arg(0)) + " skipped: " + skipPhrase(arg(0), arg(1), arg(2))
	case "more-notices":
		if arg(0) == "1" {
			return "1 more notice; a taller window shows it."
		}
		return arg(0) + " more notices; a taller window shows them."
	case "machine-notice":
		return oneLine(arg(0)) + ": " + arg(1)
	case "machine-here":
		// this machine's name in a table that also has a machine line of
		// that name
		return oneLine(arg(0)) + " (this one)"
	case "no-machines":
		return "The config has no machine lines: only this machine was searched."
	case "machines-scope":
		return "--machines searches every directory of every machine: it goes with --scope all only."
	case "bad-search":
		return "The search is not one devtools ai can answer: " + oneLine(arg(0))
	case "not-listed":
		return "The conversations could not be listed: " + oneLine(arg(0))
	case "no-scope":
		return "There is no scope " + oneLine(arg(0)) + ". Use worktree, project, directory or all."
	case "dir-scope":
		return "--dir goes with --scope directory only."
	case "no-project":
		return oneLine(arg(0)) + " is not inside a project. Use --scope directory or --scope all."
	case "bad-limit":
		return "--limit takes a number from 1 to " + count(arg(0)) + "."
	case "no-query":
		return "Give the text to search for: devtools ai search <query>."
	case "not-a-ref":
		return oneLine(arg(0)) + " is not a conversation. Use the id devtools ai prints, or devtools:<id>."
	case "machines-archive":
		return "--archived lists the archive of this machine: it does not go with --machines."
	case "archived":
		return "Archived " + plural(arg(0), "conversation", "conversations") + "."
	case "unarchived":
		return "Took " + plural(arg(0), "conversation", "conversations") + " out of the archive."
	case "not-archived":
		return "The archive could not be changed: " + oneLine(arg(0))
	case "bad-days":
		return "--days takes a number from 1 to " + count(arg(0)) + "."
	case "no-cleanup":
		return "No cleanup period is set: give --days, or put ai-cleanup <days> in the config."
	case "not-cleaned":
		return "The conversations could not all be cleaned up: " + oneLine(arg(0))
	case "cleaned":
		return "Removed " + plural(arg(0), "conversation", "conversations") + " unchanged for " + plural(arg(1), "day", "days") + "."
	case "would-clean":
		return "Would remove " + plural(arg(0), "conversation", "conversations") + " unchanged for " + plural(arg(1), "day", "days") + "."
	case "cleanup-busy":
		return "Kept " + plural(arg(0), "running conversation", "running conversations") + "."
	case "archive-title":
		return "Archived conversations"
	case "pick-archived":
		return "Archived; ctrl+o shows the archive."
	case "pick-unarchived":
		return "Back in the history."
	case "pick-archive-remote":
		return "A conversation of another machine is archived there."
	case "no-archive":
		return "Conversations cannot be archived here."
	case "pick-delete-confirm":
		if t := oneLine(arg(0)); t != "" {
			return "Delete " + t + " and its files for good? Press alt+x again; any other key keeps it."
		}
		return "Delete this conversation and its files for good? Press alt+x again; any other key keeps it."
	case "pick-deleted":
		return "Deleted."
	case "pick-delete-remote":
		return "A conversation of another machine is deleted there."
	case "pick-delete-foreign":
		return "Only a conversation of devtools ai is deleted here; Claude Code and Codex keep their own."
	case "pick-delete-live":
		return "It runs: stop it before deleting it."
	case "no-delete":
		return "Conversations cannot be deleted here."
	case "not-deleted":
		return "It could not be deleted: " + oneLine(arg(0))
	case "preview-none":
		return "No preview: only a conversation of devtools ai of this machine has one."
	case "preview-loading":
		return "Loading the preview…"
	case "preview-failed":
		return "The preview could not be read: " + oneLine(arg(0))
	case "preview-empty":
		return "No messages yet."
	case "preview-you":
		return "You"
	case "preview-agent":
		return "Agent"
	case "no-mode":
		return "There is no mode " + oneLine(arg(0)) + ". Use summary or transcript."
	case "bad-from-turn":
		return "--from-turn takes a turn number, 0 or more."
	case "bad-max-bytes":
		return "--max-bytes takes a number from 1 to " + count(arg(0)) + "."
	case "not-read":
		return oneLine(arg(0)) + " could not be read: " + oneLine(arg(1))
	case "read-you":
		return "You"
	case "read-no-turns":
		return "The conversation has no messages from here."
	case "read-more":
		// The command that goes on: the ref, the next turn, and the mode,
		// the byte budget and, when arg(4) is "json", --json of the read
		// that was cut, so that the next page reads as this one did.
		more := "More follows: devtools ai read " + oneLine(arg(0)) + " --mode " + oneLine(arg(2)) +
			" --from-turn " + arg(1) + " --max-bytes " + arg(3)
		if arg(4) == "json" {
			more += " --json"
		}
		return more
	case "read-turn-cut":
		return "The last turn was longer than --max-bytes and was cut; a larger --max-bytes, up to " + arg(0) + ", gives more of it."
	case "read-turn-cut-max":
		return "The last turn was longer than the most a read gives, " + arg(0) + " bytes, and was cut."
	case "read-cut":
		return "Part of the conversation was too long to read; its earliest or latest turns may be missing."
	case "mcp-local":
		return "Note: devtools could not reach this conversation (" + oneLine(arg(0)) + "), so this tool ran on its own, as for a harness outside devtools ai."
	case "mcp-no-endpoint":
		return "it has no endpoint"
	case "mcp-no-write":
		return "devtools could not reach this conversation (" + oneLine(arg(1)) + "), so it cannot run " + oneLine(arg(0)) +
			" for it: a spawn records the conversation that spawned it and counts its depth and its children, and a send or an interrupt reaches only the conversations it spawned."
	case "mcp-no-local":
		return "devtools could not reach this conversation (" + oneLine(arg(0)) + "), and the tools cannot run on their own either: " + oneLine(arg(1))
	case "mcp-failed":
		return "The devtools tools did not start in " + harnessName(arg(0)) + ": " + oneLine(arg(1))
	case "palette-harness":
		return "Switch to another harness, or choose one and its model"
	case "palette-harness-args":
		return "[claude|codex] [model]"
	case "palette-model":
		return "Set the model and the effort of the next turns"
	case "palette-model-args":
		return "[model] [effort]"
	case "palette-compact":
		return "Compact the conversation's context"
	case "palette-rewind":
		return "Rewind to before a message"
	case "palette-fork":
		return "Fork the conversation into a new one"
	case "palette-title":
		return "Rename the conversation, or show its title"
	case "palette-title-args":
		return "[title]"
	case "title-is":
		return "Title: " + oneLine(arg(0))
	case "title-none":
		return "The conversation has no title yet; /title <title> gives it one."
	case "titled":
		return "Renamed."
	case "title-unsupported":
		return "This conversation's devtools ai is older than /title; resume it in a newer one to rename it."
	case "not-titled":
		return "Not renamed: " + oneLine(arg(0))
	case "palette-resume":
		return "Resume another conversation"
	case "palette-copy-ref":
		return "Copy a reference to this conversation"
	case "palette-keys":
		return "List every key"
	case "palette-quit":
		return "Quit, or go back from a view in place"
	case "palette-none":
		return "No command matches; enter sends the text as typed."
	case "keys-title":
		return "Keys"
	case "keys-usage":
		return "Use /keys alone."
	case "keys-group":
		switch arg(0) {
		case "modes":
			return "Modes"
		case "insert":
			return "Composer: insert"
		case "normal":
			return "Composer: normal"
		case "transcript":
			return "Transcript"
		case "folds":
			return "Folds"
		case "search":
			return "Search"
		case "agents":
			return "Agents"
		case "questions":
			return "Questions"
		case "pickers":
			return "Pickers"
		case "commands":
			return "Commands"
		}
		panic("ui.AI: unknown group of keys " + strconv.Quote(arg(0)))
	case "model-title":
		return "Model of " + harnessName(arg(0))
	case "model-current":
		return "in use"
	case "model-none":
		return "No models were listed; /model <model> [effort] sets one by name."
	case "model-usage":
		return "Use /model to choose, or /model <model> [effort]."
	case "compact-usage":
		return "Use /compact alone."
	case "no-model":
		return harnessName(arg(0)) + " has no model " + oneLine(arg(1)) + "."
	case "no-effort":
		return oneLine(arg(0)) + " has no effort " + oneLine(arg(1)) + "; it takes " + oneLine(arg(2)) + "."
	case "effort-needed":
		return oneLine(arg(0)) + " does not take the effort in use, " + oneLine(arg(1)) + "; choose one of " + oneLine(arg(2)) + "."
	case "not-set":
		return "The model was not set: " + oneLine(arg(0))
	case "not-compacted":
		return "Not compacted: " + oneLine(arg(0))
	case "not-offered":
		return harnessName(arg(0)) + " does not offer " + oneLine(arg(1)) + "."
	case "compact-busy":
		return harnessName(arg(0)) + " compacts only between turns; try again once this one has ended."
	case "status-interrupting":
		return "interrupting"
	case "status-compacting":
		return "compacting"
	case "queue-queued":
		return "queued"
	case "queue-steered":
		return "steered"
	case "queue-more":
		return "and " + count(arg(0)) + " more"
	case "queue-edit":
		return "The queued message is back in the composer"
	case "queue-dropped-one":
		return "Dropped the queued message"
	case "queue-gone":
		return "That message has gone to the harness already"
	case "queue-steered-kept":
		return "A steered message is with the harness already and can't be taken back"
	case "queue-empty":
		return "No message is queued"
	case "not-unqueued":
		return "Not taken back: " + oneLine(arg(0))
	case "agent-stop-confirm":
		return "Press x again to stop " + oneLine(arg(0)) + "; the turn and the other agents go on."
	case "agent-stopping":
		return "Asked " + harnessName(arg(0)) + " to stop " + oneLine(arg(1))
	case "agent-stops":
		return "stopping"
	case "agent-not-running":
		return "That agent is not running"
	case "agent-stop-unsupported":
		return "Can't stop agents on " + harnessName(arg(0))
	case "agent-stop-child":
		return "x stops an agent of the harness; open the spawned conversation to interrupt it"
	case "agent-stop-nested":
		return "Only an agent the conversation started can be stopped; this one runs inside another agent"
	case "not-stopped":
		return "Not stopped: " + oneLine(arg(0))
	case "unqueue-unsupported":
		return "the conversation runs on an older devtools ai, which cannot take queued messages back"
	case "retrying":
		text := harnessName(arg(0)) + " retries a failed request"
		switch n, most := arg(1), arg(2); {
		case n != "" && most != "":
			text += " (attempt " + n + " of " + most + ")"
		case n != "":
			text += " (attempt " + n + ")"
		}
		if t := oneLine(arg(3)); t != "" {
			text += ": " + t
		}
		return text
	case "turn-failed-hint":
		return "The turn failed. " + oneLine(arg(0))
	case "hint-auth":
		return harnessName(arg(0)) + " is not logged in, or its login expired: run " + loginCommand(arg(0)) + ", then try again."
	case "hint-limit":
		if c := oneLine(arg(0)); c != "" {
			return "The usage limit is reached; it resets at " + c + "."
		}
		return "The usage limit is reached; try again once it resets."
	case "hint-overloaded":
		return "The API is overloaded; try again shortly."
	case "hint-context":
		return "The conversation no longer fits the model's context: /compact it, or rewind to an earlier message."
	case "hint-network":
		return "The API could not be reached; check the network, then try again."
	case "limit-until":
		if c := oneLine(arg(0)); c != "" {
			return "limited until " + c
		}
		return "limited"
	case "limit-used":
		if p := oneLine(arg(0)); p != "" {
			return "usage " + p + "%"
		}
		return "usage high"
	case "limit-reset":
		return "The usage limit of " + harnessName(arg(0)) + " has reset."
	case "not-installed":
		return harnessName(arg(0)) + " is not installed: no " + programName(arg(0)) + " was found on PATH. Install it, or put it on PATH, then try again."
	case "too-old":
		text := harnessName(arg(0)) + " is older than devtools ai supports"
		if got, least := oneLine(arg(1)), oneLine(arg(2)); got != "" && least != "" {
			text = harnessName(arg(0)) + " " + got + " is older than " + least + ", the oldest devtools ai supports"
		}
		return text + ": " + updateAdvice(arg(0)) + ", then try again."
	case "no-completion":
		return "Path completion is not offered by " + harnessName(arg(0)) + "."
	case "not-completed":
		return "Paths could not be completed: " + oneLine(arg(0))
	case "image-chip":
		return "[image " + oneLine(arg(0)) + "]"
	case "image-limit":
		return "A message takes at most " + arg(0) + " images."
	case "image-too-large":
		return "The image is larger than " + arg(0) + " MiB; it is not attached."
	case "no-clipboard":
		return "No clipboard can be read here."
	case "clipboard-empty":
		return "The clipboard is empty."
	case "clipboard-no-image":
		return "The clipboard holds neither an image nor text."
	case "clipboard-failed":
		return "The clipboard could not be read: " + oneLine(arg(0))
	}
	panic("ui.AI: unknown kind " + strconv.Quote(kind))
}

// harnessName is the name of a harness as the words write it: Claude Code
// and Codex, any other name as it is.
func harnessName(name string) string {
	switch name {
	case "claude":
		return "Claude Code"
	case "codex":
		return "Codex"
	}
	return oneLine(name)
}

// programName is the program a harness runs as, for the advice of one
// that is not installed.
func programName(name string) string {
	switch name {
	case "claude", "codex":
		return name
	}
	return oneLine(name)
}

// loginCommand is the command that logs a harness in.
func loginCommand(name string) string {
	switch name {
	case "claude":
		return "claude auth login"
	case "codex":
		return "codex login"
	}
	return "its login"
}

// updateAdvice is how a harness that is too old is updated.
func updateAdvice(name string) string {
	if name == "claude" {
		return "update it (claude update)"
	}
	return "update it"
}

// AIUpdated is when a conversation of devtools ai list last changed, in
// local time to the minute: "2026-12-10 14:05".
func AIUpdated(t time.Time) string {
	if t.IsZero() {
		return "-"
	}
	return t.Local().Format("2006-01-02 15:04")
}

// AIClock is when something to come happens, as the status bar and the
// advice of devtools ai say it, in local time to the minute: the time
// alone on the day of now ("14:30"), with the day of the week within the
// six days after ("Mon 09:00"), with the date beyond ("Jan 2 09:00"); ""
// for the zero time, which is not known.
func AIClock(at, now time.Time) string {
	if at.IsZero() {
		return ""
	}
	at, now = at.Local(), now.Local()
	y, m, d := at.Date()
	ny, nm, nd := now.Date()
	switch {
	case y == ny && m == nm && d == nd:
		return at.Format("15:04")
	case at.Sub(now) < 6*24*time.Hour:
		return at.Format("Mon 15:04")
	}
	return at.Format("Jan 2 15:04")
}

// AIAgo is how long ago a conversation of the picker last changed, d
// before now: "just now" below a minute, then "5m ago", "3h ago" below a
// day, "4d ago" below 60 days, "5mo ago" below two years and "3y ago";
// "-" for a time not known (a d below zero is a clock that went back,
// and reads "just now").
func AIAgo(d time.Duration, known bool) string {
	if !known {
		return "-"
	}
	day := 24 * time.Hour
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return strconv.Itoa(int(d/time.Minute)) + "m ago"
	case d < day:
		return strconv.Itoa(int(d/time.Hour)) + "h ago"
	case d < 60*day:
		return strconv.Itoa(int(d/day)) + "d ago"
	case d < 730*day:
		return strconv.Itoa(int(d/(30*day))) + "mo ago"
	}
	return strconv.Itoa(int(d/(365*day))) + "y ago"
}

// AIDuration is how long a tool ran or runs: "0.4s" and "9.5s" below ten
// seconds, "42s" below a minute, "3m 04s" below an hour, "1h 02m" above.
func AIDuration(d time.Duration) string {
	d = max(d, 0)
	switch {
	case d < 10*time.Second:
		return strconv.FormatFloat(d.Seconds(), 'f', 1, 64) + "s"
	case d < time.Minute:
		return strconv.Itoa(int(d/time.Second)) + "s"
	case d < time.Hour:
		return fmt.Sprintf("%dm %02ds", int(d/time.Minute), int(d%time.Minute/time.Second))
	}
	return fmt.Sprintf("%dh %02dm", int(d/time.Hour), int(d%time.Hour/time.Minute))
}

// AISpan is a span of time a warning of devtools ai names, such as how
// long a harness has sent nothing, in its largest units and no zero
// ones: "45s", "5m", "1m 30s", "1h", "1h 30m" (seconds left out from an
// hour on). A span of parts of a second, a test's, reads as AIDuration
// has it.
func AISpan(d time.Duration) string {
	d = max(d, 0)
	switch {
	case d%time.Second != 0:
		return AIDuration(d)
	case d < time.Minute:
		return strconv.Itoa(int(d/time.Second)) + "s"
	case d < time.Hour:
		m, s := int(d/time.Minute), int(d%time.Minute/time.Second)
		if s == 0 {
			return strconv.Itoa(m) + "m"
		}
		return fmt.Sprintf("%dm %02ds", m, s)
	}
	h, m := int(d/time.Hour), int(d%time.Hour/time.Minute)
	if m == 0 {
		return strconv.Itoa(h) + "h"
	}
	return fmt.Sprintf("%dh %02dm", h, m)
}

// AIElapsed is how long a turn has run so far, in whole seconds, for the
// status bar, which changes it once a second: "0s" and "42s" below a
// minute, "3m 04s" below an hour, "1h 02m" above. A d below zero (a clock
// that went back) reads "0s".
func AIElapsed(d time.Duration) string {
	d = max(d, 0)
	switch {
	case d < time.Minute:
		return strconv.Itoa(int(d/time.Second)) + "s"
	case d < time.Hour:
		return fmt.Sprintf("%dm %02ds", int(d/time.Minute), int(d%time.Minute/time.Second))
	}
	return fmt.Sprintf("%dh %02dm", int(d/time.Hour), int(d%time.Hour/time.Minute))
}

// AITokens is a count of tokens in the status bar: "950 tokens",
// "12.3k tokens", "1.2M tokens".
func AITokens(n int64) string {
	switch {
	case n < 1000:
		return Number(max(n, 0)) + " tokens"
	case n < 1000000:
		return strconv.FormatFloat(float64(n)/1000, 'f', 1, 64) + "k tokens"
	}
	return strconv.FormatFloat(float64(n)/1000000, 'f', 1, 64) + "M tokens"
}

// AICost is the cost of a conversation in US dollars, as Claude Code
// reports it: "$0.42", and "<$0.01" for less than a cent.
func AICost(usd float64) string {
	if usd < 0.01 {
		return "<$0.01"
	}
	return "$" + strconv.FormatFloat(usd, 'f', 2, 64)
}

// aiHints are the tables of the list of every key of devtools ai (? and
// f1, /keys), by the kind AI and AIHints take: each a key and what it
// does there, each key once in its table, in the order they are listed.
// The views show no key hints of their own: this list is the one place
// that names the keys. A key is written as it is typed: a space separates
// the keys of one line, a key written twice is pressed twice, and a run
// of letters that names no key is typed one letter after another (gg,
// dw, 3w); a slash joins the keys of a pair (up/down), and a dash the
// first and the last of a range of digits (1-9).
var aiHints = map[string][][2]string{
	"keys-modes": {{"esc", "to normal; close"}, {"i a I A o O", "normal to insert"}, {"k", "top line: go up"},
		{"alt+up", "to the transcript"}, {"? f1", "this list"}, {"ctrl+c", "stop/end, clear, quit"},
		{"ctrl+c ctrl+c", "drop the queue too"}, {"alt+e", "edit the last queued"}, {"alt+x", "drop the last queued"},
		{"ctrl+d", "quit, empty draft"}, {":q", "quit"}},
	"keys-insert": {{"enter", "send, or queue"}, {"ctrl+s", "steer into the turn"}, {"shift/alt+enter", "new line"},
		{"/", "commands"}, {"@", "mention a file"}, {"ctrl+v", "paste an image"}, {"home/end", "line start, end"},
		{"ctrl+u", "delete to start"}, {"alt+d", "delete to end"}, {"ctrl+w", "delete a word"}, {"up/down", "earlier messages"},
		{"ctrl+r", "search"}},
	"keys-normal": {{"h l", "left, right"}, {"j k", "down, up a line"}, {"w b e", "word, back, end"}, {"W B E", "the same over blanks"},
		{"0 ^ $", "start, text, end"}, {"gg G", "first, last line"}, {"x X", "delete a character"}, {"dd D", "delete line, to end"},
		{"dw de db d$", "delete a motion"}, {"cw ce cc C", "change a motion"}, {"s S", "change char, line"}, {"rx", "replace with x"},
		{"yy yw y$", "copy a motion"}, {"p P", "put after, before"}, {"u ctrl+r", "undo, redo"}, {"3w 2dd", "counts"},
		{"enter", "send"}, {":", "commands"}, {"/", "search"}},
	"keys-transcript": {{"j k", "down, up a line"}, {"ctrl+d ctrl+u", "half a page"}, {"ctrl+f ctrl+b", "a page"},
		{"pgup/pgdown", "a page, anywhere"}, {"gg G", "top, bottom"}, {"{ }", "prompts"}, {"[ ]", "cards and folds"},
		{"enter l o", "open, enter an agent"}, {"space e", "open or close, whole"}, {"V v", "select lines"}, {"y", "copy"},
		{"rr f", "rewind, fork before"},
		{"i a I A", "to insert"}, {"h esc", "back"}},
	"keys-folds":  {{"zo zc za", "open, close, toggle"}, {"zR zM", "open, close all"}, {"ctrl+o", "last turn, or the row"}},
	"keys-search": {{"/", "search"}, {"enter", "to the match"}, {"up/down", "older, newer"}, {"n N", "next, previous match"}, {"esc", "close"}},
	"keys-agents": {{"ctrl+t", "the list"}, {"ctrl+g", "the running agents"}, {"j k", "choose"}, {"gg G", "first, last"}, {"enter l", "open"}, {"xx", "stop the agent"}, {"h esc", "close; back"}, {"left/right", "sibling agents"}},
	"keys-questions": {{"h l j k", "choose"}, {"1-9", "choose by number"}, {"space", "select one of several"}, {"enter", "answer"},
		{"[ shift+tab", "the question before"}, {"ctrl+x", "decline, with a reason"}},
	"keys-pickers": {{"j k", "choose"}, {"h l", "effort of /model"}, {"ctrl+n ctrl+p", "choose, with a query"}, {"up/down", "choose"},
		{"tab", "scope of /resume"}, {"ctrl+x", "archive in /resume"}, {"alt+x", "delete in /resume"},
		{"ctrl+o", "the archive of /resume"},
		{"enter", "take"}, {"esc", "close"}},
	"keys-commands": {{"ctrl+n ctrl+p", "choose"}, {"tab", "complete"}, {"enter", "run or fill in"}, {"esc", "close"}},
}

// HintGap is the cells between two key hints, as in the chrome's strip.
const HintGap = 3

// AIHints returns the keys of kind (a "keys-" kind of AI): each a key and
// what it does. It panics on a kind that has none, as AI does.
func AIHints(kind string) [][2]string {
	hs, ok := aiHints[kind]
	if !ok {
		panic("ui.AIHints: no hints of kind " + kind)
	}
	return hs
}

// JoinHints is key hints as one line of text: each key, a space and what it
// does, HintGap cells apart; the text a view shows for them.
func JoinHints(hs [][2]string) string {
	var b strings.Builder
	for i, h := range hs {
		if i > 0 {
			b.WriteString(strings.Repeat(" ", HintGap))
		}
		b.WriteString(h[0] + " " + h[1])
	}
	return b.String()
}

// AIDecision is how a view names a decision of an approval or an
// elicitation, spelled as the harness spells it (harness.Request): the
// spellings Claude Code and Codex use get words a person reads, any other
// is shown as it came.
func AIDecision(d string) string {
	switch d {
	case "allow", "accept", "approved":
		return "Allow"
	case "acceptForSession", "approved_for_session":
		return "Allow for this session"
	case "deny":
		return "Deny"
	case "decline":
		return "Decline"
	case "abort":
		return "Stop"
	case "cancel":
		return "Cancel"
	}
	return oneLine(d)
}

// Phone returns the words of devtools pair, printed in a terminal. An
// argument of another program or of the phone is one line already.
func Phone(kind string, args ...string) string {
	arg := func(i int) string { return oneLine(need("Phone", kind, args, i)) }
	switch kind {
	case "scan": // minutes
		return "Scan this with devtools on your iPhone, within " + plural(arg(0), "minute", "minutes") + ". It works once."
	case "scan-text":
		return "Or paste this text there:"
	case "small": // the cells and the lines a code takes
		return "This window is too small for the code, which takes " + arg(0) + " by " + arg(1) + ". Make it larger and run this again, or paste this text into devtools on your iPhone:"
	case "waiting":
		return "Waiting for the phone. ctrl-c ends the pairing."
	case "words": // the phone's name for itself
		return arg(0) + " shows three words. They must be these:"
	case "confirm":
		return "Does the phone show the same words? [y/N] "
	case "paired": // name, the file with the line of its key
		return arg(0) + " is paired. Its key is in " + arg(1) + "."
	case "replaced": // the former name
		return "It was paired as " + arg(0) + " before; that pairing is removed."
	case "remove-hint": // name
		return "devtools pair remove " + arg(0) + " removes it again."
	case "refused":
		return "Nothing was paired."
	case "expired": // the file sshd has to read
		return "No phone came in time; nothing was paired. If the phone could not log in, check that it reaches this machine and that sshd reads " + arg(0) + "."
	case "lost":
		return "The phone went away before you confirmed; nothing was paired. Run devtools pair again for a new code."
	case "second":
		return "The code was used a second time; nothing was paired. Somebody else may have seen it. Run devtools pair again for a new one."
	case "bad-keys":
		return "The phone sent keys that are none; nothing was paired."
	case "bad-proof":
		return "The phone did not prove that it has its key; nothing was paired."
	case "bad-name":
		return "A name is of small letters, digits and -, at most 64."
	case "name-taken": // name
		return arg(0) + " is paired already. Remove it first with devtools pair remove " + arg(0) + ", or choose another name."
	case "too-many": // how many
		return plural(arg(0), "phone is", "phones are") + " paired already, which is the most."
	case "runs-already":
		return "Another devtools pair is waiting for a phone. End it first."
	case "no-terminal":
		return "devtools pair asks you to compare three words, so it needs a terminal."
	case "no-program":
		return "No devtools for the phone to start was found on PATH. Install it, or name it with --program: an absolute path that stays the same after an update, not one in the Nix store."
	case "bad-program": // path
		return arg(0) + " cannot be the program the phone starts: it needs an absolute path outside the Nix store, of letters, digits and . _ + @ - alone."
	case "old-program": // path, what it said
		return arg(0) + " is a build of devtools without devtools pair (" + arg(1) + "). Install this one there first, since the phone starts it."
	case "bad-from":
		return "--from takes addresses, networks and names, separated by commas."
	case "bad-address": // address
		return arg(0) + " is no address."
	case "no-address":
		return "This machine has no address a phone could reach. Name one with --address."
	case "no-sshd": // port, what failed
		return "No sshd with an ed25519 key answers on port " + arg(0) + " of this machine (" + arg(1) + "). The phone needs one: turn it on (on a Mac: Remote Login, in System Settings under Sharing), or name its port with --port."
	case "other-key": // path, port
		return "The sshd on port " + arg(1) + " shows another host key than " + arg(0) + " holds. Name the file of its ed25519 host key with --sshd-key."
	case "bad-key-file": // path
		return arg(0) + " holds no public ed25519 host key."
	case "nix-keys": // the file, the second file
		return arg(0) + " lies in the Nix store, so devtools cannot add a key to it. There are two ways:\n" +
			"- Have sshd read a second file: add " + arg(1) + " to its AuthorizedKeysFile (services.openssh.authorizedKeysFiles in NixOS), make the file once with touch, and run devtools pair again.\n" +
			"- Or carry the keys by hand: in the app choose Pair by Text, and run devtools pair <name> --key with the text it shows."
	case "nix-keys-write": // the file
		return arg(0) + " lies in the Nix store; devtools cannot change it."
	case "bad-code":
		return "That is not the whole text the app shows. Copy it again."
	case "declare": // name
		return "Add this line to the keys that may log in to this machine, as you add any other key, and " + arg(0) + " can connect:"
	case "machine-code":
		return "Then paste this text into the app:"
	case "none":
		return "No phone is paired. devtools pair <name> pairs one."
	case "not-paired": // name
		return "No phone named " + arg(0) + " is paired with this machine."
	case "key-not-paired":
		return "No phone with this key is paired with this machine."
	case "removed": // name
		return arg(0) + " is removed. It can no longer use this machine."
	case "removed-open": // how many channels ended
		return plural(arg(0), "open channel", "open channels") + " of it ended."
	case "left-running": // the pids
		return "These processes of a removed phone may still run: " + arg(0) + ". Remove it again to end them, or end them with kill -9."
	case "left-line": // the file, what failed
		return "Its line is still in " + arg(0) + " (" + arg(1) + "). devtools refuses it whatever the line says; take it out when you can."
	case "left-declared": // the file, the end of the line
		return "Its line is still declared in " + arg(0) + ", which lies in the Nix store. devtools refuses it whatever the line says; take out the line that ends in " + arg(1) + "."
	case "no-machines":
		return "The config names no other machine."
	case "machine-removed": // machine
		return arg(0) + ": removed."
	case "machine-not-paired": // machine
		return arg(0) + ": was not paired there."
	case "machine-old": // machine
		return arg(0) + ": its devtools is older than devtools pair, so it cannot remove a phone. One whose key starts another devtools there can still use it. Update devtools there and try again."
	case "machine-failed": // machine, what failed
		return arg(0) + ": not reached (" + arg(1) + "). Run devtools pair remove there."
	case "machines-left": // names, the phone's name
		return "Not removed on " + arg(0) + ". Run devtools pair remove " + arg(1) + " --machines again when they are reachable; until then devtools pair list names what is open. For a machine that is gone for good, devtools pair remove --forget <machine> " + arg(1) + " stops asking."
	case "machines-left-unknown": // names, the phone's name
		return "Not removed on " + arg(0) + ". This machine never knew the phone, so it does not remember that: run devtools pair remove " + arg(1) + " --machines again when they are reachable."
	case "still-open": // name, day, names, id
		return arg(0) + " was removed here on " + arg(1) + ", but may still use " + arg(2) + ". devtools pair remove --machines " + arg(3) + " removes it there; --forget <machine> in place of --machines gives up on one that is gone for good."
	case "forgotten": // machine, the phone's name
		return arg(0) + " is not asked again to remove " + arg(1) + ". Nothing was removed there: if the machine still runs, " + arg(1) + " can still use it."
	case "not-open": // machine, the phone's name
		return "No removal of a phone named " + arg(1) + " is open on " + arg(0) + ". devtools pair list names those that are."
	case "list": // name, day, id
		return arg(0) + "\tpaired " + arg(1) + "\t" + arg(2)
	}
	panic("ui.Phone: unknown kind " + strconv.Quote(kind))
}
