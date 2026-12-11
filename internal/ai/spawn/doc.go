// Package spawn holds the limits on conversations of devtools ai that
// other conversations start (section 9 of docs/ai-plan.md, "Limits";
// section 2, "Records and locks"). They are safety nets against runaway
// recursion, not throttles:
//
//   - Depth: a chain of spawns is at most Limits.Depth deep, 4 by default.
//     A conversation a user started has depth 0, its children depth 1.
//   - Children: a conversation has at most Limits.Children spawned
//     conversations live at once, 16 by default.
//   - Machine: at most Limits.Machine spawned conversations are live on
//     the machine at once, by default 32 and at most one per GiB of
//     physical memory (P0 measured about 350 MiB per conversation, harness,
//     host and MCP process together; docs/ai-p0-results.md).
//   - Rate: a conversation spawns at most Limits.Rate conversations within
//     any minute, 10 by default.
//
// An `ai-spawn <depth> <per-conversation> <per-machine> [<per-minute>]`
// line of the config replaces the defaults it names, the one-per-GiB bound
// included; a line of three numbers leaves the rate at 10 a minute.
//
// The machine and children limits are enforced by Reserve under an
// exclusive flock on <state>/ai/quota.lock, so that two spawns, of one
// conversation or of two, that race never pass the limit together: the
// count and the write of the spawn spec that holds the place happen under
// one lock. The lock is a platform.Lock, released by Release or by the
// death of its holder, so a spawning process that dies never leaves the
// quota locked. The child's host takes the spec with Claim, under the
// same lock, and writes its record and run file before it lets go, so
// the place it holds passes from the spec to the live host without a gap;
// a spec older than SpecTTL is no longer counted and cannot be claimed.
// A spawn that has work to do before its spec is final, a worktree to
// check out, takes its place first with HoldPlace, under the same lock and
// limits, as a placeholder spec whose time it keeps fresh meanwhile, and
// StartHeld writes the final spec in that place.
// A spawned conversation that stopped and is resumed starts a new host,
// which takes a place again with Admit, under the same lock and the same
// limits. The count is complete or refused (ErrCensus): a run or spawn
// directory of more names than are read, or a live host whose record
// cannot be read, stops spawns rather than let one through on too low a
// count.
//
// The rate of a conversation is AllowRate's, a sliding window over the
// times of its recent spawns kept in <state>/ai/rate/<id>.json under the
// quota lock, so that a host that ends and is resumed does not start the
// window over. An external caller, which has no conversation id, has a
// RateLimiter in its `devtools ai mcp` process.
//
// A conversation counts as live only when its host does: a run file of
// <state>/ai/run whose pid is a process with the start time the file
// recorded (platform.StartTime). A run file alone proves nothing, because
// a killed host leaves its run file behind and the pid may go to another
// process later.
//
// Every file this package reads goes through store, bounded: run files,
// records and specs each to their own byte cap, and the run and spawn
// directories to a bounded number of names.
//
// The package also starts spawned conversations (launcher.go): Start
// chooses a launcher before anything is written (Choose: the multiplexer's
// pane, which the CLI adapts from mux, then always the headless launcher
// of headless.go, which runs `devtools ai host <id>` detached through
// internal/ai/proc), reserves the place and writes the spec, launches, and
// waits up to ReadyWait for the child's hello on its endpoint (ready.go),
// whose welcome names the turn of the spec's prompt. The spec carries the
// end of that wait (ReadyBy), past which a child sends no prompt, and a
// spawn that gives up takes its spec back (Withdraw), or, when the child
// took it first, fails with UncertainError, which names the child.
//
// The package imports nothing of mux, backend, the server, the client or
// the hub (import rule 14).
package spawn
