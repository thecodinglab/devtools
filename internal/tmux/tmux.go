package tmux

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"time"
)

type Session struct {
	Name     string
	Windows  int
	Attached bool
}

func ListSessions() ([]Session, error) {
	out, err := output("tmux", "list-sessions", "-F", "#{session_name}\t#{session_windows}\t#{session_attached}")
	if err != nil {
		return nil, err
	}
	return parseSessionList(out)
}

func parseSessionList(out string) ([]Session, error) {
	var sessions []Session
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if line == "" {
			continue
		}
		parts := strings.Split(line, "\t")
		if len(parts) != 3 {
			return nil, fmt.Errorf("unexpected tmux list-sessions output %q", line)
		}
		windows, err := strconv.Atoi(parts[1])
		if err != nil {
			return nil, fmt.Errorf("unexpected tmux session window count %q", parts[1])
		}
		sessions = append(sessions, Session{
			Name:     parts[0],
			Windows:  windows,
			Attached: parts[2] != "0",
		})
	}
	return sessions, nil
}

func output(name string, args ...string) (string, error) {
	cmd := exec.Command(name, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return "", fmt.Errorf("%s %s: %s", name, strings.Join(args, " "), msg)
	}
	return stdout.String(), nil
}

func hasSession(session string) bool {
	err := run("tmux", "has-session", "-t", session)
	return err == nil
}

func runAttached(name string, args ...string) error {
	cmd := exec.Command(name, args...)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s %s: %s", name, strings.Join(args, " "), err)
	}
	return nil
}

func run(name string, args ...string) error {
	cmd := exec.Command(name, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return fmt.Errorf("%s %s: %s", name, strings.Join(args, " "), msg)
	}
	return nil
}

// The functions below are the ones the tmux backend of internal/backend
// calls (P2-14, 5.3.11 of the plan). None of them reads the environment:
// whether the caller is inside tmux is the argument inside of Remove, and
// the TMUX variable reaches PaneTTY and Alive as their argument.

// checkLimit bounds each of the two liveness checks, PaneTTY and Alive.
const checkLimit = 500 * time.Millisecond

// Has reports whether the tmux server has a session of this name.
func Has(session string) bool { return hasSession(session) }

// NewDetached creates the session in dir without attaching a client to it.
// dir is taken literally (literalDir).
func NewDetached(session, dir string) error {
	return run("tmux", "new-session", "-d", "-s", session, "-c", literalDir(dir))
}

// SwitchClient switches the current client to the session. It starts no
// client: inside tmux the current client is the one of the caller's pane.
func SwitchClient(session string) error {
	return run("tmux", "switch-client", "-t", session)
}

// Attach runs a tmux client in this terminal until it detaches or ends. It
// is the only function that starts a tmux client. With a dir it attaches
// to the session or creates it there (new-session -A); with a session and
// no dir it attaches to that session; with neither it attaches to the
// session tmux used last. dir is taken literally (literalDir).
func Attach(session, dir string) error {
	switch {
	case dir != "" && session != "":
		return runAttached("tmux", "new-session", "-A", "-s", session, "-c", literalDir(dir))
	case session != "":
		return runAttached("tmux", "attach-session", "-t", session)
	}
	return runAttached("tmux", "attach-session")
}

// Remove leaves the session target and ends it, for merge and done. Inside
// tmux the client first moves to fallback, created detached in fallbackDir
// when it is missing, or detaches when fallback is target itself; outside
// there is no client to move. Then the session is killed when it exists.
func Remove(target, fallback, fallbackDir string, inside bool) error {
	if inside {
		if target == fallback {
			if err := run("tmux", "detach-client"); err != nil {
				return err
			}
		} else {
			if !Has(fallback) {
				if err := NewDetached(fallback, fallbackDir); err != nil {
					return err
				}
			}
			if err := SwitchClient(fallback); err != nil {
				return err
			}
		}
	}
	if Has(target) {
		return run("tmux", "kill-session", "-t", target)
	}
	return nil
}

