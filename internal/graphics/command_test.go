package graphics

import (
	"bytes"
	"reflect"
	"strings"
	"testing"
)

func TestParseReadsEveryKeyOfAPlaceholderTransmit(t *testing.T) {
	c, err := Parse([]byte("Ga=T,t=d,f=24,o=z,i=4294967295,I=7,p=3,m=1,q=2,s=640,v=480,c=20,r=10,U=1,d=I,S=12,O=34;AAECAw=="))
	if err != nil {
		t.Fatal(err)
	}
	want := Command{
		Action: 'T', Medium: 'd', Format: 24, Compression: 'z', ID: 4294967295, Number: 7, Placement: 3,
		More: true, Quiet: 2, Width: 640, Height: 480, Cols: 20, Rows: 10, Virtual: true, Delete: 'I',
		Size: 12, Offset: 34, Payload: []byte{0, 1, 2, 3},
	}
	c.keys, want.keys = 0, 0
	if !equalCommand(c, want) {
		t.Fatalf("parsed %+v\nwant   %+v", c, want)
	}
	for _, k := range "atfoiIpmqsvcrUdSO" {
		if !mustParse(t, "Ga=T,t=d,f=24,o=z,i=1,I=7,p=3,m=1,q=2,s=640,v=480,c=20,r=10,U=1,d=I,S=12,O=34").Has(byte(k)) {
			t.Errorf("key %c is not reported present", k)
		}
	}

	// Absent keys take kitty's defaults, and are not present.
	d := mustParse(t, "G")
	if d.Action != 't' || d.Medium != 'd' || d.Format != 32 || d.Delete != 'a' || d.Quiet != 0 || d.Payload != nil {
		t.Fatalf("defaults %+v", d)
	}
	if d.Has('a') || d.Has('q') {
		t.Fatal("an absent key is reported present")
	}

	// A payload without its padding decodes as well.
	if p := mustParse(t, "Gi=1;AAECAw").Payload; !bytes.Equal(p, []byte{0, 1, 2, 3}) {
		t.Fatalf("unpadded payload %v", p)
	}
	// The keys of direct placements are read for form and not kept.
	if _, err := Parse([]byte("Ga=p,i=1,x=1,y=2,w=3,h=4,X=5,Y=6,C=1,z=-9,P=1,Q=2,H=-3,V=4")); err != nil {
		t.Fatalf("the keys of a direct placement: %v", err)
	}
	// A key given twice takes its last value.
	if c := mustParse(t, "Gi=1,i=2"); c.ID != 2 {
		t.Fatalf("i=1,i=2 gave %d", c.ID)
	}
}

func TestParseRefusesMalformedCommandsWithoutPanic(t *testing.T) {
	for _, s := range []string{
		"",
		"X",
		"a=q",
		"Ga",
		"Ga=",
		"G=1",
		"Gab=1",
		"G,",
		"Gi=1,",
		"Ga=qq",
		"Ga=x",
		"Ga=1",
		"Gt=x",
		"Gi=-1",
		"Gi=4294967296",
		"Gi=12345678901",
		"Gi=1a",
		"Gi=+1",
		"Gm=2",
		"Gq=3",
		"GU=2",
		"Gz=2147483648",
		"Gz=-",
		"G#=1",
		"G\x00=1",
		"Gk=1",
		"Gi=1;A",
		"Gi=1;AA=A",
		"Gi=1;AA===",
		"Gi=1;!!!!",
		"G" + strings.Repeat("i=1,", maxKeys) + "i=1",
	} {
		c, err := Parse([]byte(s))
		if err == nil {
			t.Errorf("%q parsed: %+v", s, c)
		}
		if c.Payload != nil {
			t.Errorf("%q: a refused command keeps a payload", s)
		}
	}
	// The keys read before a fault are kept, so a reply names the image.
	if c, err := Parse([]byte("Gi=9,q=1,a=nope")); err == nil || c.ID != 9 || c.Quiet != 1 {
		t.Fatalf("a fault after i=9: %+v, %v", c, err)
	}
	// As many keys as the bound allows parse.
	if _, err := Parse([]byte("G" + strings.TrimSuffix(strings.Repeat("i=1,", maxKeys), ","))); err != nil {
		t.Fatalf("%d keys: %v", maxKeys, err)
	}
}

func mustParse(t *testing.T, s string) Command {
	t.Helper()
	c, err := Parse([]byte(s))
	if err != nil {
		t.Fatalf("%q: %v", s, err)
	}
	return c
}

func equalCommand(a, b Command) bool { return reflect.DeepEqual(a, b) }

func TestParseTakesTheUsageHint(t *testing.T) {
	c := mustParse(t, "Ga=T,f=100,i=1,U=1,N=1")
	if !c.Has('N') || c.Action != 'T' || !c.Virtual {
		t.Fatalf("parsed %+v", c)
	}
	if _, err := Parse([]byte("Gi=1,N=x")); err == nil {
		t.Fatal("a usage hint that is not a number was taken")
	}
}
