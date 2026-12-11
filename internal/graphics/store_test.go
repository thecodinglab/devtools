package graphics

import (
	"bytes"
	"compress/zlib"
	"encoding/base64"
	"fmt"
	"strings"
	"testing"
)

// do hands the store one command as internal/vt reports it and returns
// the reply.
func do(s *Store, cmd string) string { return string(s.Handle([]byte(cmd))) }

// okReply and errReply are kitty's replies for the image id.
func okReply(id uint32) string { return fmt.Sprintf("\x1b_Gi=%d;OK\x1b\\", id) }
func errReply(id uint32, code string) string {
	return fmt.Sprintf("\x1b_Gi=%d;%s:\x1b\\", id, code)
}

// pixels is w*h pixels of format 24, each byte its offset's low byte.
func pixels(w, h int) []byte {
	b := make([]byte, w*h*3)
	for i := range b {
		b[i] = byte(i)
	}
	return b
}

func b64(b []byte) string { return base64.StdEncoding.EncodeToString(b) }

// pngData is the start of a PNG file: the store checks no more than the
// signature.
var pngData = append(append([]byte(nil), pngSignature...), "\x00\x00\x00\rIHDR"...)

func TestAChunkedTransmitIsStoredOnceItsLastChunkArrives(t *testing.T) {
	data := pixels(4, 4) // 48 bytes, 64 of base64
	enc := b64(data)
	s := NewStore(nil)
	changes := 0
	s.OnChange(func() { changes++ })
	if r := do(s, "Ga=T,f=24,s=4,v=4,i=5,U=1,c=2,r=1,m=1;"+enc[:16]); r != "" {
		t.Fatalf("the first chunk was answered %q", r)
	}
	for i := 16; i < 48; i += 16 {
		if r := do(s, "Gm=1;"+enc[i:i+16]); r != "" {
			t.Fatalf("a middle chunk was answered %q", r)
		}
	}
	if len(s.List()) != 0 || changes != 0 {
		t.Fatalf("an image is kept before its last chunk: %+v, %d changes", s.List(), changes)
	}
	if r := do(s, "Gm=0;"+enc[48:]); r != okReply(5) {
		t.Fatalf("the last chunk was answered %q", r)
	}
	l := s.List()
	if len(l) != 1 || l[0].ID != 5 || l[0].Format != 24 || l[0].Width != 4 || l[0].Height != 4 || l[0].Size != 48 || changes != 1 {
		t.Fatalf("kept %+v, %d changes", l, changes)
	}
	if got, ok := s.Data(5, l[0].DataGen); !ok || !bytes.Equal(got, data) {
		t.Fatalf("the data is %v, %v", got, ok)
	}
	if len(l[0].Placements) != 1 || l[0].Placements[0] != (Placement{Cols: 2, Rows: 1}) {
		t.Fatalf("placements %+v", l[0].Placements)
	}

	// A later chunk may carry a=t and other keys: they are the first
	// chunk's that count, and its q when it has one.
	s2 := NewStore(nil)
	do(s2, "Ga=t,f=24,s=4,v=4,i=6,m=1;"+enc[:32])
	if r := do(s2, "Ga=t,i=99,f=32,m=0,q=1;"+enc[32:]); r != "" {
		t.Fatalf("the last chunk with q=1 was answered %q", r)
	}
	if l := s2.List(); len(l) != 1 || l[0].ID != 6 || l[0].Format != 24 {
		t.Fatalf("kept %+v", l)
	}

	// Any other command between the chunks aborts the transmit: the
	// chunks after it continue nothing and keep nothing.
	for _, between := range []string{"Ga=p,U=1,i=6", "Ga=d,d=i,i=6", "Ga=q,i=7,s=1,v=1,f=24;AAAA", "Gi=1,a=nope", "Ga=T,t=f,i=8;L3RtcC94"} {
		s3 := NewStore(nil)
		do(s3, "Ga=T,f=24,s=4,v=4,i=5,m=1;"+enc[:32])
		do(s3, between)
		if r := do(s3, "Gm=0;"+enc[32:]); r != "" {
			t.Errorf("after %q the last chunk was answered %q", between, r)
		}
		for _, in := range s3.List() {
			if in.ID == 5 {
				t.Errorf("after %q the aborted image was kept", between)
			}
		}
	}
}

