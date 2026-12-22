package tui

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"

	tea "charm.land/bubbletea/v2"

	"devtools/internal/ai/conv"
	"devtools/internal/ai/harness"
	"devtools/internal/ui"
	"devtools/internal/widget"
)

// The model picker of /model (section 8, Pickers): a modal overlay in the
// middle of the screen, like the harness picker (harnesspicker.go), over
// the models of the harness that runs as its probe listed them
// (Options.Harnesses, listed once for both pickers), each with the
// efforts it takes (harness.Model.Efforts). Up and down (tab and
// shift+tab too) choose a model, left and right the effort of the model
// highlighted, enter sets both through Conversation.SetModel, and esc or a
// click outside closes it. A click on a model sets it with the effort its
// row shows, a click on an effort sets the model with that effort.
//
// The model and the effort the session reports are marked: the model's
// row with the mark of the harness that runs and "in use", its effort in
// the accent colour, and the marks follow the session's reports while the
// picker is open. Every row starts on the effort in use when the model
// takes it, else on none, which SetModel takes as "keep the effort as it
// is". A model that lists its efforts but not the one in use is not set
// with none: Codex would keep the effort, and its next turn would ask the
// model for one it does not take, so enter or a click on such a model with
// no effort chosen says so and leaves the picker open. A model the session
// runs that the probe did not list (an alias, say) is shown first, so the
// one in use is always there to see.
//
// The models and the efforts are the harness's text: each is cleaned and
// cut (foreignText), at most maxModels models and maxEfforts efforts of
// each are taken.
//
// "/model <model> [effort]" typed sets them without the picker. A model
// the probe did not list for the harness that runs is refused with a
// notice, and so is an effort the model does not take, or no effort for a
// model that does not take the one in use; when nothing was listed (no
// Options.Harnesses, or a listing that failed) the harness itself
// decides, and its refusal comes back as the call's error. A /model typed
// before the models are listed takes its place among the calls into the
// conversation at once (modelWait), so a message sent after it never
// reaches the harness before it, and is checked when the listing answers.

// The bounds of what the picker takes of a probe.
const (
	maxModels      = 200
	maxEfforts     = 16
	maxModelName   = 128 // bytes of a model's id
	maxEffortName  = 32  // bytes of an effort
	modelNameCells = 32  // the widest the column of the models gets
)

// modelRow is one model of the picker: its id, the efforts it takes, the
// index of the effort chosen among them, -1 keeps the effort, and whether
// the user chose it rather than the row starting on it.
type modelRow struct {
	model   string
	efforts []string
	effort  int
	moved   bool
}

// modelPicker is the state of the open model picker: the harness that
// runs, the model and the effort its session reports, the rows, the one
// highlighted and the first one shown, and whether the models are still
// being listed.
type modelPicker struct {
	harness       harness.Name
	model, effort string
	rows          []modelRow
	sel, top      int
	listing       bool
}

// newModelPicker returns the picker of the conversation of st with the
// models of infos, the highlight on the model in use.
func newModelPicker(st *conv.State, infos map[harness.Name]harness.Info, listing bool) *modelPicker {
	p := &modelPicker{}
	p.fill(st, infos, listing)
	return p
}

// fill builds the rows anew, keeping the highlight and the effort chosen
// (by its name: a listing may bring a model more efforts than the row of
// the model in use had before it) on the models that are still there of
// the same harness; a picker that held no row yet highlights the model in
// use.
//
// Only an effort the user chose is kept: a row the user left alone starts
// on the effort in use now, so that a session that reports another
// effort moves it with it.
func (p *modelPicker) fill(st *conv.State, infos map[harness.Name]harness.Info, listing bool) {
	was := map[string]string{}
	selModel := ""
	for i, r := range p.rows {
		if r.moved {
			_, was[r.model], _ = p.choose(i)
		}
		if i == p.sel {
			selModel = r.model
		}
	}
	h, model, effort := sessionLook(st)
	if h != p.harness {
		was, selModel = map[string]string{}, ""
	}
	p.harness, p.model, p.effort, p.listing = h, model, effort, listing
	p.rows = p.rows[:0]
	seen := map[string]bool{}
	for _, md := range infos[h].Models {
		if len(p.rows) == maxModels {
			break
		}
		id := foreignText(md.ID, maxModelName)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		var efforts []string
		for _, e := range md.Efforts {
			if e = foreignText(e, maxEffortName); e != "" && !slices.Contains(efforts, e) && len(efforts) < maxEfforts {
				efforts = append(efforts, e)
			}
		}
		p.rows = append(p.rows, modelRow{model: id, efforts: efforts, effort: slices.Index(efforts, effort)})
	}
	if model != "" && !seen[model] {
		var efforts []string
		if effort != "" {
			efforts = []string{effort}
		}
		p.rows = slices.Insert(p.rows, 0, modelRow{model: model, efforts: efforts, effort: slices.Index(efforts, effort)})
	}
	for i := range p.rows {
		if e, ok := was[p.rows[i].model]; ok {
			p.rows[i].effort, p.rows[i].moved = slices.Index(p.rows[i].efforts, e), true
		}
	}
	if selModel == "" {
		selModel = model
	}
	p.sel = max(slices.IndexFunc(p.rows, func(r modelRow) bool { return r.model == selModel }), 0)
}

