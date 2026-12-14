package agent

import (
	"strings"
	"unicode/utf8"
)

// The rules of 3.6.1 and 3.6.2 of the plan, as experiment E4 recorded them
// (docs/replace-herdr/experiments/e4-agent-reports.md). E4 ran its automatable
// parts only; every rule below that rests on a part still pending carries the
// word provisional and the id E4.

// identify returns the kind of agent the processes of a pane's foreground
// group show, or "" when none is an agent. When the current kind is still
// present it wins, so a group that holds both kinds does not flip.
func identify(current Kind, group []Proc) Kind {
	if current != "" {
		for _, p := range group {
			if kindOf(p) == current {
				return current
			}
		}
	}
	for _, p := range group {
		if k := kindOf(p); k != "" {
			return k
		}
	}
	return ""
}

// Processes returns the processes of group that the identity table of 3.6.1
// counts as an agent of kind k, in the order of group. A group can hold more
// than one: a wrapper and the program it starts, or a child of the agent.
func Processes(k Kind, group []Proc) []Proc {
	var out []Proc
	for _, p := range group {
		if k != "" && kindOf(p) == k {
			out = append(out, p)
		}
	}
	return out
}

// kindOf applies the identity table to one process.
func kindOf(p Proc) Kind {
	switch {
	case isClaude(p):
		return Claude
	case isCodex(p):
		return Codex
	case isAI(p):
		return AI
	}
	return ""
}

// isClaude is the claude row of the identity table of 3.6.1, widened by E4:
// on NixOS Claude Code runs with the name ".claude-wrapped" (the wrapper's
// exec -a keeps argv[0] ".../bin/claude"), which the planning rule missed.
// The macOS shapes are provisional (E4): no ps of a Mac was recorded; the
// argv[0] rule is what covers a native install whose executable is named
// after its version.
func isClaude(p Proc) bool {
	name := base(p.Name)
	if name == "claude" || name == ".claude-wrapped" {
		return true
	}
	if len(p.Args) > 0 && base(p.Args[0]) == "claude" {
		return true
	}
	if name != "node" && name != "bun" {
		return false
	}
	for _, a := range firstArgs(p.Args, 3) {
		if base(a) == "claude" || strings.Contains(a, "/claude-code/") {
			return true
		}
	}
	return false
}

// isCodex is the codex row of the identity table of 3.6.1. The name
// ".codex-wrapped" with an argv[0] whose base name is "codex" is how the
// Nix wrapper runs it (inferred by E4 from Codex 0.167.0, seen with Codex
// 0.172.0 on NixOS); the other shapes are provisional (E4).
func isCodex(p Proc) bool {
	name := base(p.Name)
	if name == "codex" || name == ".codex-wrapped" || strings.HasPrefix(name, "codex-") {
		return true
	}
	if len(p.Args) > 0 && base(p.Args[0]) == "codex" {
		return true
	}
	if name != "node" {
		return false
	}
	for _, a := range firstArgs(p.Args, len(p.Args)) {
		if base(a) == "codex" || strings.Contains(a, "/codex/") {
			return true
		}
	}
	return false
}

// devtoolsWrapped is the name the Nix wrapper's exec gives devtools, as
// ".claude-wrapped" is Claude Code's. The kernel keeps only the first 15
// bytes of a process name on Linux and 16 on macOS, so its cut forms count
// too, down to 15 bytes.
const devtoolsWrapped = ".devtools-wrapped"

// isAI is the devtools ai row of the identity table (section 6 of
// docs/ai-plan.md): a devtools process that runs a conversation's host
// here, which is devtools ai with no subcommand or with a prompt, and
// devtools ai resume with an id or without one (the conversation picker,
// then the host of the conversation picked, in the same process). The
// process is named devtools or by its
// wrapper, or its argv[0] is devtools (a wrapper that keeps argv[0]).
// Every other devtools ai command (aiCommands) and every other devtools
// command is not an agent: they come and go without a conversation on the
// pane's screen. The harness never shows here: it runs in a session of its
// own, outside the pane's foreground group.
//
// The arguments are read as the command line parser of devtools (cobra)
// reads them, so that what runs a host is matched and nothing else: flags
// may stand anywhere, before "--", and take their value as the next word
// or after "="; the first word that is not a flag is the command, ai, and
// the second, when it is a subcommand of ai, is that; every other word is
// an argument, the words after "--" too. A flag devtools ai does not know,
// and help, end the command before it runs a host. A test of internal/cli
// holds the two together.
func isAI(p Proc) bool {
	name := base(p.Name)
	wrapped := len(name) >= 15 && strings.HasPrefix(devtoolsWrapped, name)
	if name != "devtools" && !wrapped && (len(p.Args) == 0 || base(p.Args[0]) != "devtools") {
		return false
	}
	if len(p.Args) < 2 {
		return false
	}
	var words []string // the words before "--" that are not flags
	var rest []string  // the words after "--"
	aiFlag := false    // a flag of devtools ai itself was given
	args := p.Args[1:]
	for len(args) > 0 {
		a := args[0]
		args = args[1:]
		if a == "--" {
			rest = args
			break
		}
		if !strings.HasPrefix(a, "-") || a == "-" {
			words = append(words, a)
			continue
		}
		name, _, inline := strings.Cut(a, "=")
		switch {
		case rootFlags[name]:
		case aiFlags[name]:
			aiFlag = true
		default:
			return false // unknown, or help: no host
		}
		if !inline {
			if len(args) == 0 {
				return false // a flag without its value
			}
			args = args[1:]
		}
	}
	if len(words) == 0 || words[0] != "ai" {
		return false
	}
	switch {
	case len(words) == 1:
		return true // devtools ai, devtools ai -- <prompt>
	case words[1] == "resume":
		// The flags of devtools ai are not those of its resume.
		return !aiFlag && len(words)-2+len(rest) <= 1
	case aiCommands[words[1]]:
		return false
	}
	return true // devtools ai <prompt>
}