func TestATransmitWithU1MakesAVirtualPlacementOfItsCellsAndOneWithoutKeepsOnlyTheImage(t *testing.T) {
	s := NewStore(nil)
	img := b64(pixels(2, 2))
	if r := do(s, "Ga=T,f=24,s=2,v=2,i=1,U=1,c=8,r=4,p=3;"+img); r != "\x1b_Gi=1,p=3;OK\x1b\\" {
		t.Fatalf("reply %q", r)
	}
	if r := do(s, "Ga=T,f=24,s=2,v=2,i=2,c=8,r=4;"+img); r != okReply(2) {
		t.Fatalf("reply %q", r)
	}
	if r := do(s, "Ga=t,f=24,s=2,v=2,i=3,U=1,c=8,r=4;"+img); r != okReply(3) {
		t.Fatalf("reply %q", r)
	}
	l := s.List()
	if len(l) != 3 {
		t.Fatalf("kept %+v", l)
	}
	if p := l[0].Placements; len(p) != 1 || p[0] != (Placement{ID: 3, Cols: 8, Rows: 4}) {
		t.Fatalf("a=T,U=1 made %+v", p)
	}
	if len(l[1].Placements) != 0 || len(l[2].Placements) != 0 {
		t.Fatalf("a direct placement or a=t made placements: %+v", l)
	}

	// a=p with U=1 places an image kept before, without changing its data;
	// one with the id of a placement replaces it; without U=1 nothing
	// changes, and an image that is not there is ENOENT.
	before := l[1]
	if r := do(s, "Ga=p,U=1,i=2,c=3,r=2"); r != okReply(2) {
		t.Fatalf("a=p reply %q", r)
	}
	if r := do(s, "Ga=p,U=1,i=2,p=7,c=3,r=2"); r != "\x1b_Gi=2,p=7;OK\x1b\\" {
		t.Fatalf("a=p reply %q", r)
	}
	if r := do(s, "Ga=p,U=1,i=2,p=7,c=5,r=5"); r != "\x1b_Gi=2,p=7;OK\x1b\\" {
		t.Fatalf("a=p reply %q", r)
	}
	if r := do(s, "Ga=p,i=2,c=3,r=2"); r != okReply(2) {
		t.Fatalf("a direct a=p reply %q", r)
	}
	if r := do(s, "Ga=p,U=1,i=40"); r != errReply(40, "ENOENT") {
		t.Fatalf("a=p of no image %q", r)
	}
	after := s.List()[1]
	want := []Placement{{Cols: 3, Rows: 2}, {ID: 7, Cols: 5, Rows: 5}}
	if fmt.Sprint(after.Placements) != fmt.Sprint(want) {
		t.Fatalf("placements %+v, want %+v", after.Placements, want)
	}
	if after.DataGen != before.DataGen || after.PlaceGen <= before.PlaceGen {
		t.Fatalf("gens went from %+v to %+v", before, after)
	}

	// Past MaxPlacements the oldest placement goes.
	s2 := NewStore(nil)
	do(s2, "Ga=t,f=24,s=2,v=2,i=1;"+img)
	for i := range MaxPlacements + 5 {
		do(s2, fmt.Sprintf("Ga=p,U=1,i=1,p=%d,c=1,r=1", i+1))
	}
	ps := s2.List()[0].Placements
	if len(ps) != MaxPlacements || ps[0].ID != 6 || ps[len(ps)-1].ID != MaxPlacements+5 {
		t.Fatalf("%d placements from %d to %d", len(ps), ps[0].ID, ps[len(ps)-1].ID)
	}
}

func TestAPlacementLargerThanTheLargestPaneIsRefusedNotKept(t *testing.T) {
	// A window shows at most MaxPlacementCols by MaxPlacementRows cells,
	// and a placement made smaller on its way would scale the image to
	// other cells: the store refuses it, as a terminal refuses what it
	// cannot draw, and keeps nothing of its command.
	s := NewStore(nil)
	img := b64(pixels(2, 2))
	for _, c := range []struct {
		cmd  string
		id   uint32
		want string
	}{
		{fmt.Sprintf("Ga=T,f=24,s=2,v=2,i=1,U=1,c=%d,r=1;%s", MaxPlacementCols+1, img), 1, "EINVAL"},
		{fmt.Sprintf("Ga=T,f=24,s=2,v=2,i=2,U=1,c=1,r=%d;%s", MaxPlacementRows+1, img), 2, "EINVAL"},
		{fmt.Sprintf("Ga=T,f=24,s=2,v=2,i=3,U=1,c=%d,r=%d;%s", MaxPlacementCols, MaxPlacementRows, img), 3, "OK"},
		{fmt.Sprintf("Ga=T,f=24,s=2,v=2,i=4,c=%d,r=%d;%s", MaxPlacementCols+1, MaxPlacementRows+1, img), 4, "OK"},
		{fmt.Sprintf("Ga=p,U=1,i=3,c=%d,r=1", MaxPlacementCols+1), 3, "EINVAL"},
		{fmt.Sprintf("Ga=p,U=1,i=3,c=1,r=%d", MaxPlacementRows+1), 3, "EINVAL"},
	} {
		want := okReply(c.id)
		if c.want != "OK" {
			want = errReply(c.id, c.want)
		}
		if r := do(s, c.cmd); r != want {
			t.Errorf("%.60s answered %q, want %q", c.cmd, r, want)
		}
	}
	l := s.List()
	if len(l) != 2 || l[0].ID != 3 || l[1].ID != 4 {
		t.Fatalf("kept %+v, want images 3 and 4", l)
	}
	want := []Placement{{Cols: MaxPlacementCols, Rows: MaxPlacementRows}}
	if fmt.Sprint(l[0].Placements) != fmt.Sprint(want) || len(l[1].Placements) != 0 {
		t.Fatalf("placements %+v and %+v, want %+v and none (a direct placement is not kept)", l[0].Placements, l[1].Placements, want)
	}
}