// move moves the highlight by d rows, round the ends.
func (p *modelPicker) move(d int) {
	if n := len(p.rows); n > 0 {
		p.sel = ((p.sel+d)%n + n) % n
	}
}

// moveEffort moves the effort of the highlighted model by d, stopping at
// either end; from none, right takes the first and left the last.
func (p *modelPicker) moveEffort(d int) {
	if p.sel < 0 || p.sel >= len(p.rows) {
		return
	}
	r := &p.rows[p.sel]
	n := len(r.efforts)
	r.moved = r.moved || n > 0
	switch {
	case n == 0:
	case r.effort < 0 && d > 0:
		r.effort = 0
	case r.effort < 0:
		r.effort = n - 1
	default:
		r.effort = min(max(r.effort+d, 0), n-1)
	}
}

// choose returns the model of row i and the effort its row shows, "" for
// none.
func (p *modelPicker) choose(i int) (model, effort string, ok bool) {
	if i < 0 || i >= len(p.rows) {
		return "", "", false
	}
	r := p.rows[i]
	if r.effort >= 0 && r.effort < len(r.efforts) {
		effort = r.efforts[r.effort]
	}
	return r.model, effort, true
}

// element builds the picker at most w wide and h high.
func (p *modelPicker) element(w, h int, st *styles) *widget.Element {
	col := widget.Col()
	col.Key = keyModels
	col.Border = widget.BorderRounded
	col.BorderStyle = st.comment
	col.Title = ui.AI("model-title", string(p.harness))
	col.TitleStyle = st.strong
	col.Pad = widget.PadXY(1, 0)
	col.W = widget.Fixed(min(w, max(w*2/3, 72), 96))

	fixed := 2 // the border
	if p.listing || len(p.rows) == 0 {
		fixed++
	}
	var first, n, hidden int
	first, n, hidden, p.top = rowWindow(len(p.rows), p.sel, p.top, h-fixed)
	nameW := 0
	for _, r := range p.rows[first : first+n] {
		nameW = max(nameW, ui.Width(r.model))
	}
	nameW = min(nameW, modelNameCells)
	for i := first; i < first+n; i++ {
		col.Children = append(col.Children, line(p.rowElement(i, nameW, st)))
	}
	if hidden > 0 {
		col.Children = append(col.Children, line(moreLines(hidden, st)))
	}
	switch {
	case p.listing:
		col.Children = append(col.Children, line(widget.Label(ui.AI("picker-listing"), st.muted)))
	case len(p.rows) == 0:
		col.Children = append(col.Children, line(widget.Label(ui.AI("model-none"), st.muted)))
	}
	return col
}

