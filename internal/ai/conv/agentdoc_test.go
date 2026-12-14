package conv

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"

	"devtools/internal/ai/harness"
)

func TestCutAgentKeepsADocWithinItsBoundsAndLeavesTheOriginalAlone(t *testing.T) {
	long := strings.Repeat("ü", 4<<10) // two bytes each: a cut may fall inside one
	doc := harness.AgentDoc{Title: long, State: harness.ItemRunning, Omitted: 2}
	for i := range harness.MaxAgentItems + 30 {
		doc.Items = append(doc.Items, harness.Item{ID: fmt.Sprint(i), Type: harness.ItemAgent, State: harness.ItemDone, Text: "made up"})
	}
	for range MaxAgentPhases + 5 {
		doc.Phases = append(doc.Phases, long)
	}
	for i := range harness.MaxWorkflowAgents + 5 {
		doc.Agents = append(doc.Agents, harness.WorkflowAgent{ID: fmt.Sprintf("w%d", i), Label: long, Phase: long, Type: long, Model: long,
			State: harness.ItemDone, Tokens: 10, Result: long, Err: long})
	}
	doc.Agents[1].ID = strings.Repeat("a", MaxAgentField+1)
	before := fmt.Sprint(doc)

	got := CutAgent(doc)
	if fmt.Sprint(doc) != before {
		t.Fatal("CutAgent changed the doc it was given")
	}
	if len(got.Items) != harness.MaxAgentItems || got.Items[0].ID != "30" || got.Omitted != 32 {
		t.Fatalf("the doc holds %d items from %s, omitted %d", len(got.Items), got.Items[0].ID, got.Omitted)
	}
	if len(got.Phases) != MaxAgentPhases || len(got.Agents) != harness.MaxWorkflowAgents {
		t.Fatalf("the doc holds %d phases and %d agents", len(got.Phases), len(got.Agents))
	}
	check := func(what, s string, n int) {
		t.Helper()
		if len(s) > n || len(s) < n-1 || !utf8.ValidString(s) {
			t.Fatalf("%s holds %d bytes, valid %v, want the first %d", what, len(s), utf8.ValidString(s), n)
		}
	}
	check("the title", got.Title, MaxAgentTitle)
	check("a phase", got.Phases[0], MaxAgentField)
	a := got.Agents[0]
	for what, s := range map[string]string{"a label": a.Label, "a phase of an agent": a.Phase, "a type": a.Type, "a model": a.Model} {
		check(what, s, MaxAgentField)
	}
	check("a result", a.Result, harness.MaxAgentLast)
	check("an error", a.Err, MaxAgentErr)
	if a.ID != "w0" || got.Agents[1].ID != "" || got.Agents[2].ID != "w2" || a.Tokens != 10 {
		t.Fatalf("the agents came as %q, %q, %q", a.ID, got.Agents[1].ID, got.Agents[2].ID)
	}

	// A doc as a harness returns it comes through as it was.
	small := harness.AgentDoc{Title: "t", State: harness.ItemDone, Items: doc.Items[:3], Phases: []string{"p"},
		Agents: []harness.WorkflowAgent{{ID: "w1", Label: "l", State: harness.ItemRunning}}}
	if got := CutAgent(small); !reflect.DeepEqual(got, small) {
		t.Fatalf("a doc within its bounds came as %+v", got)
	}
}

func TestFitCutsWhatAHarnessReportsOfASubagent(t *testing.T) {
	long := strings.Repeat("x", 100_000)
	it := harness.Item{ID: "toolu_1", Type: harness.ItemSubagent, State: harness.ItemRunning, Agent: long,
		Run: harness.AgentRun{Kind: harness.AgentTask, ID: long, Model: long, Last: "Grep", Tokens: 9}}
	got, cut := Fit(it, 2000)
	if !cut || jsonLen(got) > 2000 {
		t.Fatalf("Fit left %d bytes, cut %v", jsonLen(got), cut)
	}
	if got.Run.Kind != harness.AgentTask || got.Run.Tokens != 9 || got.Run.Last != "Grep" || !strings.HasPrefix(long, got.Agent) {
		t.Fatalf("Fit made %+v of the subagent", got.Run)
	}
	if it.Run.ID != long {
		t.Fatal("Fit changed the item it was given")
	}
}
