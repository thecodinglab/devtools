package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"devtools/internal/ai/harness"
	"devtools/internal/ai/index"
	"devtools/internal/ai/spawn"
	"devtools/internal/ai/store"
	"devtools/internal/devgit"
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
//
// With worktree {project, branch, from?} (section 7, "Wider tools") the
// child runs in a worktree of a project instead of the caller's directory.
// The input is checked first with the rest, before any git runs: the
// project is a name, the branch and from no option, and placement split
// is refused with it, as a split beside the caller's pane would sit in
// another worktree's session. Once the depth, the children and the rate
// have passed, and before any spec is written, the project is found among
// the index's roots (devgit.ProjectRoot); only a bare-layout project has
// worktrees, so a plain repository is refused. The worktree is
// <project>/<devgit.WorktreeName(branch)>: one already there, a worktree
// that git registers at that path, of that project on that branch, is
// reused, and refused together with from, which it could not honour;
// anything else there is refused. Otherwise the spawn first takes its
// place of the machine's and the caller's quota (spawn.HoldPlace), so
// that a spawn the quota refuses makes no branch and no checkout, and then
// devgit.AddWorktreeContext makes the worktree: an existing branch, local
// or on origin's exact remote-tracking ref, as it is, with from refused;
// a new one at from, which it requires. git's messages, which the
// repository's hooks and files can fill, are fenced as untrusted
// (repoError). The spec then runs in it, written in the held place
// (spawn.StartHeld), with the placement worktree: a launcher opens it in a
// tab of that worktree's session, even from a pane of another. A spawn
// that fails after the worktree was made leaves it, as it may be wanted
// for the task again, and its error names its path. The call has
// worktreeAddTimeout for the checkout besides callTimeout.
//
// With continue_from, a ref of any source (section 7, "Wider tools"), the
// child continues that conversation. The ref is checked with the input
// (index.Ref.Valid), and looked up once the limits have passed and before
// any worktree or spec is written, so an unknown ref writes nothing.
// Without fork, the newest turns of the source are carried
// (index.Carry): they go in the spec, and the child's host gives them to
// the new session as its preamble, fenced and labelled as an earlier part
// of the conversation (section 5). The spec, prompt included, must stay
// within store.MaxSpawnSpec, so the carried items get what the rest of the
// spec leaves, measured as JSON, at most maxCarry bytes; once the
// directory is final the oldest items go until the spec fits. With fork,
// the child forks the source's harness session inside its harness
// (index.ForkSource): the harness must be the source's (a devtools
// conversation's latest segment's), so that is checked, and the session
// must be known. Claude finds a session only under the project directory
// of the cwd it ran in, so a claude fork runs in the source's directory,
// and a claude fork into a worktree is refused with the input; a codex
// fork runs in the caller's directory or the worktree, which thread/fork
// takes as its cwd.
//
// With preset review the child reviews the changes of the directory it
// runs in, with the diff attached to its first message (review.go); the
// prompt is then optional, the focus of the review.
//
// With notify the child notes the end of each of its turns to the caller
// (section 2 of the plan, "Results back to the parent"): its spec and
// record say NotifyParent, and its host sends ai.notify to the caller's,
// which queues a short note while it is idle (internal/ai/host,
// notify.go). An external caller has no conversation to queue a note
// into, so notify is refused for it with the input.

