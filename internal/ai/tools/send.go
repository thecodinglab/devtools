package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"devtools/internal/ai/harness"
	"devtools/internal/ai/wire"
)

// conversation_send and conversation_interrupt (section 7 of the plan,
// "Wider tools", and section 9, "Identity"): a message to a conversation
// the caller spawned, or one that a conversation it spawned spawned in
// turn, and the end of such a conversation's running turn. They reach
// only the strict descendants of Caller.Conversation, as the records'
// parents link them (store.Dir.IsDescendant): never the caller itself,
// its parent, a sibling or any other conversation of the machine, and
// nothing for an external caller, which is no conversation and has none.
// Each refusal comes before anything is dialled.
//
// The parents are read from the records, which each conversation's own
// host writes, and any process of the user could write one that makes a
// conversation a descendant of another. That is accepted: both harnesses
// run with every permission of the user anyway (section 9, "Every
// permission, explicitly"), so the check keeps a model to the
// conversations it started, not the user's own processes out.
//
// The target is reached as conversation_status reaches it: a view's
// hello, without ai.watch, the dial and the hello within dialTimeout. A
// target that no host runs is an error that says it is not running; one
// whose host runs but cannot be reached is an error with the reason. A
// send returns the turn its message started (the host's SendReply), so
// that status and wait bind to that turn and never answer with the turn
// before it; a message steered into a running Claude turn shares that
// turn's result, which ai.turn answers through store.LastTurn.Also. The
// send's call to the host is bounded by callTimeout, as the harness may
// take a while to take a message; the interrupt by lookTimeout.

// The deliveries a send offers. "now", which ends the running turn first
// (harness.Now), is not offered: a model that means it interrupts and
// then sends.
const (
	deliveryQueue = "queue"
	deliverySteer = "steer"
)

var sendSpec = Spec{
	Name: NameSend,
	Description: "Send a message (a follow-up prompt, more instructions or a correction) to an AI " +
		"agent conversation this conversation spawned with conversation_spawn, or to one that such a " +
		"sub-agent spawned in turn: only to descendants, never to itself, its parent or another conversation. " +
		"delivery queue sends it once the running turn has ended (at once when it is idle); steer writes it " +
		"into the running turn, which the agent reads at its next step. It returns the turn the message " +
		"started, which conversation_status and conversation_wait take to read its final answer. " +
		"It sends an ordinary message: it does not answer a pending_question that conversation_status " +
		"reports, which is for the user to answer, and a queued message waits until that turn has ended.",
	InputSchema: schema(`{
		"type": "object",
		"properties": {
			"ref": ` + devtoolsRefSchema + `,
			"text": {"type": "string", "minLength": 1, "maxLength": 524288, "description": "The message."},
			"delivery": {"type": "string", "enum": ["queue", "steer"], "description": "queue: after the running turn, as a turn of its own; steer: into the running turn."}
		},
		"required": ["ref", "text", "delivery"],
		"additionalProperties": false
	}`),
}

var interruptSpec = Spec{
	Name: NameInterrupt,
	Description: "Interrupt (stop, cancel, abort) the running turn of an AI agent conversation this conversation " +
		"spawned with conversation_spawn, or of one that such a sub-agent spawned in turn: only descendants, " +
		"never itself, its parent or another conversation. The conversation stays open and takes the next " +
		"message of conversation_send; a message queued for it is kept. When its harness did not stop the turn " +
		"for an earlier interrupt, this one ends the harness's process instead, and the conversation goes on " +
		"with its session resumed. Use conversation_status to see how its turn ended.",
	InputSchema: schema(`{
		"type": "object",
		"properties": {
			"ref": ` + devtoolsRefSchema + `
		},
		"required": ["ref"],
		"additionalProperties": false
	}`),
}

// sendInput is the input of conversation_send; Ref is decoded strictly
// on its own, and a nil field was not given.
type sendInput struct {
	Ref      json.RawMessage `json:"ref"`
	Text     *string         `json:"text"`
	Delivery *string         `json:"delivery"`
}

// interruptInput is the input of conversation_interrupt.
type interruptInput struct {
	Ref json.RawMessage `json:"ref"`
}

// sendOutput is the result of conversation_send: Turn is the turn its
// message started, as the target's host named it.
type sendOutput struct {
	Ref      refJSON `json:"ref"`
	Turn     string  `json:"turn"`
	Delivery string  `json:"delivery"`
	Machine  string  `json:"machine"`
}

// interruptOutput is the result of conversation_interrupt.
type interruptOutput struct {
	OK      bool    `json:"ok"`
	Ref     refJSON `json:"ref"`
	Machine string  `json:"machine"`
}

// input checks the input of a send and returns its target and the
// message as the host takes it.
func (in sendInput) input() (string, harness.Input, error) {
	id, err := devtoolsRef(in.Ref)
	if err != nil {
		return "", harness.Input{}, err
	}
	switch {
	case in.Text == nil || strings.TrimSpace(*in.Text) == "":
		return "", harness.Input{}, badf("text is required: the message to send")
	case len(*in.Text) > maxPrompt:
		return "", harness.Input{}, badf("text is %d bytes, more than %d", len(*in.Text), maxPrompt)
	}
	if in.Delivery == nil {
		return "", harness.Input{}, badf("delivery is required: queue (after the running turn) or steer (into it)")
	}
	msg := harness.Input{Text: *in.Text}
	switch *in.Delivery {
	case deliveryQueue:
		msg.Delivery = harness.Queue
	case deliverySteer:
		msg.Delivery = harness.Steer
	case string(harness.Now):
		return "", harness.Input{}, badf("delivery now is not offered: use conversation_interrupt, then send with queue")
	default:
		return "", harness.Input{}, badf("no delivery %q: use queue or steer", *in.Delivery)
	}
	return id, msg, nil
}

