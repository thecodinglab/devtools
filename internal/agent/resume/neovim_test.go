package resume

import (
	"slices"
	"testing"

	"devtools/internal/agent"
)

// leader is the leader of a process group.
func leader(pid int, name string, args ...string) agent.Proc {
	return agent.Proc{Pid: pid, Pgid: pid, Name: name, Args: args}
}

func TestOfIsNeovimWhenItLeadsTheGroup(t *testing.T) {
	const store = "/nix/store/vmgn2kv7y49zy7b6yk42v5qr5ma590kh-neovim-unwrapped-0.12.6/bin/nvim"
	lsp := agent.Proc{Pid: 11, Pgid: 10, Name: "gopls", Args: []string{"gopls"}}
	for name, group := range map[string][]agent.Proc{
		// The NixOS wrapper execs the unwrapped nvim (seen with 0.12.6).
		"nixos":                   {leader(10, "nvim", store, "--cmd", "set packpath^=/nix/store/x", "main.go"), lsp},
		"plain":                   {leader(10, "nvim")},
		"wrapped":                 {leader(10, ".nvim-wrapped", "/usr/bin/nvim")},
		"argv0":                   {leader(10, "nvim-0.12", "nvim")},
		"leader second":           {lsp, leader(10, "nvim", "nvim", "-d", "a", "b")},
		"a file named --headless": {leader(10, "nvim", "nvim", "--", "--headless")},
	} {
		k, procs := Of("", group)
		if k != KindNeovim || len(procs) != 1 || procs[0].Pid != 10 {
			t.Errorf("%s: Of = %q, %v; want nvim, its leader", name, k, procs)
		}
	}
}

func TestOfIsNotNeovimStartedByAnotherProgram(t *testing.T) {
	nvim := func(pid int, args ...string) agent.Proc {
		return agent.Proc{Pid: pid, Pgid: 10, Name: "nvim", Args: append([]string{"nvim"}, args...)}
	}
	for name, group := range map[string][]agent.Proc{
		"git's editor": {leader(10, "git", "git", "commit"), nvim(11, ".git/COMMIT_EDITMSG")},
		"sudoedit":     {leader(10, "sudo", "sudoedit", "/etc/hosts"), nvim(11, "/var/tmp/hosts.XXXX")},
		"pager":        {leader(10, "man", "man", "ls"), nvim(11, "+Man!")},
		"headless":     {leader(10, "nvim", "nvim", "--headless", "+Lazy! sync", "+qa")},
		"embedded":     {leader(10, "nvim", "nvim", "--embed")},
		"lua script":   {leader(10, "nvim", "nvim", "-l", "build.lua")},
		"batch ex":     {leader(10, "nvim", "nvim", "-es", "+qa")},
		"pid unknown":  {{Name: "nvim", Args: []string{"nvim"}}},
		"vim":          {leader(10, "vim", "vim")},
		"nvim-qt":      {leader(10, "nvim-qt", "nvim-qt")},
		"empty":        nil,
	} {
		if k, procs := Of("", group); k != "" || procs != nil {
			t.Errorf("%s: Of = %q, %v; want nothing", name, k, procs)
		}
	}
}

func TestOfIsTheAgentOfAnAgentPane(t *testing.T) {
	group := []agent.Proc{leader(10, "nvim", "nvim"), {Pid: 11, Pgid: 10, Name: ".codex-wrapped", Args: []string{"/bin/codex"}}}
	k, procs := Of(agent.Codex, group)
	if k != Kind(agent.Codex) || len(procs) != 1 || procs[0].Pid != 11 {
		t.Fatalf("Of = %q, %v; want codex, its process", k, procs)
	}
}

func TestNeovimStartsWithoutFiles(t *testing.T) {
	n := Neovim{}
	if id, ok := n.Lookup(Process{Pid: 10, Args: []string{"nvim", "main.go"}}); !ok || id != "" {
		t.Fatalf("Lookup = %q, %v", id, ok)
	}
	if !n.Valid("") || n.Valid("main.go") {
		t.Fatal("Valid takes an id")
	}
	if got := n.Command(""); !slices.Equal(got, []string{"nvim"}) {
		t.Fatalf("Command = %q", got)
	}
}
