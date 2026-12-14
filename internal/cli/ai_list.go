package cli

// devtools ai list, devtools ai search and devtools ai read (section 6 of
// docs/ai-plan.md, "CLI"; section 5, "The index" and "Search scopes"): the
// conversations of this machine as internal/ai/index finds them, devtools's
// own records, the sessions Claude Code stored and Codex's threads, merged
// into one list and read in one shape.
//
// None of the three reaches a terminal or a multiplexer: they read files
// and ask a `codex app-server` of their own, started through
// internal/ai/proc with the user's environment, so that the codex found is
// the one of the user's PATH. A source that cannot be asked (Codex not
// installed) or that a bound cut gives a notice on standard error, and the
// others are still listed.
//
// Every text the index returns, titles, snippets, directories, messages
// and tool briefs, is the harness's or the user's: untrusted. The table and
// the transcript print it with its control characters replaced, so that a
// title cannot carry a terminal's escape sequence; --json prints it as it
// is, escaped by JSON.
//
// The bounds are the index's own (index.MaxLimit results a page,
// index.MaxReadBytes of text a read, its byte and time bounds per source),
// and the whole command is bounded besides by aiListTimeout.
//
// With --machines, list and search also ask every machine of the config's
// `machine` lines, through internal/ai/peers: this command dials each
// machine's devtools server itself, as a window's fleet does, over the
// shared ssh connections of the state directory, and may log in, as a
// person runs it. Each machine answers with its devtools ai records and its
// Claude Code sessions of every directory, never its Codex threads; the
// pages are merged with this machine's, newest first, and every result
// names its machine. A machine that cannot be asked is a notice on
// standard error, and the others are still listed. Read and resume stay
// with the machine that has the conversation: nothing here reads another
// machine's conversation.
//
// SIGINT and SIGTERM end a query rather than the process (aiQueryContext):
// the `codex app-server` runs in a session of its own, which neither the
// terminal's signal nor, on macOS, its parent's death reaches, so the
// process waits for the index to end and reap it before it exits.

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"

	"devtools/internal/ai/harness"
	"devtools/internal/ai/index"
	"devtools/internal/ai/peers"
	"devtools/internal/ai/proc"
	"devtools/internal/ai/store"
	"devtools/internal/proto"
	"devtools/internal/remote"
	"devtools/internal/ui"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/spf13/cobra"
)

// aiListTimeout bounds a whole list, search or read: the index bounds each
// source on its own (Codex's app-server at 20 s, Claude's text search at
// 2 s), so this only catches a source that does not keep to its bound.
const aiListTimeout = 60 * time.Second

// The widths of the table's cut columns, in cells: a longer title, or a
// longer snippet under a search result, ends in an ellipsis.
const (
	aiTitleWidth   = 48
	aiSnippetWidth = 100
)

// aiListFlags are the flags list and search share. dirSet says that
// --dir was given, even as "", which a variable that is not set gives.
type aiListFlags struct {
	scope, dir, harness                      string
	live, asJSON, machines, dirSet, archived bool
	limit                                    int
}

func (f *aiListFlags) register(cmd *cobra.Command) {
	cmd.Flags().StringVar(&f.scope, "scope", "", "worktree, project, directory or all (default: the worktree, or the directory outside a project)")
	cmd.Flags().StringVar(&f.dir, "dir", "", "the directory of --scope directory (default: the current one)")
	cmd.Flags().BoolVar(&f.live, "live", false, "only the conversations a devtools ai has open now")
	cmd.Flags().StringVar(&f.harness, "harness", "", "only the conversations that ran on claude or codex")
	cmd.Flags().IntVar(&f.limit, "limit", index.DefaultLimit, "the most conversations shown, at most "+strconv.Itoa(index.MaxLimit))
	cmd.Flags().BoolVar(&f.asJSON, "json", false, "print one JSON document")
	cmd.Flags().BoolVar(&f.machines, "machines", false, "also search the machines of the config's machine lines, in every directory (not their Codex threads)")
	cmd.Flags().BoolVar(&f.archived, "archived", false, "list the archived conversations instead (devtools ai archive), of this machine only")
}

const aiListUsage = "devtools ai list [--scope worktree|project|directory|all] [--dir DIR] [--live] [--harness claude|codex] [--limit N] [--machines] [--archived] [--json]"