// PaneTTY asks the tmux server named in tmuxVar (the value of TMUX,
// "socket,pid,session") for the terminal device of pane. known is false
// with a nil error when the question was answered and the answer is no:
// the socket does not exist or refuses, or the server has no such pane. An
// error means it was not answered: the limit of 500 ms ended first, or
// anything else failed.
func PaneTTY(tmuxVar, pane string) (tty string, known bool, err error) {
	out, answered, err := ask(tmuxVar, "display-message", "-p", "-t", pane, "#{pane_tty}")
	if err != nil || !answered {
		return "", false, err
	}
	tty = strings.TrimSpace(out)
	if tty == "" {
		return "", false, nil
	}
	return tty, true, nil
}

// Alive reports whether the tmux server named in tmuxVar is the one that
// set it: its pid equals the pid field of the variable. alive is false
// with a nil error when the socket does not exist or refuses, or when
// another server answers there; an error as for PaneTTY.
func Alive(tmuxVar string) (alive bool, err error) {
	_, pid, ok := splitTmuxVar(tmuxVar)
	if !ok {
		return false, fmt.Errorf("tmux: malformed TMUX value %q", tmuxVar)
	}
	out, answered, err := ask(tmuxVar, "display-message", "-p", "#{pid}")
	if err != nil || !answered {
		return false, err
	}
	return strings.TrimSpace(out) == pid, nil
}

// Installed reports whether a tmux program is found on PATH.
func Installed() bool {
	_, err := exec.LookPath("tmux")
	return err == nil
}

// splitTmuxVar splits the value of TMUX, "socket,pid,session", into the
// socket path and the pid. The socket path may itself hold commas, so the
// two fields are taken from the end.
func splitTmuxVar(v string) (socket, pid string, ok bool) {
	i := strings.LastIndexByte(v, ',')
	if i < 0 {
		return "", "", false
	}
	rest := v[:i]
	j := strings.LastIndexByte(rest, ',')
	if j <= 0 {
		return "", "", false
	}
	return rest[:j], rest[j+1:], true
}

// ask runs one tmux command against the socket named in tmuxVar within
// checkLimit. answered is false with a nil error when the answer is "no":
// the socket does not exist, nothing listens there, or the server knows no
// such target. Every other failure, the limit included, is an error.
func ask(tmuxVar string, args ...string) (out string, answered bool, err error) {
	socket, _, ok := splitTmuxVar(tmuxVar)
	if !ok {
		return "", false, fmt.Errorf("tmux: malformed TMUX value %q", tmuxVar)
	}
	if _, err := os.Stat(socket); errors.Is(err, fs.ErrNotExist) {
		return "", false, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), checkLimit)
	defer cancel()
	argv := append([]string{"-S", socket}, args...)
	cmd := exec.CommandContext(ctx, "tmux", argv...)
	// a tmux that left a child behind holding the pipes is not waited for
	cmd.WaitDelay = 100 * time.Millisecond
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	runErr := cmd.Run()
	if ctx.Err() != nil {
		return "", false, fmt.Errorf("tmux %s: no answer within %s", strings.Join(argv, " "), checkLimit)
	}
	if runErr == nil {
		return stdout.String(), true, nil
	}
	msg := strings.TrimSpace(stderr.String())
	var exit *exec.ExitError
	if errors.As(runErr, &exit) && saysNo(msg) {
		return "", false, nil
	}
	if msg == "" {
		msg = runErr.Error()
	}
	return "", false, fmt.Errorf("tmux %s: %s", strings.Join(argv, " "), msg)
}

// saysNo reports whether tmux's error text is one of the answers "no": no
// server listens on the socket, or the server has no such pane, window or
// session.
func saysNo(msg string) bool {
	for _, no := range []string{
		"no server running on",
		"Connection refused",
		"can't find pane",
		"can't find window",
		"can't find session",
	} {
		if strings.Contains(msg, no) {
			return true
		}
	}
	return false
}

