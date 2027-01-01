package ui

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// TestMain is hermetic by construction: internal/ui reads no environment,
// no clock and no file outside testdata.
func TestMain(m *testing.M) {
	os.Exit(m.Run())
}

// assertGolden compares got with testdata/golden/<name>.txt, which holds
// the text and one newline after it. The messages of 5a.9.3 have the text
// layer only, typed from the mockup; it is never written by a test, so this
// helper has no -update. It stands in for golden.Assert of internal/testkit
// (P1-01), which is not merged when this package is written.
func assertGolden(t *testing.T, name, got string) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "golden", name+".txt"))
	if err != nil {
		t.Fatalf("golden %s: %v", name, err)
	}
	want := string(raw)
	got += "\n"
	if got == want {
		return
	}
	gl, wl := strings.Split(got, "\n"), strings.Split(want, "\n")
	for i := 0; i < max(len(gl), len(wl)); i++ {
		var g, w string
		if i < len(gl) {
			g = gl[i]
		}
		if i < len(wl) {
			w = wl[i]
		}
		if g == w {
			continue
		}
		col := 0
		for col < len(g) && col < len(w) && g[col] == w[col] {
			col++
		}
		t.Errorf("golden %s differs in line %d:\n got  %q\n want %q\n       %s^", name, i+1, g, w, strings.Repeat(" ", col))
		return
	}
}

// The machine of the examples of 5a.14 and the backends of 5a.14.6.
const machine = "macmini"

var (
	backends     = []string{"devtools", "tmux", "herdr"}
	capabilities = []string{"machines", "agent-status", "window", "pane-focus", "layout", "detached-open"}
	reasons      = []string{"auth", "login", "host-key", "unreachable", "no-devtools", "no-server", "incompatible", "protocol", "lost"}
)

func TestMachinePhraseForEveryStateAndReason(t *testing.T) {
	long := strings.Repeat("abcdefghij", 10) // 100 cells, the phrase keeps 60
	cases := []struct {
		row     string
		state   string
		p       Problem
		listing bool
		phrase  string
		failed  bool
	}{
		{"online, listing complete", "online", Problem{}, false, "", false},
		{"online, still listing", "online", Problem{}, true, "listing…", false},
		{"connecting", "connecting", Problem{}, false, "connecting…", false},
		{"off", "off", Problem{}, false, "not connected.", false},
		{"unreachable, retrying", "retrying", Problem{Reason: "unreachable", Retry: "retrying"}, false, "not reachable. Retrying.", false},
		{"unreachable, retried when the hub opens", "off", Problem{Reason: "unreachable", Retry: "next-open"}, false, "not reachable. Opening the hub again retries.", false},
		{"auth", "attention", Problem{Reason: "auth", Retry: "in-30s"}, false, "ssh could not log in. Open the hub to try again.", true},
		{"login", "attention", Problem{Reason: "login", Retry: "login"}, false, "needs a new ssh login. Open the hub to log in.", false},
		{"login, retried when the hub opens", "off", Problem{Reason: "login", Retry: "next-open"}, false, "needs a new ssh login. Open the hub to log in.", false},
		{"host-key", "attention", Problem{Reason: "host-key", Retry: "in-30s"}, false, "host key not accepted. Run ssh macmini once and check it.", true},
		{"no-devtools", "attention", Problem{Reason: "no-devtools"}, false, "devtools is not installed there.", true},
		{"no-server", "attention", Problem{Reason: "no-server"}, false, "the devtools server is not running there.", true},
		{"incompatible", "attention", Problem{Reason: "incompatible"}, false, "incompatible. Update devtools on macmini.", true},
		{"protocol", "retrying", Problem{Reason: "protocol", Text: long, Retry: "retrying"}, false, "unexpected answer: " + long[:60], true},
		{"a lost link", "retrying", Problem{Reason: "lost", Retry: "retrying"}, false, "not reachable. Retrying.", false},
	}
	for _, c := range cases {
		phrase, failed := MachinePhrase(machine, c.state, c.p, c.listing)
		if phrase != c.phrase || failed != c.failed {
			t.Errorf("%s: MachinePhrase = %q, %v; want %q, %v", c.row, phrase, failed, c.phrase, c.failed)
		}
	}
	if phrase, _ := MachinePhrase(machine, "retrying", Problem{Reason: "protocol", Text: "a\nb\x1b[2J"}, false); strings.ContainsAny(phrase, "\n\x1b") {
		t.Errorf("a protocol text keeps its control characters: %q", phrase)
	}

	if got := ListPhrase("cut"); got != "list cut at 2,000 rows. Type to narrow it." {
		t.Errorf("list cut: %q", got)
	}
	if got := ListPhrase("incomplete"); got != "scan did not finish. Some worktrees may be missing." {
		t.Errorf("scan incomplete: %q", got)
	}
	if got := LocalPhrase("older"); got != "server is older than this client. Run devtools server restart." {
		t.Errorf("this machine, server older: %q", got)
	}
	if got := LocalPhrase("stopped"); got != "the devtools server stopped. Reconnecting." {
		t.Errorf("this machine, server stopped: %q", got)
	}
	if BannerPaused != "Typing is paused." {
		t.Errorf("the banner's sentence is %q", BannerPaused)
	}
}

func TestReasonWordForEveryReason(t *testing.T) {
	want := map[string]string{
		"auth":         "auth",
		"login":        "login",
		"host-key":     "host key",
		"unreachable":  "unreachable",
		"no-devtools":  "no devtools",
		"no-server":    "no server",
		"incompatible": "incompatible",
		"protocol":     "protocol",
		"lost":         "lost",
	}
	for _, r := range reasons {
		if got := ReasonWord(r); got != want[r] {
			t.Errorf("ReasonWord(%q) = %q, want %q", r, got, want[r])
		}
	}
}