func aiListCommand(a *app) *cobra.Command {
	var f aiListFlags
	cmd := &cobra.Command{
		Use:   "list [--scope worktree|project|directory|all] [--dir DIR] [--live] [--harness claude|codex] [--limit N] [--machines] [--archived] [--json]",
		Short: "List the conversations of Claude Code, Codex and devtools ai",
		Long: "List the conversations of this machine, newest first: those of devtools ai and the\n" +
			"sessions Claude Code and Codex keep themselves, each once, but those without a\n" +
			"message and those archived (--archived lists the archive). Inside a worktree the\n" +
			"default scope is the worktree, elsewhere the current directory. --machines also asks\n" +
			"the machines of the config's machine lines, in every directory.",
		Args: usageNoArgs("usage: " + aiListUsage),
		RunE: func(cmd *cobra.Command, args []string) error {
			f.dirSet = cmd.Flags().Changed("dir")
			return a.aiList(f, "")
		},
	}
	f.register(cmd)
	return cmd
}

func aiSearchCommand(a *app) *cobra.Command {
	var f aiListFlags
	usage := "usage: devtools ai search <query> [--scope worktree|project|directory|all] [--dir DIR] [--live] [--harness claude|codex] [--limit N] [--machines] [--archived] [--json]"
	cmd := &cobra.Command{
		Use:   "search <query> [--scope worktree|project|directory|all] [--dir DIR] [--live] [--harness claude|codex] [--limit N] [--machines] [--archived] [--json]",
		Short: "Search the conversations of Claude Code, Codex and devtools ai by their text",
		Long: "Search the conversations of this machine for the text, case-insensitively, in their\n" +
			"titles and messages; the words of the query are searched as one text. The scopes\n" +
			"and the flags are those of devtools ai list.",
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) == 0 {
				return errors.New(usage)
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			text := strings.Join(args, " ")
			if strings.TrimSpace(text) == "" {
				return words(ui.AI("no-query"))
			}
			f.dirSet = cmd.Flags().Changed("dir")
			return a.aiList(f, text)
		},
	}
	f.register(cmd)
	return cmd
}

func aiReadCommand(a *app) *cobra.Command {
	var (
		mode           string
		from, maxBytes int
		asJSON         bool
	)
	cmd := &cobra.Command{
		Use:   "read <ref> [--mode summary|transcript] [--from-turn N] [--max-bytes N] [--json]",
		Short: "Print a conversation of Claude Code, Codex or devtools ai",
		Long: "Print the turns of a conversation: <ref> is the id devtools ai prints, or the ref\n" +
			"devtools ai list shows, claude:<id> or codex:<id>. The summary mode gives each\n" +
			"message and the final answer of each turn, the transcript mode every message of\n" +
			"the agent and the tools it used. A conversation longer than --max-bytes is cut\n" +
			"after a whole turn, and says the --from-turn to go on with. --max-bytes counts the\n" +
			"text as the conversation holds it, before control characters are replaced and\n" +
			"without the names and indentation around it.",
		Args: usageExactArgs(1, "usage: devtools ai read <ref> [--mode summary|transcript] [--from-turn N] [--max-bytes N] [--json]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			ref, err := index.ParseRef(args[0])
			if err != nil {
				return words(ui.AI("not-a-ref", args[0]))
			}
			opts := index.ReadOptions{Mode: index.ReadMode(mode), FromTurn: from, MaxBytes: maxBytes}
			switch {
			case opts.Mode != index.ModeSummary && opts.Mode != index.ModeTranscript:
				return words(ui.AI("no-mode", mode))
			case from < 0:
				return words(ui.AI("bad-from-turn"))
			case maxBytes < 1 || maxBytes > index.MaxReadBytes:
				return words(ui.AI("bad-max-bytes", strconv.Itoa(index.MaxReadBytes)))
			}
			return a.aiRead(args[0], ref, opts, asJSON)
		},
	}
	cmd.Flags().StringVar(&mode, "mode", string(index.ModeSummary), "summary or transcript")
	cmd.Flags().IntVar(&from, "from-turn", 0, "the first turn printed, from 0")
	cmd.Flags().IntVar(&maxBytes, "max-bytes", index.DefaultReadBytes, "the most bytes of the conversation's text read, at most "+strconv.Itoa(index.MaxReadBytes))
	cmd.Flags().BoolVar(&asJSON, "json", false, "print one JSON document")
	return cmd
}