// rowElement is row i: the highlight bar, the mark of the model in use,
// the model in a column nameW wide, then its efforts, the one chosen
// drawn as a button (reversed on the highlighted row, strong elsewhere)
// and the one in use in the accent colour, and "in use" after the model
// that runs.
func (p *modelPicker) rowElement(i, nameW int, st *styles) *widget.Element {
	r := p.rows[i]
	on := i == p.sel
	current := r.model == p.model
	bar, label := " ", st.ink
	if on {
		bar, label = st.theme.Glyph(ui.GlyphSelected), st.strong
	}
	lead := widget.Label(bar, st.accent)
	lead.W = widget.Fixed(2)
	mark := " "
	if current {
		mark = st.theme.Glyph(ui.GlyphWorking)
	}
	name := widget.Label(r.model, label)
	name.W = widget.Fixed(nameW + 1)
	kids := []*widget.Element{lead, gutter(mark, st.accent), name}
	for j, e := range r.efforts {
		style := st.muted
		switch {
		case j == r.effort && on:
			style = buttonStyle(true, st)
		case j == r.effort:
			style = st.strong
		case current && e == p.effort:
			style = st.accent
		}
		chip := widget.Label(" "+e+" ", style)
		chip.Key = keyModelRow + strconv.Itoa(i) + keyModelEffort + strconv.Itoa(j)
		kids = append(kids, chip)
	}
	if current {
		kids = append(kids, &widget.Element{Spans: []widget.Span{{Text: ui.AI("model-current"), Style: st.muted}}, Truncate: true, Pad: widget.Insets{Left: 1}})
	}
	kids = append(kids, &widget.Element{W: widget.Fill(1)})
	row := widget.RowOf(kids...)
	row.Key = keyModelRow + strconv.Itoa(i)
	return row
}

// modelRowOf returns the row a key of the hit map names, and the effort
// when the key is one of the row's efforts, -1 otherwise.
func modelRowOf(key string) (row, effort int, ok bool) {
	rest, ok := strings.CutPrefix(key, keyModelRow)
	if !ok {
		return 0, 0, false
	}
	effort = -1
	if r, e, cut := strings.Cut(rest, keyModelEffort); cut {
		n, err := strconv.Atoi(e)
		if err != nil {
			return 0, 0, false
		}
		rest, effort = r, n
	}
	row, err := strconv.Atoi(rest)
	return row, effort, err == nil
}

// modelWant is a model and an effort a /model asks for, and the number of
// the guess that shows them (guessModel) once they are to be set.
type modelWant struct {
	model, effort string
	guess         uint64
}

// modelWait is a /model typed while the models were not listed yet. Its
// call into the conversation is made when it is typed, in the order of
// the calls (Model.call), and waits there for decided: Model.listed
// checks the /model once the listing has answered and sends what to set,
// or closes decided when it refused it, and the view's end closes it too.
// decided holds one value, so neither ever blocks.
type modelWait struct {
	want    modelWant
	decided chan modelWant
}

// effortKept reports whether a model that takes efforts may be set with
// none, which keeps the effort in use: when it takes no effort the
// listing names, there is none in use, or it takes the one in use.
func effortKept(efforts []string, inUse string) bool {
	return len(efforts) == 0 || inUse == "" || slices.Contains(efforts, inUse)
}

// openModels opens the model picker and lists the models when they are
// not listed yet.
func (m *Model) openModels() tea.Cmd {
	cmd := m.listInfos()
	m.models = newModelPicker(&m.st, m.infos, m.infosState == infosListing)
	m.dirty = true
	return cmd
}

// slashModel runs /model with its arguments: none opens the picker; a
// model, and optionally an effort, are checked against the listing of the
// harness that runs and set. While the listing runs the command waits for
// it (modelWant).
func (m *Model) slashModel(args []string) tea.Cmd {
	switch {
	case m.switching:
		m.toast(ui.AI("switching-already"), toastNotice)
		return nil
	case len(args) == 0:
		return m.openModels()
	case len(args) > 2:
		m.toast(ui.AI("model-usage"), toastNotice)
		return nil
	}
	want := modelWant{model: args[0]}
	if len(args) == 2 {
		want.effort = args[1]
	}
	if m.o.Harnesses != nil && m.infosState != infosListed {
		return tea.Batch(m.listInfos(), m.waitModel(want))
	}
	if !m.checkModel(want) {
		return nil
	}
	return m.setModel(want.model, want.effort)
}

// waitModel is the call of a /model typed while the models are being
// listed: it takes its place among the calls now and sets the model once
// Model.listed has checked it, or does nothing when it was refused. The
// calls made after it wait for it, at most until the listing answers,
// which harnessesWait bounds.
func (m *Model) waitModel(want modelWant) tea.Cmd {
	w := modelWait{want: want, decided: make(chan modelWant, 1)}
	m.modelWaits = append(m.modelWaits, w)
	c := m.conv
	return m.call(opModel, func(ctx context.Context) doneMsg {
		select {
		case got, ok := <-w.decided:
			if !ok {
				return doneMsg{op: opModel}
			}
			return doneMsg{op: opModel, guess: got.guess, err: c.SetModel(ctx, got.model, got.effort)}
		case <-ctx.Done():
			return doneMsg{op: opModel, err: ctx.Err()}
		}
	})
}

