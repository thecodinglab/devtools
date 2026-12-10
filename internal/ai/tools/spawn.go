package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"devtools/internal/ai/harness"
	"devtools/internal/ai/spawn"
	"devtools/internal/ai/store"
)

// conversation_spawn (section 7 of the plan, "Spawn and results"): a new
// conversation of devtools ai on a harness, started with a prompt in the
// caller's directory, which runs on by itself; the caller follows it with
// conversation_status and conversation_wait, bound to the turn the prompt
// started.
//
// The order is that of section 2, "Launchers", and section 9, "Limits":
// the input is checked, then the caller's depth (the child's is one more),
// the caller's live children and its spawn rate, each refused before
// anything is asked or written; then spawn.StartWithin chooses a launcher
// (each one's Ready, the headless one last, before anything is written),
// reserves a place of the machine's quota under its lock by writing the
// spec, launches, and waits up to ReadyWait for the child's hello. A
// launch or a hello that fails removes the spec, and the error names the
// launcher; when the child took its spec before the spawn gave up, it may
// run, and the error says so and gives its ref (spawn.UncertainError).
// The rate counts every spawn that passed the depth and the
// children, launched or not, so that a model that retries a failing spawn
// in a loop is held to it as well.
//
// An external caller (Caller.Conversation "") has depth 0, no live
// children to count and a rate of its own in this Tools; its child
// records no parent. A conversation's rate limiter lives as long as the
// Tools does, which is the life of its host.

var spawnSpec = Spec{
	Name: NameSpawn,
	Description: "Spawn (start, launch, delegate to) a new AI coding agent conversation, a sub-agent: Claude " +
		"Code (claude) or Codex (codex) on this machine, in the caller's working directory and worktree, " +
		"with a first prompt it starts working on at once. Use it to hand a task to another agent, run " +
		"work in parallel, or get a second opinion from the other harness. It returns as soon as the new " +
		"conversation runs: its ref and the turn its prompt started, which conversation_status and " +
		"conversation_wait take to follow it and read its final answer. The new conversation runs with " +
		"every permission, as this one does. It opens as a tab (or a split) of devtools when a devtools " +
		"server runs on the machine, and headless otherwise. Limits, by default: a chain of spawns at most 4 " +
		"deep, 16 live spawned conversations per conversation, 10 spawns a minute, and a per-machine limit.",
	InputSchema: schema(`{
		"type": "object",
		"properties": {
			"harness": {"type": "string", "enum": ["claude", "codex"], "description": "The harness the new conversation runs on."},
			"prompt": {"type": "string", "minLength": 1, "maxLength": 524288, "description": "The first message: the task, with everything the new agent needs to know."},
			"model": {"type": "string", "minLength": 1, "maxLength": 256, "description": "The model; leave it out for the harness's default (harnesses_list lists the models)."},
			"effort": {"type": "string", "minLength": 1, "maxLength": 256, "description": "The reasoning effort; leave it out for the model's default."},
			"placement": {"type": "string", "enum": ["tab", "split"], "description": "Inside devtools: a new tab (the default) or a split beside the caller's pane. Ignored when headless."},
			"title": {"type": "string", "minLength": 1, "maxLength": 200, "description": "A short title of the new conversation; leave it out to take it from the prompt."}
		},
		"required": ["harness", "prompt"],
		"additionalProperties": false
	}`),
}

// The bounds of a spawn's input. maxPrompt keeps the spec well below
// store.MaxSpawnSpec, its JSON escapes included; the words and the title
// are those of store.SpawnSpec.Check, the title shorter still, as it is a
// line in a sidebar.
const (
	maxPrompt     = 512 << 10
	maxSpawnWord  = 256
	maxSpawnTitle = 200
)

// spawnInput is the input of conversation_spawn; a nil field was not
// given.
type spawnInput struct {
	Harness   *string `json:"harness"`
	Prompt    *string `json:"prompt"`
	Model     *string `json:"model"`
	Effort    *string `json:"effort"`
	Placement *string `json:"placement"`
	Title     *string `json:"title"`
}

// spawnOutput is the result of conversation_spawn. Pane is the pane the
// launcher opened, "" for a headless conversation; Launcher names the
// launcher.
type spawnOutput struct {
	Ref      refJSON `json:"ref"`
	Turn     string  `json:"turn"`
	Pane     string  `json:"pane"`
	Launcher string  `json:"launcher"`
	Harness  string  `json:"harness"`
	Depth    int     `json:"depth"`
	Machine  string  `json:"machine"`
}

