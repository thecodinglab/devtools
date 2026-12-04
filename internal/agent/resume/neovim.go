package resume

import (
	"strings"

	"devtools/internal/agent"
)

// Neovim starts Neovim again, as `nvim` in the pane's directory: the files
// it had open, its windows and its buffers are not brought back (a session
// plugin of the user's own may do that when Neovim starts). There is no id;
// a running Neovim is all there is to know.
type Neovim struct{}

func (Neovim) Lookup(Process) (string, bool) { return "", true }

func (Neovim) Valid(id string) bool { return id == "" }

func (Neovim) Command(string) []string { return []string{"nvim"} }

// isNeovim reports whether p is an interactive Neovim. On NixOS the
// wrapper is a script that execs the unwrapped nvim, so the process is
// named "nvim" with argv[0] its store path; ".nvim-wrapped" is the name of
// a wrapper that execs with -a. A Neovim with --headless or --embed draws
// no screen of its own (a job, or the server half of a UI), and one with
// -l runs a Lua script, as does -es/-Es (batch Ex mode); options end at
// "--", after which an argument is a file.
func isNeovim(p agent.Proc) bool {
	name := base(p.Name)
	if name != "nvim" && name != ".nvim-wrapped" && (len(p.Args) == 0 || base(p.Args[0]) != "nvim") {
		return false
	}
	for i, a := range p.Args {
		if i == 0 {
			continue
		}
		switch a {
		case "--":
			return true
		case "--headless", "--embed", "-l", "-es", "-Es":
			return false
		}
	}
	return true
}

// base is the last element of a slash-separated path.
func base(s string) string {
	if i := strings.LastIndexByte(s, '/'); i >= 0 {
		return s[i+1:]
	}
	return s
}
