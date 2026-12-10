package claude

import "devtools/internal/ai/harness"

// Argv returns the command line of a claude session (section 1 of the
// plan):
//
//	claude -p --input-format stream-json --output-format stream-json --verbose
//	  --include-partial-messages --permission-prompt-tool stdio
//	  --permission-mode bypassPermissions --replay-user-messages
//	  [--resume <id>] [--model <model>]
//
// The permission mode is always passed, so the user's own default mode
// changes nothing (section 4, Permissions); --permission-prompt-tool stdio
// routes any request that still arrives (AskUserQuestion, an approval
// despite bypass) to the driver as can_use_tool. --replay-user-messages
// makes claude echo each user message, with the driver's uuid, when it
// takes the message into a request; the P0 recordings of command_lifecycle
// all ran with it, so it is kept, and the driver ignores the echoes.
//
// Fork, Effort, MCP and Instructions add nothing in P1.
func Argv(program string, o harness.Options) []string {
	argv := []string{
		program, "-p",
		"--input-format", "stream-json",
		"--output-format", "stream-json",
		"--verbose",
		"--include-partial-messages",
		"--permission-prompt-tool", "stdio",
		"--permission-mode", "bypassPermissions",
		"--replay-user-messages",
	}
	if o.Resume != "" {
		argv = append(argv, "--resume", o.Resume)
	}
	if o.Model != "" {
		argv = append(argv, "--model", o.Model)
	}
	return argv
}
