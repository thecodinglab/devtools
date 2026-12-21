package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"time"

	"devtools/internal/ai/harness"
	"devtools/internal/ai/index"
	"devtools/internal/ai/store"
	"devtools/internal/ai/tui"
	"devtools/internal/config"
	"devtools/internal/ui"

	"github.com/spf13/cobra"
)

// aiCleanupEvery is how often the cleanup of the ai-cleanup line runs on
// its own, at the start of devtools ai, devtools ai resume and devtools
// ai list: a conversation removed a day late is no loss, and a start
// costs a listing of the records at most once a day.
const aiCleanupEvery = 24 * time.Hour

func aiArchiveCommand(a *app) *cobra.Command {
	return &cobra.Command{
		Use:   "archive <ref>...",
		Short: "Archive conversations, out of the way of the history",
		Long: "Archive the conversations: <ref> is the id devtools ai prints, or the ref devtools\n" +
			"ai list shows. An archived conversation is left out of\n" +
			"devtools ai list and search and of the picker of devtools ai resume, and kept from\n" +
			"the cleanup of the config's ai-cleanup line; devtools ai list --archived lists them.\n" +
			"It is read by its ref and resumed by its id as before.",
		Args: aiRefArgs("usage: devtools ai archive <ref>..."),
		RunE: func(cmd *cobra.Command, args []string) error {
			return a.aiArchive(args, true)
		},
	}
}

func aiUnarchiveCommand(a *app) *cobra.Command {
	return &cobra.Command{
		Use:   "unarchive <ref>...",
		Short: "Take conversations out of the archive, back into the history",
		Args:  aiRefArgs("usage: devtools ai unarchive <ref>..."),
		RunE: func(cmd *cobra.Command, args []string) error {
			return a.aiArchive(args, false)
		},
	}
}

// aiArchive archives the conversations of the refs, or takes them out of
// the archive, and says how many changed. Every ref is checked before any
// is written; a devtools conversation must have a record.
func (a *app) aiArchive(args []string, archived bool) error {
	d, err := store.Resolve()
	if err != nil {
		return err
	}
	keys := make([]string, 0, len(args))
	for _, arg := range args {
		ref, err := index.ParseRef(arg)
		if err != nil {
			return words(ui.AI("not-a-ref", arg))
		}
		if archived {
			if _, err := d.ReadRecord(ref.ID); errors.Is(err, os.ErrNotExist) {
				return words(ui.AI("no-record", ref.ID))
			}
		}
		keys = append(keys, ref.String())
	}
	n, err := d.SetArchived(keys, archived, time.Now())
	if err != nil {
		return words(ui.AI("not-archived", err.Error()))
	}
	kind := "unarchived"
	if archived {
		kind = "archived"
	}
	a.say(ui.AI(kind, strconv.Itoa(n)))
	return nil
}

func aiCleanupCommand(a *app) *cobra.Command {
	var (
		days   int
		dryRun bool
	)
	cmd := &cobra.Command{
		Use:   "cleanup [--days N] [--dry-run]",
		Short: "Remove the conversations of devtools ai that have not changed for a while",
		Long: "Remove the conversations of devtools ai that have not changed for the days of the\n" +
			"config's ai-cleanup line, or of --days: their records, messages and logs. A running\n" +
			"or archived conversation is kept. With an ai-cleanup line this runs on its own once a\n" +
			"day, when devtools ai starts.",
		Args: usageNoArgs("usage: devtools ai cleanup [--days N] [--dry-run]"),
		RunE: func(cmd *cobra.Command, args []string) error {
			if !cmd.Flags().Changed("days") {
				cfg, err := loadConfig()
				if err != nil {
					return err
				}
				days = cfg.AICleanupDays
			}
			if days < 1 {
				return words(ui.AI("no-cleanup"))
			}
			if days > config.MaxAICleanupDays {
				return words(ui.AI("bad-days", strconv.Itoa(config.MaxAICleanupDays)))
			}
			d, err := store.Resolve()
			if err != nil {
				return err
			}
			res, err := aiCleanup(d, days, dryRun, time.Now())
			if err != nil {
				return words(ui.AI("not-cleaned", err.Error()))
			}
			kind := "cleaned"
			if dryRun {
				kind = "would-clean"
				for _, id := range res.Removed {
					if _, err := a.stdout.Write([]byte(id + "\n")); err != nil {
						return err
					}
				}
			}
			a.say(ui.AI(kind, strconv.Itoa(len(res.Removed)), strconv.Itoa(days)))
			if res.Busy > 0 {
				a.say(ui.AI("cleanup-busy", strconv.Itoa(res.Busy)))
			}
			if res.Err != nil {
				return words(ui.AI("not-cleaned", res.Err.Error()))
			}
			return nil
		},
	}
	cmd.Flags().IntVar(&days, "days", 0, "remove what has not changed for this many days (default: the config's ai-cleanup line)")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "print the ids of what would be removed, and remove nothing")
	return cmd
}

