package cli

// The commands behind the phone (docs/mobile-protocol.md): devtools phone,
// which its key starts over ssh and the server starts for a push, and
// devtools pair, which the user types. Their work is internal/phone; this
// file gives it the config, the roots and git, and the terminal.

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"devtools/internal/config"
	"devtools/internal/devgit"
	"devtools/internal/phone"
	"devtools/internal/proto"
	"devtools/internal/remote"
	"devtools/internal/ui"

	"github.com/charmbracelet/x/term"
	"github.com/spf13/cobra"
)

// phoneOptions are the options of internal/phone for this machine. The
// config is read when something of it is needed, so that a config that
// cannot be read costs the methods that need it and not the login.
func (a *app) phoneOptions() (*phone.Options, error) {
	dir, err := phone.Resolve()
	if err != nil {
		return nil, err
	}
	return &phone.Options{
		Dir: dir, Version: version,
		Roots: sync.OnceValues(func() ([]string, error) {
			g, err := a.globals()
			return g.roots, err
		}),
		Push: sync.OnceValues(func() (*config.PhonePush, error) {
			cfg, err := loadConfig()
			return cfg.PhonePush, err
		}),
		Review: devgit.WorktreeReview, Plan: devgit.PlanMerge, Merge: devgit.MergeWorktree,
	}, nil
}

// phoneIn and phoneOut are the channel of a login; tests replace them.
var (
	phoneIn  io.Reader = os.Stdin
	phoneOut io.Writer = os.Stdout
)

// loginEnvironment gives a login that ran no profile what a terminal here
// has: the directories of the programs, and the ssh agent the server hands
// out, with which git signs.
func loginEnvironment() {
	home, err := os.UserHomeDir()
	if err != nil {
		return
	}
	// As the key line names it, in the profile whose other programs are
	// wanted too: the running image lies elsewhere.
	program := os.Args[0]
	os.Setenv("PATH", phone.AddPath(os.Getenv("PATH"), program, home))
	if os.Getenv("SSH_AUTH_SOCK") != "" {
		return
	}
	cfg, err := loadConfig()
	if err != nil || cfg.SSHAgent == "" {
		return
	}
	path, err := expandPath(cfg.SSHAgent)
	if err != nil {
		return
	}
	if conn, err := net.DialTimeout("unix", path, time.Second); err == nil {
		conn.Close()
		os.Setenv("SSH_AUTH_SOCK", path)
	}
}

// phoneCommand is `devtools phone`, which nobody types: the forced command
// of a phone's key (--device), that of the throwaway key of a pairing
// (enroll), and the program the server runs to send a push (push).
func phoneCommand(a *app, stdout io.Writer) *cobra.Command {
	var device, pairing string
	run := func(fn func(o *phone.Options) int) error {
		loginEnvironment()
		o, err := a.phoneOptions()
		if err != nil {
			return err
		}
		if code := fn(o); code != 0 {
			return &exit{code: code}
		}
		return nil
	}
	cmd := &cobra.Command{
		Use:    "phone --device <id>",
		Short:  "Serve a paired phone over ssh (its key runs this)",
		Hidden: true,
		Args:   usageNoArgs("usage: devtools phone --device <id>"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return run(func(o *phone.Options) int {
				return o.Serve(device, os.Getenv("SSH_ORIGINAL_COMMAND"), phoneIn, phoneOut)
			})
		},
	}
	cmd.Flags().StringVar(&device, "device", "", "id of the device")
	enroll := &cobra.Command{
		Use:    "enroll --pairing <id>",
		Short:  "Pass the messages of a pairing on (its throwaway key runs this)",
		Hidden: true,
		Args:   usageNoArgs("usage: devtools phone enroll --pairing <id>"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return run(func(o *phone.Options) int {
				return o.Enroll(pairing, os.Getenv("SSH_ORIGINAL_COMMAND"), phoneIn, phoneOut)
			})
		},
	}
	enroll.Flags().StringVar(&pairing, "pairing", "", "id of the pairing")
	push := &cobra.Command{
		Use:    "push",
		Short:  "Send one push (the server runs this)",
		Hidden: true,
		Args:   usageNoArgs("usage: devtools phone push"),
		RunE: func(cmd *cobra.Command, args []string) error {
			text := os.Getenv(proto.PushJobEnv)
			var job proto.PushJob
			if len(text) > proto.MaxPushJob || json.Unmarshal([]byte(text), &job) != nil {
				return &exit{code: 2, text: "devtools phone push reads its job from " + proto.PushJobEnv}
			}
			return run(func(o *phone.Options) int {
				ctx, stop := signal.NotifyContext(cmd.Context(), syscall.SIGTERM, os.Interrupt)
				defer stop()
				b, err := json.Marshal(o.SendJob(ctx, job))
				if err != nil {
					return 1
				}
				fmt.Fprintf(stdout, "%s\n", b)
				return 0
			})
		},
	}
	cmd.AddCommand(enroll, push)
	return cmd
}

