package fleet_test

import (
	"slices"
	"testing"
	"time"

	"devtools/internal/fleet"
	"devtools/internal/fleet/fleettest"
	"devtools/internal/hub"
	"devtools/internal/proto"
)

// SW17, SEC11
func TestARoutedSwitchStaysOnTheMachineItCameFrom(t *testing.T) {
	r := startShowing(t, "M connect")
	online(t, r, "M", fleettest.Snapshot(ss(2), ss(3)))
	show(t, r, "M", 2)
	// a command in a pane of M asks for s3; the local machine has an s3
	// too, and the message cannot say which machine it means
	r.M("M").Push(proto.Encode(proto.UISwitch{Session: "s3"}))
	id, vs := nextViewSet(t, r, "M", 1)
	if vs.Session != "s3" {
		t.Fatalf("view.set %+v", vs)
	}
	if viewSets(r, "") != 1 {
		t.Fatal("the routed switch reached the local server")
	}
	r.M("M").Push(viewOK(id, 3))
	r.M("M").Push(frame("p3", 1, true, "x"))
	if u := r.NextWhere(fleet.Shown, func(u fleet.Update) bool { return u.Target.Session == "s3" }); u.Target.Machine != "M" {
		t.Fatalf("shown %+v", u.Target)
	}
}

func TestARoutedSwitchByDirectoryOpensThere(t *testing.T) {
	r := startShowing(t, "M connect")
	online(t, r, "M", fleettest.Snapshot(ss(2)))
	show(t, r, "M", 2)
	r.M("M").Push(proto.Encode(proto.UISwitch{Dir: dir(4), Name: "p4-main"}))
	_, vs := nextViewSet(t, r, "M", 1)
	if vs.Dir != dir(4) || vs.Name != "p4-main" {
		t.Fatalf("view.set %+v", vs)
	}
}

// SEC11
func TestRoutedRequestsOfABackgroundMachineAreDropped(t *testing.T) {
	r := startShowing(t, "M connect")
	online(t, r, "M", fleettest.Snapshot(ss(2)))
	r.M("M").Push(proto.Encode(proto.UISwitch{Session: "s2"}))
	r.M("M").Push(proto.Encode(proto.UIHub{Mode: proto.HubAgents}))
	// a routed copy never has an id: one with an id is not honoured either
	r.M("").Push(proto.Request(5, proto.UIHub{Mode: proto.HubAll}))
	r.None(fleet.OpenHub)
	if viewSets(r, "M") != 0 || viewSets(r, "") != 1 {
		t.Fatal("a routed request of a machine that is not shown was honoured")
	}
	mode(t, r, "showing", "", 1)
}

func TestARoutedHubOpensTheHubWithTheMachineOfTheLink(t *testing.T) {
	r := startShowing(t, "M connect")
	online(t, r, "M", fleettest.Snapshot(ss(2)))
	show(t, r, "M", 2)
	r.M("M").Push(proto.Encode(proto.UIHub{Mode: proto.HubAgents, Query: "fix\x1b]52;c;x\x07", Here: dir(2), Pane: "p2"}))
	u := r.Next(fleet.OpenHub)
	if u.Hub.Mode != hub.ModeAgents || u.Hub.Here.Machine != "M" || u.Hub.Here.Dir != dir(2) {
		t.Fatalf("hub request %+v", u.Hub)
	}
	if u.Hub.Query != "fix]52;c;x" {
		t.Fatalf("query %q is not sanitised", u.Hub.Query)
	}
	for m, want := range map[string]hub.Mode{proto.HubAll: hub.ModeAll, proto.HubOpen: hub.ModeSessions, proto.HubNew: hub.ModeNew} {
		r.M("M").Push(proto.Encode(proto.UIHub{Mode: m}))
		if u := r.Next(fleet.OpenHub); u.Hub.Mode != want {
			t.Fatalf("mode %q gave %v", m, u.Hub.Mode)
		}
	}
	r.M("M").Push(proto.Encode(proto.UIHub{Mode: "everything"}))
	r.None(fleet.OpenHub)
}