// aiIndex is the index of this machine: the state directory of devtools
// ai, the home directory Claude Code keeps its sessions under, the
// workspace roots of this command (--root, DEVTOOLS_ROOT, the config) for
// the worktree and project scopes, and Codex's app-server started through
// proc with this process's environment.
func (a *app) aiIndex() (*index.Index, error) {
	g, err := a.globals()
	if err != nil {
		return nil, err
	}
	dir, err := store.Resolve()
	if err != nil {
		return nil, err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	return &index.Index{
		Dir:   dir,
		Home:  home,
		Roots: g.roots,
		Codex: index.CodexApp{Spawner: proc.Spawner{}, Env: os.Environ()},
	}, nil
}

// query checks the flags and makes the query of text for a caller in
// cwd, with the scope it resolves to. Every refusal is a words error: an
// unknown scope or harness, a limit outside 1 to index.MaxLimit, --dir
// with a scope other than directory, a worktree or project scope outside
// every project.
func (f aiListFlags) query(text, cwd string, roots []string) (index.Query, index.Resolved, error) {
	kind := index.ScopeKind(f.scope)
	switch kind {
	case index.ScopeDefault, index.ScopeWorktree, index.ScopeProject, index.ScopeDirectory, index.ScopeAll:
	default:
		return index.Query{}, index.Resolved{}, words(ui.AI("no-scope", f.scope))
	}
	if f.dir != "" && kind != index.ScopeDefault && kind != index.ScopeDirectory {
		return index.Query{}, index.Resolved{}, words(ui.AI("dir-scope"))
	}
	h := harness.Name(f.harness)
	if h != "" && !h.Valid() {
		return index.Query{}, index.Resolved{}, words(ui.AI("no-harness", f.harness))
	}
	if f.limit < 1 || f.limit > index.MaxLimit {
		return index.Query{}, index.Resolved{}, words(ui.AI("bad-limit", strconv.Itoa(index.MaxLimit)))
	}
	resolved, err := index.ResolveScope(roots, cwd, kind, f.dir)
	if errors.Is(err, index.ErrNoProject) {
		return index.Query{}, index.Resolved{}, words(ui.AI("no-project", cwd))
	}
	if err != nil {
		return index.Query{}, index.Resolved{}, err
	}
	return index.Query{
		Text:     text,
		Scope:    index.Scope{Kind: kind, Dir: f.dir},
		Cwd:      cwd,
		Harness:  h,
		LiveOnly: f.live,
		Archived: archiveFilter(f.archived),
		Limit:    f.limit,
	}, resolved, nil
}

// aiList lists, or with a text searches, the conversations as the flags
// say, and prints them as a table or as JSON; the notices of the sources
// go to standard error. With --machines it asks the machines of the
// config as well (aiAskMachines), at the same time as this machine's
// index, and merges their pages with this machine's.
func (a *app) aiList(f aiListFlags, text string) error {
	if f.machines && f.archived {
		// Another machine answers from its history: its archive is its own.
		return words(ui.AI("machines-archive"))
	}
	if f.machines {
		// Another machine searches every directory: the scopes of this
		// one mean nothing there, so this machine's is all too. --dir is
		// refused even empty: it was asked for a directory all the same.
		if kind := index.ScopeKind(f.scope); (kind != index.ScopeDefault && kind != index.ScopeAll) || f.dirSet || f.dir != "" {
			return words(ui.AI("machines-scope"))
		}
		f.scope = string(index.ScopeAll)
	}
	cwd, err := os.Getwd()
	if err != nil {
		return err
	}
	ix, err := a.aiIndex()
	if err != nil {
		return err
	}
	q, resolved, err := f.query(text, cwd, ix.Roots)
	if err != nil {
		return err
	}
	// Only a command that will run cleans up.
	aiCleanupDue()
	var machines []string
	ask := proto.AISearch{Text: text, Harness: f.harness, LiveOnly: f.live, Limit: f.limit}
	if f.machines {
		if err := ask.Check(); err != nil {
			return words(ui.AI("bad-search", err.Error()))
		}
		cfg, err := loadConfig()
		if err != nil {
			return err
		}
		for _, m := range cfg.Machines {
			machines = append(machines, m.Name)
		}
	}
	ctx, done := aiQueryContext()
	var answers []peers.Answer
	asked := make(chan struct{})
	go func() {
		defer close(asked)
		if len(machines) > 0 {
			answers = a.aiAskMachines(ctx, machines, ask)
		}
	}()
	res, err := ix.List(ctx, q)
	<-asked
	if sig := done(); sig != nil {
		return aiInterrupted(sig)
	}
	if err != nil {
		return words(ui.AI("not-listed", err.Error()))
	}
	for _, n := range res.Notices {
		a.say(aiNoticeWords(n))
	}
	var (
		searched []aiMachineJSON
		notices  []aiNoticeJSON
		more     = res.Next != ""
	)
	if f.machines {
		res, more, searched, notices = a.aiMergeMachines(f.limit, ix, res, answers)
		if len(machines) == 0 {
			a.say(ui.AI("no-machines"))
		}
	}
	if f.asJSON {
		doc := aiListJSON(resolved.Kind, res)
		doc.More = more
		doc.Notices = append(doc.Notices, notices...)
		doc.Machines = searched
		return writeAIJSON(a.stdout, doc)
	}
	if len(res.Items) == 0 {
		a.say(ui.AI("none-found"))
		return nil
	}
	table := aiTable{snippets: text != "", machines: f.machines}
	if f.machines {
		table.lines = machines
	}
	if err := printAITable(a.stdout, res.Items, table); err != nil {
		return err
	}
	if more {
		a.say(ui.AI("more-found", strconv.Itoa(len(res.Items)), strconv.Itoa(index.MaxLimit)))
	}
	return nil
}

// aiPeerDialer is the dialer of devtools ai list --machines: ssh to each
// machine's devtools bridge with the one-shot hello of internal/ai/peers,
// over the shared connections of <state>/ssh, where a window's fleet keeps
// them (backend/devtools.go builds the same directory), so a search reuses
// the connections a window has open. A variable for the tests, which
// replace it.
var aiPeerDialer = func() remote.Dialer {
	controlDir := ""
	if dir, err := proto.StateDir(); err == nil {
		controlDir = filepath.Join(dir, "ssh")
	}
	return remote.NewDialer(remote.DialOptions{SSH: "ssh", Hello: peers.Hello(version), ControlDir: controlDir})
}

// aiAskMachines asks the machines for the page q, each within
// peers.DefaultWait for its dial and its answer together, and may log in:
// a person runs the command.
func (a *app) aiAskMachines(ctx context.Context, machines []string, q proto.AISearch) []peers.Answer {
	return peers.Search(ctx, peers.Options{Dialer: aiPeerDialer(), Machines: machines, Login: true}, q)
}

// aiMergeMachines merges this machine's page with the pages the machines
// answered, newest first, cut at exactly limit (index.MergeFirst: the
// command shows one page and asks for no other, so no cursor needs a
// position kept whole), with this machine's notices; more says whether
// more matched. The notices of another machine's sources are said with
// its name and returned for the JSON document, and every machine skipped
// is a notice of its own; the machines of the JSON document are this one
// first, then those of the config in its order, each but this one
// remote, as a machine line may have this machine's name.
func (a *app) aiMergeMachines(limit int, ix *index.Index, local index.Results, answers []peers.Answer) (merged index.Results, more bool, machines []aiMachineJSON, notices []aiNoticeJSON) {
	here := ix.Machine
	if here == "" {
		here, _ = os.Hostname()
	}
	pages := []index.Results{local}
	machines = []aiMachineJSON{{Name: here, Searched: true}}
	for _, ans := range answers {
		m := aiMachineJSON{Name: ans.Machine, Searched: ans.Searched(), Remote: true}
		if !ans.Searched() {
			m.Reason, m.Detail = string(ans.Reason), ans.Skipped
			a.say(ui.AI("machine-skipped", ans.Machine, string(ans.Reason), ans.Skipped))
		}
		machines = append(machines, m)
		for _, n := range ans.Result.Notices {
			a.say(ui.AI("machine-notice", ans.Machine, aiNoticeWords(n)))
			notices = append(notices, aiNoticeJSON{Source: string(n.Source), Kind: string(n.Kind), Detail: n.Detail, Machine: ans.Machine})
		}
		pages = append(pages, ans.Result)
	}
	merged, more = index.MergeFirst(limit, pages...)
	merged.Notices = local.Notices
	return merged, more, machines, notices
}

// aiQueryContext returns the context of one list, search or read: it ends
// at aiListTimeout, or at the first SIGINT or SIGTERM, which this process
// then catches instead of dying of it. Dying of it would leave the `codex
// app-server` of the query running, in the session proc starts it in;
// cancelled, the index kills it (proc ends its group when the context
// ends) and reaps it before the query returns. done stops catching the
// signals and returns the one that ended the query, nil when none did; it
// must be called once, after the query.
func aiQueryContext() (ctx context.Context, done func() os.Signal) {
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGINT, syscall.SIGTERM)
	ctx, cancel := context.WithTimeout(context.Background(), aiListTimeout)
	stop := make(chan struct{})
	got := make(chan os.Signal, 1)
	go func() {
		select {
		case sig := <-sigs:
			cancel()
			got <- sig
		case <-stop:
			got <- nil
		}
	}()
	return ctx, func() os.Signal {
		signal.Stop(sigs)
		close(stop)
		cancel()
		return <-got
	}
}