func TestDeletesByIdRemoveImagesAndPlacementsAndScreenClearsKeepThem(t *testing.T) {
	img := b64(pixels(1, 1))
	// Images 1 to 3 have two virtual placements each, image 4 none.
	fill := func() *Store {
		s := NewStore(nil)
		for id := 1; id <= 3; id++ {
			do(s, fmt.Sprintf("Ga=T,f=24,s=1,v=1,i=%d,U=1,p=1,c=1,r=1;%s", id, img))
			do(s, fmt.Sprintf("Ga=p,U=1,i=%d,p=2,c=2,r=2", id))
		}
		do(s, "Ga=t,f=24,s=1,v=1,i=4;"+img)
		return s
	}
	shape := func(s *Store) string {
		var b strings.Builder
		for _, in := range s.List() {
			fmt.Fprintf(&b, "%d:%d ", in.ID, len(in.Placements))
		}
		return strings.TrimSpace(b.String())
	}
	// Kitty's d=a and d=A (and a=d alone, d=a by default) clear the
	// screen: they never touch a virtual placement, and d=A frees only an
	// image whose last placement it removed, so a store keeps everything.
	for _, c := range []struct{ cmd, want string }{
		{"Ga=d,d=i,i=2", "1:2 2:0 3:2 4:0"},
		{"Ga=d,d=i,i=2,p=2", "1:2 2:1 3:2 4:0"},
		{"Ga=d,d=I,i=2", "1:2 3:2 4:0"},
		{"Ga=d,d=I,i=2,p=2", "1:2 2:1 3:2 4:0"},
		{"Ga=d,d=I,i=4", "1:2 2:2 3:2"},
		{"Ga=d,d=a", "1:2 2:2 3:2 4:0"},
		{"Ga=d", "1:2 2:2 3:2 4:0"},
		{"Ga=d,d=A", "1:2 2:2 3:2 4:0"},
		{"Ga=d,d=i,i=9", "1:2 2:2 3:2 4:0"},
		{"Ga=d,d=c", "1:2 2:2 3:2 4:0"},
		{"Ga=d,d=z,z=1", "1:2 2:2 3:2 4:0"},
	} {
		s := fill()
		changes := 0
		s.OnChange(func() { changes++ })
		if r := do(s, c.cmd); r != "" {
			t.Errorf("%s was answered %q", c.cmd, r)
		}
		if got := shape(s); got != c.want {
			t.Errorf("%s left %q, want %q", c.cmd, got, c.want)
		}
		if changed := shape(fill()) != c.want; changed != (changes > 0) {
			t.Errorf("%s: %d changes reported", c.cmd, changes)
		}
	}
	// d=I with p removes the image once its last placement went.
	s := fill()
	do(s, "Ga=d,d=I,i=2,p=1")
	do(s, "Ga=d,d=I,i=2,p=2")
	if got := shape(s); got != "1:2 3:2 4:0" {
		t.Fatalf("left %q", got)
	}

	// A program that clears the screen and draws only the placeholder
	// cells of its image again still has the placement and the data.
	s = fill()
	before := s.List()
	do(s, "Ga=d,d=A")
	do(s, "Ga=d,d=a")
	if after := s.List(); fmt.Sprint(after) != fmt.Sprint(before) {
		t.Fatalf("a clear changed the images from %+v to %+v", before, after)
	}
}