// rootFlags are the flags of every devtools command that take a value
// (cobra's persistent flags of the root command).
var rootFlags = map[string]bool{"--root": true}

// aiFlags are the flags of devtools ai itself that take a value.
var aiFlags = map[string]bool{"--harness": true, "--model": true}

// aiCommands are the subcommands of devtools ai, but resume, that do not
// run a host in the terminal. Only those registered with the command line
// count: a word that is not one is the start of a prompt. Each subcommand
// the plan adds (list, search, read, send, harnesses, mcp, host) goes here
// when it is registered; the test of internal/cli fails until it does.
// devtools ai host runs a host too, but a headless one with no view, which
// reports no status to a pane: it is no agent of the pane it may run in.
// devtools ai search-answer, the server's answer to another machine's
// search, runs no host at all.
var aiCommands = map[string]bool{"list": true, "search": true, "read": true, "archive": true, "unarchive": true, "cleanup": true, "mcp": true, "host": true, "search-answer": true}

// firstArgs returns at most n arguments after argv[0].
func firstArgs(args []string, n int) []string {
	if len(args) < 2 {
		return nil
	}
	args = args[1:]
	if len(args) > n {
		args = args[:n]
	}
	return args
}

// base is the last element of a slash-separated path.
func base(s string) string {
	if i := strings.LastIndexByte(s, '/'); i >= 0 {
		return s[i+1:]
	}
	return s
}

// fromReport maps the state of an OSC 7501 root report (3.6.2): working and
// blocked (any kind) are themselves, everything else (idle, done, clear,
// error, a state nobody knows) is idle; done is derived by the tracker.
func fromReport(r Report) Status {
	switch r.State {
	case "working":
		return Working
	case "blocked":
		return Blocked
	}
	return Idle
}

// fromClaudeTitle is the title row of Claude in 3.6.2, used only while the
// pane has sent no report: a spinner glyph and a space is working, "✳ " is
// idle, and anything else changes nothing (ok false). E4 read the glyphs in
// the Claude Code 2.1.319 bundle ("◐ "/"◑ " while busy, "✳ " otherwise); the
// sequence they come in is provisional (E4), not recorded.
func fromClaudeTitle(title string) (Status, bool) {
	r, rest, ok := firstRune(title)
	if !ok {
		return "", false
	}
	if (isBraille(r) || r >= 0x25d0 && r <= 0x25d3) && strings.HasPrefix(rest, " ") {
		return Working, true
	}
	if r == '✳' && strings.HasPrefix(rest, " ") {
		return Idle, true
	}
	return "", false
}

// fromCodexTitle is the title row of Codex in 3.6.2. The strings ("[ ! ]
// Action Required", the braille frames) are the ones E4 found in the Codex
// 0.167.0 binary; that Codex shows them in this order is provisional (E4).
// Codex reports through OSC 7501 too (E4 part C), but until a recording
// confirms what it sends, the title is its only source (provisional E4).
func fromCodexTitle(title string) Status {
	if r, _, ok := firstRune(title); ok && isBraille(r) {
		return Working
	}
	if strings.Contains(title, "Action Required") {
		return Blocked
	}
	return Idle
}

func isBraille(r rune) bool { return r >= 0x2800 && r <= 0x28ff }

func firstRune(s string) (rune, string, bool) {
	if s == "" {
		return 0, "", false
	}
	r, n := utf8.DecodeRuneInString(s)
	return r, s[n:], true
}

// Rank orders statuses by urgency: blocked 4, done 3, working 2, idle 1,
// unknown 0. A status this package does not know ranks with unknown.
func Rank(s Status) int {
	switch s {
	case Blocked:
		return 4
	case Done:
		return 3
	case Working:
		return 2
	case Idle:
		return 1
	}
	return 0
}

// Rollup is the most urgent of statuses (blocked > done > working > idle >
// unknown); a status this package does not know counts as unknown. It is
// "" when statuses is empty: there is no agent.
func Rollup(statuses []Status) Status {
	var top Status
	for _, s := range statuses {
		if Rank(s) == 0 {
			s = Unknown
		}
		if top == "" || Rank(s) > Rank(top) {
			top = s
		}
	}
	return top
}
