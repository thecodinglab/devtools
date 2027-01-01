package phone

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"devtools/internal/ai/harness"
	"devtools/internal/ai/store"
	"devtools/internal/devgit"
	"devtools/internal/phone/phonewire"
)

// A merge that is past its time has moved main or is about to say that it
// has not: the call waits for it, keeps it for a repeat and tells it.
func TestAMergeThatEndsAfterItsTimeIsStillTold(t *testing.T) {
	r := newRig(t)
	dev, _ := r.pair("iphone")
	main := r.project("api")
	for i, m := range phonewire.Methods {
		if m.Name == phonewire.MethodWorktreeMerge {
			phonewire.Methods[i].Seconds = 1
			t.Cleanup(func() { phonewire.Methods[i].Seconds = m.Seconds })
		}
	}
	head := r.git(main, "rev-parse", "HEAD")
	r.Merge = func(ctx context.Context, q devgit.MergeRequest) (devgit.MergeReport, error) {
		<-ctx.Done()
		time.Sleep(6 * time.Second)
		return devgit.MergeReport{MainBranch: "main", Main: head, Branch: head, Commits: 1}, nil
	}
	q := phonewire.WorktreeMerge{Path: main, Head: head, Main: head, Style: phonewire.StyleRebase}
	var done, again phonewire.WorktreeMergeReply
	if _, err := r.ask(dev, q, nil, &done); err != nil || done.Main != head || done.Repeated {
		t.Fatalf("the merge = %+v, %v", done, err)
	}
	if _, err := r.ask(dev, q, nil, &again); err != nil || !again.Repeated {
		t.Errorf("a repeat = %+v, %v", again, err)
	}
}

// A path is looked up with its links followed, so what is stored must be
// the directory that was found: without them /outside/link/.. is /outside.
func TestAStartIsInTheDirectoryThatWasFound(t *testing.T) {
	r := newRig(t)
	dev, _ := r.pair("iphone")
	main := r.project("api")
	sub := filepath.Join(main, "sub")
	outside := filepath.Join(r.home, "outside")
	for _, dir := range []string{sub, outside} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	link := filepath.Join(outside, "link")
	if err := os.Symlink(sub, link); err != nil {
		t.Fatal(err)
	}
	d, err := r.state()
	if err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]string{link + "/..": main, link: sub, main: main, sub + "/": sub, main + "/sub/../sub": sub} {
		_, p, err := r.opening(Caller{Device: dev}, d, phonewire.AIStart{Conversation: store.NewID(), Cwd: path, Harness: harness.Claude, Prompt: "hi"})
		if err != nil || p == nil {
			t.Errorf("%s: %+v, %v", path, p, err)
		} else if p.Cwd != want {
			t.Errorf("%s starts in %s, want %s", path, p.Cwd, want)
		}
	}
}