func TestTheQueryIsAnsweredOnlyWhileAnswerIsOn(t *testing.T) {
	s := NewStore(nil)
	query := string(Query(31))
	q := strings.TrimSuffix(strings.TrimPrefix(query, "\x1b_"), "\x1b\\")
	if r := do(s, q); r != "" {
		t.Fatalf("the query was answered %q before SetAnswer", r)
	}
	s.SetAnswer(true)
	if r := do(s, q); r != okReply(31) {
		t.Fatalf("the query was answered %q", r)
	}
	if len(s.List()) != 0 {
		t.Fatal("the query kept its image")
	}
	// A query is checked as a transmit is.
	for cmd, code := range map[string]string{
		"Ga=q,i=31,t=f;L3RtcC94":      "EINVAL",
		"Ga=q,i=31,f=24,s=2,v=2;AAAA": "ENODATA",
		"Ga=q,i=31,f=100;AAAA":        "EBADPNG",
		"Ga=q,i=31,f=24;AAAA":         "EINVAL",
		"Ga=q,I=31,f=24,s=1,v=1;AAAA": "",
	} {
		r := do(s, cmd)
		want := errReply(31, code)
		if code == "" {
			want = "\x1b_GI=31;EINVAL:\x1b\\"
		}
		if r != want {
			t.Errorf("%s was answered %q, want %q", cmd, r, want)
		}
	}
	s.SetAnswer(false)
	if r := do(s, q); r != "" {
		t.Fatalf("the query was answered %q after SetAnswer(false)", r)
	}
	if r := do(s, "Ga=q,i=31,t=f;L3RtcC94"); r != "" {
		t.Fatalf("a bad query was answered %q after SetAnswer(false)", r)
	}
}

func TestRepliesFollowQuietOneAndTwo(t *testing.T) {
	img := b64(pixels(1, 1))
	for _, c := range []struct {
		quiet      string
		ok, failed bool
	}{{"", true, true}, {",q=0", true, true}, {",q=1", false, true}, {",q=2", false, false}} {
		s := NewStore(nil)
		s.SetAnswer(true)
		cmds := []struct {
			cmd      string
			succeeds bool
		}{
			{"Ga=T,f=24,s=1,v=1,i=1" + c.quiet + ";" + img, true},
			{"Ga=p,U=1,i=1" + c.quiet, true},
			{"Ga=q,f=24,s=1,v=1,i=1" + c.quiet + ";" + img, true},
			{"Ga=T,f=24,s=2,v=2,i=2" + c.quiet + ";" + img, false},
			{"Ga=p,U=1,i=3" + c.quiet, false},
			{"Ga=T,t=s,i=4" + c.quiet + ";L3NobQ", false},
			{"Gi=5" + c.quiet + ",a=x", false},
		}
		for _, x := range cmds {
			cmd, succeeds := x.cmd, x.succeeds
			r := do(s, cmd)
			want := succeeds && c.ok || !succeeds && c.failed
			if (r != "") != want {
				t.Errorf("%s: reply %q, want one: %v", cmd, r, want)
			}
			if r != "" && strings.Contains(r, ";OK") != succeeds {
				t.Errorf("%s: reply %q", cmd, r)
			}
		}
	}
	// A transmit without an id keeps nothing and gets no reply.
	s := NewStore(nil)
	if r := do(s, "Ga=T,f=24,s=1,v=1;"+img); r != "" || len(s.List()) != 0 {
		t.Fatalf("a transmit without an id: %q, %+v", r, s.List())
	}
}

func TestFileTempfileAndSharedMemoryMediaAreRefused(t *testing.T) {
	for _, m := range []string{"f", "t", "s"} {
		s := NewStore(nil)
		cmd := fmt.Sprintf("Ga=T,t=%s,f=100,i=7,U=1;%s", m, b64([]byte("/etc/passwd")))
		if r := do(s, cmd); r != errReply(7, "EINVAL") {
			t.Errorf("t=%s was answered %q", m, r)
		}
		if len(s.List()) != 0 {
			t.Errorf("t=%s kept an image", m)
		}
	}
}

func TestImageNumbersAreRefused(t *testing.T) {
	s := NewStore(nil)
	img := b64(pixels(1, 1))
	if r := do(s, "Ga=T,f=24,s=1,v=1,I=12;"+img); r != "\x1b_GI=12;EINVAL:\x1b\\" {
		t.Fatalf("a transmit with I was answered %q", r)
	}
	if r := do(s, "Ga=T,f=24,s=1,v=1,I=12,i=3;"+img); r != "\x1b_Gi=3,I=12;EINVAL:\x1b\\" {
		t.Fatalf("a transmit with i and I was answered %q", r)
	}
	do(s, "Ga=t,f=24,s=1,v=1,i=3;"+img)
	if r := do(s, "Ga=p,U=1,I=12"); r != "\x1b_GI=12;EINVAL:\x1b\\" {
		t.Fatalf("a placement with I was answered %q", r)
	}
	if l := s.List(); len(l) != 1 || l[0].ID != 3 || len(l[0].Placements) != 0 {
		t.Fatalf("kept %+v", l)
	}
	// A chunked transmit with I is answered once, after its last chunk.
	if r := do(s, "Ga=T,f=24,s=1,v=1,I=12,m=1;AA=="); r != "" {
		t.Fatalf("the first chunk was answered %q", r)
	}
	if r := do(s, "Gm=0;AA=="); r != "\x1b_GI=12;EINVAL:\x1b\\" {
		t.Fatalf("the last chunk was answered %q", r)
	}
}

