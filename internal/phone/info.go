package phone

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"

	"devtools/internal/ai/harness"
	"devtools/internal/ai/tools"
	"devtools/internal/phone/phonewire"
	"devtools/internal/proto"
)

// info answers what the machine is and what this build can do.
func (o *Options) info(ctx context.Context, c Caller, m proto.Msg) (any, func(io.Writer) error, error) {
	var q phonewire.Info
	if err := decode(m, &q); err != nil {
		return nil, nil, err
	}
	r := phonewire.InfoReply{
		Protocol: phonewire.Version, Version: o.Version, Machine: machineName(), OS: runtime.GOOS,
		Device: phonewire.DeviceInfo{ID: c.Device.ID, Name: c.Device.Name, Paired: c.Device.Paired},
	}
	hs := o.handlers()
	for _, x := range phonewire.Methods {
		if hs[x.Name] != nil {
			r.Methods = append(r.Methods, x.Name)
		}
	}
	r.Server, r.NotifiesNot = o.serverInfo(ctx)
	r.Notifies = r.NotifiesNot == ""
	if q.Probe {
		r.Harnesses = probeHarnesses(ctx)
		return r, nil, nil
	}
	for _, name := range []harness.Name{harness.Claude, harness.Codex} {
		r.Harnesses = append(r.Harnesses, phonewire.HarnessInfo{Harness: name, Available: onPath(string(name))})
	}
	return r, nil, nil
}

// serverInfo is the devtools server, and why this machine sends no
// notifications, "" when it does.
func (o *Options) serverInfo(ctx context.Context) (phonewire.ServerInfo, string) {
	var info phonewire.ServerInfo
	not := phonewire.NotifiesNoServer
	if s, err := dialServer(ctx, o.Version); err == nil {
		info = phonewire.ServerInfo{Running: true, Version: s.welcome.Version}
		not = ""
		if !s.has(proto.CapAINotices) {
			not = phonewire.NotifiesOldServer
		}
		s.Close()
	}
	// The key first: it is what the user has to do something about.
	if _, err := o.pushKey(); err != nil {
		not = phonewire.NotifiesNoKey
	}
	return info, not
}

// probeHarnesses starts each harness once, as harnesses_list does.
func probeHarnesses(ctx context.Context) []phonewire.HarnessInfo {
	home, err := os.UserHomeDir()
	if err != nil {
		home = "/"
	}
	infos, errs := tools.ProbeHarnesses(ctx, nil, home)
	var out []phonewire.HarnessInfo
	for _, name := range []harness.Name{harness.Claude, harness.Codex} {
		h := phonewire.HarnessInfo{Harness: name}
		if info, ok := infos[name]; ok {
			h.Available, h.Version, h.LoggedIn = true, info.Version, info.LoggedIn
			for _, x := range info.Models {
				h.Models = append(h.Models, phonewire.ModelInfo{ID: x.ID, Efforts: slices.Clone(x.Efforts)})
			}
		} else {
			err := errs[name]
			if err == nil {
				err = errors.New("no answer")
			}
			h.Error = oneLine(err.Error(), 1<<10)
		}
		out = append(out, h)
	}
	return out
}

// onPath reports whether PATH has the program.
func onPath(program string) bool {
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		if !filepath.IsAbs(dir) {
			continue
		}
		if fi, err := os.Stat(filepath.Join(dir, program)); err == nil && fi.Mode().IsRegular() && fi.Mode().Perm()&0o111 != 0 {
			return true
		}
	}
	return false
}