// The functions below open a window, a pane or a session that runs a given
// program, for the Launch of the tmux backend (P6a-1 of docs/ai-plan.md:
// a conversation of devtools ai spawned by another), and answer the
// questions Launch asks before it opens one. None of them starts a client:
// every one that opens passes -d, so no client's current window or pane
// changes either.
//
// The program is an argument vector, and tmux gets each word as an
// argument of its own after "--", so no shell parses the words and a
// word that starts with "-" is not taken for a flag. tmux runs a command
// of two words or more directly (execvp); a command of one word it hands
// to sh -c, so these functions refuse an argv of fewer than two words.
//
// Two kinds of text tmux still reads in an argument of its own, verified
// with a real tmux 3.8, and these functions escape both (literalWord,
// literalDir): tmux's command parser ends a command at every argument that
// ends in ";", whichever option or word it is and "--" or not, unless the
// ";" follows a "\", which it then drops; and the directory of -c is
// expanded as a format, so a "#" in it starts one unless it is doubled.
// The values of -e and the words of the program are not expanded.
//
// env is the variables of the new pane, each "K=V", set with -e on top of
// the environment tmux gives every pane (its global environment and the
// session's); a variable of the caller that env does not name is not
// passed. new-session would also copy the variables that the option
// update-environment names (SSH_AUTH_SOCK and DISPLAY among them by
// default) from the environment of the command into the session, so it
// gets -E, which leaves them out. PATH is the one exception tmux makes: it
// sets the PATH of a new pane from the environment of the tmux command
// that asks for it, when that command runs outside every client (as
// here), over -e (spawn.c of tmux 3.8, verified with a real tmux 3.8). So
// the PATH of a launched pane is the PATH of client, the environment the
// tmux command runs with: the caller gives its own environment with the
// PATH the pane is to have, or nil for this process's, since this package
// reads no environment (rule 13, N18). The program tmux is looked up on
// this process's PATH either way. A PATH in env is passed as well, for
// the PATH of a client that has none. The flags need tmux 3.0 (-e of
// new-window and split-window) and 3.2 (-e of new-session).

// launchLimit bounds each tmux command of a launch, and Version. tmux
// answers them at once; a server that does not within the limit is an
// error, though a pane may exist by then when the command opens one.
const launchLimit = 5 * time.Second

// ErrDuplicateSession is the error of NewSessionRunning when the session
// exists already (tmux's "duplicate session"): tmux has created nothing
// then, so a window can be opened in that session instead.
var ErrDuplicateSession = errors.New("tmux: the session exists already")

// Release is a version of tmux, as `tmux -V` names it: the major and the
// minor number. A letter after them (3.2a, a release that fixes 3.2) and
// the "next-" of a build of the development branch are left out.
type Release struct {
	Major, Minor int
}

// AtLeast reports whether r is major.minor or later.
func (r Release) AtLeast(major, minor int) bool {
	return r.Major > major || r.Major == major && r.Minor >= minor
}

func (r Release) String() string { return fmt.Sprintf("%d.%d", r.Major, r.Minor) }

// Version runs `tmux -V`, which asks no server, within launchLimit, and
// reads the release it prints.
func Version() (Release, error) {
	out, err := bounded(context.Background(), nil, "-V")
	if err != nil {
		return Release{}, err
	}
	return parseVersion(out)
}

// parseVersion reads the output of `tmux -V`: "tmux 3.8", "tmux
// next-3.9" for a build of the development branch, "tmux 3.2a" for a
// lettered release, and a trailing "-rc" or the like. Anything else, such
// as the "tmux master" of old builds from git or "tmux openbsd-7.5" of
// OpenBSD's own, is an error: its release cannot be told.
func parseVersion(out string) (Release, error) {
	fields := strings.Fields(out)
	if len(fields) != 2 || fields[0] != "tmux" {
		return Release{}, fmt.Errorf("tmux -V printed %q, not a version of tmux", strings.TrimSpace(out))
	}
	v := strings.TrimPrefix(fields[1], "next-")
	major, rest, ok := strings.Cut(v, ".")
	minor := leadingDigits(rest)
	if !ok || major == "" || leadingDigits(major) != major || minor == "" || len(major) > 4 || len(minor) > 4 {
		return Release{}, fmt.Errorf("tmux -V printed %q, whose release cannot be told", strings.TrimSpace(out))
	}
	a, _ := strconv.Atoi(major)
	b, _ := strconv.Atoi(minor)
	return Release{Major: a, Minor: b}, nil
}

