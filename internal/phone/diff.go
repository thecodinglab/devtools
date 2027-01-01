package phone

import (
	"context"
	"encoding/json"
	"io"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"devtools/internal/devgit"
	"devtools/internal/phone/phonewire"
	"devtools/internal/proto"
	"devtools/internal/syntax"
	"devtools/internal/ui"
)

// worktreeDiff answers with the changes of a worktree, file by file, each
// line numbered, highlighted and with the words that changed marked, so
// that the app draws and works nothing out.
func (o *Options) worktreeDiff(ctx context.Context, c Caller, m proto.Msg) (any, func(io.Writer) error, error) {
	var q phonewire.WorktreeDiff
	if err := decode(m, &q); err != nil {
		return nil, nil, err
	}
	kinds := map[string]devgit.BaseKind{
		"": devgit.BaseMain, phonewire.BaseMain: devgit.BaseMain,
		phonewire.BaseUpstream: devgit.BaseUpstream, phonewire.BaseUncommitted: devgit.BaseUncommitted,
	}
	kind, ok := kinds[q.Base]
	if !ok {
		return nil, nil, invalid("base is main, upstream or uncommitted")
	}
	if q.File != "" && (!filepath.IsLocal(q.File) || strings.ContainsRune(q.File, 0) || len(q.File) > proto.MaxAIPath) {
		return nil, nil, invalid("the file is no path in the worktree")
	}
	at, err := o.worktree(q.Path, false)
	if err != nil {
		return nil, nil, err
	}
	rev, err := o.Review(ctx, at.Path, kind, q.File, phonewire.MaxDiffPatch)
	if err != nil {
		return nil, nil, err
	}
	base := q.Base
	if base == "" {
		base = phonewire.BaseMain
	}
	return diffReply(rev, base), nil, nil
}

// diffReply is the review as the app gets it.
func diffReply(rev devgit.Review, base string) phonewire.WorktreeDiffReply {
	r := phonewire.WorktreeDiffReply{
		Base: phonewire.DiffBase{Kind: base, Ref: rev.Ref, Commit: rev.Commit}, Files: []phonewire.DiffFile{},
		Omitted: rev.Omitted, Additions: rev.Additions, Deletions: rev.Deletions,
	}
	hunks := parsePatch(rev.Patch)
	for i, f := range rev.Files {
		if i == phonewire.MaxDiffFiles {
			r.Omitted += len(rev.Files) - i
			break
		}
		d := phonewire.DiffFile{
			Path: valid(f.Path), OldPath: valid(f.OldPath), Op: phonewire.OpModify,
			Additions: f.Additions, Deletions: f.Deletions, Binary: f.Binary, Truncated: f.Truncated,
		}
		switch f.Op {
		case 'A':
			d.Op = phonewire.OpAdd
		case 'D':
			d.Op = phonewire.OpDelete
		case 'R':
			d.Op = phonewire.OpRename
		}
		if !f.Binary {
			d.Hunks = hunks[f.Path]
			markWords(d.Hunks)
			highlight(f.Path, d.Hunks)
		}
		r.Files = append(r.Files, d)
	}
	fitDiff(&r)
	return r
}

// maxDiffReply bounds the reply of a diff: a frame less its envelope. A
// patch of MaxDiffPatch with a span for every word could pass it.
const maxDiffReply = proto.MaxMessage - 64<<10

// fitDiff makes r fit a frame: without the highlighting first, then with
// hunks left out, the longest first, which marks their file Truncated,
// then with files left out from the end.
func fitDiff(r *phonewire.WorktreeDiffReply) {
	size := func(v any) int { b, _ := json.Marshal(v); return len(b) }
	if size(r) <= maxDiffReply {
		return
	}
	for i := range r.Files {
		for _, h := range r.Files[i].Hunks {
			for k := range h.Lines {
				h.Lines[k].Spans, h.Lines[k].Emph = nil, nil
			}
		}
	}
	sizes := make([]int, len(r.Files))
	total := 1 << 10
	for i, f := range r.Files {
		sizes[i] = size(f) + 1
		total += sizes[i]
	}
	for total > maxDiffReply {
		big := -1
		for i, f := range r.Files {
			if f.Hunks != nil && (big < 0 || sizes[i] > sizes[big]) {
				big = i
			}
		}
		if big < 0 {
			break
		}
		r.Files[big].Hunks, r.Files[big].Truncated = nil, true
		n := size(r.Files[big]) + 1
		total, sizes[big] = total-sizes[big]+n, n
	}
	for total > maxDiffReply && len(r.Files) > 0 {
		last := len(r.Files) - 1
		total -= sizes[last]
		r.Files, r.Omitted = r.Files[:last], r.Omitted+1
	}
}

func valid(s string) string { return strings.ToValidUTF8(s, "\uFFFD") }