func TestRollupWordSingularAndPlural(t *testing.T) {
	cases := []struct {
		status string
		n      int
		want   string
	}{
		{"blocked", 1, "needs you"},
		{"blocked", 2, "need you"},
		{"blocked", 12, "need you"},
		{"done", 1, "done"},
		{"done", 3, "done"},
		{"working", 1, ""},
		{"working", 4, ""},
		{"idle", 2, ""},
	}
	for _, c := range cases {
		if got := RollupWord(c.status, c.n); got != c.want {
			t.Errorf("RollupWord(%q, %d) = %q, want %q", c.status, c.n, got, c.want)
		}
	}
	if got := UrgentPlace("macmini api", 1); got != "in macmini api" {
		t.Errorf("one urgent agent: %q", got)
	}
	if got := UrgentPlace("api", 2); got != "first in api" {
		t.Errorf("several urgent agents: %q", got)
	}
	for status, want := range map[string]string{"blocked": "needs you", "done": "done", "working": "working", "idle": "idle", "": "open", "unknown": "open"} {
		if got := AgentWord(status); got != want {
			t.Errorf("AgentWord(%q) = %q, want %q", status, got, want)
		}
	}
}

// notices is every kind of Notice with the arguments of the examples of
// 5a.14.4, the machine macmini.
func notices() map[string][]string {
	n := map[string][]string{
		"copied":           {"1204"},
		"unbound":          {"z"},
		"no-answer":        {machine},
		"still-connecting": {machine},
		"refused":          {machine, "no such session"},
		"keys-dropped":     nil,
		"restarted":        {machine},
		"upgraded":         {machine, "0.1.0+04c5fef"},
		"closed-idle":      {machine},
		"self":             {machine},
		"older-server":     nil,
		"bad-frame":        {machine},
		"not-pasted":       {"the clipboard is empty"},
		"sending":          {"12 MiB", machine},
	}
	for _, r := range reasons {
		args := []string{machine, r}
		if r == "protocol" {
			args = append(args, "HTTP/1.1 400")
		}
		n["machine "+r] = args
	}
	return n
}

func notice(kind string, args []string) string {
	return Notice(strings.Fields(kind)[0], args...)
}

func TestEveryNoticeFitsFiftyCells(t *testing.T) {
	for kind, args := range notices() {
		got := notice(kind, args)
		if got == "" {
			t.Errorf("notice %s is empty", kind)
		}
		if w := Width(got); w > 50 {
			t.Errorf("notice %s is %d cells, at most 50: %q", kind, w, got)
		}
		if strings.Contains(got, "\n") {
			t.Errorf("notice %s has two lines: %q", kind, got)
		}
	}
	for kind, want := range map[string]string{
		"copied":           "Copied 1,204 characters",
		"unbound":          "No binding for z",
		"no-answer":        "macmini did not answer",
		"still-connecting": "still connecting to macmini",
		"machine auth":     "macmini ssh could not log in.",
		"machine login":    "macmini needs a new ssh login.",
		"machine lost":     "macmini not reachable.",
		"refused":          "macmini: no such session",
		"keys-dropped":     "Some keys typed during the switch were dropped",
		"restarted":        "macmini restarted. Its shells are new.",
		"upgraded":         "macmini upgraded to 0.1.0+04c5fef.",
		"closed-idle":      "macmini closed after 10 min idle",
		"self":             "macmini is this machine and is left out",
		"older-server":     "Server is older. Run devtools server restart.",
		"bad-frame":        "macmini sent an unreadable frame. Reconnecting.",
		"not-pasted":       "Not pasted: the clipboard is empty",
		"sending":          "Sending 12 MiB to macmini…",
	} {
		if got := notice(kind, notices()[kind]); got != want {
			t.Errorf("notice %s = %q, want %q", kind, got, want)
		}
	}
	if got := Notice("copied", "1"); got != "Copied 1 character" {
		t.Errorf("one character copied: %q", got)
	}
}

// messages is every kind of Message with the arguments of a mockup.
func messages() map[string][]string {
	return map[string][]string{
		"noserver":    nil,
		"nested":      {"devtools", "desktop"},
		"othermux":    {"devtools", "tmux"},
		"unknown":     nil,
		"notty":       {"attach"},
		"generation":  {"7"},
		"drift":       {"0.1.0+6ee3170", "0.1.0+04c5fef"},
		"otherbuild":  {"0.1.0+6ee3170", "0.1.0+04c5fef-dirty"},
		"restart":     {"7", "3"},
		"no-client":   nil,
		"opened-only": {"devtools-main"},
		"unsupported": {"tmux", "agent-status"},
		"mismatch":    {"tmux", "devtools"},
		"unavailable": {"herdr"},
		"ambiguous":   {"tmux", "herdr"},
	}
}

var (
	emptyKinds = map[string]string{
		"projects": "", "sessions": "", "agents": "", "machine": machine, "query": "api",
		"name": "", "loading": "", "loading-sessions": "",
	}
	busyKinds = map[string][]string{
		"open":        {"api"},
		"open-remote": {"api", machine},
		"create":      {"login", "api"},
		"merge":       {"login"},
	}
)

// panics reports whether f panicked.
func panics(f func()) (did bool) {
	defer func() { did = recover() != nil }()
	f()
	return false
}