func TestTheFormatOfTheDataIsChecked(t *testing.T) {
	var z bytes.Buffer
	w := zlib.NewWriter(&z)
	w.Write(pngData)
	w.Close()
	var zbad bytes.Buffer
	w = zlib.NewWriter(&zbad)
	w.Write([]byte("GIF89a and more"))
	w.Close()
	for _, c := range []struct {
		cmd, code string
		size      int
	}{
		{"Ga=t,f=24,s=2,v=1,i=1;" + b64(pixels(2, 1)), "", 6},
		{"Ga=t,f=24,s=2,v=1,i=1;" + b64(pixels(3, 1)), "", 6}, // more data is cut
		{"Ga=t,f=24,s=2,v=1,i=1;" + b64(pixels(1, 1)), "ENODATA", 0},
		{"Ga=t,f=32,s=1,v=1,i=1;" + b64(pixels(1, 1)), "ENODATA", 0},
		{"Ga=t,f=32,s=1,v=1,i=1;AAAAAA==", "", 4},
		{"Ga=t,f=24,s=1,i=1;" + b64(pixels(1, 1)), "EINVAL", 0},
		{"Ga=t,f=24,v=1,i=1;" + b64(pixels(1, 1)), "EINVAL", 0},
		{"Ga=t,f=24,s=10001,v=1,i=1;" + b64(pixels(1, 1)), "EINVAL", 0},
		{"Ga=t,f=24,s=5000,v=5000,i=1,o=z;" + b64(pixels(1, 1)), "EFBIG", 0},
		{"Ga=t,f=24,s=1,v=1,i=1,o=z;" + b64(pixels(1, 1)), "", 3}, // not inflated
		{"Ga=t,f=24,s=1,v=1,i=1,o=x;" + b64(pixels(1, 1)), "EINVAL", 0},
		{"Ga=t,f=7,s=1,v=1,i=1;" + b64(pixels(1, 1)), "EINVAL", 0},
		{"Ga=t,f=24,s=1,v=1,i=1", "ENODATA", 0},
		{"Ga=t,f=100,i=1;" + b64(pngData), "", len(pngData)},
		{"Ga=t,f=100,i=1;" + b64([]byte("GIF89a")), "EBADPNG", 0},
		{"Ga=t,f=100,i=1;" + b64(pngData[:7]), "EBADPNG", 0},
		{"Ga=t,f=100,i=1,o=z;" + b64(z.Bytes()), "", z.Len()},
		{"Ga=t,f=100,i=1,o=z;" + b64(zbad.Bytes()), "EBADPNG", 0},
		{"Ga=t,f=100,i=1,o=z;" + b64(pngData), "EBADPNG", 0},
	} {
		s := NewStore(nil)
		r := do(s, c.cmd)
		want := okReply(1)
		if c.code != "" {
			want = errReply(1, c.code)
		}
		if r != want {
			t.Errorf("%.60s: reply %q, want %q", c.cmd, r, want)
		}
		l := s.List()
		if (len(l) == 1) != (c.code == "") || len(l) == 1 && l[0].Size != c.size {
			t.Errorf("%.60s: kept %+v", c.cmd, l)
		}
	}
}