func TestRoutedRequestsOfAStaleViewAreNotHonoured(t *testing.T) {
	r := startShowing(t, "M connect")
	online(t, r, "M", fleettest.Snapshot(ss(2)))
	show(t, r, "M", 2)
	// a switch to the local machine is pending: M's link still shows the
	// view, so a routed hub from it is honoured, one from the local link not
	r.F.Switch(target("", 1))
	nextViewSet(t, r, "", 1)
	r.M("").Push(proto.Encode(proto.UIHub{Mode: proto.HubAll}))
	r.None(fleet.OpenHub)
	r.M("M").Push(proto.Encode(proto.UIHub{Mode: proto.HubAll}))
	r.Next(fleet.OpenHub)
}

// SEC15
func TestClipboardOfABackgroundMachineIsDropped(t *testing.T) {
	r := startShowing(t, "M connect")
	online(t, r, "M", fleettest.Snapshot(ss(2)))
	r.M("M").Push(proto.Encode(proto.Clipboard{Pane: "p2", Data: []byte("from M")}))
	r.M("M").Push(proto.Encode(proto.Bell{Pane: "p2"}))
	r.None(fleet.Clipboard)
	r.None(fleet.Bell)
	r.M("").Push(proto.Encode(proto.Clipboard{Pane: "p1", Data: []byte("from here")}))
	if u := r.Next(fleet.Clipboard); string(u.Data) != "from here" {
		t.Fatalf("clipboard %q", u.Data)
	}
	r.M("").Push(proto.Encode(proto.Clipboard{Pane: "p1", Data: nil}))
	r.None(fleet.Clipboard)
	r.M("").Push(proto.Encode(proto.Bell{Pane: "p1"}))
	u := r.Next(fleet.Bell)
	var b proto.Bell
	if u.Frame.T != proto.TypeEventBell || u.Frame.Decode(&b) != nil || b.Pane != "p1" {
		t.Fatalf("bell %+v: a program's bell names its pane", u)
	}
}

func TestARequestGoesToTheShownServerAndItsReplyComesBack(t *testing.T) {
	r := startShowing(t, "M connect")
	online(t, r, "M", fleettest.Snapshot(ss(2)))
	show(t, r, "M", 2)
	reply := r.F.Request(proto.Request(41, proto.TabNew{Session: "s2"}))
	r.Eventually("tab.new on M", func() bool { return len(r.M("M").SentOf(proto.TypeTabNew)) == 1 })
	sent := r.M("M").SentOf(proto.TypeTabNew)[0]
	var tn proto.TabNew
	if err := sent.Decode(&tn); err != nil || tn.Session != "s2" || sent.ID == 0 {
		t.Fatalf("tab.new %+v %v", sent, err)
	}
	if len(r.M("").SentOf(proto.TypeTabNew)) != 0 {
		t.Fatal("the request reached the local server")
	}
	r.M("M").Push(proto.OKReply(sent.ID, proto.TabNewResult{Tab: "t9", Pane: "p9"}))
	got := <-reply
	var res proto.TabNewResult
	if got.T != proto.TypeOK || got.ID != 41 || got.Decode(&res) != nil || res.Pane != "p9" {
		t.Fatalf("reply %+v", got)
	}
}