func TestEveryKindHasWords(t *testing.T) {
	for kind, args := range messages() {
		if got := Message(kind, args...); got == "" {
			t.Errorf("Message(%q) is empty", kind)
		}
	}
	for kind, args := range notices() {
		if got := notice(kind, args); got == "" {
			t.Errorf("Notice(%q) is empty", kind)
		}
	}
	for kind, arg := range emptyKinds {
		if got := Empty(kind, arg); got == "" {
			t.Errorf("Empty(%q) is empty", kind)
		}
	}
	for kind, args := range busyKinds {
		if got := Busy(kind, args...); got == "" {
			t.Errorf("Busy(%q) is empty", kind)
		}
	}

	// unsupported with each of the six capabilities and each backend;
	// the names are written out (internal/ui imports no devtools package)
	// and TestCapsTableHasSixCapabilities pins the same six in
	// internal/mux.
	for _, b := range backends {
		for _, c := range capabilities {
			got := Message("unsupported", b, c)
			if !strings.HasPrefix(got, b+" cannot ") {
				t.Errorf("unsupported %s %s does not name the backend first: %q", b, c, got)
			}
			if strings.Contains(got, c) && c != "layout" && c != "window" && c != "machines" {
				t.Errorf("unsupported %s %s names the capability's identifier: %q", b, c, got)
			}
			hasSecond := strings.HasSuffix(got, ". A devtools window can.")
			if hasSecond != (c != "detached-open") {
				t.Errorf("unsupported %s %s: the sentence about a devtools window is %v: %q", b, c, hasSecond, got)
			}
		}
	}
	if !panics(func() { Message("unsupported", "tmux", "teleport") }) {
		t.Error("an unknown capability does not panic")
	}
	if !panics(func() { Message("unsupported", "tmux") }) {
		t.Error("unsupported without a capability does not panic")
	}
	if !panics(func() { Message("noserver", "herdr") }) {
		t.Error("noserver with another word than tmux does not panic")
	}
	for name, f := range map[string]func(){
		"Message": func() { Message("nonsense") },
		"Notice":  func() { Notice("nonsense") },
		"Empty":   func() { Empty("nonsense", "") },
		"Busy":    func() { Busy("nonsense") },
	} {
		if !panics(f) {
			t.Errorf("%s with an unknown kind does not panic", name)
		}
	}
}

func TestMessagesBeforeStart(t *testing.T) {
	cases := []struct {
		id   string
		kind string
		args []string
	}{
		{"message-noserver", "noserver", nil},
		{"message-nested", "nested", []string{"devtools", "desktop"}},
		{"message-othermux", "othermux", []string{"devtools", "tmux"}},
		{"message-unknown", "unknown", nil},
		{"message-notty", "notty", []string{"attach"}},
		{"message-generation", "generation", []string{"7"}},
		{"message-drift", "drift", []string{"0.1.0+6ee3170", "0.1.0+04c5fef"}},
		{"message-drift-unknown", "drift", []string{"dev", "unknown"}},
		{"message-otherbuild", "otherbuild", []string{"0.1.0+6ee3170", "0.1.0+04c5fef-dirty"}},
		{"message-restart", "restart", []string{"7", "3"}},
		{"message-noclient", "no-client", nil},
		{"message-openedonly", "opened-only", []string{"devtools-main"}},
	}
	for _, c := range cases {
		t.Run(c.id, func(t *testing.T) {
			assertGolden(t, c.id, Message(c.kind, c.args...))
		})
	}
}

func TestMessagesOfTheBackends(t *testing.T) {
	cases := []struct {
		id   string
		kind string
		args []string
	}{
		{"message-noserver-tmux", "noserver", []string{"tmux"}},
		{"message-nested-tmux", "nested", []string{"tmux", "desktop"}},
		{"message-othermux-tmux", "othermux", []string{"tmux", "screen"}},
		{"message-unsupported-machines", "unsupported", []string{"tmux", "machines"}},
		{"message-unsupported-agent-status", "unsupported", []string{"tmux", "agent-status"}},
		{"message-unsupported-window", "unsupported", []string{"tmux", "window"}},
		{"message-unsupported-pane-focus", "unsupported", []string{"herdr", "pane-focus"}},
		{"message-unsupported-layout", "unsupported", []string{"tmux", "layout"}},
		{"message-unsupported-detached-open", "unsupported", []string{"herdr", "detached-open"}},
		{"message-mismatch", "mismatch", []string{"tmux", "devtools"}},
		{"message-unavailable", "unavailable", []string{"herdr"}},
		{"message-ambiguous", "ambiguous", []string{"tmux", "herdr"}},
	}
	for _, c := range cases {
		t.Run(c.id, func(t *testing.T) {
			assertGolden(t, c.id, Message(c.kind, c.args...))
		})
	}
}

func TestBackendMessagesFitEightyCells(t *testing.T) {
	const host = "macbookpro"
	var all []string
	add := func(kind string, args ...string) { all = append(all, Message(kind, args...)) }
	add("noserver")
	add("noserver", "tmux")
	for _, b := range backends {
		add("unavailable", b)
		add("nested", b, host)
		for _, c := range capabilities {
			add("unsupported", b, c)
		}
		for _, where := range append([]string{"screen", "zellij"}, backends...) {
			if where != b {
				add("othermux", b, where)
			}
		}
		for _, other := range backends {
			if other != b {
				add("mismatch", b, other)
				add("ambiguous", b, other)
			}
		}
	}
	for _, m := range all {
		for _, line := range strings.Split(m, "\n") {
			if w := Width(line); w > 80 {
				t.Errorf("a line is %d cells, at most 80: %q", w, line)
			}
		}
	}
}