// parsePatch reads the hunks of git's patch by the path of their file: the
// new path, or the old one of a file that was deleted. The counts of a
// hunk's header say how many lines are its own, so a removed line "-- x"
// is not taken for a header.
func parsePatch(patch string) map[string][]phonewire.DiffHunk {
	files := map[string][]phonewire.DiffHunk{}
	path, old := "", ""
	var h *phonewire.DiffHunk
	oldNo, newNo, oldLeft, newLeft := 0, 0, 0, 0
	flush := func() {
		if h != nil && path != "" {
			files[path] = append(files[path], *h)
		}
		h = nil
	}
	for l := range strings.Lines(patch) {
		l = strings.TrimSuffix(l, "\n")
		if h != nil && (oldLeft > 0 || newLeft > 0) {
			op := byte(' ')
			text := ""
			if l != "" {
				op, text = l[0], l[1:]
			}
			d := phonewire.DiffLine{Op: string(op), Text: diffText(text)}
			switch op {
			case ' ':
				d.Old, d.New = oldNo, newNo
				oldNo, newNo, oldLeft, newLeft = oldNo+1, newNo+1, oldLeft-1, newLeft-1
			case '-':
				d.Old = oldNo
				oldNo, oldLeft = oldNo+1, oldLeft-1
			case '+':
				d.New = newNo
				newNo, newLeft = newNo+1, newLeft-1
			default: // "\ No newline at end of file"
				continue
			}
			h.Lines = append(h.Lines, d)
			continue
		}
		switch {
		case strings.HasPrefix(l, "diff --git "):
			flush()
			path, old = "", ""
		case strings.HasPrefix(l, "--- "):
			old = headerPath(l[4:], "a/")
		case strings.HasPrefix(l, "+++ "):
			if path = headerPath(l[4:], "b/"); path == "" {
				path = old
			}
		case strings.HasPrefix(l, "@@ "):
			flush()
			var ok bool
			if h, ok = hunkHeader(l); ok {
				oldNo, newNo, oldLeft, newLeft = h.OldStart, h.NewStart, h.OldLines, h.NewLines
			}
		}
	}
	flush()
	return files
}

// diffText is a line as it is sent: valid UTF-8, without the carriage
// return of a file from Windows, cut at MaxDiffLine.
func diffText(s string) string {
	s = strings.TrimSuffix(valid(s), "\r")
	if len(s) <= phonewire.MaxDiffLine {
		return s
	}
	n := phonewire.MaxDiffLine
	for n > 0 && s[n]&0xc0 == 0x80 {
		n--
	}
	return s[:n]
}

// headerPath is the path of a "---" or "+++" line, "" for /dev/null. git
// quotes a path with a quote, a control character or, unless told
// otherwise, a byte beyond ASCII, as C does and Go reads; and it ends one
// with a space in it with a tab, quoted or not.
func headerPath(p, prefix string) string {
	p = strings.TrimSuffix(p, "\t")
	if strings.HasPrefix(p, `"`) {
		if q, err := strconv.Unquote(p); err == nil {
			p = q
		}
	}
	if p == "/dev/null" {
		return ""
	}
	return strings.TrimPrefix(p, prefix)
}

// hunkHeader reads "@@ -a,b +c,d @@ section".
func hunkHeader(l string) (*phonewire.DiffHunk, bool) {
	rest, ok := strings.CutPrefix(l, "@@ -")
	ranges, section, ok2 := strings.Cut(rest, " @@")
	a, b, ok3 := strings.Cut(ranges, " +")
	if !ok || !ok2 || !ok3 {
		return nil, false
	}
	read := func(s string) (start, n int, ok bool) {
		x, y, counted := strings.Cut(s, ",")
		start, err := strconv.Atoi(x)
		n = 1
		if err == nil && counted {
			n, err = strconv.Atoi(y)
		}
		return start, n, err == nil && start >= 0 && n >= 0
	}
	var h phonewire.DiffHunk
	var okA, okB bool
	h.OldStart, h.OldLines, okA = read(a)
	h.NewStart, h.NewLines, okB = read(b)
	h.Section = diffText(strings.TrimSpace(section))
	h.Lines = []phonewire.DiffLine{}
	return &h, okA && okB
}

// highlight gives the lines of a file the spans of its language: the
// context and the removed lines in order are the old text, the context and
// the added ones the new one, a blank line between two hunks. A side past
// the bounds of syntax.Highlight, or of a language without a grammar,
// stays plain.
func highlight(path string, hunks []phonewire.DiffHunk) {
	lang, ok := syntax.LangOfPath(path)
	if !ok {
		return
	}
	// side reads the text without the lines of skip, and gives the spans
	// to the lines of own.
	side := func(skip string, own ...string) {
		var src strings.Builder
		var lines []*phonewire.DiffLine
		var starts []int
		for h := range hunks {
			for i := range hunks[h].Lines {
				l := &hunks[h].Lines[i]
				if l.Op == skip {
					continue
				}
				lines, starts = append(lines, l), append(starts, src.Len())
				src.WriteString(l.Text + "\n")
			}
			src.WriteByte('\n')
		}
		i := 0
		for _, s := range syntax.Highlight(lang, []byte(src.String())) {
			class := styleClass(s.Style)
			for ; i < len(lines) && starts[i]+len(lines[i].Text) <= s.Start; i++ {
			}
			// A span may run over several lines: a comment, a string.
			for k := i; k < len(lines) && starts[k] < s.End; k++ {
				from, to := max(s.Start-starts[k], 0), min(s.End-starts[k], len(lines[k].Text))
				if from < to && class != "" && slices.Contains(own, lines[k].Op) {
					lines[k].Spans = append(lines[k].Spans, phonewire.DiffSpan{Start: from, End: to, Class: class})
				}
			}
		}
	}
	side(phonewire.LineAdd, phonewire.LineDelete)
	side(phonewire.LineDelete, phonewire.LineAdd, phonewire.LineContext)
}