// aiInterrupted is the end of a query a signal stopped: nothing printed,
// and the status of a process the signal killed, 128 and its number.
func aiInterrupted(sig os.Signal) error {
	code := 130 // SIGINT
	if s, ok := sig.(syscall.Signal); ok {
		code = 128 + int(s)
	}
	return &exit{code: code}
}

// aiNoticeWords is what a person reads for a notice of a source.
func aiNoticeWords(n index.Notice) string {
	switch n.Kind {
	case index.NoticeCut:
		return ui.AI("notice-cut", string(n.Source), n.Detail)
	case index.NoticeSkipped:
		return ui.AI("notice-skipped", string(n.Source))
	}
	return ui.AI("notice-failed", string(n.Source), n.Detail)
}

// aiListDoc is the document of list --json and search --json. Its fields
// are stable: new ones may be added, none renamed or removed. Every text
// in it is untrusted.
type aiListDoc struct {
	// Scope is the scope the listing used, the default resolved.
	Scope         string       `json:"scope"`
	Conversations []aiConvJSON `json:"conversations"`
	// More is set when more conversations matched than --limit shows.
	More    bool           `json:"more"`
	Notices []aiNoticeJSON `json:"notices"`
	// Machines, with --machines only, are the machines asked: this one
	// first, then those of the config's machine lines.
	Machines []aiMachineJSON `json:"machines,omitempty"`
}

