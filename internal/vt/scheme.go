//go:build cgo

package vt

// The colour scheme reports of DEC private mode 2031. The library keeps
// the mode, answers DECRQM for it and CSI ? 996 n (dtColorScheme), and
// carries it in a snapshot, but it sends no report of its own. The
// terminal sends them: the current scheme each time the program sets the
// mode (CSI ? 2031 h, also when it was set already, as tmux does), and the
// new one each time SetColors flips the scheme while the mode is on.
//
// The report of a DECSET must come at that point of the program's output,
// among the replies to what the program wrote before and after it: a
// program that sets the mode and asks DA1 in one write, and takes DA1's
// answer as the end of the replies, must have the report first. So Write
// cuts the output after every DECSET and DECRST that names mode 2031
// (modeScan), hands the library the part up to the cut, and acts on the
// mode there, before the library reads anything after it.

// modeSchemeReports is DEC private mode 2031: the program wants a colour
// scheme report whenever the scheme changes.
const modeSchemeReports = 2031

// schemeSet acts on a DECSET (set) or DECRST of mode 2031 the library has
// just read: a set is reported at once, a reset ends the reports.
func (t *term) schemeSet(set bool) {
	on := t.schemeMode()
	t.schemeReports = on
	if set && on {
		t.reportScheme()
	}
}

// watchScheme follows mode 2031 after a piece of output, for a change of
// the mode by anything but a DECSET or DECRST that modeScan saw (a soft or
// a full reset, a sequence cut by a live upgrade): a mode that came on so
// is reported, as a set is.
func (t *term) watchScheme() {
	on := t.schemeMode()
	if on && !t.schemeReports {
		t.reportScheme()
	}
	t.schemeReports = on
}

// reportScheme queues the colour scheme report of the current colours;
// nothing while no colours were set, as CSI ? 996 n gets no answer then.
// The bytes are those of ghostty_color_scheme_report_encode, which are the
// library's own answer to CSI ? 996 n.
func (t *term) reportScheme() {
	if !t.hasColors {
		return
	}
	if t.colors.Dark {
		t.replies = append(t.replies, "\x1b[?997;1n"...)
	} else {
		t.replies = append(t.replies, "\x1b[?997;2n"...)
	}
}

// modeScan finds the ends of the DECSET and DECRST sequences of mode 2031
// in a stream of output, across the pieces it comes in: CSI ? Pm h and
// CSI ? Pm l with 2031 among their parameters. It follows the parser of a
// VT500 as far as these need: ESC starts a sequence anywhere, also inside
// a string, CAN and SUB cancel one, other C0 controls inside it are
// executed without ending it, and a sequence with an intermediate byte
// (DECRQM, CSI ? 2031 $ p) or another final byte sets no mode.
type modeScan struct {
	st    uint8 // one of the scan states below
	param int   // the parameter being read; capped, so it never overflows
	named bool  // 2031 is among the parameters read so far
	inter bool  // an intermediate byte came: no DECSET or DECRST
}

const (
	scanGround  = iota
	scanEsc     // after ESC
	scanCSI     // after ESC [
	scanPrivate // after ESC [ ?, reading parameters
	scanOther   // inside any other CSI, up to its final byte
)

// next returns the length k of the prefix of p that ends with the next
// DECSET or DECRST of mode 2031, set true for a DECSET, and cut true; or
// len(p) and cut false when p ends before one does. The state carries
// over to the next call.
func (s *modeScan) next(p []byte) (k int, set, cut bool) {
	for i, b := range p {
		if b == 0x1b {
			s.st = scanEsc
			continue
		}
		if b == 0x18 || b == 0x1a {
			s.st = scanGround
			continue
		}
		switch s.st {
		case scanEsc:
			s.st = scanGround
			if b == '[' {
				s.st = scanCSI
			}
		case scanCSI:
			switch {
			case b == '?':
				s.st, s.param, s.named, s.inter = scanPrivate, 0, false, false
			case b >= 0x40 && b <= 0x7e:
				s.st = scanGround
			case b >= 0x20:
				s.st = scanOther
			}
		case scanPrivate:
			switch {
			case b >= '0' && b <= '9':
				s.param = min(s.param*10+int(b-'0'), 1<<20)
			case b == ';' || b == ':':
				s.named = s.named || s.param == modeSchemeReports
				s.param = 0
			case b >= 0x20 && b <= 0x2f:
				s.inter = true
			case b >= 0x40 && b <= 0x7e:
				s.st = scanGround
				named := s.named || s.param == modeSchemeReports
				if named && !s.inter && (b == 'h' || b == 'l') {
					return i + 1, b == 'h', true
				}
			case b >= 0x20:
				s.inter = true // a parameter byte out of place: no mode
			}
		case scanOther:
			if b >= 0x40 && b <= 0x7e {
				s.st = scanGround
			}
		}
	}
	return len(p), false, false
}