// A server whose welcome lacks a family is used for what it has: a request
// of that family is answered unsupported without reaching it, the others
// go through.
func TestARequestOfAFamilyTheServerLacksIsAnsweredLocally(t *testing.T) {
	r := startShowing(t, "M connect")
	w := r.M("M").Welcome()
	w.Gen, w.Caps = 2, []string{proto.CapStateGet}
	r.M("M").SetWelcome(w)
	online(t, r, "M", fleettest.Snapshot(ss(2)))
	show(t, r, "M", 2)
	rep, ok := proto.AsReply(<-r.F.Request(proto.Request(5, proto.PaneResize{Pane: "p2", Direction: "left", Cells: 5})))
	if !ok || rep.OK || rep.Code != proto.CodeUnsupported || rep.Msg.ID != 5 || rep.Text != "resizing panes needs a newer devtools server" {
		t.Fatalf("reply %+v, want err unsupported", rep)
	}
	if n := len(r.M("M").SentOf(proto.TypePaneResize)); n != 0 {
		t.Fatalf("pane.resize reached a server without the tree family %d times", n)
	}
	rep, ok = proto.AsReply(<-r.F.Request(proto.Request(7, proto.DropPut{Name: "clipboard.png", Data: []byte("x")})))
	if !ok || rep.OK || rep.Code != proto.CodeUnsupported || rep.Text != "pasting the clipboard as a file needs a newer devtools server" {
		t.Fatalf("drop.put: reply %+v, want err unsupported", rep)
	}
	if n := len(r.M("M").SentOf(proto.TypeDropPut)); n != 0 {
		t.Fatalf("drop.put reached a server without the drop family %d times", n)
	}
	r.F.Request(proto.Request(6, proto.PaneSplit{Pane: "p2", Direction: proto.SplitRight}))
	r.Eventually("pane.split on M", func() bool { return len(r.M("M").SentOf(proto.TypePaneSplit)) == 1 })
}

func TestAnErrReplyIsSanitised(t *testing.T) {
	r := startShowing(t)
	reply := r.F.Request(proto.Request(3, proto.PaneClose{Pane: "p1"}))
	r.Eventually("pane.close", func() bool { return len(r.M("").SentOf(proto.TypePaneClose)) == 1 })
	id := r.M("").SentOf(proto.TypePaneClose)[0].ID
	r.M("").Push(proto.ErrReply(id, proto.CodeNoPane, "no\x1b[31m pane"))
	rep, ok := proto.AsReply(<-reply)
	if !ok || rep.OK || rep.Code != proto.CodeNoPane || rep.Text != "no[31m pane" || rep.Msg.ID != 3 {
		t.Fatalf("reply %+v", rep)
	}
}

func TestRequestsInFlightAreAnsweredLostAndNotResent(t *testing.T) {
	r := startShowing(t, "M connect")
	online(t, r, "M", fleettest.Snapshot(ss(2)))
	show(t, r, "M", 2)
	reply := r.F.Request(proto.Request(7, proto.TabNew{Session: "s2"}))
	r.Eventually("tab.new on M", func() bool { return len(r.M("M").SentOf(proto.TypeTabNew)) == 1 })
	r.M("M").Drop()
	rep, ok := proto.AsReply(<-reply)
	if !ok || rep.OK || rep.Code != proto.CodeLost || rep.Msg.ID != 7 {
		t.Fatalf("reply %+v, want err lost with the request's id", rep)
	}
	reconnect(t, r, "M", fleettest.Snapshot(ss(2)))
	nextViewSet(t, r, "M", 1)
	if n := len(r.M("M").SentOf(proto.TypeTabNew)); n != 1 {
		t.Fatalf("tab.new was sent %d times", n)
	}
	// a request while nothing is shown, and one while stale, are lost at once
	r.M("M").Drop()
	r.Next(fleet.Stale)
	rep, _ = proto.AsReply(<-r.F.Request(proto.Request(8, proto.TabNew{Session: "s2"})))
	if rep.OK || rep.Code != proto.CodeLost || rep.Msg.ID != 8 {
		t.Fatalf("reply %+v", rep)
	}
}