// aiCleanup removes the conversations of d that have not changed for
// days, from 1 to config.MaxAICleanupDays, but the archived ones.
func aiCleanup(d store.Dir, days int, dryRun bool, now time.Time) (store.CleanupResult, error) {
	if days < 1 || days > config.MaxAICleanupDays {
		return store.CleanupResult{}, fmt.Errorf("a cleanup period of %d days, not from 1 to %d", days, config.MaxAICleanupDays)
	}
	// An archive that does not read may hold any conversation: Cleanup
	// then removes none of them.
	return d.Cleanup(store.CleanupOptions{
		Before:       now.Add(-time.Duration(days) * 24 * time.Hour),
		KeepArchived: true,
		DryRun:       dryRun,
	})
}

// aiCleanupDue runs the cleanup of the config's ai-cleanup line when it
// is due (aiCleanupEvery): what devtools ai, devtools ai resume without
// an id and devtools ai list do first. devtools ai resume <id> does not:
// a pane opens a spawned conversation with it, within the deadline of the
// spawn, and the conversation it resumes must not be removed meanwhile.
// Nothing it meets is an error of the command: a config that does not
// read, or a cleanup that fails, is left for the commands themselves or
// for the next day.
func aiCleanupDue() {
	cfg, err := loadConfig()
	if err != nil || cfg.AICleanupDays < 1 {
		return
	}
	d, err := store.Resolve()
	if err != nil {
		return
	}
	now := time.Now()
	if !d.CleanupDue(aiCleanupEvery, now) {
		return
	}
	aiCleanup(d, cfg.AICleanupDays, false, now)
}

// aiRefArgs takes one ref or more, and says usage otherwise.
func aiRefArgs(usage string) cobra.PositionalArgs {
	return func(cmd *cobra.Command, args []string) error {
		if len(args) == 0 {
			return errors.New(usage)
		}
		return nil
	}
}

// aiArchiver is ctrl+x of the picker: the result goes into the archive of
// d, or out of it.
func aiArchiver(d store.Dir) tui.ArchiveFunc {
	return func(ctx context.Context, r index.Result, archived bool) error {
		_, err := d.SetArchived([]string{r.Ref.String()}, archived, time.Now())
		return err
	}
}

// aiPreview is the preview pane of the picker: the items of the end of the
// item log in d of a conversation of devtools ai, its last tui.PreviewBytes.
// The picker asks it only for those, and reads it on a goroutine of its
// own; ctx is not heeded, since the read is bounded.
func aiPreview(d store.Dir) tui.PreviewFunc {
	return func(ctx context.Context, r index.Result) ([]harness.Item, error) {
		if r.Ref.Source != index.SourceDevtools {
			return nil, nil
		}
		entries, err := d.ReadItems(r.Ref.ID, tui.PreviewBytes)
		if err != nil {
			return nil, err
		}
		items := make([]harness.Item, 0, len(entries))
		for _, e := range entries {
			items = append(items, e.Item)
		}
		return items, nil
	}
}

// aiRemover is alt+x pressed twice in the picker: the conversation of
// devtools ai goes out of d with every file of it (store.Dir.Remove),
// unless a host runs it (store.ErrBusy).
func aiRemover(d store.Dir) tui.RemoveFunc {
	return func(ctx context.Context, r index.Result) error {
		if r.Ref.Source != index.SourceDevtools || r.Remote {
			return errors.New(ui.AI("pick-delete-foreign"))
		}
		return d.Remove(r.Ref.ID)
	}
}