// pairCommand is `devtools pair`.
func pairCommand(a *app, stdout io.Writer) *cobra.Command {
	var p phone.PairOptions
	cmd := &cobra.Command{
		Use:   "pair <name>",
		Short: "Pair a phone with this machine",
		Long: "Pair a phone with this machine: devtools pair <name> shows a code, which devtools on the phone scans.\n" +
			"devtools pair list names the paired phones and devtools pair remove <name> removes one.",
		Args: usageExactArgs(1, "usage: devtools pair <name> | devtools pair list | devtools pair remove <name>"),
		RunE: func(cmd *cobra.Command, args []string) error {
			o, err := a.phoneOptions()
			if err != nil {
				return err
			}
			p.Name = args[0]
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
			defer stop()
			err = o.Pair(ctx, p, pairTerminal(stdout))
			if errors.Is(err, context.Canceled) && ctx.Err() != nil {
				return &exit{code: 130, text: "\n" + ui.Phone("refused")}
			}
			return err
		},
	}
	f := cmd.Flags()
	f.StringVar(&p.Keys, "key", "", "pair by hand with the text the app shows, and print the line to declare")
	f.StringArrayVar(&p.Addresses, "address", nil, "address the phone reaches this machine at (repeatable, in the order to try)")
	f.Uint16Var(&p.Port, "port", 22, "port of sshd")
	f.StringVar(&p.From, "from", "", "accept the phone's key only from these addresses or networks, separated by commas")
	f.StringVar(&p.Program, "program", "", "absolute path of the devtools the phone starts (default: the one on PATH)")
	f.StringVar(&p.KeyFile, "sshd-key", "", "file of sshd's public ed25519 key")

	list := &cobra.Command{
		Use:   "list",
		Short: "List the paired phones",
		Args:  usageNoArgs("usage: devtools pair list"),
		RunE: func(cmd *cobra.Command, args []string) error {
			o, err := a.phoneOptions()
			if err != nil {
				return err
			}
			ds, err := o.Dir.Devices()
			if err != nil {
				return err
			}
			if len(ds) == 0 {
				fmt.Fprintln(a.stderr, ui.Phone("none"))
			}
			return errors.Join(o.List(&phone.Terminal{Out: stdout}), o.ListOpen(&phone.Terminal{Out: a.stderr}))
		},
	}

	var machines bool
	var key, forget string
	remove := &cobra.Command{
		Use:   "remove <name>",
		Short: "Remove a phone and end what it has open",
		Long: "Remove a phone and end what it has open. A machine that --machines could not ask, or that did not confirm it,\n" +
			"stays in devtools pair list and is asked again by the next --machines. --forget <machine> gives up on one that\n" +
			"is gone for good: it asks nobody and removes nothing.",
		Args: func(cmd *cobra.Command, args []string) error {
			if key != "" && !machines && len(args) == 0 {
				return nil
			}
			return usageExactArgs(1, "usage: devtools pair remove [--machines | --forget <machine>] <name>")(cmd, args)
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			name := ""
			if len(args) > 0 {
				name = args[0]
			}
			if cmd.Flags().Changed("forget") {
				return a.forgetMachine(stdout, forget, name)
			}
			return a.removePhone(cmd.Context(), stdout, name, key, machines)
		},
	}
	remove.Flags().BoolVar(&machines, "machines", false, "remove it on every machine of the config too, over ssh")
	remove.Flags().StringVar(&key, "key-hash", "", "remove any phone with this key too, whatever its name; alone, that phone only")
	remove.Flags().MarkHidden("key-hash")
	remove.Flags().StringVar(&forget, "forget", "", "stop asking this machine to remove a phone that was removed here")
	remove.MarkFlagsMutuallyExclusive("forget", "machines")
	remove.MarkFlagsMutuallyExclusive("forget", "key-hash")
	cmd.AddCommand(list, remove)
	return cmd
}

