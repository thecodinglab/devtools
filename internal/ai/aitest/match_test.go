package aitest

import (
	"strings"
	"testing"
)

func TestANormalizedIdBindsOnFirstSightAndIsSubstitutedLater(t *testing.T) {
	b := NewBinder()

	// claude: the client's request id and message uuid bind to what the
	// driver chose; key order and number spelling do not matter.
	want := `{"type":"control_request","request_id":"req_0001","request":{"subtype":"initialize","n":1}}`
	got := `{"request":{"n":1.0,"subtype":"initialize"},"type":"control_request","request_id":"r-77"}`
	if err := b.Match([]byte(want), []byte(got)); err != nil {
		t.Fatal(err)
	}
	if v, ok := b.Bound("req_0001"); !ok || v != "r-77" {
		t.Fatalf("req_0001 is bound to %q, %v", v, ok)
	}
	err := b.Match([]byte(`{"uuid":"00000000-0000-4000-8000-000000000007"}`), []byte(`{"uuid":"u-1"}`))
	if err != nil {
		t.Fatal(err)
	}

	// A later harness line gets the bound values, inside longer strings
	// too for UUIDs, and keeps its key order; an id the harness chose binds
	// to itself.
	line := `{"type":"control_response","response":{"request_id":"req_0001","echo":["00000000-0000-4000-8000-000000000007"],"path":"/s/00000000-0000-4000-8000-000000000007.jsonl"},"session_id":"00000000-0000-4000-8000-000000000004"}`
	out, err := b.Substitute([]byte(line))
	if err != nil {
		t.Fatal(err)
	}
	wantOut := `{"type":"control_response","response":{"request_id":"r-77","echo":["u-1"],"path":"/s/u-1.jsonl"},"session_id":"00000000-0000-4000-8000-000000000004"}`
	if string(out) != wantOut {
		t.Fatalf("substituted\n %s\nwant\n %s", out, wantOut)
	}
	if v, _ := b.Bound("00000000-0000-4000-8000-000000000004"); v != "00000000-0000-4000-8000-000000000004" {
		t.Fatalf("the harness's session id is bound to %q, not itself", v)
	}
	// A line with nothing to replace comes back byte for byte.
	same := `{"b": 1, "a":"x"}`
	if out, _ := b.Substitute([]byte(same)); string(out) != same {
		t.Fatalf("an unchanged line was rewritten: %s", out)
	}

	// From now on the client is held to its bindings and to the harness's
	// ids; a failed match binds nothing.
	for _, c := range []struct{ want, got, says string }{
		{`{"request_id":"req_0001"}`, `{"request_id":"r-78"}`, `bound to "r-77"`},
		{`{"session_id":"00000000-0000-4000-8000-000000000004"}`, `{"session_id":"other"}`, "bound to"},
		{`{"a":"req_0009","b":"x"}`, `{"a":"r-77","b":"x"}`, "used for both"},
		{`{"a":"req_0010","b":"x"}`, `{"a":"fresh","b":"y"}`, `$.b: want "x"`},
		{`{"a":1}`, `{"a":1,"extra":true}`, `"extra" is not expected`},
		{`{"a":[1,2]}`, `{"a":[1]}`, "want 2 elements"},
		{`{"a":"req_0011"}`, `{"a":7}`, "want the id req_0011"},
	} {
		err := b.Match([]byte(c.want), []byte(c.got))
		if err == nil || !strings.Contains(err.Error(), c.says) {
			t.Errorf("Match(%s, %s) = %v, want an error saying %q", c.want, c.got, err, c.says)
		}
	}
	if _, ok := b.Bound("req_0010"); ok {
		t.Fatal("a failed match left a binding behind")
	}

	// codex: integer JSON-RPC ids live in two spaces. The client's
	// request 3 binds to the id it used, and the harness's answer to it
	// gets that id; the harness's own request 3 is another id.
	if err := b.Match([]byte(`{"id":3,"method":"turn/start","params":{}}`), []byte(`{"id":12,"method":"turn/start","params":{}}`)); err != nil {
		t.Fatal(err)
	}
	if out, _ := b.Substitute([]byte(`{"id":3,"result":{"turn":{}}}`)); string(out) != `{"id":12,"result":{"turn":{}}}` {
		t.Fatalf("the answer to the client's request: %s", out)
	}
	if out, _ := b.Substitute([]byte(`{"method":"item/tool/requestUserInput","id":3,"params":{}}`)); string(out) != `{"method":"item/tool/requestUserInput","id":3,"params":{}}` {
		t.Fatalf("the harness's own request: %s", out)
	}
	if err := b.Match([]byte(`{"id":3,"result":{"answers":{}}}`), []byte(`{"id":3,"result":{"answers":{}}}`)); err != nil {
		t.Fatalf("the client's answer to the harness's request 3: %v", err)
	}
	if err := b.Match([]byte(`{"id":3,"result":{}}`), []byte(`{"id":12,"result":{}}`)); err == nil {
		t.Fatal("the client answered the harness's request 3 with its own id 12")
	}
	if got := b.SubstituteText(`{"id":3,"method":"turn/interrupt","params":{"r":"req_0001"}}`); got != `{"id":12,"method":"turn/interrupt","params":{"r":"r-77"}}` {
		t.Fatalf("SubstituteText = %s", got)
	}
}
