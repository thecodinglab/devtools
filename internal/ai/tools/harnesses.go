package tools

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"devtools/internal/ai/harness"
	"devtools/internal/ai/harness/claude"
	"devtools/internal/ai/harness/codex"
	"devtools/internal/ai/proc"
)

// harnesses_list (section 7): the harnesses of this machine, each probed
// as its driver probes it, started once through proc (claude's initialize;
// codex's initialize, model/list and account/read), both at once and
// bounded together by probeTimeout. A probe costs a process start and up to
// a few seconds, so its result is kept for probeCache, and calls that come
// while a probe runs wait for that one instead of starting their own.
//
// A probe belongs to the Tools, not to the call that started it: a caller
// that gives up leaves it running for the others. Its ctx is the Tools'
// lifetime, which Close ends; Close then waits, at most closeWait, for the
// probe and for each driver it started to return, so that the harness a
// probe started (in a process group of its own, which the end of the
// process would not reach) is killed before the process exits.

// The bounds of a probe.
const (
	// probeTimeout bounds the probes of both harnesses together; a
	// harness that has not answered by then is killed and reported as not
	// available.
	probeTimeout = 20 * time.Second
	// probeCache is how long a probe's result is given again.
	probeCache = 30 * time.Second
	// closeWait bounds how long Close waits for a cancelled probe: its
	// drivers kill their harness at once and then wait a few seconds at
	// most for it to exit.
	closeWait = 10 * time.Second
)

// errClosed is the error of harnesses_list after Close.
var errClosed = errors.New("devtools is shutting down; the harnesses are not probed")

var harnessesSpec = Spec{
	Name: NameHarnesses,
	Description: "List the AI coding agent harnesses installed on this machine, Claude Code (claude) and " +
		"Codex (codex), with each one's version, whether it is logged in, and the models it offers with " +
		"their reasoning efforts. Use it to choose a harness or a model, or to check that claude or codex " +
		"is installed and works. Read-only.",
	InputSchema: schema(`{"type": "object", "properties": {}, "additionalProperties": false}`),
}

// harnessesOutput is the result of harnesses_list.
type harnessesOutput struct {
	Machine   string        `json:"machine"`
	Harnesses []harnessJSON `json:"harnesses"`
}

// harnessJSON is one harness: Available is false, and Error says why, when
// it could not be probed (not installed, too old, no answer).
type harnessJSON struct {
	Harness     string      `json:"harness"`
	Available   bool        `json:"available"`
	Version     string      `json:"version,omitempty"`
	LoggedIn    bool        `json:"logged_in"`
	Provisional bool        `json:"provisional,omitempty"`
	Models      []modelJSON `json:"models"`
	Error       string      `json:"error,omitempty"`
}

type modelJSON struct {
	ID      string   `json:"id"`
	Efforts []string `json:"efforts"`
}

// probeEntry is one probe: done is closed when infos and errs are set,
// at is when it ended.
type probeEntry struct {
	done  chan struct{}
	infos map[harness.Name]harness.Info
	errs  map[harness.Name]error
	at    time.Time
}

func (t *Tools) now() time.Time {
	if t.Now != nil {
		return t.Now()
	}
	return time.Now()
}