func TestTheWindowsOwnMessagesAreNoRequests(t *testing.T) {
	r := startShowing(t)
	for _, m := range []proto.Msg{
		proto.Request(1, proto.ViewSet{Session: "s1"}),
		proto.Encode(proto.Key{Pane: "p1", Key: "a"}),
		proto.Request(2, proto.UISwitch{Session: "s1"}),
	} {
		rep, _ := proto.AsReply(<-r.F.Request(m))
		if rep.OK || rep.Code != proto.CodeInvalid {
			t.Fatalf("%s: reply %+v", m.T, rep)
		}
	}
	if viewSets(r, "") != 1 {
		t.Fatal("a view.set went out through Request")
	}
}

func TestSteppingStaysOnTheDisplayedMachine(t *testing.T) {
	r := startShowing(t, "M connect")
	online(t, r, "M", fleettest.Snapshot(ss(2), ss(3)))
	show(t, r, "M", 3)
	r.F.Step(+1)
	id, vs := nextViewSet(t, r, "M", 1)
	if vs.Session != "s2" {
		t.Fatalf("session-next from the last session of M went to %+v, want M's first", vs)
	}
	r.M("M").Push(viewOK(id, 2))
	r.M("M").Push(frame("p2", 1, true, "x"))
	r.NextWhere(fleet.Shown, func(u fleet.Update) bool { return u.Target.Session == "s2" })
	r.F.Step(-1)
	_, vs = nextViewSet(t, r, "M", 2)
	if vs.Session != "s3" {
		t.Fatalf("session-prev went to %+v", vs)
	}
	if viewSets(r, "") != 1 {
		t.Fatal("stepping reached another machine")
	}
	// the step is a switch like any other, to M's other session
	mode(t, r, "switching", "M", 3)
	// a second step while it runs drops it, which sets the shown view
	// again on the shared link, and steps from the shown view
	r.F.Step(+1)
	_, vs = nextViewSet(t, r, "M", 3)
	if vs.Session != "s2" {
		t.Fatalf("view.set %+v, want the shown view set again", vs)
	}
	_, vs = nextViewSet(t, r, "M", 4)
	if vs.Session != "s3" {
		t.Fatalf("session-next from s2 while a switch ran went to %+v", vs)
	}
}

func TestSteppingWithOneSessionDoesNothing(t *testing.T) {
	r := startShowing(t)
	r.F.Step(1)
	r.None(fleet.Notice)
	if viewSets(r, "") != 1 {
		t.Fatal("a step with one session sent a view.set")
	}
}

// RequestIn and InputIn reach the server of their view only: another view
// gets nothing, and the reply says the view changed.
func TestRequestInAndInputInStayInTheirView(t *testing.T) {
	r := startShowing(t, "M connect")
	online(t, r, "M", fleettest.Snapshot(ss(2), ss(3)))
	show(t, r, "M", 2)
	rep, ok := proto.AsReply(<-r.F.RequestIn(target("M", 3), proto.Request(8, proto.DropPut{Name: "a", Data: []byte("x")})))
	if !ok || rep.OK || rep.Code != proto.CodeLost || rep.Msg.ID != 8 {
		t.Fatalf("reply %+v, want err lost", rep)
	}
	r.F.InputIn(target("", 2), proto.Encode(proto.Paste{Pane: "p2", Text: "elsewhere"}))
	r.F.InputIn(target("M", 2), proto.Encode(proto.Paste{Pane: "p2", Text: "here"}))
	r.F.RequestIn(target("M", 2), proto.Request(9, proto.DropPut{Name: "a", Data: []byte("x")}))
	r.Eventually("drop.put on M", func() bool { return len(r.M("M").SentOf(proto.TypeDropPut)) == 1 })
	pastes := r.M("M").SentOf(proto.TypeInputPaste)
	if len(pastes) != 1 {
		t.Fatalf("%d pastes reached M, want the one of its view", len(pastes))
	}
	var p proto.Paste
	if pastes[0].Decode(&p); p.Text != "here" {
		t.Fatalf("the paste of another view reached M: %q", p.Text)
	}
}