// decideModels checks the /model commands that waited for the listing and
// lets their calls go on: with what to set, or with nothing.
func (m *Model) decideModels() {
	for _, w := range m.modelWaits {
		if m.checkModel(w.want) {
			w.want.guess = m.guessModel(w.want.model, w.want.effort)
			w.decided <- w.want
		}
		close(w.decided)
	}
	m.modelWaits = nil
}

// dropModels lets the calls of the /model commands that wait for the
// listing go on with nothing: the conversation has ended.
func (m *Model) dropModels() {
	for _, w := range m.modelWaits {
		close(w.decided)
	}
	m.modelWaits = nil
}

// checkModel reports whether want may be set, checked against the models
// listed for the harness that runs: a model not among them is refused,
// and so is an effort its model does not take, or no effort when the
// model does not take the effort in use (effortKept); each refusal is a
// notice. With no models listed it may be set unchecked, and the harness
// decides.
func (m *Model) checkModel(want modelWant) bool {
	h, _, inUse := sessionLook(&m.st)
	models := m.infos[h].Models
	if len(models) == 0 {
		return true
	}
	i := slices.IndexFunc(models, func(md harness.Model) bool { return md.ID == want.model })
	if i < 0 {
		m.toast(ui.AI("no-model", string(h), want.model), toastNotice)
		return false
	}
	e := models[i].Efforts
	switch {
	case want.effort != "" && len(e) > 0 && !slices.Contains(e, want.effort):
		m.toast(ui.AI("no-effort", want.model, want.effort, strings.Join(e, ", ")), toastNotice)
		return false
	case want.effort == "" && !effortKept(e, inUse):
		m.toast(ui.AI("effort-needed", want.model, inUse, strings.Join(e, ", ")), toastNotice)
		return false
	}
	return true
}

// setModel sets the model and the effort through the conversation, in
// the order of the calls; the status bar shows them at once (guess), and
// only a failure is a notice.
func (m *Model) setModel(model, effort string) tea.Cmd {
	c, n := m.conv, m.guessModel(model, effort)
	return m.call(opModel, func(ctx context.Context) doneMsg {
		return doneMsg{op: opModel, guess: n, err: c.SetModel(ctx, model, effort)}
	})
}

// modelsKey handles a key while the model picker is open.
func (m *Model) modelsKey(act action) tea.Cmd {
	p := m.models
	switch act {
	case actInterrupt, actQuit:
		m.models = nil
	case actUp, actBackTab:
		p.move(-1)
	case actDown, actTab:
		p.move(1)
	case actLeft:
		p.moveEffort(-1)
	case actRight:
		p.moveEffort(1)
	case actSend:
		return m.chooseModel(p.sel, -1)
	default:
		return nil
	}
	m.dirty = true
	return nil
}

// chooseModel sets the model of row i with the effort its row shows, or
// with its effort e when e is not -1, and closes the picker.
func (m *Model) chooseModel(i, e int) tea.Cmd {
	p := m.models
	if e >= 0 && i >= 0 && i < len(p.rows) && e < len(p.rows[i].efforts) {
		p.rows[i].effort = e
	}
	model, effort, ok := p.choose(i)
	if !ok {
		return nil
	}
	if effort == "" && !effortKept(p.rows[i].efforts, p.effort) {
		// The row's model does not take the effort in use: the picker
		// stays open for the user to choose one.
		p.sel, m.dirty = i, true
		m.toast(ui.AI("effort-needed", model, p.effort, strings.Join(p.rows[i].efforts, ", ")), toastNotice)
		return nil
	}
	m.models, m.dirty = nil, true
	return m.setModel(model, effort)
}

// modelsClick handles a click while the model picker is open: outside it
// closes it, on a model or one of its efforts it sets them.
func (m *Model) modelsClick(res widget.Result) tea.Cmd {
	if res.Outside {
		m.models, m.dirty = nil, true
		return nil
	}
	if i, e, ok := modelRowOf(res.Target); ok {
		return m.chooseModel(i, e)
	}
	return nil
}

// notOffered is the notice of a call of the command cmd that failed: that
// the harness that runs does not offer it, else other, the notice of the
// failure.
func (m *Model) notOffered(err error, cmd, other string) string {
	if errors.Is(err, errors.ErrUnsupported) {
		h, _, _ := sessionLook(&m.st)
		return ui.AI("not-offered", string(h), cmd)
	}
	return other
}