// aiMachineJSON is one machine of aiListDoc: whether its conversations
// were searched, and when not the reason (that of internal/ai/peers: login,
// unreachable, no-devtools, no-server, incompatible, auth, host-key,
// no-index, protocol, refused, timeout, cancelled) and its line. Remote is
// set on every machine of the config's machine lines, which may have
// this machine's name, and on none other.
type aiMachineJSON struct {
	Name     string `json:"name"`
	Searched bool   `json:"searched"`
	Reason   string `json:"reason,omitempty"`
	Detail   string `json:"detail,omitempty"`
	Remote   bool   `json:"remote"`
}

// aiConvJSON is one conversation of aiListDoc.
type aiConvJSON struct {
	// Ref is what devtools ai read takes: devtools:<id>, claude:<id> or
	// codex:<id>.
	Ref       string   `json:"ref"`
	Harnesses []string `json:"harnesses"`
	Title     string   `json:"title"`
	Snippet   string   `json:"snippet,omitempty"`
	Cwd       string   `json:"cwd"`
	Worktree  string   `json:"worktree"`
	// Updated is RFC 3339 in UTC, to the second.
	Updated string `json:"updated"`
	Parent  string `json:"parent,omitempty"`
	Live    bool   `json:"live"`
	// Status is the host's last status of a devtools conversation:
	// working, blocked or idle while it is live, ended once it is not;
	// absent for the sessions of Claude Code and Codex.
	Status  string `json:"status,omitempty"`
	Machine string `json:"machine"`
	// Remote is set on a conversation of another machine's answer, with
	// --machines: devtools ai read and resume do not find it here,
	// whatever Machine says (a machine line may have this machine's name).
	Remote bool `json:"remote,omitempty"`
}

// aiNoticeJSON is one notice of aiListDoc: kind failed (the source could
// not be asked), cut (a bound stopped it) or skipped (it was not asked).
// Machine names the machine of the source with --machines, when it is
// another than this one.
type aiNoticeJSON struct {
	Source  string `json:"source"`
	Kind    string `json:"kind"`
	Detail  string `json:"detail"`
	Machine string `json:"machine,omitempty"`
}

func aiListJSON(scope index.ScopeKind, res index.Results) aiListDoc {
	doc := aiListDoc{Scope: string(scope), Conversations: []aiConvJSON{}, More: res.Next != "", Notices: []aiNoticeJSON{}}
	for _, r := range res.Items {
		c := aiConvJSON{
			Ref:       r.Ref.String(),
			Harnesses: []string{},
			Title:     r.Title,
			Snippet:   r.Snippet,
			Cwd:       r.Cwd,
			Worktree:  r.Worktree,
			Updated:   r.Updated.UTC().Format(time.RFC3339),
			Live:      r.Live,
			Status:    r.Status,
			Machine:   r.Machine,
			Remote:    r.Remote,
		}
		for _, h := range r.Harnesses {
			c.Harnesses = append(c.Harnesses, string(h))
		}
		if !r.Parent.IsZero() {
			c.Parent = r.Parent.String()
		}
		doc.Conversations = append(doc.Conversations, c)
	}
	for _, n := range res.Notices {
		doc.Notices = append(doc.Notices, aiNoticeJSON{Source: string(n.Source), Kind: string(n.Kind), Detail: n.Detail})
	}
	return doc
}

// writeAIJSON prints v as one indented JSON document, without the HTML
// escapes, which a transcript's text is full of.
func writeAIJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

// aiTable says how printAITable prints: with the snippets of a search,
// and with the machine of every row, lines the names of the config's
// machine lines that were asked.
type aiTable struct {
	snippets, machines bool
	lines              []string
}