// image.resend goes through Input to the shown server, and only to one
// whose welcome lists graphics; it is no request. One asked for while a
// switch runs goes out when the switch is cancelled and the view stays;
// while the view is stale it goes nowhere.
func TestImageResendIsNotSentToAServerWithoutGraphics(t *testing.T) {
	r := startShowing(t, "M connect")
	withGraphics(r, "M")
	online(t, r, "M", fleettest.Snapshot(ss(2)))
	resends := func(name string) int { return len(r.M(name).SentOf(proto.TypeImageResend)) }
	// the local server's welcome lacks graphics
	r.F.Input(proto.Encode(proto.ImageResend{}))
	r.F.Input(key("p1", "a"))
	r.Eventually("the key after it", func() bool { return len(keysOf(t, r, "")) == 1 })
	if resends("") != 0 || resends("M") != 0 {
		t.Fatalf("image.resend reached a server without graphics (%d) or one not shown (%d)", resends(""), resends("M"))
	}
	show(t, r, "M", 2)
	r.F.Input(proto.Encode(proto.ImageResend{}))
	r.Eventually("image.resend to M", func() bool { return resends("M") == 1 })
	if m := r.M("M").SentOf(proto.TypeImageResend)[0]; m.ID != 0 {
		t.Fatalf("image.resend went out with id %d, want a notification", m.ID)
	}
	// it is the window's own message, never a request
	rep, _ := proto.AsReply(<-r.F.Request(proto.Request(4, proto.ImageResend{})))
	if rep.OK || rep.Code != proto.CodeInvalid || rep.Msg.ID != 4 {
		t.Fatalf("Request of image.resend = %+v, want err invalid", rep)
	}
	// while a switch runs it waits for the switch to end; while the view
	// is stale nobody is asked
	r.F.Switch(target("", 1))
	nextViewSet(t, r, "", 1)
	r.F.Input(proto.Encode(proto.ImageResend{}))
	time.Sleep(fleettest.Quiet)
	if resends("M") != 1 {
		t.Fatalf("image.resend reached M while a switch ran")
	}
	r.F.Cancel()
	r.Eventually("image.resend to M after the cancel", func() bool { return resends("M") == 2 })
	r.M("M").Drop()
	r.Next(fleet.Stale)
	r.F.Input(proto.Encode(proto.ImageResend{}))
	time.Sleep(fleettest.Quiet)
	if resends("M") != 2 || resends("") != 0 {
		t.Fatalf("image.resend went out %d times to M and %d to the local server, want twice and never", resends("M"), resends(""))
	}
}