func TestAnImageOverThirtyTwoMiBIsRefusedQuietlyAndEvictsNothing(t *testing.T) {
	b := NewBudget()
	s := NewStore(b)
	changes := 0
	s.OnChange(func() { changes++ })
	small := pixels(1, 1)
	s.Apply(Command{Action: 'T', Medium: 'd', Format: 24, Width: 1, Height: 1, ID: 1, Payload: small})
	changes = 0
	over := make([]byte, ImageMax+1)
	// One command of PNG data over the bound, quiet and not.
	if r := s.Apply(Command{Action: 'T', Medium: 'd', Format: 100, ID: 2, Quiet: 2, Payload: over}); r != nil {
		t.Fatalf("a quiet refusal was answered %q", r)
	}
	if r := s.Apply(Command{Action: 'T', Medium: 'd', Format: 100, ID: 2, Payload: over}); string(r) != errReply(2, "EFBIG") {
		t.Fatalf("the refusal was answered %q", r)
	}
	// The same in chunks: refused at its last chunk, having kept nothing
	// past the bound meanwhile.
	half := over[:ImageMax/2+1]
	s.Apply(Command{Action: 'T', Medium: 'd', Format: 100, ID: 3, Quiet: 2, More: true, Payload: append(append([]byte(nil), pngSignature...), half...)})
	s.Apply(Command{Action: 't', Medium: 'd', More: true, Payload: half})
	if _, _, pend, _ := s.held(); pend != 0 {
		t.Fatalf("a refused transmit holds %d bytes", pend)
	}
	if r := s.Apply(Command{Action: 't', Medium: 'd', Payload: half}); r != nil {
		t.Fatalf("a quiet refusal in chunks was answered %q", r)
	}
	// RGB pixels that would be more than the bound, compressed or not.
	if r := s.Apply(Command{Action: 'T', Medium: 'd', Format: 32, Width: 4000, Height: 2100, ID: 4, Compression: 'z', Payload: small}); string(r) != errReply(4, "EFBIG") {
		t.Fatalf("pixels over the bound were answered %q", r)
	}
	if l := s.List(); len(l) != 1 || l[0].ID != 1 || changes != 0 || b.Used() != 3 {
		t.Fatalf("kept %+v, %d changes, %d bytes in the budget", l, changes, b.Used())
	}

	// An image of exactly the bound is kept, and evicts the store's
	// others to stay within its own bound.
	exact := append(append([]byte(nil), pngSignature...), make([]byte, ImageMax-len(pngSignature))...)
	if r := s.Apply(Command{Action: 'T', Medium: 'd', Format: 100, ID: 5, Payload: exact}); string(r) != okReply(5) {
		t.Fatalf("an image of the bound was answered %q", r)
	}
	if l := s.List(); len(l) != 1 || l[0].ID != 5 || b.Used() != ImageMax {
		t.Fatalf("kept %+v with %d bytes in the budget", l, b.Used())
	}
}

func TestAStoreKeepsAtMostItsBoundOfImagesDroppingTheOldest(t *testing.T) {
	s := newStore(nil, limits{image: 64, store: 100, images: 3, placements: 2})
	for id := uint32(1); id <= 5; id++ {
		s.Apply(Command{Action: 't', Medium: 'd', Format: 24, Width: 1, Height: 1, ID: id, Payload: pixels(1, 1)})
	}
	if l := s.List(); len(l) != 3 || l[0].ID != 3 || l[2].ID != 5 {
		t.Fatalf("kept %+v", l)
	}
	// A transmit under a kept id replaces it and is the newest.
	s.Apply(Command{Action: 't', Medium: 'd', Format: 24, Width: 1, Height: 1, ID: 3, Payload: pixels(1, 1)})
	s.Apply(Command{Action: 't', Medium: 'd', Format: 24, Width: 1, Height: 1, ID: 6, Payload: pixels(1, 1)})
	if l := s.List(); len(l) != 3 || l[0].ID != 3 || l[1].ID != 5 || l[2].ID != 6 {
		t.Fatalf("kept %+v", l)
	}
	// Bytes: a store of 100 keeps one image of 64 and one of 27.
	s.Apply(Command{Action: 't', Medium: 'd', Format: 24, Width: 8, Height: 2, ID: 7, Payload: make([]byte, 48)})
	s.Apply(Command{Action: 't', Medium: 'd', Format: 24, Width: 3, Height: 3, ID: 8, Payload: make([]byte, 27)})
	s.Apply(Command{Action: 't', Medium: 'd', Format: 100, ID: 9, Payload: append(append([]byte(nil), pngSignature...), make([]byte, 56)...)})
	if l := s.List(); len(l) != 2 || l[0].ID != 8 || l[1].ID != 9 {
		t.Fatalf("kept %+v", l)
	}
	if _, data, _, _ := s.held(); data != 27+64 {
		t.Fatalf("the store counts %d bytes", data)
	}
}

func TestDataIsHandedOutOnlyForItsGen(t *testing.T) {
	s := NewStore(nil)
	do(s, "Ga=t,f=24,s=1,v=1,i=1;"+b64([]byte{1, 2, 3}))
	first := s.List()[0]
	do(s, "Ga=t,f=24,s=1,v=1,i=1;"+b64([]byte{4, 5, 6}))
	second := s.List()[0]
	if second.DataGen <= first.DataGen {
		t.Fatalf("a new transmit kept gen %d after %d", second.DataGen, first.DataGen)
	}
	if _, ok := s.Data(1, first.DataGen); ok {
		t.Fatal("the data of an old gen is handed out")
	}
	if d, ok := s.Data(1, second.DataGen); !ok || !bytes.Equal(d, []byte{4, 5, 6}) {
		t.Fatalf("data %v, %v", d, ok)
	}
	if _, ok := s.Data(2, second.DataGen); ok {
		t.Fatal("the data of a missing image is handed out")
	}
}