// printAITable prints the conversations as a table with a heading: the
// title, the harnesses, when it was last updated, where it worked (the
// project and worktree, else the directory with the home written ~), with
// machines the machine it is on, and the ref devtools ai read takes. A
// row of this machine whose machine is also the name of a machine line
// asked says it is this one's (ui "machine-here"). With snippets, the
// snippet of a search follows its row, indented.
func printAITable(w io.Writer, items []index.Result, o aiTable) error {
	snippets, machines := o.snippets, o.machines
	head := []string{ui.AI("col-title"), ui.AI("col-harnesses"), ui.AI("col-updated"), ui.AI("col-place"), ui.AI("col-ref")}
	if machines {
		head = slices.Insert(head, 4, ui.AI("col-machine"))
	}
	rows := make([][]string, 0, len(items))
	for _, r := range items {
		title := aiLine(r.Title)
		if title == "" {
			title = ui.AI("untitled")
		}
		var names []string
		for _, h := range r.Harnesses {
			names = append(names, ui.AI("harness", string(h)))
		}
		place := aiLine(r.Worktree)
		if place == "" {
			place = aiLine(homeShort(r.Cwd))
		}
		row := []string{
			ansi.Truncate(title, aiTitleWidth, "…"),
			strings.Join(names, ", "),
			ui.AIUpdated(r.Updated),
			place,
			r.Ref.String(),
		}
		if machines {
			name := aiLine(r.Machine)
			if !r.Remote && slices.Contains(o.lines, r.Machine) {
				name = ui.AI("machine-here", r.Machine)
			}
			row = slices.Insert(row, 4, name)
		}
		rows = append(rows, row)
	}
	widths := make([]int, len(head))
	for _, row := range append([][]string{head}, rows...) {
		for i, c := range row {
			widths[i] = max(widths[i], lipgloss.Width(c))
		}
	}
	line := func(cells []string, style func(i int) lipgloss.Style) string {
		var b strings.Builder
		for i, c := range cells {
			if i > 0 {
				b.WriteString("   ")
			}
			b.WriteString(style(i).Render(c))
			if i < len(cells)-1 {
				b.WriteString(strings.Repeat(" ", widths[i]-lipgloss.Width(c)))
			}
		}
		return b.String() + "\n"
	}
	out := colorWriter(w)
	if _, err := io.WriteString(out, line(head, func(int) lipgloss.Style { return ui.CommentText })); err != nil {
		return err
	}
	for i, row := range rows {
		s := line(row, func(i int) lipgloss.Style {
			if i == 0 {
				return ui.Plain
			}
			return ui.CommentText
		})
		if snippet := aiLine(items[i].Snippet); snippets && snippet != "" {
			s += "  " + ui.MutedText.Render(ansi.Truncate(snippet, aiSnippetWidth, "…")) + "\n"
		}
		if _, err := io.WriteString(out, s); err != nil {
			return err
		}
	}
	return nil
}

// homeShort writes path with the home directory as ~.
func homeShort(path string) string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" || path == "" {
		return path
	}
	if path == home {
		return "~"
	}
	if rest, ok := strings.CutPrefix(path, home+string(filepath.Separator)); ok {
		return "~/" + rest
	}
	return path
}

// aiLine is untrusted text made fit for one line of a terminal: every
// control character, line breaks included, becomes a space.
func aiLine(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s)
}

// aiText is untrusted text made fit for a terminal over several lines:
// line breaks and tabs stay, every other control character (an escape
// sequence's ESC among them) becomes U+FFFD.
func aiText(s string) string {
	return strings.Map(func(r rune) rune {
		if r != '\n' && r != '\t' && unicode.IsControl(r) {
			return unicode.ReplacementChar
		}
		return r
	}, s)
}

// aiRead reads the conversation ref, typed as arg, and prints it as a
// transcript or as JSON; the hint of a cut read goes to standard error in
// both cases, as the notices of a listing do.
func (a *app) aiRead(arg string, ref index.Ref, opts index.ReadOptions, asJSON bool) error {
	ix, err := a.aiIndex()
	if err != nil {
		return err
	}
	ctx, done := aiQueryContext()
	t, err := ix.Read(ctx, ref, opts)
	if sig := done(); sig != nil {
		return aiInterrupted(sig)
	}
	switch {
	case errors.Is(err, index.ErrNotFound):
		return words(ui.AI("no-record", arg))
	case err != nil:
		return words(ui.AI("not-read", arg, err.Error()))
	}
	if asJSON {
		err = writeAIJSON(a.stdout, aiReadJSON(t))
	} else {
		err = a.printAITranscript(t)
	}
	if err != nil {
		return err
	}
	switch {
	case t.NextTurn > 0:
		// The command that goes on reads as this one did: the same mode,
		// byte budget and output.
		format := ""
		if asJSON {
			format = "json"
		}
		a.say(ui.AI("read-more", ref.String(), strconv.Itoa(t.NextTurn), string(opts.Mode), strconv.Itoa(opts.MaxBytes), format))
	case t.TurnCut && opts.MaxBytes < index.MaxReadBytes:
		// No turn follows the one cut, so no --from-turn gives the rest
		// of it; only a larger budget does.
		a.say(ui.AI("read-turn-cut", strconv.Itoa(index.MaxReadBytes)))
	case t.TurnCut:
		a.say(ui.AI("read-turn-cut-max", strconv.Itoa(index.MaxReadBytes)))
	case t.Truncated:
		a.say(ui.AI("read-cut"))
	}
	return nil
}

