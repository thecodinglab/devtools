package cli

import (
	"io"
	"slices"
	"testing"

	"devtools/internal/agent"

	"github.com/spf13/cobra"
)

// runsAIHost reports whether the command line of devtools args (argv
// without argv[0]) reaches the start of a host of devtools ai: devtools ai
// or devtools ai resume, as cobra resolves and parses it. The commands of
// devtools ai record that they ran instead of running; ran is the name of
// the one that ran, "" when none did.
func runsAIHost(t *testing.T, args []string) (ran string) {
	t.Helper()
	root := newRootCommand(io.Discard, io.Discard)
	root.PersistentPreRunE = nil // the feature gate reads the config
	var ai *cobra.Command
	for _, c := range root.Commands() {
		if c.Name() == "ai" {
			ai = c
		}
	}
	if ai == nil {
		t.Fatal("no command ai")
	}
	record := func(name string) func(*cobra.Command, []string) error {
		return func(*cobra.Command, []string) error {
			ran = name
			return nil
		}
	}
	ai.RunE = record("ai")
	for _, c := range ai.Commands() {
		c.RunE, c.Run = record(c.Name()), nil
	}
	root.SetArgs(args)
	root.Execute()
	return ran
}

// aiSubcommands are the names of the subcommands of devtools ai.
func aiSubcommands() []string {
	var names []string
	for _, c := range newRootCommand(io.Discard, io.Discard).Commands() {
		if c.Name() == "ai" {
			for _, s := range c.Commands() {
				names = append(names, s.Name())
				names = append(names, s.Aliases...)
			}
		}
	}
	return names
}

// The server counts a pane as an agent of the kind ai while its foreground
// process is a host of devtools ai (agent.Processes): that must be what
// the command line runs a host for, and nothing else.
func TestTheAgentMatcherAgreesWithTheCommandLineOnDevtoolsAi(t *testing.T) {
	const id = "6f1c2b9e-3d4a-4f5b-8c6d-7e8f9a0b1c2d"
	forms := [][]string{
		{"ai"},
		{"ai", "fix the parser"},
		{"ai", "fix", "the", "parser"},
		{"ai", "--harness", "codex", "--model=m", "hello"},
		{"ai", "fix", "it", "--harness", "codex"},
		{"--root", "/src", "ai"},
		{"--model", "m", "ai", "hello"},
		{"ai", "--", "resume", id},
		{"ai", "--", "-h"},
		{"ai", "list", "the", "files"},
		{"ai", "search", "parser"},
		{"ai", "help"},
		{"ai", "completion"},
		{"ai", "resume", id},
		{"ai", "resume", "--", id},
		{"ai", "resume", id, "--"},
		{"ai", "resume", id, "--root", "/src"},
		{"--root=/src", "ai", "resume", id},
		{"ai", "resume"},
		{"ai", "resume", id, "x"},
		{"ai", "resume", id, "--", "x"},
		{"ai", "--harness", "codex", "resume", id},
		{"ai", "resume", "--model", "m", id},
		{"ai", "resume", id, "-h"},
		{"ai", "--help"},
		{"ai", "-h", "hello"},
		{"ai", "--verbose"},
		{"ai", "--harness"},
		{"--", "ai"},
		{"attach"},
		{"server", "status"},
	}
	for _, name := range aiSubcommands() {
		forms = append(forms, []string{"ai", name}, []string{"ai", name, "x"}, []string{"ai", "--root", "/src", name})
	}
	hosts := 0
	for _, args := range forms {
		ran := runsAIHost(t, args)
		host := ran == "ai" || ran == "resume"
		if host {
			hosts++
		}
		argv := append([]string{"devtools"}, args...)
		matched := len(agent.Processes(agent.AI, []agent.Proc{{Pid: 1, Pgid: 1, Name: "devtools", Args: argv}})) == 1
		if matched != host {
			t.Errorf("%q: the command line runs %q, the agent matcher says host %v", argv, ran, matched)
		}
	}
	if hosts == 0 || hosts == len(forms) {
		t.Fatalf("%d of %d forms run a host: the recorder records nothing useful", hosts, len(forms))
	}
	if !slices.Contains(aiSubcommands(), "resume") {
		t.Fatal("devtools ai has no subcommand resume")
	}
}