func TestNoServerWithoutTmuxHasTwoLines(t *testing.T) {
	got := Message("noserver")
	raw, err := os.ReadFile(filepath.Join("testdata", "golden", "message-noserver.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if got+"\n" != string(raw) {
		t.Errorf("Message(\"noserver\") is %q, the golden of revision 1 is %q", got, raw)
	}
	if n := strings.Count(got, "\n") + 1; n != 2 {
		t.Errorf("Message(\"noserver\") has %d lines, want 2", n)
	}
	if strings.Contains(got, "DEVTOOLS_MULTIPLEXER") {
		t.Error("without tmux the words name the tmux fallback")
	}
}

// everyText is every text words.go can produce, with the arguments of the
// tests above.
func everyText() []string {
	var all []string
	for kind, args := range messages() {
		all = append(all, Message(kind, args...))
	}
	for _, b := range backends {
		for _, c := range capabilities {
			all = append(all, Message("unsupported", b, c))
		}
		all = append(all, Message("nested", b, "desktop"), Message("unavailable", b))
	}
	all = append(all, Message("noserver", "tmux"), Message("notty"))
	for kind, args := range notices() {
		all = append(all, notice(kind, args))
	}
	for kind, arg := range emptyKinds {
		all = append(all, Empty(kind, arg))
	}
	for kind, args := range busyKinds {
		all = append(all, Busy(kind, args...))
	}
	for _, state := range []string{"off", "connecting", "online", "retrying", "attention"} {
		for _, r := range append([]string{""}, reasons...) {
			for _, retry := range []string{"", "retrying", "next-open", "in-30s", "login"} {
				for _, listing := range []bool{false, true} {
					p, _ := MachinePhrase(machine, state, Problem{Reason: r, Text: "x", Retry: retry}, listing)
					all = append(all, p)
				}
			}
		}
	}
	for _, r := range reasons {
		all = append(all, ReasonWord(r))
	}
	for _, status := range []string{"blocked", "done", "working", "idle", ""} {
		all = append(all, AgentWord(status), RollupWord(status, 1), RollupWord(status, 2))
	}
	all = append(all, LocalPhrase("older"), LocalPhrase("stopped"), ListPhrase("cut"), ListPhrase("incomplete"))
	for _, scope := range []string{ScopeAll, ScopeSessions, ScopeAgents} {
		all = append(all, Placeholder(scope, false), scope)
	}
	all = append(all, Placeholder(ScopeAll, true))
	for _, h := range HintOrder() {
		all = append(all, HintLabel(h[0], h[1]))
	}
	row := CreateRow("login", "api", "main")
	all = append(all, row[0]+row[1]+row[2], MergeQuestion("login"), UrgentPlace("api", 2))
	for short := 0; short <= 2; short++ {
		all = append(all, ConfirmClose("vim", short), CopyPosition(12, 7412, short))
	}
	all = append(all, PaneKilled("vim", 9), PaneNotStarted("vim", "no such file"),
		ModePrefix, ModeSwitching, ModeCopy, ModeScrolled, SwitchingTo,
		Selecting, SelectingLines, SelectingBlock, AnyKeyReturns, FleetRetrying, FleetOff,
		HintCancel, HintMore, HintSelect, HintCopy, HintLeave,
		HubSwitch, HubCreate, HubJump, HubMerge, HubNewFeature, HubMergeMain, HubClose, HubClear, HubCancel,
		BannerPaused, CreateNotHere, MergeNotHere, ConfirmClosePane, ConfirmCancel, PressEnter,
		TooSmall, TooSmallNeed)
	for kind, args := range aiKinds {
		all = append(all, AI(kind, args...))
	}
	for kind, args := range phoneKinds {
		all = append(all, Phone(kind, args...))
	}
	return all
}

func TestWordsSayNeitherWorkspaceNorHostNorPeer(t *testing.T) {
	// "host key" is ssh's name for the thing and is allowed (5a.14.2).
	host := regexp.MustCompile(`\bhost\b(?: key\b)?`)
	for _, text := range everyText() {
		low := strings.ToLower(text)
		for _, word := range []string{"workspace", "peer", "please", "sorry", "error:"} {
			if strings.Contains(low, word) {
				t.Errorf("%q says %q", text, word)
			}
		}
		for _, m := range host.FindAllString(low, -1) {
			if m != "host key" {
				t.Errorf("%q says host", text)
			}
		}
	}
}

func TestHintLabelsFollowTheOrderOfTheBindings(t *testing.T) {
	want := []string{"hub", "sessions", "agents", "new feature", "new tab", "next tab", "previous tab",
		"tab", "split right", "split down", "close pane", "zoom", "copy", "session", "detach"}
	order := HintOrder()
	if len(order) != len(want) {
		t.Fatalf("HintOrder has %d hints, 5a.11.2 has %d", len(order), len(want))
	}
	for i, h := range order {
		if got := HintLabel(h[0], h[1]); got != want[i] {
			t.Errorf("hint %d (%s %s) is %q, want %q", i, h[0], h[1], got, want[i])
		}
	}
	if HintLabel("tab-select", "4") != "tab" || HintLabel("session-next", "") != "session" {
		t.Error("tab-select 4 and session-next do not share the label of their group")
	}
	if HintLabel("focus-left", "vim") != "" {
		t.Error("an action outside the strip has a label")
	}
	if TooSmallNeed != Number(MinCols)+" by "+Number(MinRows)+" needed" {
		t.Errorf("the too-small text %q does not say the minimum size", TooSmallNeed)
	}
}

func TestEveryUpgradeKindHasWords(t *testing.T) {
	for kind, args := range map[string][]string{
		"upgrading": {"0.1.0+a", "0.1.0+b", "3"}, "upgraded": {"0.1.0+b", "1"}, "current": {"2"},
		"incompatible": {"x"}, "busy": {"x"}, "failed": {"x"}, "fallback": {"x"}, "cold": {"x"},
		"pending": nil, "unknown": nil, "not-the-service": {"42"},
		"no-answer": {"i/o timeout"}, "other-server": {"42"}, "no-service": {"x"},
	} {
		if got := Upgrade(kind, args...); got == "" || strings.Contains(got, "%") {
			t.Errorf("Upgrade(%q) = %q", kind, got)
		}
	}
	if got, want := Upgrade("upgrading", "a", "b", "1"), "Upgrading the devtools server from a to b; 1 program keeps running."; got != want {
		t.Errorf("upgrading = %q, want %q", got, want)
	}
	if !panics(func() { Upgrade("nope") }) {
		t.Errorf("an unknown kind does not panic")
	}
}

// phoneKinds is every kind of Phone with the arguments of an example.
var phoneKinds = map[string][]string{
	"scan": {"5"}, "scan-text": nil, "small": {"65", "33"}, "waiting": nil, "words": {"iPhone"}, "confirm": nil,
	"paired": {"iphone", "/home/me/.ssh/authorized_keys"}, "replaced": {"old"}, "remove-hint": {"iphone"},
	"refused": nil, "expired": {"/home/me/.ssh/authorized_keys"}, "lost": nil, "second": nil, "bad-keys": nil, "bad-proof": nil,
	"bad-name": nil, "name-taken": {"iphone"}, "too-many": {"32"}, "runs-already": nil, "no-terminal": nil,
	"no-program": nil, "bad-program": {"/a b"}, "old-program": {"/usr/bin/devtools", "unknown command"}, "bad-from": nil,
	"bad-address": {"a b"}, "no-address": nil, "no-sshd": {"22", "refused"}, "other-key": {"/etc/ssh/key.pub", "22"}, "bad-key-file": {"/x"},
	"nix-keys": {"/a", "/b"}, "nix-keys-write": {"/a"}, "bad-code": nil, "declare": {"iphone"}, "machine-code": nil,
	"none": nil, "not-paired": {"iphone"}, "removed": {"iphone"}, "removed-open": {"2"}, "left-running": {"1, 2"}, "key-not-paired": nil,
	"left-line": {"/a", "read-only"}, "left-declared": {"/a", "devtools:iphone"},
	"no-machines": nil, "machine-removed": {"desktop"}, "machine-not-paired": {"desktop"}, "machine-old": {"desktop"},
	"machine-failed": {"desktop", "no route"}, "machines-left": {"desktop", "iphone"}, "machines-left-unknown": {"desktop", "iphone"}, "still-open": {"iphone", "Mon 2 Jan", "desktop", "id"},
	"forgotten": {"desktop", "iphone"}, "not-open": {"desktop", "iphone"}, "list": {"iphone", "Mon 2 Jan", "id"},
}

func TestEveryPhoneKindHasWords(t *testing.T) {
	src, err := os.ReadFile("words.go")
	if err != nil {
		t.Fatal(err)
	}
	_, body, _ := strings.Cut(string(src), "\nfunc Phone(")
	for _, m := range regexp.MustCompile(`(?m)^\tcase "([a-z-]+)":`).FindAllStringSubmatch(body, -1) {
		if _, ok := phoneKinds[m[1]]; !ok {
			t.Errorf("Phone(%q) is not looked at", m[1])
		}
	}
	for kind, args := range phoneKinds {
		if got := Phone(kind, args...); got == "" || strings.Contains(got, "%") {
			t.Errorf("Phone(%q) = %q", kind, got)
		}
		if len(args) > 0 && !panics(func() { Phone(kind, args[1:]...) }) {
			t.Errorf("Phone(%q) with too few arguments does not panic", kind)
		}
	}
	if !panics(func() { Phone("nope") }) {
		t.Errorf("an unknown kind does not panic")
	}
}

// aiKinds is every kind of AI with the arguments of an example.
var aiKinds = map[string][]string{
	"placeholder": nil, "placeholder-busy": nil, "placeholder-ended": nil, "placeholder-lost": nil,
	"activity-thinking": nil, "activity-writing": nil, "new-below": {"3"},
	"ended-crash": {"claude", "exit status 2"}, "ended-clean": nil, "ended-lost": nil,
	"lost":    {"0b1e5a8c-3f1d-4c2e-9a7b-1c2d3e4f5a6b"},
	"harness": {"claude"}, "effort": {"high"}, "context": {"42"}, "queued": {"2"}, "status-ended": nil,
	"thinking": nil, "compacted": nil, "plan": nil, "omitted": {"500"},
	"compacting": nil, "compact-failed": nil, "compact-interrupted": nil, "compact-skipped": nil, "compacted-how": {"manual", "52340"},
	"continued-from": {"claude:00000000-0000-4000-8000-000000000001"}, "forked-from": {"devtools:0b1e5a8c-3f1d-4c2e-9a7b-1c2d3e4f5a6b"},
	"tool-command": nil, "tool-add": nil, "tool-update": nil, "tool-delete": nil, "tool-move": nil,
	"tool-search": nil, "tool-agent": nil, "more-files": {"3"}, "fold-steps": {"12"}, "fold-more": {"4"},
	"fold-read": {"5"}, "fold-commands": {"2"}, "fold-tools": {"1"}, "fold-web": {"3"}, "fold-agents": {"2"}, "fold-failed": {"1"},
	"fold-files": {"2"}, "fold-lines": {"52", "5"}, "card-agent": {"Explore find the callers"}, "card-subagent": nil, "card-waiting": {"2"},
	"item-cut": nil, "item-loading": nil, "not-loaded": {"connection lost"},
	"interrupted": nil, "declined": nil, "failed": nil, "exit": {"1"}, "more-lines": {"12"},
	"question": nil, "question-of": {"1", "2"}, "other": nil, "other-hint": nil, "answer": nil,
	"approval": {"codex"}, "approval-agent": {"claude", "Vendor and patch GPUI"}, "approval-subagent": {"claude"}, "elicitation": {"github"},

	"interrupted-turn": nil, "queue-dropped": nil, "command-dropped": {"/compact"}, "ended": nil,
	"turn-failed": {"overloaded"}, "not-sent": {"the conversation has ended"},
	"not-answered": {"timeout"}, "not-interrupted": {"timeout"},
	"provisional": {"claude"}, "unreadable": {"codex"}, "harness-notice": {"codex", "rate limited"},
	"title": nil, "resume-hint": {"0b1e5a8c-3f1d-4c2e-9a7b-1c2d3e4f5a6b"}, "no-view": {"0b1e5a8c-3f1d-4c2e-9a7b-1c2d3e4f5a6b"},
	"not-an-id": {"x"}, "busy": {"0b1e5a8c-3f1d-4c2e-9a7b-1c2d3e4f5a6b"},
	"busy-no-endpoint": {"0b1e5a8c-3f1d-4c2e-9a7b-1c2d3e4f5a6b"}, "goes-on": {"0b1e5a8c-3f1d-4c2e-9a7b-1c2d3e4f5a6b"},
	"no-record": {"0b1e5a8c-3f1d-4c2e-9a7b-1c2d3e4f5a6b"}, "no-harness": {"gemini"},
	"not-started": {"claude", "executable file not found"},
	"switched":    {"codex", "gpt-6-sol"}, "switched-carried": {"codex", "gpt-6-sol", "12", "3", "2", "38000", "64000", "1"},
	"model-set": {"gpt-6-sol", "high"}, "summarizing": {"12"}, "status-summarizing": nil, "summary-failed": {"no summary within 1m30s"}, "child-waits": {"Fix the lexer"}, "agent-waits": {"Explore find the callers"},
	"picker-title": nil, "picker-default": nil, "picker-last": nil, "picker-current": nil,
	"picker-listing": nil, "ask-title": {"codex"}, "ask-text": nil, "ask-wait": nil,
	"ask-interrupt": nil, "switching": {"codex"}, "not-switched": {"timeout"},
	"no-models": {"codex: not logged in"}, "same-harness": {"claude"}, "switching-already": nil, "harness-usage": nil,
	"col-title": nil, "col-harnesses": nil, "col-updated": nil, "col-place": nil, "col-ref": nil,
	"col-machine": nil, "machine-skipped": {"macmini", "no-server", ""}, "machine-notice": {"macmini", "The conversations of Codex were not searched."},
	"machine-here": {"macmini"},
	"no-machines":  nil, "machines-scope": nil,
	"untitled": nil, "none-found": nil, "more-found": {"20", "50"}, "source": {"devtools"},
	"notice-failed": {"codex", "executable file not found"}, "notice-cut": {"claude", "more than 5000 sessions"},
	"not-listed": {"context deadline exceeded"}, "no-scope": {"nowhere"}, "dir-scope": nil,
	"no-project": {"/tmp/plain"}, "bad-limit": {"50"}, "no-query": nil, "not-a-ref": {"gemini:x"},
	"machines-archive": nil, "archived": {"2"}, "unarchived": {"1"}, "not-archived": {"permission denied"},
	"no-cleanup": nil, "bad-days": {"36500"}, "not-cleaned": {"permission denied"}, "cleaned": {"4", "30"}, "would-clean": {"1", "1"},
	"cleanup-busy": {"2"}, "archive-title": nil, "pick-archived": nil, "pick-unarchived": nil,
	"pick-archive-remote": nil, "no-archive": nil,
	"pick-delete-confirm": {"Fix the build"}, "pick-deleted": nil, "pick-delete-remote": nil, "pick-delete-foreign": nil,
	"pick-delete-live": nil, "no-delete": nil, "not-deleted": {"permission denied"},
	"preview-none": nil, "preview-loading": nil, "preview-failed": {"no such file"}, "preview-empty": nil,
	"preview-you": nil, "preview-agent": nil,
	"no-mode": {"full"}, "bad-from-turn": nil, "bad-max-bytes": {"262144"},
	"not-read": {"codex:x", "thread not found"}, "read-you": nil, "read-no-turns": nil,
	"read-more": {"claude:x", "3", "transcript", "50", "json"}, "read-turn-cut": {"262144"}, "read-turn-cut-max": {"262144"}, "read-cut": nil,
	"mcp-local": {"it has no endpoint"}, "mcp-no-endpoint": nil, "mcp-no-local": {"it has no endpoint", "bad config"}, "mcp-no-write": {"conversation_send", "it has no endpoint"}, "mcp-failed": {"codex", "failed to start"},
	"resume-title": nil, "resume-placeholder": nil, "searching": nil,
	"scope": {"worktree"}, "remote-pick": {"macmini", "0b1e5a8c-3f1d-4c2e-9a7b-1c2d3e4f5a6b"}, "remote-pick-on": {"macmini"}, "remote-pick-run": {"0b1e5a8c-3f1d-4c2e-9a7b-1c2d3e4f5a6b"}, "more-notices": {"3"}, "badge": {"codex"}, "found": {"12"}, "found-more": {"1000"}, "found-next": {"50"}, "loading-more": nil,
	"resume-usage": nil, "no-search": nil,
	"palette-title": nil, "palette-title-args": nil, "title-is": {"Fix the parser"}, "title-none": nil, "titled": nil,
	"title-unsupported": nil, "not-titled": {"the conversation has ended"},
	"children-title": nil, "children-more": {"3"},
	"children-failed": {"permission denied"}, "not-attached": {"connection refused"}, "no-attach": nil,
	"not-attachable": {"0b1e5a8c-3f1d-4c2e-9a7b-1c2d3e4f5a6b"},
	"child-title":    {"Fix the lexer"}, "child-of": {"Release the parser"},
	"tool-workflow": nil, "agent-title": {"Explore", "find the callers of lex"}, "agent-tools": {"14"}, "agent-background": nil,
	"agent-open": nil, "agents-title": nil, "agent-running": nil, "agent-done": nil, "agent-failed": nil, "agent-interrupted": nil,
	"agent-done-in": {"2m 03s"}, "agent-failed-with": {"the model refused"}, "agent-missing": nil, "agent-unsupported": nil,
	"agent-unreadable": {"permission denied"}, "agent-empty": nil, "workflow-empty": nil, "phase-count": {"2", "5"},
	"agent-of": {"2", "3"}, "needs-you": nil,
	"copied": {"3"}, "copy-cut": nil, "nothing-selected": nil,
	"search-label": nil, "search-placeholder": nil, "search-count": {"3", "17"},
	"search-count-more": {"3", "17"}, "search-none": nil,
	"palette-harness": nil, "palette-model": nil, "palette-compact": nil, "palette-resume": nil,
	"palette-harness-args": nil, "palette-model-args": nil, "palette-none": nil,
	"palette-copy-ref": nil, "ref-copied": {"devtools:0123456789abcdef"}, "copy-ref-usage": nil,
	"palette-keys": nil, "keys-title": nil, "keys-usage": nil,
	"keys-group": {"normal"}, "mode": {"insert"}, "palette-quit": nil,
	"keys-modes": nil, "keys-insert": nil, "keys-normal": nil, "keys-transcript": nil, "keys-folds": nil, "keys-questions": nil, "keys-pickers": nil, "keys-commands": nil,
	"keys-search": nil, "keys-agents": nil,
	"no-completion": {"codex"}, "not-completed": {"context deadline exceeded"},
	"model-title": {"codex"}, "model-current": nil, "model-none": nil, "model-usage": nil,
	"compact-usage": nil, "no-model": {"codex", "gpt-9"}, "no-effort": {"gpt-6-sol", "ultra", "low, medium, high"},
	"effort-needed": {"gpt-6-luna", "ultra", "low, medium"},
	"not-set":       {"claude: unknown model"}, "not-compacted": {"timeout"}, "not-offered": {"codex", "/compact"},
	"compact-busy": {"codex"}, "status-compacting": nil, "status-interrupting": nil, "queue-queued": nil, "queue-steered": nil, "queue-more": {"4"},
	"queue-edit": nil, "queue-dropped-one": nil, "queue-gone": nil, "queue-steered-kept": nil, "queue-empty": nil,
	"not-unqueued": {"the conversation has ended"}, "unqueue-unsupported": nil,
	"agent-stop-confirm": {"List the files"}, "agent-stopping": {"claude", "List the files"}, "agent-not-running": nil, "agent-stops": nil,
	"agent-stop-unsupported": {"codex"}, "agent-stop-nested": nil, "not-stopped": {"claude: stop_task failed"},
	"card-decline": nil, "card-decline-hint": nil, "card-decline-ask": nil, "card-no-decline": nil,
	"card-gone-exited": {"claude"}, "card-gone-ended": nil, "card-gone": {"claude: no open request \"q-1\""},
	"retrying":         {"claude", "2", "10", "overloaded"},
	"turn-failed-hint": {"The API is overloaded; try again shortly."}, "hint-auth": {"codex"}, "hint-limit": {"14:30"},
	"hint-overloaded": nil, "hint-context": nil, "hint-network": nil,
	"limit-until": {"14:30"}, "limit-used": {"85"}, "limit-reset": {"claude"},
	"not-installed": {"codex"}, "too-old": {"claude", "2.0.1", "2.1.336"},
	"image-chip": {"screenshot.png"}, "image-limit": {"8"}, "image-too-large": {"20"},
	"no-clipboard": nil, "clipboard-empty": nil, "clipboard-no-image": nil, "clipboard-failed": {"osascript: timed out"},
}

func TestEverySkipReasonOfAMachineHasItsOwnWords(t *testing.T) {
	seen := map[string]string{}
	for _, reason := range []string{"no-index", "login", "unreachable", "no-devtools", "no-server", "incompatible",
		"auth", "host-key", "protocol", "refused", "timeout", "cancelled", "a-reason-of-later"} {
		got := AI("machine-skipped", "macmini", reason, "the \x1b[2Jline\nof "+reason)
		if !strings.HasPrefix(got, "macmini skipped: ") || strings.ContainsAny(got, "\n\x1b") {
			t.Errorf("the words of %s are %q", reason, got)
		}
		if other, dup := seen[got]; dup {
			t.Errorf("%s and %s have the same words %q", reason, other, got)
		}
		seen[got] = reason
	}
}

func TestEveryAIKindHasWords(t *testing.T) {
	for kind, args := range aiKinds {
		got := AI(kind, args...)
		if got == "" || strings.ContainsAny(got, "\n\x1b") {
			t.Errorf("AI(%q) = %q", kind, got)
		}
		if len(args) > 0 && !panics(func() { AI(kind) }) {
			t.Errorf("AI(%q) without its arguments does not panic", kind)
		}
	}
	if !panics(func() { AI("nonsense") }) {
		t.Error("an unknown kind does not panic")
	}
	if got := AI("harness", "claude") + ", " + AI("harness", "codex"); got != "Claude Code, Codex" {
		t.Errorf("the harness names are %q", got)
	}
	if got := AI("queued", "1") + ", " + AI("more-lines", "1") + ", " + AI("omitted", "1"); got != "1 queued, 1 more line, 1 earlier item is not shown" {
		t.Errorf("the singular forms are %q", got)
	}
	if got := AI("switched", "codex", "gpt-6-sol") + ", " + AI("switched", "claude", ""); got != "Codex takes over with gpt-6-sol, Claude Code takes over" {
		t.Errorf("the divider of a switch says %q", got)
	}
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"codex", "gpt-6-sol", "12", "3", "2", "38000", "64000", ""}, "Codex takes over with gpt-6-sol · carried 12 turns (3 summarized, 2 dropped) · 38.0k of 64.0k tokens"},
		{[]string{"claude", "", "1", "0", "5", "900", "32768", "1"}, "Claude Code takes over · carried 1 turn (5 dropped) · 900 of 32.8k tokens · the summary failed"},
		{[]string{"codex", "", "4", "0", "0", "2000", "0", ""}, "Codex takes over · carried 4 turns"},
	} {
		if got := AI("switched-carried", c.args...); got != c.want {
			t.Errorf("the divider of a switch that carried %v says %q, want %q", c.args, got, c.want)
		}
	}
	for _, c := range []struct{ trigger, tokens, want string }{
		{"manual", "52340", "Conversation compacted (manual, 52.3k tokens before)"},
		{"auto", "", "Conversation compacted (automatic)"},
		{"", "900", "Conversation compacted (900 tokens before)"},
		{"", "0", "Conversation compacted"},
		{"later", "x", "Conversation compacted"},
	} {
		if got := AI("compacted-how", c.trigger, c.tokens); got != c.want {
			t.Errorf("the divider of a compaction %s from %q tokens says %q, want %q", c.trigger, c.tokens, got, c.want)
		}
	}
	for _, c := range []struct{ n, most, text, want string }{
		{"2", "10", "overloaded", "Claude Code retries a failed request (attempt 2 of 10): overloaded"},
		{"3", "", "", "Claude Code retries a failed request (attempt 3)"},
		{"", "", "a\nb", "Claude Code retries a failed request: a b"},
	} {
		if got := AI("retrying", "claude", c.n, c.most, c.text); got != c.want {
			t.Errorf("a retry %s of %s says %q, want %q", c.n, c.most, got, c.want)
		}
	}
	if got := AI("harness-notice", "codex", "a\x1b[2Jb\nc"); strings.ContainsAny(got, "\n\x1b") {
		t.Errorf("a harness's text keeps its control characters: %q", got)
	}
	// A harness that gave no reason, and a turn that failed without one,
	// are told without a colon that leads nowhere.
	for _, c := range []struct{ got, want string }{
		{AI("ended-crash", "codex", "exit status 2"), "Codex exited unexpectedly: exit status 2"},
		{AI("ended-crash", "claude", ""), "Claude Code exited unexpectedly"},
		{AI("ended-crash", "claude", "a\nb"), "Claude Code exited unexpectedly: a b"},
		{AI("turn-failed", "rate limited"), "The turn failed: rate limited"},
		{AI("turn-failed", " "), "The turn failed"},
		{AI("new-below", "1204"), "1,204 new"},
	} {
		if c.got != c.want {
			t.Errorf("got %q, want %q", c.got, c.want)
		}
	}
}

