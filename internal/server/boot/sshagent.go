package boot

import (
	"os"
	"path/filepath"
	"strings"

	"devtools/internal/config"
	"devtools/internal/server"
)

// loadConfig reads the config of the server's user (4.6); a variable for
// the tests.
var loadConfig = func() (config.Config, error) {
	path, err := config.Path()
	if err != nil {
		return config.Config{}, err
	}
	return config.Load(path)
}

// agentOptions opens the socket of the ssh agent that the `ssh-agent` line
// of the config names, and sets the agent's options of the server
// (server/sshagent.go). The config is read at every start, a live upgrade's
// too, so a changed line takes effect with the next upgrade or restart. The
// socket is made like the server's own (mode 0600, a stale one removed);
// the listener passes on connections of this user only. Anything that goes
// wrong is logged and the server runs without the agent: it is no reason
// to keep the panes from starting.
func (r *run) agentOptions(o *server.Options) {
	// A start after a failed adoption in the same process (coldRecovery)
	// opens it again: the listener of the attempt would answer the check
	// for a stale socket as a live one.
	if r.agentLn != nil {
		r.agentLn.Close()
		r.agentLn, r.agentSocket = nil, ""
	}
	cfg, err := loadConfig()
	if err != nil {
		r.log.Warn("ssh agent: the config does not load; no agent is handed out", "err", err.Error())
		return
	}
	if cfg.SSHAgent == "" {
		return
	}
	sock, err := expandHome(cfg.SSHAgent)
	if err != nil {
		r.log.Warn("ssh agent: no agent is handed out", "socket", cfg.SSHAgent, "err", err.Error())
		return
	}
	fallback := ""
	if cfg.SSHAgentFallback != "" {
		if fallback, err = expandHome(cfg.SSHAgentFallback); err != nil {
			r.log.Warn("ssh agent: no fallback agent", "agent", cfg.SSHAgentFallback, "err", err.Error())
			fallback = ""
		}
	}
	if sock == filepath.Clean(r.socket) {
		r.log.Warn("ssh agent: the socket is the server's own; no agent is handed out", "socket", sock)
		return
	}
	if n := len(sock); n > MaxSocketPath {
		r.log.Warn("ssh agent: the socket path is longer than a unix socket allows; no agent is handed out", "socket", sock, "bytes", n)
		return
	}
	if err := os.MkdirAll(filepath.Dir(sock), 0o700); err != nil {
		r.log.Warn("ssh agent: no agent is handed out", "socket", sock, "err", err.Error())
		return
	}
	if err := clearStaleSocket(sock); err != nil {
		r.log.Warn("ssh agent: no agent is handed out", "socket", sock, "err", err.Error())
		return
	}
	l, err := listen(sock)
	if err != nil {
		r.log.Warn("ssh agent: no agent is handed out", "socket", sock, "err", err.Error())
		return
	}
	r.agentLn, r.agentSocket = l, sock
	o.SSHAgent = newPeerListener(l, ownUID(), peerUID, r.log)
	o.SSHAgentPath = sock
	o.SSHAgentFallback = fallback
	r.log.Info("ssh agent", "socket", sock, "fallback", fallback)
}

// expandHome makes path absolute; a leading ~ is the home directory.
func expandHome(path string) (string, error) {
	if path == "~" || strings.HasPrefix(path, "~/") {
		home, err := homeDir()
		if err != nil {
			return "", err
		}
		path = filepath.Join(home, strings.TrimPrefix(path[1:], "/"))
	}
	if !filepath.IsAbs(path) {
		return "", failf("%s is not an absolute path", path)
	}
	return filepath.Clean(path), nil
}