// TestAnImageResendDuringASwitchGoesOutWhenTheViewStays: the window
// dropped the images of the view it shows and asked for them again while
// a switch ran. That view stays shown when the switch is cancelled or
// fails, and when it commits to the same session, whose images the window
// keeps: its server is asked then, after the view.set that shows the view
// again. A commit to another session drops the request, since the window
// drops every image of the view before and the new view's server sends
// its own.
func TestAnImageResendDuringASwitchGoesOutWhenTheViewStays(t *testing.T) {
	r := startShowing(t, "M connect")
	withGraphics(r, "M")
	online(t, r, "M", fleettest.Snapshot(ss(2), ss(3)))
	show(t, r, "M", 2)
	resends := func() int { return len(r.M("M").SentOf(proto.TypeImageResend)) }

	// A switch to another machine that is cancelled.
	r.F.Switch(target("", 1))
	nextViewSet(t, r, "", 1)
	r.F.Input(proto.Encode(proto.ImageResend{}))
	time.Sleep(fleettest.Quiet)
	if n := resends(); n != 0 {
		t.Fatalf("M was asked for its images %d times while the switch ran", n)
	}
	r.F.Cancel()
	r.Eventually("image.resend to M after the cancel", func() bool { return resends() == 1 })

	// A switch that fails: the local server refuses it.
	r.F.Switch(target("", 1))
	id, _ := nextViewSet(t, r, "", 2)
	r.F.Input(proto.Encode(proto.ImageResend{}))
	r.M("").Push(proto.ErrReply(id, proto.CodeNoSession, "no such session"))
	r.Eventually("image.resend to M after the refusal", func() bool { return resends() == 2 })

	// A switch to another session of M, replaced by one back to the
	// session shown: the view.set of s2 goes out before the resend, and
	// its commit asks.
	before := viewSets(r, "M")
	r.F.Switch(target("M", 3))
	nextViewSet(t, r, "M", before)
	r.F.Input(proto.Encode(proto.ImageResend{}))
	r.F.Switch(target("M", 2))
	id, _ = nextViewSet(t, r, "M", before+1)
	time.Sleep(fleettest.Quiet)
	if n := resends(); n != 2 {
		t.Fatalf("M was asked for its images %d times before the commit, want 2", n)
	}
	r.M("M").Push(viewOK(id, 2))
	r.M("M").Push(frame("p2", 1, true, "again"))
	r.NextWhere(fleet.Shown, func(u fleet.Update) bool { return u.Target.Session == "s2" })
	r.Eventually("image.resend to M after the commit to s2", func() bool { return resends() == 3 })

	// A switch to another session of M that is cancelled: the view.set
	// that shows s2 again goes out first, then the resend.
	before = viewSets(r, "M")
	r.F.Switch(target("M", 3))
	nextViewSet(t, r, "M", before)
	r.F.Input(proto.Encode(proto.ImageResend{}))
	r.F.Cancel()
	r.Eventually("image.resend to M after the cancel", func() bool { return resends() == 4 })
	var order []string
	for _, m := range r.M("M").Sent() {
		if m.T == proto.TypeViewSet || m.T == proto.TypeImageResend {
			order = append(order, m.T)
		}
	}
	if got := order[len(order)-3:]; !slices.Equal(got, []string{proto.TypeViewSet, proto.TypeViewSet, proto.TypeImageResend}) {
		t.Fatalf("M got %q last, want the view.set of s3, the one of s2 again, then image.resend", got)
	}
	var vs proto.ViewSet
	if sets := r.M("M").SentOf(proto.TypeViewSet); sets[len(sets)-1].Decode(&vs) != nil || vs.Session != "s2" {
		t.Fatalf("the last view.set to M is for %q, want s2", vs.Session)
	}
	r.M("M").Push(viewOK(r.M("M").SentOf(proto.TypeViewSet)[before+1].ID, 2))
	r.NextWhere(fleet.Shown, func(u fleet.Update) bool { return u.Target.Session == "s2" })

	// A switch that commits to another session of M drops the request.
	before = viewSets(r, "M")
	r.F.Switch(target("M", 3))
	id, _ = nextViewSet(t, r, "M", before)
	r.F.Input(proto.Encode(proto.ImageResend{}))
	r.M("M").Push(viewOK(id, 3))
	r.M("M").Push(frame("p3", 1, true, "other"))
	r.NextWhere(fleet.Shown, func(u fleet.Update) bool { return u.Target.Session == "s3" })
	time.Sleep(fleettest.Quiet)
	if n := resends(); n != 4 {
		t.Fatalf("M was asked for its images %d times after a commit to another session, want 4", n)
	}
	// And one that is cancelled after the view turned stale asks nobody.
	r.F.Switch(target("", 1))
	nextViewSet(t, r, "", 3)
	r.F.Input(proto.Encode(proto.ImageResend{}))
	r.M("M").Drop()
	r.Next(fleet.Stale)
	r.F.Cancel()
	time.Sleep(fleettest.Quiet)
	if n := resends(); n != 4 {
		t.Fatalf("M was asked for its images %d times after its view turned stale, want 4", n)
	}
}