func TestAIElapsedCountsWholeSeconds(t *testing.T) {
	for d, want := range map[time.Duration]string{
		0: "0s", 999 * time.Millisecond: "0s", 9500 * time.Millisecond: "9s", 42 * time.Second: "42s",
		184 * time.Second: "3m 04s", 62 * time.Minute: "1h 02m", -time.Hour: "0s",
	} {
		if got := AIElapsed(d); got != want {
			t.Errorf("AIElapsed(%v) = %q, want %q", d, got, want)
		}
	}
}

func TestAIAgoSaysHowLongAgoInOneShortWord(t *testing.T) {
	day := 24 * time.Hour
	for d, want := range map[time.Duration]string{
		-time.Minute: "just now", 59 * time.Second: "just now", 5 * time.Minute: "5m ago", 3 * time.Hour: "3h ago",
		4 * day: "4d ago", 61 * day: "2mo ago", 800 * day: "2y ago",
	} {
		if got := AIAgo(d, true); got != want {
			t.Errorf("AIAgo(%v) = %q, want %q", d, got, want)
		}
	}
	if got := AIAgo(time.Hour, false); got != "-" {
		t.Errorf("AIAgo of a time not known = %q", got)
	}
	for _, s := range []string{"worktree", "project", "directory", "all", "machines"} {
		if got := AI("scope", s); got != s {
			t.Errorf("AI(scope, %s) = %q", s, got)
		}
	}
	if !panics(func() { AI("scope", "nowhere") }) {
		t.Error("an unknown scope does not panic")
	}
	if got, want := AI("remote-pick", "macmini", "0b1e5a8c"), "On macmini, run there: devtools ai resume 0b1e5a8c"; got != want {
		t.Errorf("a conversation of another machine chosen says %q, want %q", got, want)
	}
	if got := AI("remote-pick", "mac\x1b[2Jmini", "0b1e5a8c"); !strings.HasPrefix(got, "On mac") || strings.Contains(got, "\x1b") || !strings.HasSuffix(got, "resume 0b1e5a8c") {
		t.Errorf("a conversation of a machine with a control character in its name says %q", got)
	}
	if got := AI("found", "1") + ", " + AI("found", "3"); got != "1 conversation, 3 conversations" {
		t.Errorf("the counts of the picker are %q", got)
	}
}