func TestACloseLetsTheBudgetGoAndTakesNoMoreCommands(t *testing.T) {
	b := NewBudget()
	s := NewStore(b)
	do(s, "Ga=t,f=24,s=1,v=1,i=1;"+b64([]byte{1, 2, 3}))
	s.Close()
	if b.Used() != 0 || len(s.List()) != 0 {
		t.Fatalf("after Close the budget holds %d bytes, the store %+v", b.Used(), s.List())
	}
	if r := do(s, "Ga=t,f=24,s=1,v=1,i=1;"+b64([]byte{1, 2, 3})); r != "" || len(s.List()) != 0 {
		t.Fatalf("a closed store answered %q and kept %+v", r, s.List())
	}
}

// deflate is b compressed as kitty's o=z takes it, a zlib stream.
func deflate(b []byte) []byte {
	var z bytes.Buffer
	w := zlib.NewWriter(&z)
	w.Write(b)
	w.Close()
	return z.Bytes()
}

func TestPixelsCutFromALargerPayloadAreCopiedNotKeptWithIt(t *testing.T) {
	// One pixel of format 24 sent with a megabyte of data, in one command
	// and in chunks: the store keeps three bytes, and holds nothing of the
	// megabyte, which a change to the payload afterwards would show.
	const big = 1 << 20
	direct := make([]byte, big)
	copy(direct, []byte{1, 2, 3})
	s := NewStore(nil)
	if r := s.Apply(Command{Action: 't', Medium: 'd', Format: 24, Width: 1, Height: 1, ID: 1, Payload: direct}); string(r) != okReply(1) {
		t.Fatalf("reply %q", r)
	}
	chunk := make([]byte, big)
	s.Apply(Command{Action: 't', Medium: 'd', Format: 24, Width: 1, Height: 1, ID: 2, More: true, Payload: []byte{4, 5, 6}})
	if r := s.Apply(Command{Action: 't', Medium: 'd', Payload: chunk}); string(r) != okReply(2) {
		t.Fatalf("reply %q", r)
	}
	direct[0] = 9
	for _, in := range s.List() {
		d, _ := s.Data(in.ID, in.DataGen)
		// The allocator rounds a copy up to its smallest size class.
		if in.Size != 3 || len(d) != 3 || cap(d) > 16 {
			t.Errorf("image %d keeps %d bytes in a buffer of %d", in.ID, len(d), cap(d))
		}
	}
	if d, _ := s.Data(1, s.List()[0].DataGen); d[0] != 1 {
		t.Error("the image shares its buffer with the payload it was cut from")
	}
}

func TestAPausedTransmitHoldsOnlyWhatCameAndCountsItInTheBudget(t *testing.T) {
	// A first chunk of four bytes of an image of 16 MB holds a buffer of
	// four bytes, counted by the budget until the transmit ends.
	b := NewBudget()
	s := NewStore(b)
	s.Apply(Command{Action: 'T', Medium: 'd', Format: 32, Width: 2000, Height: 2000, ID: 1, More: true, Payload: make([]byte, 4)})
	if b.pending != 4 {
		t.Fatalf("a paused transmit of 4 bytes counts %d in the budget", b.pending)
	}
	s.Apply(Command{Action: 'd', Delete: 'I', ID: 1})
	if b.pending != 0 {
		t.Fatalf("an aborted transmit still counts %d", b.pending)
	}

	// The buffers of the transmits of every store together are bounded:
	// a chunk past the bound refuses its transmit, ENOMEM at its end.
	b = newBudget(100)
	lim := limits{image: 64, store: 100, images: 4, placements: 4}
	one, two := newStore(b, lim), newStore(b, lim)
	one.Apply(Command{Action: 't', Medium: 'd', Format: 100, ID: 1, More: true, Payload: pngOf(60)})
	two.Apply(Command{Action: 't', Medium: 'd', Format: 100, ID: 2, More: true, Payload: pngOf(30)})
	two.Apply(Command{Action: 't', Medium: 'd', More: true, Payload: make([]byte, 30)})
	if b.pending > 100 {
		t.Fatalf("the transmits in chunks count %d, more than the budget", b.pending)
	}
	if r := two.Apply(Command{Action: 't', Medium: 'd', Payload: make([]byte, 1)}); string(r) != errReply(2, "ENOMEM") {
		t.Fatalf("the transmit past the bound was answered %q", r)
	}
	if b.pending != 60 {
		t.Fatalf("after the refusal the budget counts %d pending bytes, want 60", b.pending)
	}
	if r := one.Apply(Command{Action: 't', Medium: 'd', Payload: make([]byte, 2)}); string(r) != okReply(1) {
		t.Fatalf("the first transmit was answered %q", r)
	}
	if b.pending != 0 || b.Used() != 62 {
		t.Fatalf("after the last chunk the budget counts %d pending and %d kept", b.pending, b.Used())
	}

	// A refusal over the bound of one image, a malformed command and a
	// close let the buffer go too.
	one.Apply(Command{Action: 't', Medium: 'd', Format: 100, ID: 3, More: true, Payload: pngOf(40)})
	one.Apply(Command{Action: 't', Medium: 'd', More: true, Payload: make([]byte, 40)})
	if b.pending != 0 {
		t.Fatalf("a transmit over one image's bound counts %d", b.pending)
	}
	one.Apply(Command{Action: 't', Medium: 'd', Format: 100, ID: 4, More: true, Payload: pngOf(40)})
	one.Handle([]byte("Ga=t,i=4,m=1;!!!!"))
	two.Apply(Command{Action: 't', Medium: 'd', Format: 100, ID: 5, More: true, Payload: pngOf(40)})
	two.Close()
	if b.pending != 0 {
		t.Fatalf("after an abort and a close the budget counts %d pending", b.pending)
	}
}