// leadingDigits is the longest prefix of s of the digits 0 to 9.
func leadingDigits(s string) string {
	i := strings.IndexFunc(s, func(r rune) bool { return r < '0' || r > '9' })
	if i < 0 {
		return s
	}
	return s[:i]
}

// NewWindow opens a window in the session target (a session's name, "="
// and a name for that name exactly, or its id "$N") that runs argv in dir
// with env, behind the session's current window (-d), and returns the
// window's pane, "%N".
func NewWindow(target, dir string, env, argv, client []string) (pane string, err error) {
	args := []string{"new-window", "-d", "-P", "-F", "#{pane_id}", "-t", literalWord(target + ":"), "-c", literalDir(dir)}
	return opened(client, env, args, argv)
}

// SplitWindow splits the pane targetPane and runs argv in the new pane, in
// dir with env, and returns the new pane, "%N". The focus stays on the pane
// that had it (-d).
func SplitWindow(targetPane, dir string, env, argv, client []string) (pane string, err error) {
	args := []string{"split-window", "-d", "-P", "-F", "#{pane_id}", "-t", literalWord(targetPane), "-c", literalDir(dir)}
	return opened(client, env, args, argv)
}

// NewSessionRunning creates the session, which must not exist yet, in dir
// without attaching a client to it (-d); its first window runs argv with
// env in place of a shell. It returns that window's pane, "%N". A session
// of that name that exists is ErrDuplicateSession, and nothing is created.
// A server that is not running is started by it, with client (this
// process's environment when nil) as its global environment.
func NewSessionRunning(session, dir string, env, argv, client []string) (pane string, err error) {
	args := []string{"new-session", "-d", "-E", "-s", literalWord(session), "-c", literalDir(dir), "-P", "-F", "#{pane_id}"}
	return opened(client, env, args, argv)
}

// HasSession reports whether the tmux server has the session target (as
// for NewWindow), within launchLimit and ctx. false with a nil error is
// the answer no: the server has no such session, or no server runs (the
// socket is missing or nobody listens on it). Any other failure, a server
// that does not answer in time and an ended ctx among them, is an error,
// as whether the session exists is not known then.
func HasSession(ctx context.Context, target string) (bool, error) {
	_, err := bounded(ctx, nil, "has-session", "-t", literalWord(target))
	var f *failed
	switch {
	case err == nil:
		return true, nil
	case errors.As(err, &f) && sessionMissing(f.msg):
		return false, nil
	}
	return false, err
}

// SessionHolds reports whether the pane is in a window of the session
// target, within launchLimit and ctx: false with a nil error when it is
// not, or when the server has no such session; an error as for
// HasSession.
func SessionHolds(ctx context.Context, target, pane string) (bool, error) {
	out, err := bounded(ctx, nil, "list-panes", "-s", "-t", literalWord(target), "-F", "#{pane_id}")
	var f *failed
	if errors.As(err, &f) && sessionMissing(f.msg) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return slices.Contains(strings.Fields(out), pane), nil
}

// SessionOfPane is the id of a session, "$N", whose window holds the pane,
// within launchLimit and ctx. A window linked into several sessions is in
// each of them, and tmux names the one it finds first, which need not be
// the session the pane was opened in.
func SessionOfPane(ctx context.Context, pane string) (string, error) {
	out, err := bounded(ctx, nil, "display-message", "-p", "-t", literalWord(pane), "#{session_id}")
	if err != nil {
		return "", err
	}
	id := strings.TrimSpace(out)
	if !strings.HasPrefix(id, "$") || len(id) < 2 {
		return "", fmt.Errorf("tmux: the session of pane %s is %q, not a session's id", pane, id)
	}
	return id, nil
}

