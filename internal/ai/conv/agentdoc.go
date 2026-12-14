package conv

import (
	"slices"

	"devtools/internal/ai/harness"
)

// The bounds of the strings of an AgentDoc as a view gets it (CutAgent).
// The doc comes from the harness's own storage, which devtools does not
// write: a workflow's names and an agent's error are whatever the harness
// wrote there, and a view draws each on a line or a few. An agent's id is
// for AgentReader.Agent's sub only, which a harness never makes longer
// than a few dozen bytes.
const (
	MaxAgentTitle  = 1 << 10 // the doc's title
	MaxAgentField  = 256     // an agent's id, label, phase, type and model; a phase's title
	MaxAgentErr    = 1 << 10 // an agent's error
	MaxAgentPhases = 100     // the phases of a workflow; the first are kept
)

// CutAgent returns doc made fit for a view: at most harness.MaxAgentItems
// items, the newest kept and those dropped before them counted in
// Omitted; at most harness.MaxWorkflowAgents agents and MaxAgentPhases
// phases, the first kept; the title, the phases and the strings of every
// agent cut at a UTF-8 boundary to the bounds above, an agent's Result to
// harness.MaxAgentLast. An agent's id longer than MaxAgentField is
// dropped rather than cut, since a cut id would name another agent or
// none: the view cannot open that agent's transcript. The host cuts what
// its harness returned (host's AgentReader), and the wire again what a
// host sent, so that a view gets the doc bounded whatever answered, as
// CutCompletions does for completions. The items themselves are passed on
// as they are; the wire cuts them to fit (wire.AgentReplyMsg). doc itself
// is not changed.
func CutAgent(doc harness.AgentDoc) harness.AgentDoc {
	doc.Omitted = max(doc.Omitted, 0)
	if n := len(doc.Items) - harness.MaxAgentItems; n > 0 {
		doc.Items = doc.Items[n:]
		doc.Omitted += n
	}
	doc.Items = slices.Clip(doc.Items)
	doc.Title = cutUTF8(doc.Title, MaxAgentTitle)
	if len(doc.Phases) > 0 {
		phases := slices.Clone(doc.Phases[:min(len(doc.Phases), MaxAgentPhases)])
		for i := range phases {
			phases[i] = cutUTF8(phases[i], MaxAgentField)
		}
		doc.Phases = phases
	}
	if len(doc.Agents) > 0 {
		agents := slices.Clone(doc.Agents[:min(len(doc.Agents), harness.MaxWorkflowAgents)])
		for i := range agents {
			a := &agents[i]
			if len(a.ID) > MaxAgentField {
				a.ID = ""
			}
			a.Label = cutUTF8(a.Label, MaxAgentField)
			a.Phase = cutUTF8(a.Phase, MaxAgentField)
			a.Type = cutUTF8(a.Type, MaxAgentField)
			a.Model = cutUTF8(a.Model, MaxAgentField)
			a.Result = cutUTF8(a.Result, harness.MaxAgentLast)
			a.Err = cutUTF8(a.Err, MaxAgentErr)
		}
		doc.Agents = agents
	}
	return doc
}