// spec checks the input and makes the spawn spec of it for the caller:
// a new id, the caller as the parent, one more than its depth, its
// directory.
func (in spawnInput) spec(c Caller, now time.Time) (*store.SpawnSpec, error) {
	if in.Harness == nil {
		return nil, badf("harness is required: claude or codex")
	}
	h := harness.Name(*in.Harness)
	if !h.Valid() {
		return nil, badf("no harness %q: use claude or codex", *in.Harness)
	}
	if in.Prompt == nil || strings.TrimSpace(*in.Prompt) == "" {
		return nil, badf("prompt is required: the first message of the new conversation")
	}
	if len(*in.Prompt) > maxPrompt {
		return nil, badf("prompt is %d bytes, more than %d", len(*in.Prompt), maxPrompt)
	}
	s := &store.SpawnSpec{
		ID: store.NewID(), Parent: c.Conversation, Depth: c.Depth + 1, Harness: h,
		Prompt: *in.Prompt, Created: now.UTC(),
	}
	word := func(name string, v *string, max int) (string, error) {
		if v == nil {
			return "", nil
		}
		switch {
		case *v == "":
			return "", badf("%s is empty; leave it out for the default", name)
		case len(*v) > max:
			return "", badf("%s is %d bytes, more than %d", name, len(*v), max)
		case strings.ContainsFunc(*v, func(r rune) bool { return r < 0x20 || r == 0x7f }):
			return "", badf("%s has a control character", name)
		}
		return *v, nil
	}
	var err error
	if s.Model, err = word("model", in.Model, maxSpawnWord); err != nil {
		return nil, err
	}
	if s.Effort, err = word("effort", in.Effort, maxSpawnWord); err != nil {
		return nil, err
	}
	if s.Title, err = word("title", in.Title, maxSpawnTitle); err != nil {
		return nil, err
	}
	if in.Placement != nil {
		switch p := *in.Placement; p {
		case store.PlacementTab, store.PlacementSplit:
			s.Placement = p
		default:
			return nil, badf("no placement %q: use tab or split", p)
		}
	}
	return s, nil
}

func (t *Tools) spawn(ctx context.Context, c Caller, in spawnInput) (Result, error) {
	s, err := in.spec(c, t.now())
	if err != nil {
		return Result{}, err
	}
	if c.Cwd == "" || !filepath.IsAbs(c.Cwd) {
		return Result{}, errors.New("the caller's directory is not known, so there is nowhere to spawn a conversation")
	}
	s.Cwd = filepath.Clean(c.Cwd)
	if c.Conversation != "" && !store.Valid(c.Conversation) {
		return Result{}, fmt.Errorf("the caller %q is not a conversation of devtools ai", c.Conversation)
	}
	l := t.limits()
	d := t.dir()
	if err := l.CheckDepth(c.Depth); err != nil {
		return Result{}, err
	}
	if c.Conversation != "" {
		n, err := spawn.LiveChildren(d, c.Conversation)
		if err != nil {
			return Result{}, err
		}
		if n >= l.Children {
			return Result{}, fmt.Errorf("%w (%d live, at most %d)", spawn.ErrChildren, n, l.Children)
		}
	}
	if c.Conversation != "" {
		err = spawn.AllowRate(d, c.Conversation, l.Rate, t.now())
	} else {
		err = t.rate(l).Allow()
	}
	if err != nil {
		return Result{}, err
	}
	var launchers []spawn.Launcher
	if t.Launchers != nil {
		launchers = t.Launchers()
	}
	started, err := spawn.StartWithin(ctx, d, l, s, launchers, t.headless(), t.ReadyWait)
	var uncertain *spawn.UncertainError
	if errors.As(err, &uncertain) {
		// The child took its spec and may be working on the prompt: the
		// model gets its ref, to look at it before it spawns again.
		ref, merr := json.Marshal(refJSON{Source: sourceDevtools, ID: uncertain.ID})
		if merr != nil {
			return Result{}, err
		}
		return Result{}, fmt.Errorf("%w; its ref is %s", err, ref)
	}
	if err != nil {
		return Result{}, err
	}
	out := spawnOutput{
		Ref:  refJSON{Source: sourceDevtools, ID: s.ID},
		Turn: string(started.Welcome.SpawnTurn), Pane: started.Pane, Launcher: started.Launcher,
		Harness: string(s.Harness), Depth: s.Depth, Machine: t.machine(),
	}
	text, err := marshal(out)
	if err != nil {
		return Result{}, err
	}
	about := fmt.Sprintf("Spawned the conversation %s on %s (%s) on the machine %s; it is working on the prompt now. "+
		"Follow it with conversation_status or conversation_wait and this ref; the turn is the one its prompt started.",
		s.ID, s.Harness, where(started), out.Machine)
	return Result{Text: about + "\n" + text + "\n", Value: out}, nil
}

// where words where a spawned conversation runs, for the text of the
// result.
func where(s spawn.Started) string {
	if s.Pane == "" {
		return s.Launcher
	}
	return s.Launcher + ", pane " + s.Pane
}

// limits are the Tools' Limits, or this machine's defaults when they are
// the zero value, read once.
func (t *Tools) limits() spawn.Limits {
	if t.Limits != (spawn.Limits{}) {
		return t.Limits
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.defLimits == (spawn.Limits{}) {
		t.defLimits = spawn.Current(nil)
	}
	return t.defLimits
}

// dir is the state directory: Dir, or the index's.
func (t *Tools) dir() store.Dir {
	if t.Dir.Root() != "" {
		return t.Dir
	}
	return t.Index.Dir
}

// headless is the launcher of last resort: Headless, or the headless
// launcher of this executable with Env, on the state directory.
func (t *Tools) headless() spawn.Launcher {
	if t.Headless != nil {
		return t.Headless
	}
	return spawn.Headless{Dir: t.dir(), Env: t.Env}
}

// rate returns the spawn rate limiter of the external caller, made at
// its first spawn with the rate of l and the Tools' clock. An external
// caller has no conversation id to keep its times under in the state
// directory, as spawn.AllowRate keeps a conversation's; `devtools ai mcp`
// serves its one external caller and keeps them for as long as it runs.
func (t *Tools) rate(l spawn.Limits) *spawn.RateLimiter {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.external == nil {
		t.external = spawn.NewRateLimiter(l.Rate, t.now)
	}
	return t.external
}