var spawnSpec = Spec{
	Name: NameSpawn,
	Description: "Spawn (start, launch, delegate to) a new AI coding agent conversation, a sub-agent: Claude " +
		"Code (claude) or Codex (codex) on this machine, in the caller's working directory and worktree, " +
		"with a first prompt it starts working on at once. Use it to hand a task to another agent, run " +
		"work in parallel, or get a second opinion from the other harness. It returns as soon as the new " +
		"conversation runs: its ref and the turn its prompt started, which conversation_status and " +
		"conversation_wait take to follow it and read its final answer. The new conversation runs with " +
		"every permission, as this one does. It opens as a tab (or a split) of devtools when a devtools " +
		"server runs on the machine, and headless otherwise. With worktree it runs instead in a git worktree " +
		"of a project of the workspace (a branch checked out beside the others, as worktrees_list lists " +
		"them): the worktree of that branch when there is one, else a new one made for it, from the start " +
		"point from for a new branch; it then opens in that worktree's devtools session. Limits, by default: " +
		"a chain of spawns at most 4 deep, 16 live spawned conversations per conversation, 10 spawns a " +
		"minute, and a per-machine limit. With continue_from (a ref from conversations_search, of any source) " +
		"the new conversation continues that one: its newest turns are carried into the new conversation as " +
		"context, on any harness; with fork as well, the harness forks that conversation's own session " +
		"instead, which keeps all of it but must use the harness it ran on (a claude fork runs in that " +
		"session's directory and cannot go with worktree). With preset review the new conversation reviews " +
		"(code review, second opinion) the changes of the worktree it runs in against review_base (main by " +
		"default: what the branch changed since it left the default branch, the one origin's HEAD names, else main or master; upstream: what is not pushed; " +
		"uncommitted: what is not committed): the diff is attached to its first message, and Codex runs its " +
		"own review; prompt is then optional and gives the review a focus. Its final answer is the findings. With " +
		"notify, each time the new conversation finishes a turn while this conversation is idle, a short note " +
		"with its status and the start of its final message is queued here as a message from devtools; while " +
		"this conversation is busy (waiting for it, say) the note is dropped, as conversation_wait and " +
		"conversation_status give the same.",
	InputSchema: schema(`{
		"type": "object",
		"properties": {
			"harness": {"type": "string", "enum": ["claude", "codex"], "description": "The harness the new conversation runs on."},
			"prompt": {"type": "string", "minLength": 1, "maxLength": 524288, "description": "The first message: the task, with everything the new agent needs to know. Required, except with preset review, where it is the focus of the review."},
			"model": {"type": "string", "minLength": 1, "maxLength": 256, "description": "The model; leave it out for the harness's default (harnesses_list lists the models)."},
			"effort": {"type": "string", "minLength": 1, "maxLength": 256, "description": "The reasoning effort; leave it out for the model's default."},
			"placement": {"type": "string", "enum": ["tab", "split"], "description": "Inside devtools: a new tab (the default) or a split beside the caller's pane. Ignored when headless. A split cannot go with worktree."},
			"title": {"type": "string", "minLength": 1, "maxLength": 200, "description": "A short title of the new conversation; leave it out to take it from the prompt."},
			"worktree": {
				"type": "object",
				"description": "Run the new conversation in a worktree of a project instead of the caller's directory: the worktree of branch, made when there is none.",
				"properties": {
					"project": {"type": "string", "minLength": 1, "maxLength": 255, "description": "The project, a bare-layout project of a workspace root, as worktrees_list names it."},
					"branch": {"type": "string", "minLength": 1, "maxLength": 255, "description": "The branch: an existing one (local or on origin) is checked out, a new one is made from from."},
					"from": {"type": "string", "minLength": 1, "maxLength": 255, "description": "The start point (a branch, tag or commit) of a new branch, which a new branch needs; leave it out to check out an existing branch (local or on origin), or to reuse its worktree, where it is refused."}
				},
				"required": ["project", "branch"],
				"additionalProperties": false
			},
			"continue_from": {
				"type": "object",
				"description": "Continue this conversation: a ref as conversations_search gives it. Its newest turns are carried into the new conversation as context, or with fork its session is forked.",
				"properties": {
					"source": {"type": "string", "enum": ["devtools", "claude", "codex"]},
					"id": {"type": "string", "minLength": 1, "maxLength": 256}
				},
				"required": ["source", "id"],
				"additionalProperties": false
			},
			"fork": {"type": "boolean", "description": "With continue_from: fork the conversation's own harness session instead of carrying its turns. harness must be the one it ran on."},
			"preset": {"type": "string", "enum": ["review"], "description": "review: the new conversation reviews the changes of the worktree it runs in, with the diff attached to its first message. Not with fork."},
			"review_base": {"type": "string", "enum": ["main", "upstream", "uncommitted"], "description": "With preset review: what the changes are taken against, main by default."},
			"notify": {"type": "boolean", "description": "Queue a short note into this conversation when the new one finishes a turn while this one is idle. false by default."}
		},
		"required": ["harness"],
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

// The bounds of the carried context of a spawn with continue_from.
// maxCarry bounds the JSON of the carried items: four times
// harness.DefaultCarryMax, the bound of their rendering in the child,
// which leaves room for the encoding around each item and its escapes, so
// that whatever the rendering takes is carried. minCarry is the least room
// a carry is made with: a prompt that leaves less is refused. specSlack is
// room kept for what is set after the room is measured, the spec's
// ReadyBy and the name of the harness the items came from.
const (
	maxCarry  = 4 * harness.DefaultCarryMax
	minCarry  = 4 << 10
	specSlack = 256
)

// The bounds of a spawn into a worktree. maxGitName bounds the project,
// the branch and the start point: 255 bytes, the longest name of a file
// that most file systems keep, which a project and a worktree are.
// maxDotGit bounds the read of a worktree's .git file, one line naming
// its git directory, and of that registration's gitdir file, one line
// naming the .git file back. worktreeAddTimeout bounds git worktree add,
// which checks out every file of the branch: two minutes, which a checkout
// of a large repository on a local disk keeps within. The call of such a
// spawn is bounded by callTimeout and worktreeAddTimeout together
// (spawnInput.timeout), so that the checkout has its two minutes and the
// launch and the child's hello their time after it.
const (
	maxGitName         = 255
	maxDotGit          = 4 << 10
	worktreeAddTimeout = 2 * time.Minute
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
	// Worktree is the object {project, branch, from?}, decoded as strictly
	// as the input (spawnInput.target); nil when not given.
	Worktree json.RawMessage `json:"worktree"`
	// ContinueFrom is a ref {source, id}, decoded as strictly
	// (spawnInput.continuation); nil when not given.
	ContinueFrom json.RawMessage `json:"continue_from"`
	Fork         *bool           `json:"fork"`
	// Preset is "review" for a review (review.go), and ReviewBase its
	// base.
	Preset     *string `json:"preset"`
	ReviewBase *string `json:"review_base"`
	// Notify asks for the note of each of the child's turns (notify).
	Notify *bool `json:"notify"`
}

// timeout bounds the call of a spawn with this input: callTimeout, and
// worktreeAddTimeout more with a worktree, which git may have to check
// out first. A caller's earlier end still ends the call.
func (in spawnInput) timeout() time.Duration {
	if in.Worktree != nil {
		return callTimeout + worktreeAddTimeout
	}
	return callTimeout
}

// continuation is the checked continue_from of a spawn: the source and
// whether it is forked.
type continuation struct {
	ref  index.Ref
	fork bool
}

// worktreeInput is the worktree of a spawn's input; a nil field was not
// given.
type worktreeInput struct {
	Project *string `json:"project"`
	Branch  *string `json:"branch"`
	From    *string `json:"from"`
}

// spawnTarget is a checked worktree of a spawn: a project's name, a
// branch whose worktree name (devgit.WorktreeName) is a plain name of a
// directory, and the start point from, "" for none. Neither branch nor
// from begins with '-'.
type spawnTarget struct {
	project, branch, from string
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
	// Worktree is the worktree the conversation runs in when the spawn
	// named one, nil otherwise.
	Worktree *spawnWorktreeJSON `json:"worktree,omitempty"`
	// ContinuedFrom is the conversation it continues, nil for none;
	// Forked says that its session was forked from that one's, Carried
	// how many items of that one were carried otherwise.
	ContinuedFrom *refJSON `json:"continued_from,omitempty"`
	Forked        bool     `json:"forked,omitempty"`
	Carried       int      `json:"carried,omitempty"`
	// Preset is the preset of the spawn, "" for none; Review is the
	// review of the preset review.
	Preset string      `json:"preset,omitempty"`
	Review *reviewJSON `json:"review,omitempty"`
	// Notify says that the child notes the end of its turns to the
	// caller.
	Notify bool `json:"notify,omitempty"`
}

// spawnWorktreeJSON is the worktree of a spawn's result: its project, its
// name (the directory under the project), its path, its branch, and
// whether the spawn made it (false: it was there and is reused).
type spawnWorktreeJSON struct {
	Project  string `json:"project"`
	Worktree string `json:"worktree"`
	Path     string `json:"path"`
	Branch   string `json:"branch"`
	Created  bool   `json:"created"`
}

// spec checks the input and makes the spawn spec of it for the caller:
// a new id, the caller as the parent, one more than its depth. Its
// directory is set by spawn: the caller's, or the worktree of target. The
// prompt is required unless a preset is given; with preset review it is
// the focus, and composeReview makes the prompt later. notify true is
// refused for an external caller, which has no conversation to note to.
func (in spawnInput) spec(c Caller, now time.Time) (*store.SpawnSpec, error) {
	if in.Harness == nil {
		return nil, badf("harness is required: claude or codex")
	}
	h := harness.Name(*in.Harness)
	if !h.Valid() {
		return nil, badf("no harness %q: use claude or codex", *in.Harness)
	}
	switch {
	case in.Prompt == nil && in.Preset == nil:
		return nil, badf("prompt is required: the first message of the new conversation")
	case in.Prompt == nil:
	case strings.TrimSpace(*in.Prompt) == "" && in.Preset == nil:
		return nil, badf("prompt is required: the first message of the new conversation")
	case strings.TrimSpace(*in.Prompt) == "":
		return nil, badf("prompt is empty; leave it out for a review without a focus")
	case len(*in.Prompt) > maxPrompt:
		return nil, badf("prompt is %d bytes, more than %d", len(*in.Prompt), maxPrompt)
	}
	if in.Notify != nil && *in.Notify && c.Conversation == "" {
		return nil, badf("notify needs a conversation of devtools ai to note to, and this caller is none: leave notify out " +
			"and follow the new conversation with conversation_status or conversation_wait")
	}
	s := &store.SpawnSpec{
		ID: store.NewID(), Parent: c.Conversation, Depth: c.Depth + 1, Harness: h, Created: now.UTC(),
		NotifyParent: in.Notify != nil && *in.Notify,
	}
	if in.Prompt != nil {
		s.Prompt = *in.Prompt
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

// target checks the worktree of the input, nil when none was given, and
// runs no git: the object has only the fields project, branch and from,
// none null; project and branch are given; each is at most maxGitName
// bytes without a control character; the project is a name, not . or ..
// and without a '/'; neither the branch nor from begins with '-', which
// git could take for an option; the branch does not begin with refs/ or
// origin/, which devgit.WorktreeName drops, so the worktree's name would
// not be the branch's; and the worktree's name is a plain name of a
// directory. A worktree with placement split is refused: the split would
// sit beside the caller's pane, in another worktree's session.
func (in spawnInput) target() (*spawnTarget, error) {
	if in.Worktree == nil {
		return nil, nil
	}
	if raw := bytes.TrimSpace(in.Worktree); len(raw) == 0 || raw[0] != '{' {
		return nil, badf("worktree must be an object: {project, branch, from?}")
	}
	var wi worktreeInput
	if err := decodeStrict(in.Worktree, &wi); err != nil {
		return nil, fmt.Errorf("worktree: %w", err)
	}
	if in.Placement != nil && *in.Placement == store.PlacementSplit {
		return nil, badf("placement split cannot go with worktree: a split sits beside the caller's pane, in another worktree's session; leave placement out")
	}
	text := func(name string, v *string) (string, error) {
		switch {
		case v == nil:
			return "", nil
		case *v == "":
			return "", badf("worktree.%s is empty", name)
		case len(*v) > maxGitName:
			return "", badf("worktree.%s is %d bytes, more than %d", name, len(*v), maxGitName)
		case strings.ContainsFunc(*v, func(r rune) bool { return r < 0x20 || r == 0x7f }):
			return "", badf("worktree.%s has a control character", name)
		case strings.HasPrefix(*v, "-"):
			return "", badf("worktree.%s must not begin with '-': %q", name, *v)
		}
		return *v, nil
	}
	var tg spawnTarget
	var err error
	if tg.project, err = text("project", wi.Project); err != nil {
		return nil, err
	}
	if tg.branch, err = text("branch", wi.Branch); err != nil {
		return nil, err
	}
	if tg.from, err = text("from", wi.From); err != nil {
		return nil, err
	}
	switch {
	case tg.project == "":
		return nil, badf("worktree.project is required: the project, as worktrees_list names it")
	case tg.project == "." || tg.project == ".." || strings.ContainsRune(tg.project, '/'):
		return nil, badf("worktree.project %q is not the name of a project", tg.project)
	case tg.branch == "":
		return nil, badf("worktree.branch is required: the branch to run in")
	case strings.HasPrefix(tg.branch, "refs/") || strings.HasPrefix(tg.branch, "origin/"):
		return nil, badf("worktree.branch %q: name the branch without refs/ or origin/", tg.branch)
	}
	switch name := devgit.WorktreeName(tg.branch); name {
	case "", ".", "..", ".bare":
		return nil, badf("worktree.branch %q has no worktree name", tg.branch)
	}
	return &tg, nil
}

func (t *Tools) spawn(ctx context.Context, c Caller, in spawnInput) (Result, error) {
	s, err := in.spec(c, t.now())
	if err != nil {
		return Result{}, err
	}
	target, err := in.target()
	if err != nil {
		return Result{}, err
	}
	rv, err := in.review()
	if err != nil {
		return Result{}, err
	}
	cont, err := in.continuation()
	if err != nil {
		return Result{}, err
	}
	if target == nil {
		if c.Cwd == "" || !filepath.IsAbs(c.Cwd) {
			return Result{}, errors.New("the caller's directory is not known, so there is nowhere to spawn a conversation")
		}
		s.Cwd = filepath.Clean(c.Cwd)
	}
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
	if cont != nil {
		// With a worktree s.Cwd is still "": carryRoom keeps room for it.
		if err := t.continueFrom(ctx, *cont, s); err != nil {
			return Result{}, err
		}
	}
	var wt *spawnWorktreeJSON
	var hold *spawn.Hold
	// holdPlace takes the spawn's place of the quota before git makes or
	// writes anything for it, so that a spawn the quota refuses leaves no
	// branch, no checkout and no object of a review's snapshot; the place
	// is held while git works, and the readiness clock starts only once
	// the spec is final (spawn.StartHeld).
	holdPlace := func(cwd, placement string) error {
		placeholder := &store.SpawnSpec{
			ID: s.ID, Parent: s.Parent, Depth: s.Depth, Harness: s.Harness,
			Cwd: cwd, Placement: placement, Created: s.Created,
		}
		h, err := spawn.HoldPlace(d, l, placeholder)
		if err != nil {
			return err
		}
		hold = h
		return nil
	}
	defer func() {
		if hold != nil {
			hold.Release()
		}
	}()
	if target != nil {
		root, found, err := t.findWorktree(ctx, *target)
		if err != nil {
			return Result{}, err
		}
		wt = found
		if wt.Created {
			if err := holdPlace(wt.Path, store.PlacementWorktree); err != nil {
				return Result{}, err
			}
			if err := makeWorktree(ctx, root, *target, wt); err != nil {
				return Result{}, err
			}
		}
		s.Cwd, s.Placement = wt.Path, store.PlacementWorktree
	}
	var review *reviewJSON
	if rv != nil {
		if hold == nil {
			if err := holdPlace(s.Cwd, s.Placement); err != nil {
				return Result{}, err
			}
		}
		if review, err = composeReview(ctx, *rv, s); err != nil {
			if wt != nil && wt.Created {
				err = fmt.Errorf("%w; the worktree %s was made for it and is left", err, wt.Path)
			}
			return Result{}, err
		}
	}
	if err := fitCarry(s); err != nil {
		return Result{}, err
	}
	var launchers []spawn.Launcher
	if t.Launchers != nil {
		launchers = t.Launchers()
	}
	var started spawn.Started
	if hold != nil {
		started, err = spawn.StartHeld(ctx, d, l, s, hold, launchers, t.headless(), t.ReadyWait)
	} else {
		started, err = spawn.StartWithin(ctx, d, l, s, launchers, t.headless(), t.ReadyWait)
	}
	if err != nil && wt != nil && wt.Created {
		// The worktree stays: it may hold the task's next try, and only
		// the model knows whether it is wanted.
		err = fmt.Errorf("%w; the worktree %s was made for it and is left", err, wt.Path)
	}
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
		Harness: string(s.Harness), Depth: s.Depth, Machine: t.machine(), Worktree: wt,
	}
	if review != nil {
		out.Preset, out.Review = presetReview, review
	}
	out.Notify = s.NotifyParent
	switch {
	case s.Carry != nil:
		out.ContinuedFrom = &refJSON{Source: s.Carry.Source.Source, ID: s.Carry.Source.ID}
		out.Carried = len(s.Carry.Items)
	case s.Fork != nil:
		out.ContinuedFrom = &refJSON{Source: s.Fork.Source.Source, ID: s.Fork.Source.ID}
		out.Forked = true
	}
	text, err := marshal(out)
	if err != nil {
		return Result{}, err
	}
	about := fmt.Sprintf("Spawned the conversation %s on %s (%s) on the machine %s; it is working on the prompt now. "+
		"Follow it with conversation_status or conversation_wait and this ref; the turn is the one its prompt started.",
		s.ID, s.Harness, where(started), out.Machine)
	if wt != nil {
		made := "the existing worktree"
		if wt.Created {
			made = "the new worktree"
		}
		about += fmt.Sprintf(" It runs in %s %s of the project %s, on the branch %s, at %s.", made, wt.Worktree, wt.Project, wt.Branch, wt.Path)
	}
	switch {
	case s.Carry != nil:
		about += fmt.Sprintf(" It continues %s, of which it was given the newest %d items as context.", s.Carry.Source, len(s.Carry.Items))
	case s.Fork != nil:
		about += fmt.Sprintf(" It is a fork of %s, the %s session %s, in %s.", s.Fork.Source, s.Fork.Harness, s.Fork.Session, s.Cwd)
	}
	if r := review; r != nil {
		about += fmt.Sprintf(" It reviews the changes against %s (%s, from the commit %s): %d files changed, %d insertions, %d deletions; "+
			"its final message is the review.", r.Base, baseName(r.Base, r.Branch), r.BaseCommit, r.Files, r.Insertions, r.Deletions)
		switch {
		case r.patchCut && r.statCut:
			about += " The stat and the patch attached to it are cut; the reviewer can read the rest with git."
		case r.patchCut:
			about += " The patch attached to it is cut; the reviewer can read the rest with git."
		case r.statCut:
			about += " The stat attached to it is cut to its first files; the patch is whole."
		}
	}
	if s.NotifyParent {
		about += " When it finishes a turn while this conversation is idle, a note of it is queued here."
	}
	return Result{Text: about + "\n" + text + "\n", Value: out}, nil
}

// findWorktree is where a spawn into tg runs, and the absolute workspace
// root that holds its project, and makes nothing: the project is found
// among the index's roots (devgit.ProjectRoot) and must have the bare
// layout; the worktree <project>/<devgit.WorktreeName(branch)> is reused
// (Created false) when it is a worktree of the project on the branch
// (worktreeOn) and from is not given, refused when it is with from (an
// ambiguity: from could not be honoured) and when it is anything else,
// and is to be made (Created true, by makeWorktree) when nothing is
// there. A project the roots do not hold, or hold twice, and a plain
// repository are ErrBadArguments.
func (t *Tools) findWorktree(ctx context.Context, tg spawnTarget) (string, *spawnWorktreeJSON, error) {
	root, err := projectRoot(t.Index.Roots, tg.project)
	if err != nil {
		return "", nil, err
	}
	if root, err = filepath.Abs(root); err != nil {
		return "", nil, err
	}
	projectPath := filepath.Join(root, tg.project)
	bare := filepath.Join(projectPath, ".bare")
	if st, err := os.Stat(bare); err != nil || !st.IsDir() {
		return "", nil, badf("the project %s is a plain repository, which has no worktrees to spawn into: "+
			"leave worktree out to spawn in the caller's directory", tg.project)
	}
	name := devgit.WorktreeName(tg.branch)
	out := &spawnWorktreeJSON{Project: tg.project, Worktree: name, Path: filepath.Join(projectPath, name), Branch: tg.branch}
	there, err := worktreeOn(ctx, bare, out.Path, tg.branch)
	if err != nil {
		return "", nil, err
	}
	if there {
		if tg.from != "" {
			return "", nil, badf("the worktree %s of the branch %s is there already, so from %q cannot be its start point: "+
				"leave from out to spawn in it, or name another branch", out.Path, tg.branch, tg.from)
		}
		return root, out, nil
	}
	out.Created = true
	return root, out, nil
}

// makeWorktree makes the worktree out of tg under the workspace root
// root, by devgit.AddWorktreeContext within worktreeAddTimeout: an
// existing branch, local or on origin, is checked out as it is, and from
// is then refused (it could not be honoured); a new branch is made at
// from, which it needs. Those two refusals are ErrBadArguments, before git
// worktree add runs. git's own message, which can hold what the
// repository's hooks, filters and files wrote, is fenced as untrusted
// (repoError).
func makeWorktree(ctx context.Context, root string, tg spawnTarget, out *spawnWorktreeJSON) error {
	actx, cancel := context.WithTimeout(ctx, worktreeAddTimeout)
	defer cancel()
	r, err := devgit.AddWorktreeContext(actx, root, tg.project, tg.branch, tg.from)
	switch {
	case errors.Is(err, devgit.ErrExistingBranch):
		return badf("the branch %s is in the project %s or on origin already, so from %q cannot be its start point: "+
			"leave from out to check it out as it is, or name a new branch", tg.branch, tg.project, tg.from)
	case errors.Is(err, devgit.ErrNoStartPoint):
		return badf("the branch %s is neither in the project %s nor on origin: give from, the start point of the new branch",
			tg.branch, tg.project)
	case err != nil && actx.Err() != nil:
		// git was killed, by the end of the call or of worktreeAddTimeout,
		// and took back what it made (devgit.AddWorktreeContext).
		return fmt.Errorf("the worktree of the branch %s of %s was not made in time (at most %s): %w",
			tg.branch, tg.project, worktreeAddTimeout, actx.Err())
	case err != nil:
		return repoErrorf(err, "The worktree of the branch %s of the project %s could not be made.", tg.branch, tg.project)
	case r.WorktreePath != out.Path:
		return fmt.Errorf("the worktree of the branch %s was made at %s, not at %s", tg.branch, r.WorktreePath, out.Path)
	}
	return nil
}

// worktreeOn reports whether path is a worktree of the bare repository
// bare checked out on branch, and false when nothing is there. Its .git
// must be a file of at most maxDotGit bytes naming a git directory under
// <bare>/worktrees (compared canonical); that registration's own gitdir
// file, as bounded, must name this .git back (compared canonical, a
// relative one taken from the registration), so that a copy of a .git
// file left where a worktree was moved from is not taken for the worktree
// git registers elsewhere, whose index it would share; and git must report
// branch as its current branch (devgit.StatusContext, within
// statusTimeout). Anything else at path is an error that says what is
// there; git's own message and the branch it reports are the repository's
// text, fenced (repoError).
func worktreeOn(ctx context.Context, bare, path, branch string) (bool, error) {
	st, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	notOurs := fmt.Errorf("%s is there and is not a worktree of the project: name another branch", path)
	if !st.IsDir() {
		return false, notOurs
	}
	dotGit := filepath.Join(path, ".git")
	gitdir, err := readGitdir(dotGit)
	if err != nil {
		return false, notOurs
	}
	if !filepath.IsAbs(gitdir) {
		gitdir = filepath.Join(path, gitdir)
	}
	canonGitdir, err1 := filepath.EvalSymlinks(gitdir)
	canonWorktrees, err2 := filepath.EvalSymlinks(filepath.Join(bare, "worktrees"))
	if err1 != nil || err2 != nil || filepath.Dir(canonGitdir) != canonWorktrees {
		return false, notOurs
	}
	back, err := readLine(filepath.Join(canonGitdir, "gitdir"))
	if err != nil {
		return false, notOurs
	}
	if !filepath.IsAbs(back) {
		back = filepath.Join(canonGitdir, back)
	}
	canonBack, err1 := filepath.EvalSymlinks(back)
	canonDotGit, err2 := filepath.EvalSymlinks(dotGit)
	if err1 != nil || err2 != nil || canonBack != canonDotGit {
		return false, fmt.Errorf("%s is there and is not where git has the worktree its .git names: name another branch", path)
	}
	sctx, cancel := context.WithTimeout(ctx, statusTimeout)
	defer cancel()
	status, err := devgit.StatusContext(sctx, path)
	switch {
	case err != nil:
		return false, repoErrorf(err, "The branch of the worktree %s could not be read.", path)
	case status.Detached:
		return false, fmt.Errorf("the worktree %s is on no branch (a detached HEAD), not on the branch %s: name another branch", path, branch)
	case status.Branch != branch:
		return false, repoErrorf(fmt.Errorf("the worktree is on the branch %s", status.Branch),
			"The worktree %s is on another branch than %s: name another branch.", path, branch)
	}
	return true, nil
}

// readGitdir is the git directory a worktree's .git file names, read
// within maxDotGit bytes as readLine reads: its first line must be
// "gitdir: <path>".
func readGitdir(dotGit string) (string, error) {
	line, err := readLine(dotGit)
	if err != nil {
		return "", err
	}
	gitdir, ok := strings.CutPrefix(line, "gitdir: ")
	if !ok || gitdir == "" {
		return "", fmt.Errorf("%s names no git directory", dotGit)
	}
	return gitdir, nil
}

// readLine is the first line of the file at path, without surrounding
// space, read within maxDotGit bytes: the file must be a regular one, not
// a symbolic link, and its line not empty. It is opened non-blocking and
// without following a link, and checked through its descriptor, so a fifo
// or a link put in its place is refused unread and never blocks. A
// worktree's .git file and its registration's gitdir file are each one
// such line.
func readLine(path string) (string, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return "", err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return "", err
	}
	if !st.Mode().IsRegular() {
		return "", fmt.Errorf("%s is not a file", path)
	}
	b, err := io.ReadAll(io.LimitReader(f, maxDotGit+1))
	if err != nil {
		return "", err
	}
	if len(b) > maxDotGit {
		return "", fmt.Errorf("%s is larger than %d bytes", path, maxDotGit)
	}
	line, _, _ := strings.Cut(string(b), "\n")
	line = strings.TrimSpace(line)
	if line == "" {
		return "", fmt.Errorf("%s is empty", path)
	}
	return line, nil
}

// continuation checks continue_from and fork, nil when neither asks for
// a continuation, and looks nothing up: continue_from is an object with
// only source and id, neither null, whose ref passes index.Ref.Valid; fork
// needs continue_from; and a fork on claude cannot go with worktree, as
// claude finds a session only under the project directory of the cwd it
// ran in, which a new worktree is not.
func (in spawnInput) continuation() (*continuation, error) {
	fork := in.Fork != nil && *in.Fork
	if in.ContinueFrom == nil {
		if fork {
			return nil, badf("fork needs continue_from: the conversation whose session is forked")
		}
		return nil, nil
	}
	if raw := bytes.TrimSpace(in.ContinueFrom); len(raw) == 0 || raw[0] != '{' {
		return nil, badf("continue_from must be an object: {source, id}, a ref from conversations_search")
	}
	var r refJSON
	if err := decodeStrict(in.ContinueFrom, &r); err != nil {
		return nil, fmt.Errorf("continue_from: %w", err)
	}
	ref := index.Ref{Source: index.Source(r.Source), ID: r.ID}
	if err := ref.Valid(); err != nil {
		return nil, badf("continue_from: %v", err)
	}
	if fork && in.Worktree != nil && in.Harness != nil && harness.Name(*in.Harness) == harness.Claude {
		return nil, badf("a claude fork cannot run in another worktree: claude finds a session only under the directory it ran in; " +
			"leave worktree out to fork it there, or leave fork out to carry its turns into the worktree")
	}
	return &continuation{ref: ref, fork: fork}, nil
}

// continueFrom looks the source of k up and sets what the spec s takes of
// it: the native fork of its session (Fork) or its newest turns (Carry).
// A fork's harness must be the source's; a claude fork runs in the
// source's directory, which must be an absolute directory that is there.
// The carry gets the room the spec leaves (carryRoom). A source that is
// not on this machine, or that has no session to fork, is ErrBadArguments.
func (t *Tools) continueFrom(ctx context.Context, k continuation, s *store.SpawnSpec) error {
	src := store.SourceRef{Source: string(k.ref.Source), ID: k.ref.ID}
	lookup := func(err error) error {
		switch {
		case errors.Is(err, index.ErrNotFound):
			return fmt.Errorf("%w: no conversation %s on the machine %s", ErrBadArguments, k.ref, t.machine())
		case errors.Is(err, index.ErrNotForkable):
			return fmt.Errorf("%w: %v; leave fork out to carry its turns instead", ErrBadArguments, err)
		}
		return fmt.Errorf("reading %s: %w", k.ref, err)
	}
	if k.fork {
		fs, err := t.Index.ForkSource(ctx, k.ref)
		if err != nil {
			return lookup(err)
		}
		if fs.Harness != s.Harness {
			return badf("a fork stays on its harness: %s runs on %s, so use harness %s, or leave fork out to carry its turns into %s",
				k.ref, fs.Harness, fs.Harness, s.Harness)
		}
		if fs.Harness == harness.Claude {
			if fs.Cwd == "" || !filepath.IsAbs(fs.Cwd) {
				return badf("the directory of the claude session of %s is not known, and claude finds a session only there: leave fork out to carry its turns", k.ref)
			}
			if st, err := os.Stat(fs.Cwd); err != nil || !st.IsDir() {
				return badf("the directory %s of the claude session of %s is gone, and claude finds a session only there: leave fork out to carry its turns", fs.Cwd, k.ref)
			}
			s.Cwd = filepath.Clean(fs.Cwd)
		}
		s.Fork = &store.SpawnFork{Source: src, Harness: fs.Harness, Session: fs.Session}
		return nil
	}
	room, err := carryRoom(s, src)
	if err != nil {
		return err
	}
	items, from, err := t.Index.Carry(ctx, k.ref, room)
	if err != nil {
		return lookup(err)
	}
	s.Carry = &store.SpawnCarry{Source: src, From: from, Items: items}
	return nil
}

// carryRoom is the bytes the carried items of s may take: what
// store.MaxSpawnSpec leaves of the JSON of s with no items, less
// specSlack and, for a spawn whose directory is not set yet (a worktree's,
// set later), room for a long one; at most maxCarry. Less than minCarry
// is refused: the prompt takes the room the turns would need.
func carryRoom(s *store.SpawnSpec, src store.SourceRef) (int, error) {
	probe := *s
	probe.Carry = &store.SpawnCarry{Source: src, Items: []harness.Item{}}
	if probe.Cwd == "" {
		probe.Cwd = "/" + strings.Repeat("d", 2*maxGitName)
	}
	b, err := json.Marshal(&probe)
	if err != nil {
		return 0, err
	}
	room := min(store.MaxSpawnSpec-1-len(b)-specSlack, maxCarry)
	if room < minCarry {
		return 0, badf("the prompt leaves no room in the spawn for the turns of continue_from (%d bytes of JSON, at most %d): "+
			"shorten it, or fork", len(b), store.MaxSpawnSpec)
	}
	return room, nil
}

// fitCarry drops the oldest carried items of s until its JSON, with
// specSlack to spare, fits store.MaxSpawnSpec, once its directory is
// final. carryRoom leaves room for that directory, so it rarely drops
// any.
func fitCarry(s *store.SpawnSpec) error {
	if s.Carry == nil {
		return nil
	}
	b, err := json.Marshal(s)
	if err != nil {
		return err
	}
	over := len(b) + 1 + specSlack - store.MaxSpawnSpec
	drop := 0
	for over > 0 && drop < len(s.Carry.Items) {
		ib, err := json.Marshal(s.Carry.Items[drop])
		if err != nil {
			return err
		}
		over -= len(ib) + 1
		drop++
	}
	s.Carry.Items = s.Carry.Items[drop:]
	if over > 0 {
		return fmt.Errorf("the spawn takes %d bytes more than %d even without the carried turns", over, store.MaxSpawnSpec)
	}
	return nil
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
