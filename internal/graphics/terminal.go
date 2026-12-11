package graphics

import "strings"

// DrawsPlaceholders reports whether the terminal that answered XTVERSION
// with version draws kitty's Unicode placeholders: kitty from 0.28.0,
// which answers "kitty(0.35.2)", and Ghostty from 1.0, which answers
// "ghostty 1.1.3" (a build of its tip adds "-main+<commit>"). Any other
// answer, none, and an embedding of Ghostty's engine ("libghostty", which
// a multiplexer that keeps no images may answer with) do not count.
func DrawsPlaceholders(version string) bool {
	if v, ok := strings.CutPrefix(version, keyKittyVersion); ok && strings.HasSuffix(v, ")") {
		return versionAtLeast(strings.TrimSuffix(v, ")"), 0, 28)
	}
	if v, ok := strings.CutPrefix(version, keyGhosttyVersion); ok {
		return versionAtLeast(v, 1, 0)
	}
	return false
}

// DrawsPlaceholdersIn is DrawsPlaceholders for a program that may run
// inside a devtools pane: with paneGraphics, which the caller sets only
// when the pane's server announced proto.CapGraphics in its welcome, the
// pane's own answer "devtools <version> <host>" (vt.SetIdentity: three
// words, the version and the host made of [A-Za-z0-9._+-]) also counts,
// since that server keeps the pane's images and passes them on to a
// window that draws placeholders. The server answers the kitty graphics
// query only while such a window shows the pane, so a pane shown in a
// plain terminal is still decided by the query. Without paneGraphics the
// devtools answer counts no more than any other, and "libghostty", the
// engine's default, never does: a server older than the capability keeps
// no images, whatever its engine answers.
func DrawsPlaceholdersIn(version string, paneGraphics bool) bool {
	if DrawsPlaceholders(version) {
		return true
	}
	if !paneGraphics {
		return false
	}
	rest, ok := strings.CutPrefix(version, keyDevtoolsVersion)
	if !ok {
		return false
	}
	v, host, ok := strings.Cut(rest, " ")
	return ok && v != "" && host != "" && !strings.Contains(host, " ")
}

// The starts of the XTVERSION answers of kitty, Ghostty and a devtools
// pane; names, never shown.
const (
	keyKittyVersion    = "kitty("
	keyGhosttyVersion  = "ghostty "
	keyDevtoolsVersion = "devtools "
)

// versionAtLeast reports whether v, a version that starts with
// major.minor in decimal digits (at most nine digits each), is at least
// major.minor; false when it does not start so.
func versionAtLeast(v string, major, minor int) bool {
	num := func() (int, bool) {
		n, i := 0, 0
		for ; i < len(v) && i < 9 && v[i] >= '0' && v[i] <= '9'; i++ {
			n = n*10 + int(v[i]-'0')
		}
		v = v[i:]
		return n, i > 0
	}
	ma, ok := num()
	if !ok || !strings.HasPrefix(v, ".") {
		return false
	}
	v = v[1:]
	mi, ok := num()
	if !ok {
		return false
	}
	return ma > major || ma == major && mi >= minor
}