// phoneRunOn runs devtools on another machine over the shared ssh
// connections of the window's fleet; tests replace it.
var phoneRunOn phone.RunOn = func(ctx context.Context, machine string, words ...string) (int, string, error) {
	controlDir := ""
	if dir, err := proto.StateDir(); err == nil {
		controlDir = filepath.Join(dir, "ssh")
	}
	return remote.Run(ctx, "ssh", controlDir, machine, words...)
}

func (a *app) removePhone(ctx context.Context, stdout io.Writer, name, key string, machines bool) error {
	if !phone.ValidDeviceName(name) && (name != "" || key == "") {
		return errors.New(ui.Phone("bad-name"))
	}
	o, err := a.phoneOptions()
	if err != nil {
		return err
	}
	t := &phone.Terminal{Out: stdout}
	devs, err := o.Remove(name, key, t)
	here := !errors.Is(err, phone.ErrNotPaired)
	if !here {
		if name == "" {
			fmt.Fprintln(a.stderr, ui.Phone("key-not-paired"))
		} else {
			fmt.Fprintln(a.stderr, ui.Phone("not-paired", name))
		}
		if !machines {
			return &exit{code: phone.ExitNotPaired}
		}
	}
	if here && err != nil {
		if !machines || devs == nil && !errors.Is(err, phone.ErrLeft) {
			return err
		}
		fmt.Fprintln(a.stderr, err) // the others still have to refuse it
	}
	if !machines {
		return nil
	}
	cfg, cfgErr := loadConfig()
	if cfgErr != nil {
		return cfgErr
	}
	var names []string
	for _, m := range cfg.Machines {
		names = append(names, m.Name)
	}
	if len(names) == 0 {
		fmt.Fprintln(a.stderr, ui.Phone("no-machines"))
	}
	left, keptErr := o.RemoveOn(ctx, phoneRunOn, names, name, devs, t)
	if keptErr != nil {
		fmt.Fprintln(a.stderr, keptErr)
	}
	if len(left) > 0 {
		what := "machines-left"
		if len(devs) == 0 && !o.Open(name) {
			what = "machines-left-unknown"
		}
		return errors.New(ui.Phone(what, strings.Join(left, ", "), name))
	}
	if here && err != nil || keptErr != nil {
		return &exit{code: 1}
	}
	return nil
}

// forgetMachine is `devtools pair remove --forget <machine> <name>`.
func (a *app) forgetMachine(stdout io.Writer, machine, name string) error {
	if !phone.ValidDeviceName(name) {
		return errors.New(ui.Phone("bad-name"))
	}
	o, err := a.phoneOptions()
	if err != nil {
		return err
	}
	err = o.Forget(machine, name, &phone.Terminal{Out: stdout})
	if errors.Is(err, phone.ErrNotPaired) {
		return &exit{code: phone.ExitNotPaired, text: ui.Phone("not-open", machine, name)}
	}
	return err
}

// pairTerminal is the terminal of devtools pair: it can ask only when both
// ends are one, so that nothing but a person at it says yes.
func pairTerminal(stdout io.Writer) *phone.Terminal {
	t := &phone.Terminal{Out: stdout}
	if !isTerminal(terminalIn) || !isTerminal(terminalOut) {
		return t
	}
	if w, h, err := term.GetSize(terminalOut.Fd()); err == nil {
		t.Width, t.Height = w, h
	}
	t.Confirm = func(question string) bool {
		// The switch to raw mode and back drops what was typed before the
		// words were shown: nobody has compared them yet.
		if restore, err := makeRaw(terminalIn); err == nil {
			restore()
		}
		fmt.Fprint(stdout, question)
		line, err := bufio.NewReader(io.LimitReader(terminalIn, 1024)).ReadString('\n')
		if err != nil {
			return false
		}
		switch strings.ToLower(strings.TrimSpace(line)) {
		case "y", "yes":
			return true
		}
		return false
	}
	return t
}