// aiReadDoc is the document of read --json, in the shape of the
// conversation_read tool of section 7 of the plan. Its fields are stable:
// new ones may be added, none renamed or removed. Untrusted is always
// true: every text in it is the harness's or the user's.
type aiReadDoc struct {
	Ref      string          `json:"ref"`
	Title    string          `json:"title"`
	Cwd      string          `json:"cwd"`
	Machine  string          `json:"machine"`
	Segments []aiSegmentJSON `json:"segments"`
	Turns    []aiMessageJSON `json:"turns"`
	// Truncated is set when not every turn from --from-turn on is in
	// Turns; NextTurn, when not 0, is the --from-turn to go on with.
	Truncated bool `json:"truncated"`
	NextTurn  int  `json:"next_turn,omitempty"`
	Untrusted bool `json:"untrusted"`
}

// aiSegmentJSON is one harness session of a conversation.
type aiSegmentJSON struct {
	Harness string `json:"harness"`
	Session string `json:"session,omitempty"`
	Model   string `json:"model,omitempty"`
}

// aiMessageJSON is one message: the user's, or the agent's with the
// tools it used since its message before, that is before its text; a
// message of the agent without text holds the tools after its last text.
type aiMessageJSON struct {
	Turn    int          `json:"turn"`
	Role    string       `json:"role"`
	Harness string       `json:"harness"`
	Text    string       `json:"text"`
	Tools   []aiToolJSON `json:"tools"`
}

type aiToolJSON struct {
	Name  string `json:"name"`
	Brief string `json:"brief"`
}

func aiReadJSON(t index.Transcript) aiReadDoc {
	doc := aiReadDoc{
		Ref: t.Ref.String(), Title: t.Title, Cwd: t.Cwd, Machine: t.Machine,
		Segments: []aiSegmentJSON{}, Turns: []aiMessageJSON{},
		Truncated: t.Truncated, NextTurn: t.NextTurn, Untrusted: true,
	}
	for _, s := range t.Segments {
		doc.Segments = append(doc.Segments, aiSegmentJSON{Harness: string(s.Harness), Session: s.HarnessSession, Model: s.Model})
	}
	for _, m := range t.Turns {
		msg := aiMessageJSON{Turn: m.Turn, Role: string(m.Role), Harness: string(m.Harness), Text: m.Text, Tools: []aiToolJSON{}}
		for _, tool := range m.Tools {
			msg.Tools = append(msg.Tools, aiToolJSON{Name: tool.Name, Brief: tool.Brief})
		}
		doc.Turns = append(doc.Turns, msg)
	}
	return doc
}

// printAITranscript prints a read for a person: the title, a line with
// the ref, the harnesses and the place, then every message under the name
// of who wrote it: the agent's tools as one line each, then its text
// indented. A message's tools are those the agent used before its text
// (index.Read), so this keeps the order in which they came.
func (a *app) printAITranscript(t index.Transcript) error {
	title := aiLine(t.Title)
	if title == "" {
		title = ui.AI("untitled")
	}
	var names []string
	for _, s := range t.Segments {
		if n := ui.AI("harness", string(s.Harness)); s.Harness != "" && !slices.Contains(names, n) {
			names = append(names, n)
		}
	}
	about := []string{t.Ref.String()}
	if len(names) > 0 {
		about = append(about, strings.Join(names, ", "))
	}
	if place := aiLine(a.aiPlace(t.Cwd)); place != "" {
		about = append(about, place)
	}
	var b strings.Builder
	b.WriteString(ui.StrongText.Render(title) + "\n")
	b.WriteString(ui.CommentText.Render(strings.Join(about, " · ")) + "\n")
	for _, m := range t.Turns {
		b.WriteString("\n")
		who := ui.AI("read-you")
		if m.Role == index.RoleAssistant {
			who = ui.AI("source", string(t.Ref.Source))
			if m.Harness != "" {
				who = ui.AI("harness", string(m.Harness))
			}
		}
		b.WriteString(ui.StrongText.Render(who) + "\n")
		for _, tool := range m.Tools {
			b.WriteString("  " + ui.CommentText.Render(strings.TrimSpace("· "+aiLine(tool.Name)+"  "+aiLine(tool.Brief))) + "\n")
		}
		if text := strings.TrimRight(aiText(m.Text), "\n"); text != "" {
			for l := range strings.SplitSeq(text, "\n") {
				b.WriteString(strings.TrimRight("  "+l, " ") + "\n")
			}
		}
	}
	if _, err := io.WriteString(colorWriter(a.stdout), b.String()); err != nil {
		return err
	}
	if len(t.Turns) == 0 {
		a.say(ui.AI("read-no-turns"))
	}
	return nil
}

