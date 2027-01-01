package phone

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"devtools/internal/devgit"
	"devtools/internal/phone/phonewire"
)

func TestADiffNumbersHighlightsAndMarksEachLine(t *testing.T) {
	r := newRig(t)
	dev, _ := r.pair("iphone")
	main := r.project("api")
	r.write(filepath.Join(main, "a.go"), "package a\n\nfunc A() int { return 2 }\n")
	r.write(filepath.Join(main, "ein Weg/ä \"b\".txt"), "-- not a header\n++ nor this\nno end")
	r.write(filepath.Join(main, "bin"), "\x00\x01")

	var got phonewire.WorktreeDiffReply
	if _, err := r.ask(dev, phonewire.WorktreeDiff{Path: main, Base: phonewire.BaseUncommitted}, nil, &got); err != nil {
		t.Fatal(err)
	}
	if got.Base.Kind != phonewire.BaseUncommitted || got.Base.Commit != r.git(main, "rev-parse", "HEAD") || len(got.Files) != 3 {
		t.Fatalf("the diff is %+v", got)
	}
	files := map[string]phonewire.DiffFile{}
	for _, f := range got.Files {
		files[f.Path] = f
	}
	f := files["a.go"]
	if f.Op != phonewire.OpModify || len(f.Hunks) != 1 || len(f.Hunks[0].Lines) != 4 {
		t.Fatalf("a.go is %+v", f)
	}
	h := f.Hunks[0]
	if h.OldStart != 1 || h.NewLines != 3 {
		t.Errorf("the hunk is %+v", h)
	}
	del, add := h.Lines[2], h.Lines[3]
	if del.Op != phonewire.LineDelete || del.Old != 3 || del.New != 0 || add.Op != phonewire.LineAdd || add.New != 3 || add.Old != 0 {
		t.Errorf("the changed lines are %+v and %+v", del, add)
	}
	if len(add.Emph) != 1 || add.Text[add.Emph[0].Start:add.Emph[0].End] != "2" || len(del.Emph) != 1 || del.Text[del.Emph[0].Start:del.Emph[0].End] != "1" {
		t.Errorf("the changed words are %+v and %+v", del.Emph, add.Emph)
	}
	for i, l := range []phonewire.DiffLine{h.Lines[0], del, add} {
		if len(l.Spans) == 0 || l.Text[l.Spans[0].Start:l.Spans[0].End] != []string{"package", "func", "func"}[i] {
			t.Errorf("line %d is highlighted as %+v", i, l.Spans)
		}
		for j, s := range l.Spans {
			if s.Start < 0 || s.End > len(l.Text) || s.Start >= s.End || j > 0 && l.Spans[j-1].End > s.Start {
				t.Errorf("line %d has the span %+v", i, s)
			}
		}
	}
	f = files["ein Weg/ä \"b\".txt"]
	if f.Op != phonewire.OpAdd || len(f.Hunks) != 1 || len(f.Hunks[0].Lines) != 3 || f.Hunks[0].Lines[0].Text != "-- not a header" || f.Hunks[0].Lines[2].Text != "no end" {
		t.Errorf("the new file is %+v", f)
	}
	if f = files["bin"]; !f.Binary || f.Hunks != nil {
		t.Errorf("the binary file is %+v", f)
	}

	// One file asked for alone.
	got = phonewire.WorktreeDiffReply{}
	if _, err := r.ask(dev, phonewire.WorktreeDiff{Path: main, Base: phonewire.BaseUncommitted, File: "a.go"}, nil, &got); err != nil || len(got.Files) != 1 || len(got.Files[0].Hunks) != 1 {
		t.Errorf("a.go alone: %+v, %v", got, err)
	}
}

func TestARenamedAndADeletedFileKeepTheirLines(t *testing.T) {
	r := newRig(t)
	dev, _ := r.pair("iphone")
	main := r.project("api")
	long := ""
	for i := range 30 {
		long += fmt.Sprintf("line %d\n", i)
	}
	r.write(filepath.Join(main, "old.txt"), long)
	r.write(filepath.Join(main, "gone.txt"), "bye\n")
	r.git(main, "add", ".")
	r.git(main, "commit", "-q", "-m", "files")
	r.write(filepath.Join(main, "new.txt"), strings.Replace(long, "line 20\n", "line twenty\n", 1))
	for _, f := range []string{"old.txt", "gone.txt"} {
		if err := os.Remove(filepath.Join(main, f)); err != nil {
			t.Fatal(err)
		}
	}
	var got phonewire.WorktreeDiffReply
	if _, err := r.ask(dev, phonewire.WorktreeDiff{Path: main, Base: phonewire.BaseUncommitted}, nil, &got); err != nil || len(got.Files) != 2 {
		t.Fatalf("%+v, %v", got, err)
	}
	for _, f := range got.Files {
		switch f.Path {
		case "gone.txt":
			if f.Op != phonewire.OpDelete || len(f.Hunks) != 1 || f.Hunks[0].Lines[0].Old != 1 {
				t.Errorf("the deleted file is %+v", f)
			}
		case "new.txt":
			if f.Op != phonewire.OpRename || f.OldPath != "old.txt" || len(f.Hunks) != 1 || f.Hunks[0].Lines[3].Old != 21 {
				t.Errorf("the renamed file is %+v", f)
			}
		default:
			t.Errorf("there is %s", f.Path)
		}
	}
}

func TestADiffFitsAFrame(t *testing.T) {
	var patch strings.Builder
	rev := devgit.Review{Ref: "main", Commit: strings.Repeat("a", 40)}
	for i := range 40 {
		path := fmt.Sprintf("f%02d.go", i)
		n := 40 * (i + 1)
		fmt.Fprintf(&patch, "diff --git a/%s b/%s\n--- /dev/null\n+++ b/%s\n@@ -0,0 +1,%d @@\n", path, path, path, n)
		for range n {
			patch.WriteString("+if a && b || c { return x + y, nil, \"text\" } // and a comment\n")
		}
		rev.Files = append(rev.Files, devgit.ReviewFile{Path: path, Op: 'A', Additions: n})
	}
	rev.Patch = patch.String()
	r := diffReply(rev, phonewire.BaseMain)
	b, err := json.Marshal(r)
	if err != nil || len(b) > maxDiffReply {
		t.Fatalf("the reply has %d bytes, %v", len(b), err)
	}
	if len(r.Files) != 40 || r.Files[0].Hunks == nil {
		t.Errorf("%d files, the first with %d hunks", len(r.Files), len(r.Files[0].Hunks))
	}
	// One line that is long beyond reason.
	rev = devgit.Review{Files: []devgit.ReviewFile{{Path: "x"}}, Patch: "diff --git a/x b/x\n--- a/x\n+++ b/x\n@@ -1 +1 @@\n-" + strings.Repeat("ä", phonewire.MaxDiffLine) + "\n+b\n"}
	l := diffReply(rev, phonewire.BaseMain).Files[0].Hunks[0].Lines[0]
	if len(l.Text) > phonewire.MaxDiffLine || strings.Trim(l.Text, "ä") != "" {
		t.Errorf("the line has %d bytes", len(l.Text))
	}
}