// styleClass is a style in the words of phonewire.DiffSpan.Class, "" for
// the one that is drawn without a span.
func styleClass(s syntax.Style) string {
	roles := map[ui.Role]string{
		ui.RoleStrong: phonewire.ClassStrong, ui.RoleMuted: phonewire.ClassMuted, ui.RoleComment: phonewire.ClassComment,
		ui.RoleAccent: phonewire.ClassAccent, ui.RoleWarning: phonewire.ClassWarning, ui.RoleError: phonewire.ClassError,
	}
	role, ok := roles[s.Role]
	if !ok {
		role = phonewire.ClassInk
	}
	words := []string{role}
	if s.Bold {
		words = append(words, phonewire.ClassBold)
	}
	if s.Italic {
		words = append(words, phonewire.ClassItalic)
	}
	if s.Underline {
		words = append(words, phonewire.ClassUnderline)
	}
	if len(words) == 1 && role == phonewire.ClassInk {
		return ""
	}
	return strings.Join(words, " ")
}

// markWords pairs each run of removed lines with the added lines right
// after it, line by line, and marks what the other line does not have.
func markWords(hunks []phonewire.DiffHunk) {
	for _, h := range hunks {
		for i := 0; i < len(h.Lines); {
			if h.Lines[i].Op != phonewire.LineDelete {
				i++
				continue
			}
			from := i
			for i < len(h.Lines) && h.Lines[i].Op == phonewire.LineDelete {
				i++
			}
			mid := i
			for i < len(h.Lines) && h.Lines[i].Op == phonewire.LineAdd {
				i++
			}
			for k := 0; k < min(mid-from, i-mid); k++ {
				a, b := &h.Lines[from+k], &h.Lines[mid+k]
				a.Emph, b.Emph = wordDiff(a.Text, b.Text)
			}
		}
	}
}

// maxWords bounds the words of a pair of lines that are compared; a longer
// pair is marked as nothing in particular.
const maxWords = 400

// wordDiff returns the ranges of a and of b outside the longest common
// subsequence of their words, those with only blanks between them joined.
// Two lines that have no word in common are changed as a whole, which the
// line's own colour says already: nothing is marked.
func wordDiff(a, b string) (ea, eb []phonewire.DiffSpan) {
	wa, wb := words(a), words(b)
	if len(wa)+len(wb) > maxWords {
		return nil, nil
	}
	n, m := len(wa), len(wb)
	common := make([][]int, n+1)
	for i := range common {
		common[i] = make([]int, m+1)
	}
	for i := n - 1; i >= 0; i-- {
		for j := m - 1; j >= 0; j-- {
			if wa[i] == wb[j] {
				common[i][j] = common[i+1][j+1] + 1
			} else {
				common[i][j] = max(common[i+1][j], common[i][j+1])
			}
		}
	}
	keptA, keptB := make([]bool, n), make([]bool, m)
	same := false
	for i, j := 0, 0; i < n && j < m; {
		switch {
		case wa[i] == wb[j]:
			keptA[i], keptB[j] = true, true
			same = same || strings.TrimSpace(wa[i]) != ""
			i, j = i+1, j+1
		case common[i+1][j] >= common[i][j+1]:
			i++
		default:
			j++
		}
	}
	if !same {
		return nil, nil
	}
	return changed(wa, keptA), changed(wb, keptB)
}

// words splits s into runs of letters, digits and underscores, runs of
// blanks, and single other characters.
func words(s string) []string {
	class := func(r rune) int {
		switch {
		case r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r):
			return 1
		case unicode.IsSpace(r):
			return 2
		}
		return 0
	}
	var out []string
	start, prev := 0, -1
	for i, r := range s {
		c := class(r)
		if i > 0 && (c == 0 || c != prev) {
			out, start = append(out, s[start:i]), i
		}
		prev = c
	}
	if start < len(s) {
		out = append(out, s[start:])
	}
	return out
}

func changed(ws []string, kept []bool) []phonewire.DiffSpan {
	var out []phonewire.DiffSpan
	at, blank := 0, true // blank: only blanks since the last range
	for i, w := range ws {
		end := at + len(w)
		switch {
		case kept[i]:
			blank = blank && strings.TrimSpace(w) == ""
		case len(out) > 0 && blank:
			out[len(out)-1].End = end
		default:
			out, blank = append(out, phonewire.DiffSpan{Start: at, End: end}), true
		}
		at = end
	}
	return out
}
