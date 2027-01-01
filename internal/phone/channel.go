package phone

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"devtools/internal/ai/store"
	"devtools/internal/config"
	"devtools/internal/devgit"
	"devtools/internal/phone/phonewire"
	"devtools/internal/proto"
	"devtools/internal/remote"
)

// Options are what the command line gives this package: what it knows of
// the machine, and the functions of git behind the methods about a
// worktree.
type Options struct {
	Dir     Dir
	Version string // of this build
	// Roots are the workspace roots, absolute; read once, when the first
	// method needs them.
	Roots func() ([]string, error)
	// Push is the phone-push line of the config, nil without one.
	Push func() (*config.PhonePush, error)

	Review devgit.ReviewFunc
	Plan   devgit.PlanFunc
	Merge  devgit.MergeFunc

	// The seams of the tests.
	Curl    string // the curl of a push; "" is the system's
	Sender  Sender // nil: curl
	Agents  Agents // nil: the server and the run files
	silence time.Duration
	pushTry []time.Duration
	startIn time.Duration
}

// state is the directory of the conversations.
func (o *Options) state() (store.Dir, error) { return store.Resolve() }

// Serve is `devtools phone --device <device>`, the forced command of a
// phone's key: it reads what the login asks for from command
// (SSH_ORIGINAL_COMMAND), registers the channel and serves it on stdin and
// stdout. It returns the exit status. Nothing of command reaches a shell,
// and nothing is done before the device was found and not revoked.
func (o *Options) Serve(device, command string, stdin io.Reader, stdout io.Writer) int {
	began := time.Now()
	cmd, err := phonewire.ParseCommand(command)
	if err != nil || cmd.Word == phonewire.WordEnroll {
		o.Dir.Log(device, "refused", phonewire.ErrUsage)
		return refuse(stdout, &CallError{phonewire.ErrUsage, phonewire.ErrCommand.Error()})
	}
	dev, end, err := o.Dir.begin(device, cmd)
	if err != nil {
		o.Dir.Log(device, cmd.Word, "refused", codeOf(err))
		return refuse(stdout, err)
	}
	defer end()
	var code int
	result := "ended"
	switch cmd.Word {
	case phonewire.WordBridge:
		code = o.bridge(stdin, stdout)
	case phonewire.WordRelay:
		code, result = o.relay(cmd.Arg, stdin, stdout)
	case phonewire.WordCall:
		code, result = o.call(dev, cmd.Arg, stdin, stdout)
	}
	o.Dir.Log(device, cmd.String(), result, time.Since(began).Round(time.Millisecond).String())
	return code
}

// refuse writes the error line of err and returns 1.
func refuse(stdout io.Writer, err error) int {
	text := err.Error()
	fmt.Fprintln(stdout, phonewire.ErrorLine(codeOf(err), text))
	return 1
}

// codeOf is the code of a CallError, "internal" for any other error, which
// proto and phonewire spell alike.
func codeOf(err error) string {
	var ce *CallError
	if errors.As(err, &ce) {
		return ce.Code
	}
	return proto.CodeInternal
}

func ready(stdout io.Writer) error {
	_, err := io.WriteString(stdout, phonewire.ReadyLine+"\n")
	return err
}

// bridge is remote.Bridge, unchanged. A phone's login forwards no agent,
// so there is none to name.
func (o *Options) bridge(stdin io.Reader, stdout io.Writer) int {
	socket, err := proto.SocketPath()
	if err != nil {
		return refuse(stdout, err)
	}
	if ready(stdout) != nil {
		return 1
	}
	return remote.Bridge(stdin, stdout, socket, false, "")
}

// relay connects the channel to the host of the conversation id: an id,
// never a path. The run files name the socket, which store.Dir.Live takes
// only when it is one of this user named for the id.
func (o *Options) relay(id string, stdin io.Reader, stdout io.Writer) (code int, result string) {
	conn, err := o.dialHost(id)
	if err != nil {
		return refuse(stdout, err), codeOf(err)
	}
	defer conn.Close()
	if ready(stdout) != nil {
		return 1, "ended"
	}
	silence := o.silence
	if silence == 0 {
		silence = phonewire.RelaySilenceSeconds * time.Second
	}
	if !pump(stdin, stdout, conn, silence) {
		return 1, "silent"
	}
	return 0, "ended"
}

func (o *Options) dialHost(id string) (net.Conn, error) {
	if !store.Valid(id) {
		return nil, &CallError{phonewire.ErrInvalid, "not the id of a conversation"}
	}
	d, err := o.state()
	if err != nil {
		return nil, err
	}
	if _, ok := d.LiveRun(id); !ok {
		return nil, &CallError{phonewire.ErrNoHost, "nothing runs this conversation"}
	}
	if socket, ok := d.Live(id); ok {
		if conn, err := net.DialTimeout("unix", socket, 5*time.Second); err == nil {
			return conn, nil
		}
	}
	return nil, &CallError{phonewire.ErrNoEndpoint, "the conversation runs, and cannot be reached"}
}

// pump copies both ways until either side ends, or until stdin has been
// silent for silence: then it reports false. A phone that vanished would
// otherwise keep an idle host alive for as long as ssh believes in the
// connection.
func pump(stdin io.Reader, stdout io.Writer, conn net.Conn, silence time.Duration) bool {
	var last atomic.Int64
	last.Store(time.Now().UnixNano())
	done := make(chan struct{}, 2)
	go func() {
		io.Copy(conn, readerFunc(func(p []byte) (int, error) {
			n, err := stdin.Read(p)
			if n > 0 {
				last.Store(time.Now().UnixNano())
			}
			return n, err
		}))
		done <- struct{}{}
	}()
	go func() {
		io.Copy(stdout, conn)
		done <- struct{}{}
	}()
	for {
		left := silence - time.Since(time.Unix(0, last.Load()))
		if left <= 0 {
			return false
		}
		select {
		case <-done:
			return true
		case <-time.After(left):
		}
	}
}

type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }

// AddPath returns the PATH of a login that ran no profile: path, and after
// it the directories programs lie in on a machine of ours, so that git,
// curl and the harnesses are found over ssh as they are in a terminal.
// program is the devtools the key line names, whose directory is that of
// the profile. Nothing comes before what path has.
func AddPath(path, program, home string) string {
	dirs := filepath.SplitList(path)
	add := []string{filepath.Dir(program), filepath.Join(home, ".local", "bin"),
		"/run/current-system/sw/bin", "/opt/homebrew/bin", "/usr/local/bin", "/usr/bin", "/bin", "/usr/sbin", "/sbin"}
	for _, dir := range add {
		if !filepath.IsAbs(dir) || contains(dirs, dir) {
			continue
		}
		if fi, err := os.Stat(dir); err == nil && fi.IsDir() {
			dirs = append(dirs, dir)
		}
	}
	return strings.Join(dirs, string(filepath.ListSeparator))
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// machineName is the name of this machine as the app shows it: its host
// name up to the first dot.
func machineName() string {
	name, _ := os.Hostname()
	name, _, _ = strings.Cut(name, ".")
	if name == "" {
		return "machine"
	}
	return cut(name, phonewire.MaxName)
}

// withTime is ctx with the time of a method.
func withTime(seconds int) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), time.Duration(seconds)*time.Second)
}
