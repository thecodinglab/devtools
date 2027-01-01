// Package phone is devtools phone and devtools pair: what a phone reaches
// on this machine over ssh, and what this machine sends it
// (docs/mobile-plan.md; docs/mobile-protocol.md is the contract with the
// app, internal/phone/phonewire the same in types).
//
// It is imported by internal/cli only (import rule 19). It may import the
// server's client side (remote.Bridge, proto), internal/ai and
// internal/devgit; the server knows nothing of it but the program it runs
// for a push (server.PushRunner) and the files of proto/phone.go.
//
// What it needs of other packages is declared where that package is:
//
//	devgit.ReviewFunc, PlanFunc, MergeFunc   the diff and the merge of a worktree (devgit/review.go)
//	store.Prepared                           a conversation to be started (ai/store/prepared.go)
//	server.PushRunner, proto.PushJob         the job of a push (server/push.go)
//	store.StartFailure                       why a conversation did not start (ai/store/startfailure.go)
//
// and what its own parts give each other in this file's neighbour,
// seams.go.
package phone