func TestAQuietSettingOfAMiddleChunkHoldsForTheRestOfTheTransmit(t *testing.T) {
	// Kitty takes a chunk's q other than 0 into the transmit: q=2 on the
	// middle chunk alone silences the OK, and q=1 there still lets an
	// error through.
	enc := b64(pixels(4, 4))
	s := NewStore(nil)
	do(s, "Ga=t,f=24,s=4,v=4,i=1,m=1;"+enc[:32])
	do(s, "Gm=1,q=2;"+enc[32:48])
	if r := do(s, "Gm=0;"+enc[48:]); r != "" {
		t.Fatalf("q=2 on the middle chunk, the last chunk was answered %q", r)
	}
	if len(s.List()) != 1 {
		t.Fatal("the image was not kept")
	}
	do(s, "Ga=t,f=24,s=8,v=8,i=2,m=1;"+enc[:32])
	do(s, "Gm=1,q=1;"+enc[32:48])
	if r := do(s, "Gm=0;"+enc[48:]); r != errReply(2, "ENODATA") {
		t.Fatalf("q=1 on the middle chunk, the error was answered %q", r)
	}
}

func TestAMalformedQueryIsAnsweredOnlyWhileAnswerIsOnAndAClosedStoreAnswersNothing(t *testing.T) {
	s := NewStore(nil)
	bad := "Ga=q,i=31,f=24,s=1,v=1;!!!!" // its keys parse, its base64 does not
	if r := do(s, bad); r != "" {
		t.Fatalf("a malformed query was answered %q while answers are off", r)
	}
	s.SetAnswer(true)
	if r := do(s, bad); r != errReply(31, "EINVAL") {
		t.Fatalf("a malformed query was answered %q while answers are on", r)
	}
	s.Close()
	for _, cmd := range []string{bad, "Ga=t,i=3;!!!!"} {
		if r := do(s, cmd); r != "" {
			t.Errorf("a closed store answered %s with %q", cmd, r)
		}
	}
}

func TestAUsageHintIsTakenAndIgnored(t *testing.T) {
	s := NewStore(nil)
	if r := do(s, "Ga=T,f=100,i=1,U=1,c=2,r=1,N=1;"+b64(pngData)); r != okReply(1) {
		t.Fatalf("a transmit with N=1 was answered %q", r)
	}
	if l := s.List(); len(l) != 1 || len(l[0].Placements) != 1 {
		t.Fatalf("kept %+v", l)
	}
}

func TestTheSizeOfACompressedPNGIsKeptAndBounded(t *testing.T) {
	z := deflate(pngData)
	s := NewStore(nil)
	if r := do(s, fmt.Sprintf("Ga=t,f=100,o=z,S=%d,i=1;%s", len(pngData), b64(z))); r != okReply(1) {
		t.Fatalf("reply %q", r)
	}
	if r := do(s, fmt.Sprintf("Ga=t,f=100,o=z,S=%d,i=2;%s", ImageMax+1, b64(z))); r != errReply(2, "EFBIG") {
		t.Fatalf("a PNG of more than ImageMax once inflated was answered %q", r)
	}
	// S is kept only of a compressed PNG, where kitty needs it.
	do(s, "Ga=t,f=100,S=99,i=3;"+b64(pngData))
	do(s, "Ga=t,f=24,s=1,v=1,o=z,S=99,i=4;"+b64(deflate(pixels(1, 1))))
	l := s.List()
	if len(l) != 3 || l[0].PNGSize != uint32(len(pngData)) || l[1].PNGSize != 0 || l[2].PNGSize != 0 {
		t.Fatalf("kept %+v", l)
	}
}
