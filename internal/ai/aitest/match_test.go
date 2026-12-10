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
		{`{"request_id":"req_0009","b":"x"}`, `{"request_id":"r-77","b":"x"}`, "used for both"},
		{`{"request_id":"req_0010","b":"x"}`, `{"request_id":"fresh","b":"y"}`, `$.b: want "x"`},
		{`{"a":1}`, `{"a":1,"extra":true}`, `"extra" is not expected`},
		{`{"a":[1,2]}`, `{"a":[1]}`, "want 2 elements"},
		{`{"item_id":"req_0011"}`, `{"item_id":7}`, "want the id req_0011"},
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

func TestOnlyAFieldThatHoldsAnIdBinds(t *testing.T) {
	b := NewBinder()
	// A prompt that looks like an id is compared as it is.
	err := b.Match([]byte(`{"type":"user","message":{"content":"task_0001"},"uuid":"00000000-0000-4000-8000-000000000001"}`),
		[]byte(`{"type":"user","message":{"content":"different prompt"},"uuid":"u-1"}`))
	if err == nil || !strings.Contains(err.Error(), `$.message.content: want "task_0001", got "different prompt"`) {
		t.Fatalf("an id-shaped prompt matched another: %v", err)
	}
	if _, ok := b.Bound("task_0001"); ok {
		t.Fatal("an id-shaped prompt was bound")
	}
	if err := b.Match([]byte(`{"message":{"content":"task_0001"}}`), []byte(`{"message":{"content":"task_0001"}}`)); err != nil {
		t.Fatalf("the literal prompt: %v", err)
	}
	// Every field that holds an id, as the protocols spell it, binds.
	for _, k := range []string{"id", "request_id", "uuid", "threadId", "claudecode/toolUseId", "session_id", "user_message_uuids"} {
		if !idKey(k) {
			t.Errorf("%s does not hold an id", k)
		}
	}
	for _, k := range []string{"content", "text", "model", "command", "status", "path"} {
		if idKey(k) {
			t.Errorf("%s holds an id", k)
		}
	}
	// An id bound in an id field is replaced in any other field.
	if err := b.Match([]byte(`{"request_id":"req_0002","note":"req_0002"}`), []byte(`{"request_id":"r-2","note":"r-2"}`)); err != nil {
		t.Fatalf("a bound id outside an id field: %v", err)
	}
}

func TestAJSONRPCIdMustBeAnIntegerOrAString(t *testing.T) {
	want := `{"id":1,"method":"initialize","params":{}}`
	for _, id := range []string{`{}`, `[]`, `null`, `true`, `1.5`} {
		b := NewBinder()
		err := b.Match([]byte(want), []byte(`{"id":`+id+`,"method":"initialize","params":{}}`))
		if err == nil || !strings.Contains(err.Error(), "$.id: want an integer or a string") {
			t.Errorf("the id %s: %v", id, err)
		}
		if _, ok := b.Bound("client:1"); ok {
			t.Errorf("the id %s was bound", id)
		}
	}
	for _, id := range []string{`7`, `"r-7"`} {
		b := NewBinder()
		if err := b.Match([]byte(want), []byte(`{"id":`+id+`,"method":"initialize","params":{}}`)); err != nil {
			t.Errorf("the id %s: %v", id, err)
		}
	}
}

func TestAStringReferringToAnIdMatchesWhateverTheKeyOrder(t *testing.T) {
	got := `{"path":"/s/u-9.jsonl","uuid":"u-9"}`
	for _, want := range []string{
		`{"uuid":"00000000-0000-4000-8000-000000000009","path":"/s/00000000-0000-4000-8000-000000000009.jsonl"}`,
		`{"path":"/s/00000000-0000-4000-8000-000000000009.jsonl","uuid":"00000000-0000-4000-8000-000000000009"}`,
	} {
		b := NewBinder()
		if err := b.Match([]byte(want), []byte(got)); err != nil {
			t.Errorf("Match(%s): %v", want, err)
		}
		if v, _ := b.Bound("00000000-0000-4000-8000-000000000009"); v != "u-9" {
			t.Errorf("Match(%s) bound the uuid to %q", want, v)
		}
	}
	// A path that does not refer to the bound uuid still fails, and binds
	// nothing.
	b := NewBinder()
	err := b.Match([]byte(`{"path":"/s/00000000-0000-4000-8000-000000000009.jsonl","uuid":"00000000-0000-4000-8000-000000000009"}`),
		[]byte(`{"path":"/s/other.jsonl","uuid":"u-9"}`))
	if err == nil || !strings.Contains(err.Error(), `$.path: want "/s/u-9.jsonl"`) {
		t.Fatalf("a wrong path: %v", err)
	}
	if _, ok := b.Bound("00000000-0000-4000-8000-000000000009"); ok {
		t.Fatal("a failed match left a binding behind")
	}
}