// devtools ai search-answer: the answer of this machine to the search of
// another (capability ai-index of the server protocol, proto.AISearch).
// The server of this machine runs it, its own image, with the query as the
// JSON of one proto.AISearch in proto.AISearchEnv, and relays what it
// prints: one proto.AISearchResult, as one line of JSON on standard
// output. The query is in the environment, not the argument vector, so
// that other users of the machine, who can read every process's
// arguments, cannot read it; it is at most proto.MaxAISearchEnv bytes.
//
// It lists every directory of this machine (the scope all, from "/"):
// the caller's scopes are of its own machine. It runs no codex
// (index.Index.SkipCodex): Codex's threads are not searched for another
// machine, and the result's notice of kind skipped says so. Everything
// else is devtools ai search's index: the state directory, the home's
// Claude Code sessions, and the workspace roots for the worktree labels.
//
// A query that is not JSON, that proto.AISearch.Check refuses or whose
// cursor the index does not take exits with status 2 and prints nothing
// on standard output. The command is hidden: it is for the server, not
// for typing.

func aiSearchAnswerCommand(a *app) *cobra.Command {
	return &cobra.Command{
		Use:    "search-answer",
		Short:  "Answer the search of another machine with this machine's conversations",
		Hidden: true,
		Args:   usageNoArgs("usage: " + proto.AISearchEnv + "=<query> devtools ai search-answer"),
		RunE: func(cmd *cobra.Command, args []string) error {
			q, err := aiSearchQuery(os.Getenv(proto.AISearchEnv))
			if err != nil {
				return &exit{code: 2, text: ui.AI("bad-search", err.Error())}
			}
			return a.aiSearchAnswer(q)
		},
	}
}

// aiSearchQuery reads the query of search-answer from the text of its
// variable: one JSON object of proto.AISearch, within its bounds.
func aiSearchQuery(text string) (proto.AISearch, error) {
	var q proto.AISearch
	if len(text) > proto.MaxAISearchEnv {
		return q, errors.New("the query is longer than " + strconv.Itoa(proto.MaxAISearchEnv) + " bytes")
	}
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return q, errors.New(proto.AISearchEnv + " is empty")
	}
	// json.Unmarshal takes null into a struct without a word and leaves
	// it as it was, which would be a listing of everything: only an
	// object is a query.
	if !strings.HasPrefix(trimmed, "{") {
		return q, errors.New(proto.AISearchEnv + " is not a JSON object")
	}
	if err := json.Unmarshal([]byte(text), &q); err != nil {
		return q, err
	}
	return q, q.Check()
}

// aiSearchAnswer lists the conversations of this machine for the query
// and prints the page as one proto.AISearchResult.
func (a *app) aiSearchAnswer(q proto.AISearch) error {
	dir, err := store.Resolve()
	if err != nil {
		return err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	// The roots only label the worktrees of the results: a config that
	// does not load leaves them out rather than the answer.
	var roots []string
	if g, err := a.globals(); err == nil {
		roots = g.roots
	}
	machine, _ := os.Hostname()
	ix := &index.Index{Dir: dir, Home: home, Roots: roots, Machine: machine, SkipCodex: true}
	ctx, done := aiQueryContext()
	res, err := ix.List(ctx, index.Query{
		Text:     q.Text,
		Scope:    index.Scope{Kind: index.ScopeAll},
		Cwd:      "/",
		Harness:  harness.Name(q.Harness),
		LiveOnly: q.LiveOnly,
		Limit:    q.PageLimit(),
		Cursor:   q.Cursor,
	})
	if sig := done(); sig != nil {
		return aiInterrupted(sig)
	}
	if errors.Is(err, index.ErrBadQuery) {
		return &exit{code: 2, text: ui.AI("bad-search", err.Error())}
	}
	if err != nil {
		return words(ui.AI("not-listed", err.Error()))
	}
	b, err := json.Marshal(index.ToWire(res, machine))
	if err != nil {
		return err
	}
	_, err = a.stdout.Write(append(b, '\n'))
	return err
}

// archiveFilter is the index's filter of the archive for --archived: the
// archive alone, else the history without it.
func archiveFilter(archived bool) index.ArchiveFilter {
	if archived {
		return index.ArchiveOnly
	}
	return index.ArchiveHide
}