func (t *Tools) send(ctx context.Context, c Caller, in sendInput) (Result, error) {
	id, msg, err := in.input()
	if err != nil {
		return Result{}, err
	}
	if err := t.descendant(c, id, NameSend); err != nil {
		return Result{}, err
	}
	cl, err := t.reach(ctx, id)
	if err != nil {
		return Result{}, err
	}
	defer cl.Close()
	turn, err := cl.Send(ctx, msg)
	if err != nil {
		return Result{}, t.failed(id, err, "take the message",
			"whether it took the message: it may have, and sending it again may deliver it twice")
	}
	delivery := deliveryQueue
	if msg.Delivery == harness.Steer {
		delivery = deliverySteer
	}
	out := sendOutput{Ref: refJSON{Source: sourceDevtools, ID: id}, Turn: string(turn), Delivery: delivery, Machine: t.machine()}
	text, err := marshal(out)
	if err != nil {
		return Result{}, err
	}
	about := fmt.Sprintf("Sent the message to the conversation %s on the machine %s (%s). "+
		"Follow it with conversation_status or conversation_wait and this turn.", id, out.Machine, delivery)
	return Result{Text: about + "\n" + text + "\n", Value: out}, nil
}

func (t *Tools) interrupt(ctx context.Context, c Caller, in interruptInput) (Result, error) {
	id, err := devtoolsRef(in.Ref)
	if err != nil {
		return Result{}, err
	}
	if err := t.descendant(c, id, NameInterrupt); err != nil {
		return Result{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, lookTimeout)
	defer cancel()
	cl, err := t.reach(ctx, id)
	if err != nil {
		return Result{}, err
	}
	defer cl.Close()
	if err := cl.Interrupt(ctx, false); err != nil {
		return Result{}, t.failed(id, err, "interrupt its turn",
			"whether it interrupted the turn: it may have, and interrupting again may stop the turn after it")
	}
	out := interruptOutput{OK: true, Ref: refJSON{Source: sourceDevtools, ID: id}, Machine: t.machine()}
	text, err := marshal(out)
	if err != nil {
		return Result{}, err
	}
	about := fmt.Sprintf("Interrupted the running turn of the conversation %s on the machine %s, if one ran; "+
		"conversation_status tells how it ended.", id, out.Machine)
	return Result{Text: about + "\n" + text + "\n", Value: out}, nil
}

// descendant returns nil when the conversation id is a strict descendant
// of the caller's conversation, and the error the tool name gives
// otherwise: for an external caller, for the caller itself, for a
// conversation the machine has no record of and for any other one. It
// reads records only (at most store.MaxSpawnDepth+1 of them, and one
// more for the error of a target that is no descendant), and dials
// nothing.
func (t *Tools) descendant(c Caller, id, name string) error {
	switch {
	case c.Conversation == "":
		return fmt.Errorf("%s reaches only the conversations a devtools ai conversation spawned, "+
			"and this caller is no devtools ai conversation", name)
	case c.Conversation == id:
		return fmt.Errorf("%s never reaches the conversation that calls it, only the conversations it spawned", name)
	}
	ok, err := t.dir().IsDescendant(c.Conversation, id)
	switch {
	case err != nil:
		return fmt.Errorf("the caller %q is not a conversation of devtools ai: %w", c.Conversation, err)
	case ok:
		return nil
	}
	if err := t.known(id); err != nil {
		return err
	}
	return fmt.Errorf("%s reaches only the conversations this one spawned, and those they spawned; "+
		"%s is not one of them", name, id)
}

// reach connects to the host of the conversation id as a view, as
// conversation_status does: an error that says it is not running when no
// host runs it, and one with the reason when its host runs but cannot be
// reached.
func (t *Tools) reach(ctx context.Context, id string) (*wire.Client, error) {
	cl, _, err := t.attach(ctx, id, false)
	switch {
	case errors.Is(err, errNoHost):
		return nil, t.notRunning(id)
	case err != nil:
		return nil, fmt.Errorf("the conversation %s cannot be reached now: %w", id, err)
	}
	return cl, nil
}

// notRunning is the error of a conversation id that no host runs.
func (t *Tools) notRunning(id string) error {
	return fmt.Errorf("the conversation %s is not running on the machine %s", id, t.machine())
}

// failed is the error of a request to the host of the conversation id
// that failed with err. A host that answered with an error refused it:
// it did not do what (words completing "its host did not ..."). A
// conversation that ended meanwhile, or whose host closed the connection
// and no longer runs, is not running. Any other failure, the end of ctx
// or of the connection before the host answered, leaves the outcome
// unknown, as the request may have been written and done with only its
// answer lost: the error then says that it is not known whether (unsure,
// words completing "it is not known ...") and warns against doing it
// again blindly, since a second message or a second interrupt does not
// undo the first but adds to it.
func (t *Tools) failed(id string, err error, what, unsure string) error {
	var we *wire.Error
	switch {
	case errors.As(err, &we) && we.Code == wire.CodeEnded, errors.Is(err, wire.ErrClosed) && !t.running(id):
		return t.notRunning(id)
	case errors.As(err, &we):
		return fmt.Errorf("the host of the conversation %s did not %s: %w", id, what, err)
	}
	return fmt.Errorf("the host of the conversation %s did not answer (%w), so it is not known %s; "+
		"read conversation_status before trying again", id, err, unsure)
}