// sessionMissing reports whether tmux's error text says that a session
// does not exist: the server has none of that name, or no server runs,
// with a socket left behind or none at all.
func sessionMissing(msg string) bool {
	if strings.HasPrefix(msg, "can't find session") || strings.HasPrefix(msg, "no server running on") {
		return true
	}
	return strings.HasPrefix(msg, "error connecting to") && strings.HasSuffix(msg, "(No such file or directory)")
}

// literalWord is s as one argument whose text tmux's command parser keeps:
// a ";" at its end, which would end the command, is escaped as "\;", from
// which the parser takes the ";" alone. Only the last character counts: a
// word that ends in "\;" is passed as "\\;", which the parser reads back as
// "\;".
func literalWord(s string) string {
	if strings.HasSuffix(s, ";") {
		return s[:len(s)-1] + `\;`
	}
	return s
}

// literalDir is the directory dir as the argument of -c, which tmux also
// expands as a format: every "#" is doubled, which the expansion reads as
// one "#", and the result is a literalWord.
func literalDir(dir string) string {
	return literalWord(strings.ReplaceAll(dir, "#", "##"))
}

// opened runs one command that opens a pane, with the environment client
// (nil: this process's): args, then -e for each variable of env, then "--"
// and argv, each a literalWord. It returns the pane tmux printed. Once it
// runs, its answer is waited for, up to launchLimit, whatever the caller's
// context does, as the pane may exist by then.
func opened(client, env, args, argv []string) (string, error) {
	if len(argv) < 2 {
		return "", fmt.Errorf("tmux: the program %q has fewer than two words, which tmux would run through a shell", argv)
	}
	for _, kv := range env {
		if k, _, ok := strings.Cut(kv, "="); !ok || k == "" {
			return "", fmt.Errorf("tmux: %q is not a variable K=V", kv)
		}
		args = append(args, "-e", literalWord(kv))
	}
	args = append(args, "--")
	for _, w := range argv {
		args = append(args, literalWord(w))
	}
	out, err := bounded(context.Background(), client, args...)
	var f *failed
	if args[0] == "new-session" && errors.As(err, &f) && strings.HasPrefix(f.msg, "duplicate session:") {
		return "", fmt.Errorf("%w: %v", ErrDuplicateSession, err)
	}
	if err != nil {
		return "", err
	}
	pane := strings.TrimSpace(out)
	if !strings.HasPrefix(pane, "%") || len(pane) < 2 {
		return "", fmt.Errorf("tmux %s printed %q, not a pane's id", args[0], pane)
	}
	return pane, nil
}

// failed is the error of a tmux command that ran to its end and failed:
// msg is what it wrote on standard error, else the error of its exit.
type failed struct {
	args []string
	msg  string
}

func (f *failed) Error() string { return fmt.Sprintf("tmux %s: %s", strings.Join(f.args, " "), f.msg) }

// bounded runs tmux with args, with the environment client (nil: this
// process's), until it ends, launchLimit has passed or ctx has ended,
// and returns its standard output. A tmux that ended in time and failed
// is *failed; one that did not end in time is killed and an error that
// says so, and so is one whose ctx ended, which wraps ctx's error.
func bounded(ctx context.Context, client []string, args ...string) (string, error) {
	limited, cancel := context.WithTimeout(ctx, launchLimit)
	defer cancel()
	cmd := exec.CommandContext(limited, "tmux", args...)
	// a tmux that left a child behind holding the pipes is not waited for
	cmd.WaitDelay = 100 * time.Millisecond
	cmd.Env = client
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if cerr := ctx.Err(); cerr != nil {
		return "", fmt.Errorf("tmux %s: given up: %w", args[0], cerr)
	}
	if limited.Err() != nil {
		return "", fmt.Errorf("tmux %s: no answer within %s", args[0], launchLimit)
	}
	if err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return "", &failed{args: args, msg: msg}
	}
	return stdout.String(), nil
}
