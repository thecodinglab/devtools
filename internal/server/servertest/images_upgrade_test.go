package servertest_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"os"
	"slices"
	"testing"
	"time"

	"devtools/internal/handover"
	"devtools/internal/proto"
	"devtools/internal/proto/prototest"
	"devtools/internal/server"
	"devtools/internal/server/servertest"
	"devtools/internal/testkit"
)

func init() { testkit.RegisterHelper("kittyimage", helperKittyImage) }

// helperKittyImage transmits one image of a PNG signature and 100 bytes
// with a virtual placement (a=T,U=1,f=100,q=2), prints "ready" and reads
// its input until it ends.
func helperKittyImage(args []string) int {
	data := append([]byte("\x89PNG\r\n\x1a\n"), make([]byte, 100)...)
	os.Stdout.WriteString("\x1b_Ga=T,U=1,f=100,i=7,c=2,r=1,q=2;" + base64.StdEncoding.EncodeToString(data) + "\x1b\\")
	os.Stdout.WriteString("ready\r\n")
	io.Copy(io.Discard, os.Stdin)
	return 0
}

// The server writes the schema the negotiation chose: version 2 with the
// pane's images for a target that reads it, version 1 without them for a
// target that reads only that one, and the upgrade keeps the program
// either way.
func TestThePayloadCarriesThePanesImagesOnlyForATargetOfSchemaTwo(t *testing.T) {
	if !slices.Equal(server.LocalCheck(servertest.Version).Handover, []int{1, 2}) {
		t.Fatalf("upgrade-check lists %v, want [1 2]", server.LocalCheck(servertest.Version).Handover)
	}
	for _, c := range []struct {
		name   string
		reads  []int
		schema int
	}{{"a new target", []int{1, 2}, 2}, {"an old target", []int{1}, 1}} {
		t.Run(c.name, func(t *testing.T) {
			type seen struct {
				schema int
				images *handover.Section
			}
			got := make(chan seen, 1)
			dir := testkit.ShortTempDir(t)
			socket := servertest.Start(t, dir, servertest.WithLiveUpgrade(), servertest.WithHelper("kittyimage"),
				servertest.WithOptions(func(o *server.Options) {
					check, exec := o.Check, o.Exec
					o.Check = func(ctx context.Context, path string, args []string) ([]byte, error) {
						out, err := check(ctx, path, args)
						if err != nil || len(args) > 3 { // the sample: as it was
							return out, err
						}
						lc := server.LocalCheck(servertest.Version)
						lc.Handover = c.reads
						return json.Marshal(lc)
					}
					o.Exec = func(h *server.Handover) error {
						s := seen{schema: h.Data.Format()}
						if len(h.Header.Panes) == 1 {
							s.images = h.Header.Panes[0].Images
						}
						got <- s
						return exec(h)
					}
				}))
			cl := prototest.Dial(t, socket, prototest.Interactive())
			v := cl.View(proto.ViewSet{Dir: dir, Name: "work", Cols: 80, Rows: 24})
			cl.WaitFor(v.Panes[0], "ready")
			if _, r := upgradeNow(t, socket); !r.OK {
				t.Fatalf("server.upgrade: %s %s", r.Code, r.Text)
			}
			var s seen
			select {
			case s = <-got:
			case <-time.After(10 * time.Second):
				t.Fatal("no exec")
			}
			if s.schema != c.schema {
				t.Errorf("the payload is of schema %d, want %d", s.schema, c.schema)
			}
			switch {
			case c.schema == 1 && s.images != nil:
				t.Errorf("a payload of schema 1 carries images %+v", s.images)
			case c.schema == 2 && (s.images == nil || s.images.Format != handover.KittyImages || s.images.Len < 100):
				t.Errorf("a payload of schema 2 carries images %+v", s.images)
			}
			cl.WaitClosed()
			testkit.Eventually(t, 10*time.Second, "the upgrade completed", func() bool { return servertest.Upgrades(socket) == 1 })
			d := prototest.Dial(t, socket, prototest.Interactive())
			if st := d.State(); st.Panes[v.Panes[0]].State != proto.PaneRunning {
				t.Fatalf("the pane after the upgrade: %+v", st.Panes[v.Panes[0]])
			}
		})
	}
}
