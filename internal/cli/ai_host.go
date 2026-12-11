package cli

// devtools ai host <id>: a host of a conversation with no view, headless
// from the start (section 2 of docs/ai-plan.md, "Host and views"). It is
// how a conversation runs where nothing can show it: a spawned
// conversation with no launcher is started this way by spawn.Headless,
// detached, in a session of its own and with its standard descriptors on
// the conversation's log already. The host moves them there again all the
// same (host.Options.Headless), before it takes the conversation's lock,
// so that one started any other way writes nothing to a terminal it may
// lose. It resumes the conversation, which must have a record or, for a
// spawned one not started yet, a spawn spec, which the host takes as it
// does when the server's pane runs devtools ai resume <id>; and runs
// until its harness ends, a SIGTERM, or its idle time with nothing to do;
// a view attaches over its endpoint meanwhile (devtools ai resume <id>).
// A hangup does nothing. The command is hidden: it is for launchers, not
// for typing.

import (
	"fmt"

	"devtools/internal/ai/host"
	"devtools/internal/ai/store"
	"devtools/internal/devgit"
	"devtools/internal/ui"

	"github.com/spf13/cobra"
)

func aiHostCommand(a *app) *cobra.Command {
	return &cobra.Command{
		Use:    "host <id>",
		Short:  "Run a conversation of devtools ai without a view",
		Hidden: true,
		Args:   usageExactArgs(1, "usage: devtools ai host <id>"),
		RunE: func(cmd *cobra.Command, args []string) error {
			id := args[0]
			if !store.Valid(id) {
				return words(ui.AI("not-an-id", id))
			}
			return a.runAIHost(id)
		},
	}
}

// runAIHost runs the host of the conversation id with no view until it
// ends. What the host logs before its descriptors move goes to standard
// error, which a launcher points at the log too; its own lines go to the
// log from then on, and so do the lines this command writes, standard
// error being the log by then.
func (a *app) runAIHost(id string) error {
	o := host.Options{
		ID: id, Resume: true, Headless: true,
		// Never a pane's: a host with no view holds its own keep-awake
		// lock while it works, wherever it was started, since no view
		// reports its status to a server.
		InPane: false,
		// And so it registers with the server of the machine, when one
		// runs, so that the hub lists it.
		Register: aiRegister(false),
		// A conversation spawned headless may itself spawn into a pane:
		// the launcher asks the multiplexer only then.
		Launchers: a.aiLaunchers(),
		// As in a view: each turn begun from idle starts from a snapshot
		// of the worktree.
		Snapshot: devgit.SnapshotTop,
		Log: func(format string, args ...any) {
			a.say(fmt.Sprintf(format, args...))
		},
	}
	defer a.aiTools(&o)()
	h, err := aiStart(o)
	if err != nil {
		return err
	}
	a.say(ui.AI("no-view", id))
	<-h.Done()
	a.say(ui.AI("ended"))
	a.say(ui.AI("resume-hint", id))
	return nil
}
