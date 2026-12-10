package spawn

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"devtools/internal/ai/proc"
	"devtools/internal/ai/store"
	"devtools/internal/proto"
)

// Headless is the launcher of last resort (section 2 of the plan, "Host
// and views", case 2): it starts `<devtools> ai host <id>` detached, in a
// session of its own, with its standard input on /dev/null and its output
// on the conversation's log, <state>/ai/log/<id>.log, 0600. The host runs
// with no view until it has had nothing to do for its idle time; a view
// attaches over its endpoint (devtools ai resume <id>), and the spawner's
// sidebar shows it. It needs nothing of a multiplexer, so a spawn always
// has a launcher.
//
// The child's environment is Env (nil is this process's) with
// DEVTOOLS_AI_STATE set to Dir, so that it finds the spec, the quota and
// the parent where the spawner put them whatever HOME or XDG_STATE_HOME it
// sees, and without DEVTOOLS_PANE: it runs in no pane, and must neither
// count as one's agent nor take a pane's way of ending on a hangup.
type Headless struct {
	// Dir is the state directory the child shares with the spawner.
	Dir store.Dir
	// Exe is the devtools executable the child runs; "" is this process's
	// own (os.Executable). It must be an absolute path.
	Exe string
	// Env is the environment the child starts from; nil is this process's.
	Env []string
}

var _ Launcher = Headless{}

// Name is "headless".
func (Headless) Name() string { return "headless" }

// Ready is nil when the executable is known and the state directory set;
// the headless launcher needs nothing else. It runs its child on its own
// Dir, which the spawner gives it, whatever d says.
func (h Headless) Ready(ctx context.Context, d store.Dir) error {
	if h.Dir.Root() == "" {
		return errors.New("spawn: no state directory for a headless host")
	}
	_, err := h.exe()
	return err
}

// Launch starts the headless host of the conversation id in dir and
// returns no pane: proc.StartDetached, which returns once the process
// exists. where does not matter without a pane.
func (h Headless) Launch(ctx context.Context, d store.Dir, dir, id string, where Placement) (string, error) {
	if !store.Valid(id) {
		return "", fmt.Errorf("%w: %q", store.ErrInvalidID, id)
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	exe, err := h.exe()
	if err != nil {
		return "", err
	}
	if err := h.Dir.MakeLogs(); err != nil {
		return "", err
	}
	_, err = proc.StartDetached([]string{exe, "ai", "host", id}, h.env(), dir, h.Dir.LogPath(id))
	return "", err
}

// exe is the executable of the child: Exe, else os.Executable; it must be
// an absolute path, since a name would be looked up on a PATH the child's
// environment may not share.
func (h Headless) exe() (string, error) {
	exe := h.Exe
	if exe == "" {
		var err error
		if exe, err = os.Executable(); err != nil {
			return "", fmt.Errorf("spawn: the devtools executable: %w", err)
		}
	}
	if !filepath.IsAbs(exe) {
		return "", fmt.Errorf("spawn: the devtools executable %q is not an absolute path", exe)
	}
	return exe, nil
}

// env is the child's environment: Env without DEVTOOLS_PANE and without
// any DEVTOOLS_AI_STATE, then DEVTOOLS_AI_STATE of Dir.
func (h Headless) env() []string {
	src := h.Env
	if src == nil {
		src = os.Environ()
	}
	out := make([]string, 0, len(src)+1)
	for _, kv := range src {
		name, _, _ := strings.Cut(kv, "=")
		if name == proto.EnvPane || name == store.EnvState {
			continue
		}
		out = append(out, kv)
	}
	return append(out, h.Dir.Env())
}