// probe returns the probe of both harnesses: the last one while it is
// younger than probeCache, the one running now, or a new one. A probe
// runs on the Tools' lifetime, bounded by probeTimeout, so that a caller
// that gives up does not cut it short for the others waiting, and Close
// does; t.probes counts it, and its drivers, until they have returned.
func (t *Tools) probe(ctx context.Context, cwd string) (*probeEntry, error) {
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return nil, errClosed
	}
	if t.life == nil {
		t.life, t.end = context.WithCancel(context.Background())
	}
	e := t.probed
	if e == nil || isDone(e.done) && t.now().Sub(e.at) >= probeCache {
		e = &probeEntry{done: make(chan struct{})}
		t.probed = e
		probe := t.Probe
		if probe == nil {
			env := t.Env
			probe = func(ctx context.Context, cwd string) (map[harness.Name]harness.Info, map[harness.Name]error) {
				return probeHarnesses(ctx, env, cwd, &t.probes)
			}
		}
		life := t.life
		t.probes.Add(1) // under mu, before closed is set: never beside a Wait at zero
		go func() {
			defer t.probes.Done()
			pctx, cancel := context.WithTimeout(life, probeTimeout)
			defer cancel()
			infos, errs := probe(pctx, cwd)
			t.mu.Lock()
			e.infos, e.errs, e.at = infos, errs, t.now()
			t.mu.Unlock()
			close(e.done)
		}()
	}
	t.mu.Unlock()
	select {
	case <-e.done:
		return e, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// Close ends the probe running now, if any, and waits for it and its
// drivers to return, at most closeWait; from then on harnesses_list fails
// with errClosed. The process calls it before it exits. Close is safe to
// call more than once and concurrently with Run.
func (t *Tools) Close() {
	t.mu.Lock()
	t.closed = true
	if t.end != nil {
		t.end()
	}
	t.mu.Unlock()
	done := make(chan struct{})
	go func() { t.probes.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(closeWait):
	}
}

func isDone(c chan struct{}) bool {
	select {
	case <-c:
		return true
	default:
		return false
	}
}

func (t *Tools) harnesses(ctx context.Context, c Caller) (Result, error) {
	e, err := t.probe(ctx, c.Cwd)
	if err != nil {
		return Result{}, err
	}
	out := harnessesOutput{Machine: t.machine(), Harnesses: []harnessJSON{}}
	for _, name := range []harness.Name{harness.Claude, harness.Codex} {
		h := harnessJSON{Harness: string(name), Models: []modelJSON{}}
		if info, ok := e.infos[name]; ok {
			h.Available, h.Version, h.LoggedIn, h.Provisional = true, info.Version, info.LoggedIn, info.Provisional
			for _, m := range info.Models {
				h.Models = append(h.Models, modelJSON{ID: m.ID, Efforts: append([]string{}, m.Efforts...)})
			}
		} else if err := e.errs[name]; err != nil {
			h.Error = err.Error()
		}
		out.Harnesses = append(out.Harnesses, h)
	}
	text, err := marshal(out)
	if err != nil {
		return Result{}, err
	}
	return Result{Text: "The harnesses on the machine " + out.Machine + ":\n" + text + "\n", Value: out}, nil
}

// ProbeHarnesses probes Claude Code and Codex at once, each as its driver
// does, in cwd and with env (nil is this process's), the processes started
// through proc. It returns the harnesses it could probe, and the error of
// each of the others, its text starting with the harness's name. ctx bounds
// both probes; a harness still starting when it ends is killed.
func ProbeHarnesses(ctx context.Context, env []string, cwd string) (map[harness.Name]harness.Info, map[harness.Name]error) {
	return probeHarnesses(ctx, env, cwd, nil)
}

// probeHarnesses is ProbeHarnesses with the drivers counted in wg, when not
// nil, until they return.
func probeHarnesses(ctx context.Context, env []string, cwd string, wg *sync.WaitGroup) (map[harness.Name]harness.Info, map[harness.Name]error) {
	if env == nil {
		env = os.Environ()
	}
	cl, cx := claude.New(), codex.New()
	cl.Env, cl.ProbeDir = env, cwd
	cx.Env, cx.ProbeDir = env, cwd
	return probeDrivers(ctx, []harness.Driver{cl, cx}, proc.Spawner{}, wg)
}

// probeDrivers probes each driver on a goroutine of its own and returns
// once all have returned or ctx has ended. Each result is kept as it comes,
// so a probe that does not return in time (its driver waiting on a pipe a
// process outside the harness's group holds) costs only its own harness:
// it is reported as not answering by ctx's end, and its goroutine is left
// to end by itself, bounded by the driver's own timeouts. wg, when not nil,
// counts each driver's goroutine until it has returned, for a caller that
// must know the harnesses gone (Tools.Close); it is added to before
// probeDrivers returns.
func probeDrivers(ctx context.Context, drivers []harness.Driver, sp harness.Spawner, wg *sync.WaitGroup) (map[harness.Name]harness.Info, map[harness.Name]error) {
	type result struct {
		name harness.Name
		info harness.Info
		err  error
	}
	results := make(chan result, len(drivers)) // never blocks a probe left behind
	for _, d := range drivers {
		if wg != nil {
			wg.Add(1)
		}
		go func() {
			if wg != nil {
				defer wg.Done()
			}
			info, err := d.Probe(ctx, sp)
			if err != nil && !strings.HasPrefix(err.Error(), string(d.Name())+":") {
				err = fmt.Errorf("%s: %w", d.Name(), err)
			}
			results <- result{d.Name(), info, err}
		}()
	}
	okInfos, failed := map[harness.Name]harness.Info{}, map[harness.Name]error{}
	take := func(r result) {
		if r.err == nil {
			okInfos[r.name] = r.info
		} else {
			failed[r.name] = r.err
		}
	}
	for n := 0; n < len(drivers); n++ {
		select {
		case r := <-results:
			take(r)
		case <-ctx.Done():
			// The results that came with the end of ctx count still.
			for ; n < len(drivers) && len(results) > 0; n++ {
				take(<-results)
			}
			for _, d := range drivers {
				if _, ok := okInfos[d.Name()]; !ok && failed[d.Name()] == nil {
					failed[d.Name()] = fmt.Errorf("%s: no answer to the probe: %w", d.Name(), ctx.Err())
				}
			}
			return okInfos, failed
		}
	}
	return okInfos, failed
}