func TestAIDurationsTokensAndCost(t *testing.T) {
	for d, want := range map[time.Duration]string{
		0: "0.0s", 420 * time.Millisecond: "0.4s", 9500 * time.Millisecond: "9.5s", 42 * time.Second: "42s",
		184 * time.Second: "3m 04s", 62 * time.Minute: "1h 02m", -time.Second: "0.0s",
	} {
		if got := AIDuration(d); got != want {
			t.Errorf("AIDuration(%v) = %q, want %q", d, got, want)
		}
	}
	for n, want := range map[int64]string{0: "0 tokens", 950: "950 tokens", 12345: "12.3k tokens", 1234567: "1.2M tokens"} {
		if got := AITokens(n); got != want {
			t.Errorf("AITokens(%d) = %q, want %q", n, got, want)
		}
	}
	for usd, want := range map[float64]string{0: "<$0.01", 0.0024: "<$0.01", 0.42: "$0.42", 12.345: "$12.35"} {
		if got := AICost(usd); got != want {
			t.Errorf("AICost(%v) = %q, want %q", usd, got, want)
		}
	}
}

// The words of a failed turn's kind, of the usage limit and of a harness
// that cannot start say what to run, and say less, never something
// false, where the harness did not tell the time or the versions.
func TestTheAdviceOfFailuresAndLimitsNamesWhatToRun(t *testing.T) {
	for _, c := range []struct{ got, want string }{
		{AI("hint-auth", "claude"), "Claude Code is not logged in, or its login expired: run claude auth login, then try again."},
		{AI("hint-auth", "codex"), "Codex is not logged in, or its login expired: run codex login, then try again."},
		{AI("hint-limit", "14:30"), "The usage limit is reached; it resets at 14:30."},
		{AI("hint-limit", ""), "The usage limit is reached; try again once it resets."},
		{AI("turn-failed-hint", AI("hint-overloaded")), "The turn failed. The API is overloaded; try again shortly."},
		{AI("limit-until", "Mon 09:00"), "limited until Mon 09:00"},
		{AI("limit-until", ""), "limited"},
		{AI("limit-used", "85"), "usage 85%"},
		{AI("limit-used", ""), "usage high"},
		{AI("not-installed", "codex"), "Codex is not installed: no codex was found on PATH. Install it, or put it on PATH, then try again."},
		{AI("too-old", "claude", "2.0.1", "2.1.336"), "Claude Code 2.0.1 is older than 2.1.336, the oldest devtools ai supports: update it (claude update), then try again."},
		{AI("too-old", "codex", "", ""), "Codex is older than devtools ai supports: update it, then try again."},
	} {
		if c.got != c.want {
			t.Errorf("got %q, want %q", c.got, c.want)
		}
	}
}

func TestAIClockSaysTheDayOnlyWhenItIsNotToday(t *testing.T) {
	now := time.Date(2026, 12, 21, 10, 0, 0, 0, time.Local)
	for _, c := range []struct {
		at   time.Time
		want string
	}{
		{time.Time{}, ""},
		{now.Add(4*time.Hour + 30*time.Minute), "14:30"},
		{time.Date(2026, 12, 22, 9, 0, 0, 0, time.Local), "Tue 09:00"},
		{time.Date(2027, 1, 2, 9, 0, 0, 0, time.Local), "Jan 2 09:00"},
	} {
		if got := AIClock(c.at, now); got != c.want {
			t.Errorf("AIClock(%v) = %q, want %q", c.at, got, c.want)
		}
	}
}