// TestAViewTheServerShowedAgainAfterAnotherIsShownAnew: a switch to
// another session of the shown machine that its server accepted and that
// then does not commit. The server showed the other session, and shows
// the first one again from scratch: it sends that view's images anew, and
// no image.del of an image deleted meanwhile. So the Shown of the view
// again is anew (the window drops its images), and the server is asked
// for every image, after the view.set that shows the view again. The same
// holds for a commit back to the shown session after the server accepted
// another. A switch the server refused leaves everything as it was.
func TestAViewTheServerShowedAgainAfterAnotherIsShownAnew(t *testing.T) {
	r := startShowing(t, "M connect")
	withGraphics(r, "M")
	online(t, r, "M", fleettest.Snapshot(ss(2), ss(3)))
	if u := show(t, r, "M", 2); u.Anew {
		t.Fatal("the first Shown of s2 is anew")
	}
	resends := func() int { return len(r.M("M").SentOf(proto.TypeImageResend)) }

	// Refused: the server never showed s3.
	before := viewSets(r, "M")
	r.F.Switch(target("M", 3))
	id, _ := nextViewSet(t, r, "M", before)
	r.M("M").Push(proto.ErrReply(id, proto.CodeNoSession, "no such session"))
	mode(t, r, "showing", "M", 2)
	time.Sleep(fleettest.Quiet)
	r.None(fleet.Shown)
	if n := resends(); n != 0 {
		t.Fatalf("M was asked for its images %d times after a refused switch, want never", n)
	}

	// Accepted, then cancelled: s2 is shown again, anew.
	before = viewSets(r, "M")
	r.F.Switch(target("M", 3))
	id, _ = nextViewSet(t, r, "M", before)
	r.M("M").Push(viewOK(id, 3))
	r.F.Cancel()
	restore, vs := nextViewSet(t, r, "M", before+1)
	if vs.Session != "s2" {
		t.Fatalf("view.set %+v after the cancel, want s2 again", vs)
	}
	r.M("M").Push(viewOK(restore, 2))
	r.M("M").Push(frame("p2", 1, true, "s2 again"))
	if u := r.NextWhere(fleet.Shown, func(u fleet.Update) bool { return u.Target.Session == "s2" }); !u.Anew {
		t.Fatal("s2 shown again after the server showed s3 is not anew")
	}
	r.Eventually("image.resend to M", func() bool { return resends() == 1 })
	var order []string
	for _, m := range r.M("M").Sent() {
		if m.T == proto.TypeViewSet || m.T == proto.TypeImageResend {
			order = append(order, m.T)
		}
	}
	if got := order[len(order)-2:]; !slices.Equal(got, []string{proto.TypeViewSet, proto.TypeImageResend}) {
		t.Fatalf("M got %q last, want the view.set of s2 again, then image.resend", got)
	}

	// Accepted, then replaced by a switch back to s2, which commits: anew.
	before = viewSets(r, "M")
	r.F.Switch(target("M", 3))
	id, _ = nextViewSet(t, r, "M", before)
	r.M("M").Push(viewOK(id, 3))
	r.F.Switch(target("M", 2))
	id, _ = nextViewSet(t, r, "M", before+1)
	r.M("M").Push(viewOK(id, 2))
	r.M("M").Push(frame("p2", 1, true, "s2 once more"))
	if u := r.NextWhere(fleet.Shown, func(u fleet.Update) bool { return u.Target.Session == "s2" }); !u.Anew {
		t.Fatal("a commit to s2 after the server showed s3 is not anew")
	}
	r.Eventually("image.resend to M after the commit", func() bool { return resends() == 2 })

	// A commit to s3 and back, each shown in turn, is never anew.
	if u := show(t, r, "M", 3); u.Anew {
		t.Fatal("s3 shown after s2 is anew")
	}
	if u := show(t, r, "M", 2); u.Anew {
		t.Fatal("s2 shown after s3 is anew")
	}
	time.Sleep(fleettest.Quiet)
	if n := resends(); n != 2 {
		t.Fatalf("M was asked for its images %d times, want 2", n)
	}
}
