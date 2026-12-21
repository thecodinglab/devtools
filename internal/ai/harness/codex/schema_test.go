package codex

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"devtools/internal/ai/harness"
	"devtools/internal/testkit/golden"
)

// The part of Codex's app-server schema the driver uses is committed under
// testdata/schema/<version>/ (section 4 of the plan, "Tests and protocol
// drift"). It is cut from the bundle Codex generates for itself:
//
//	codex app-server generate-json-schema --experimental --out "$(mktemp -d)"
//	go test ./internal/ai/harness/codex -run Schema -codex-schema <that dir> -update
//
// which checks the structs against the fresh bundle and writes, for every
// schema file the structs map to, its root and the definitions they reach,
// with every object cut to the properties the structs use, and methods.json,
// the methods of the bundle's request and notification lists the driver
// uses with the type of their params. Without the flag the test checks the
// structs against the committed subset, and that the subset is exactly what
// the cut would write, so it holds nothing the driver no longer uses.

var (
	schemaBundle  = flag.String("codex-schema", "", "check the wire structs against this bundle of codex app-server generate-json-schema --experimental; with -update, write the subset they use")
	schemaVersion = flag.String("codex-schema-version", TestedVersion, "the Codex version of the -codex-schema bundle, the directory the subset goes to")
)

// maxSchemaFile bounds a schema file the test reads; the largest of the
// 0.174.0 bundle is about 1 MB.
const maxSchemaFile = 16 << 20

// wireType is a wire struct and the schema type it is: a file of the
// bundle and, when not its root, a definition in it.
type wireType struct {
	value any
	file  string
}

// wireTypes maps every wire struct to its schema type. A struct may stand
// for several types (one response struct for thread/start and
// thread/resume); every one of them is checked.
var wireTypes = []wireType{
	{initializeParams{}, "v1/InitializeParams.json"},
	{initializeResponse{}, "v1/InitializeResponse.json"},
	{modelListParams{}, "v2/ModelListParams.json"},
	{modelListResponse{}, "v2/ModelListResponse.json"},
	{accountReadParams{}, "v2/GetAccountParams.json"},
	{accountReadResponse{}, "v2/GetAccountResponse.json"},
	{threadStartParams{}, "v2/ThreadStartParams.json"},
	{threadResumeParams{}, "v2/ThreadResumeParams.json"},
	{threadResponse{}, "v2/ThreadStartResponse.json"},
	{threadResponse{}, "v2/ThreadResumeResponse.json"},
	{threadForkParams{}, "v2/ThreadForkParams.json"},
	{threadResponse{}, "v2/ThreadForkResponse.json"},
	{threadRevertParams{}, "v2/ThreadRevertParams.json"},
	{emptyResponse{}, "v2/ThreadRevertResponse.json"},
	{reviewStartParams{}, "v2/ReviewStartParams.json"},
	{reviewStartResponse{}, "v2/ReviewStartResponse.json"},
	{turnStartParams{}, "v2/TurnStartParams.json"},
	{turnResponse{}, "v2/TurnStartResponse.json"},
	{turnSteerParams{}, "v2/TurnSteerParams.json"},
	{turnSteerResponse{}, "v2/TurnSteerResponse.json"},
	{turnInterruptParams{}, "v2/TurnInterruptParams.json"},
	{emptyResponse{}, "v2/TurnInterruptResponse.json"},
	{compactParams{}, "v2/ThreadCompactStartParams.json"},
	{emptyResponse{}, "v2/ThreadCompactStartResponse.json"},
	{threadListParams{}, "v2/ThreadListParams.json"},
	{threadListResponse{}, "v2/ThreadListResponse.json"},
	{threadSearchParams{}, "v2/ThreadSearchParams.json"},
	{threadSearchResponse{}, "v2/ThreadSearchResponse.json"},
	{threadReadParams{}, "v2/ThreadReadParams.json"},
	{threadReadResponse{}, "v2/ThreadReadResponse.json"},
	{threadTurnsParams{}, "v2/ThreadTurnsListParams.json"},
	{threadTurnsResponse{}, "v2/ThreadTurnsListResponse.json"},
	{threadStartedNote{}, "v2/ThreadStartedNotification.json"},
	{turnNote{}, "v2/TurnStartedNotification.json"},
	{turnNote{}, "v2/TurnCompletedNotification.json"},
	{itemNote{}, "v2/ItemStartedNotification.json"},
	{itemNote{}, "v2/ItemCompletedNotification.json"},
	{deltaNote{}, "v2/AgentMessageDeltaNotification.json"},
	{deltaNote{}, "v2/PlanDeltaNotification.json"},
	{deltaNote{}, "v2/CommandExecutionOutputDeltaNotification.json"},
	{deltaNote{}, "v2/FileChangeOutputDeltaNotification.json"},
	{deltaNote{}, "v2/ReasoningTextDeltaNotification.json"},
	{deltaNote{}, "v2/ReasoningSummaryTextDeltaNotification.json"},
	{diffNote{}, "v2/TurnDiffUpdatedNotification.json"},
	{planUpdatedNote{}, "v2/TurnPlanUpdatedNotification.json"},
	{compactedNote{}, "v2/ContextCompactedNotification.json"},
	{tokenUsageNote{}, "v2/ThreadTokenUsageUpdatedNotification.json"},
	{resolvedNote{}, "v2/ServerRequestResolvedNotification.json"},
	{errorNote{}, "v2/ErrorNotification.json"},
	{rateLimitsNote{}, "v2/AccountRateLimitsUpdatedNotification.json"},
	{statusNote{}, "v2/ThreadStatusChangedNotification.json"},
	{mcpStatusNote{}, "v2/McpServerStatusUpdatedNotification.json"},
	{userInputParams{}, "ToolRequestUserInputParams.json"},
	{userInputResponse{}, "ToolRequestUserInputResponse.json"},
	{commandApprovalParams{}, "CommandExecutionRequestApprovalParams.json"},
	{decisionResponse{}, "CommandExecutionRequestApprovalResponse.json"},
	{fileApprovalParams{}, "FileChangeRequestApprovalParams.json"},
	{decisionResponse{}, "FileChangeRequestApprovalResponse.json"},
	{permissionsApprovalParams{}, "PermissionsRequestApprovalParams.json"},
	{permissionsResponse{}, "PermissionsRequestApprovalResponse.json"},
	{applyPatchParams{}, "ApplyPatchApprovalParams.json"},
	{decisionResponse{}, "ApplyPatchApprovalResponse.json"},
	{execCommandParams{}, "ExecCommandApprovalParams.json"},
	{decisionResponse{}, "ExecCommandApprovalResponse.json"},
	{elicitationParams{}, "McpServerElicitationRequestParams.json"},
	{elicitationResponse{}, "McpServerElicitationRequestResponse.json"},
	{rpcError{}, "JSONRPCErrorError.json"},
	{fuzzySearchParams{}, "FuzzyFileSearchParams.json"},
	{fuzzySearchResponse{}, "FuzzyFileSearchResponse.json"},
}

// The methods the driver uses, by the list of the bundle they are in, with
// the type of their params; "" is a method whose params it does not read.
var (
	clientRequests = map[string]string{
		methodInitialize: "InitializeParams", methodModelList: "ModelListParams", methodAccountRead: "GetAccountParams",
		methodThreadStart: "ThreadStartParams", methodThreadResume: "ThreadResumeParams", methodTurnStart: "TurnStartParams",
		methodThreadFork: "ThreadForkParams", methodThreadRevert: "ThreadRevertParams", methodReviewStart: "ReviewStartParams",
		methodTurnSteer: "TurnSteerParams", methodTurnInterrupt: "TurnInterruptParams", methodCompact: "ThreadCompactStartParams",
		methodThreadList: "ThreadListParams", methodThreadSearch: "ThreadSearchParams", methodThreadRead: "ThreadReadParams",
		methodThreadTurns: "ThreadTurnsListParams", methodFuzzySearch: "FuzzyFileSearchParams",
	}
	clientNotifications = map[string]string{methodInitialized: ""}
	serverRequests      = map[string]string{
		requestUserInput: "ToolRequestUserInputParams", requestCommandApproval: "CommandExecutionRequestApprovalParams",
		requestFileApproval: "FileChangeRequestApprovalParams", requestPermissions: "PermissionsRequestApprovalParams",
		requestApplyPatch: "ApplyPatchApprovalParams", requestExecCommand: "ExecCommandApprovalParams",
		requestElicitation: "McpServerElicitationRequestParams",
	}
	serverNotifications = func() map[string]string {
		m := map[string]string{
			noteThreadStarted: "ThreadStartedNotification", noteThreadStatus: "ThreadStatusChangedNotification",
			noteTurnStarted: "TurnStartedNotification", noteTurnCompleted: "TurnCompletedNotification",
			noteTurnDiff: "TurnDiffUpdatedNotification", noteItemStarted: "ItemStartedNotification",
			notePlanUpdated: "TurnPlanUpdatedNotification", noteCompacted: "ContextCompactedNotification",
			noteItemCompleted: "ItemCompletedNotification", noteAgentDelta: "AgentMessageDeltaNotification",
			notePlanDelta: "PlanDeltaNotification", noteCommandDelta: "CommandExecutionOutputDeltaNotification",
			noteFileChangeDelta: "FileChangeOutputDeltaNotification", noteReasoningDelta: "ReasoningTextDeltaNotification",
			noteSummaryDelta: "ReasoningSummaryTextDeltaNotification", noteTokenUsage: "ThreadTokenUsageUpdatedNotification",
			noteRequestResolved: "ServerRequestResolvedNotification", noteError: "ErrorNotification",
			noteMCPStatus: "McpServerStatusUpdatedNotification", noteRateLimits: "AccountRateLimitsUpdatedNotification",
		}
		for _, n := range ignoredNotes {
			m[n] = ""
		}
		return m
	}()
)

// methodLists names the method lists of the bundle and the methods of each
// the driver uses.
var methodLists = []struct {
	file    string
	methods map[string]string
}{
	{"ClientRequest.json", clientRequests},
	{"ClientNotification.json", clientNotifications},
	{"ServerRequest.json", serverRequests},
	{"ServerNotification.json", serverNotifications},
}

func TestTheStructsConformToTheCodexSchema(t *testing.T) {
	dir := filepath.Join("testdata", "schema", TestedVersion)
	if *schemaBundle != "" {
		dir = *schemaBundle
	}
	c := newChecker(t, dir)
	for _, w := range wireTypes {
		c.checkType(w.file, "", c.root(w.file), reflect.TypeOf(w.value), w.file)
	}
	for _, v := range sentValues(t) {
		c.validate(v.file, "", c.root(v.file), v.value, v.file)
	}
	methods := c.methods(dir)
	for _, e := range c.errs {
		t.Error(e)
	}
	if t.Failed() {
		return
	}
	out := c.subset(methods)
	target := filepath.Join("testdata", "schema", *schemaVersion)
	if *schemaBundle != "" && golden.Updating() {
		if err := os.RemoveAll(target); err != nil {
			t.Fatal(err)
		}
		for _, name := range slices.Sorted(maps.Keys(out)) {
			path := filepath.Join(target, name)
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, out[name], 0o644); err != nil {
				t.Fatal(err)
			}
		}
		return
	}
	if *schemaBundle != "" {
		return
	}
	// The committed subset is what the cut writes, and nothing more.
	var have []string
	filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			rel, _ := filepath.Rel(dir, path)
			have = append(have, filepath.ToSlash(rel))
		}
		return nil
	})
	if want := slices.Sorted(maps.Keys(out)); !slices.Equal(have, want) {
		t.Errorf("the committed schema holds %q, the structs use %q", have, want)
	}
	for name, b := range out {
		got, _ := readBounded(filepath.Join(dir, name))
		if !bytes.Equal(got, b) {
			t.Errorf("%s holds more or other than the structs use; cut it again from a bundle with -codex-schema and -update", name)
		}
	}
}

// TestTheFuzzyFileSearchStructsMatchTheSchemaOf0174 holds the structs of
// fuzzyFileSearch, the request of Complete, to the files cut from 0.174.0's
// experimental schema, and the request itself to the method list. The
// conformance test above covers them along with every other struct; this
// one says so by name, and checks that a whole answer, with the fields the
// driver does not read, decodes.
func TestTheFuzzyFileSearchStructsMatchTheSchemaOf0174(t *testing.T) {
	dir := filepath.Join("testdata", "schema", "0.174.0")
	c := newChecker(t, dir)
	params, response := "FuzzyFileSearchParams.json", "FuzzyFileSearchResponse.json"
	c.checkType(params, "", c.root(params), reflect.TypeOf(fuzzySearchParams{}), params)
	c.checkType(response, "", c.root(response), reflect.TypeOf(fuzzySearchResponse{}), response)
	// The driver sends no token, a null; a token is valid as well.
	token := "t"
	c.validate(params, "", c.root(params), fuzzySearchParams{Query: "ma", Roots: []string{"/w"}}, params)
	c.validate(params, "", c.root(params), fuzzySearchParams{Query: "ma", Roots: []string{"/w"}, CancellationToken: &token}, params)
	b, err := readBounded(filepath.Join(dir, "methods.json"))
	if err != nil {
		t.Fatal(err)
	}
	var methods map[string]map[string]string
	if err := json.Unmarshal(b, &methods); err != nil {
		t.Fatal(err)
	}
	if got := methods["ClientRequest.json"][methodFuzzySearch]; got != "FuzzyFileSearchParams" {
		t.Errorf("methods.json gives %s the params %q", methodFuzzySearch, got)
	}
	if !slices.ContainsFunc(wireTypes, func(w wireType) bool { return w.file == params }) ||
		!slices.ContainsFunc(wireTypes, func(w wireType) bool { return w.file == response }) {
		t.Error("the conformance test does not cover fuzzyFileSearch")
	}
	for _, e := range c.errs {
		t.Error(e)
	}
	var r fuzzySearchResponse
	whole := `{"files":[{"root":"/w","path":"cmd/main.go","file_name":"main.go","match_type":"file","score":88,"indices":[4,5,6,7]}]}`
	if err := json.Unmarshal([]byte(whole), &r); err != nil || len(r.Files) != 1 ||
		r.Files[0] != (fuzzyMatch{Root: "/w", Path: "cmd/main.go", MatchType: "file", Score: 88}) {
		t.Fatalf("a whole answer decodes to %+v, %v", r, err)
	}
}

// sentValue is a value the driver sends, held against its schema type by
// value: an enum, a required property and a closed object are checked too.
type sentValue struct {
	value any
	file  string
}

// sentValues returns what the driver sends, made the way it makes them.
func sentValues(t *testing.T) []sentValue {
	t.Helper()
	cfg, err := threadConfig(everyOption.MCP, everyOption.Effort)
	if err != nil {
		t.Fatal(err)
	}
	cursor := "page2"
	in := harness.Input{Text: "look", Images: []harness.Image{{Path: "/w/a.png"}}}
	turn := turnStartParams{
		ThreadID: "t", Input: userInputs(in), Model: "gpt-6-luna", Effort: "low",
		ApprovalPolicy: approvalNever, SandboxPolicy: sandboxPolicy{Type: sandboxPolicyFull},
	}
	question := &openRequest{kind: harness.RequestQuestion, questions: []harness.Question{{ID: "q"}}}
	answer, err := question.answer(harness.Answer{Answers: map[string][]string{"q": {"Go"}}})
	if err != nil {
		t.Fatal(err)
	}
	permissions := &openRequest{kind: harness.RequestApproval, method: requestPermissions, decisions: permissionDecisions,
		asked: json.RawMessage(`{"network":{"enabled":true}}`)}
	granted, err := permissions.answer(harness.Answer{Decision: "accept"})
	if err != nil {
		t.Fatal(err)
	}
	return []sentValue{
		{testDriver().initializeParams(), "v1/InitializeParams.json"},
		{modelListParams{}, "v2/ModelListParams.json"},
		{modelListParams{Cursor: &cursor}, "v2/ModelListParams.json"},
		{accountReadParams{}, "v2/GetAccountParams.json"},
		{threadStartParams{Cwd: "/w", Model: "m", Config: cfg, ApprovalPolicy: approvalNever, Sandbox: sandboxReadOnly}, "v2/ThreadStartParams.json"},
		{threadStartParams{Cwd: "/w", Config: cfg, ApprovalPolicy: approvalNever, Sandbox: sandboxReadOnly,
			DeveloperInstructions: harness.Options{Instructions: "Use the devtools tools.", Preamble: []harness.Item{{Type: harness.ItemUser, Text: "hi"}}, From: harness.Claude}.StartInstructions()},
			"v2/ThreadStartParams.json"},
		{threadResumeParams{ThreadID: "t", Cwd: "/w", Model: "m", Config: cfg, ApprovalPolicy: approvalNever, Sandbox: sandboxFullAccess, ExcludeTurns: true}, "v2/ThreadResumeParams.json"},
		{threadForkParams{ThreadID: "t", Cwd: "/w", Model: "m", Config: cfg, ApprovalPolicy: approvalNever, Sandbox: sandboxFullAccess, ExcludeTurns: true}, "v2/ThreadForkParams.json"},
		{threadForkParams{ThreadID: "t", ApprovalPolicy: approvalNever, Sandbox: sandboxFullAccess, ExcludeTurns: true}, "v2/ThreadForkParams.json"},
		{threadRevertParams{ThreadID: "t", BeforeTurnID: "u"}, "v2/ThreadRevertParams.json"},
		{reviewStartParams{ThreadID: "t", Target: reviewTarget{Type: reviewBaseBranch, Branch: "main"}, Delivery: reviewInline}, "v2/ReviewStartParams.json"},
		{reviewStartParams{ThreadID: "t", Target: reviewTarget{Type: reviewUncommitted}, Delivery: reviewInline}, "v2/ReviewStartParams.json"},
		{reviewStartParams{ThreadID: "t", Target: reviewTarget{Type: reviewCustom, Instructions: "Look at the locking."}, Delivery: reviewInline}, "v2/ReviewStartParams.json"},
		{turn, "v2/TurnStartParams.json"},
		{turnSteerParams{ThreadID: "t", ExpectedTurnID: "u", Input: userInputs(harness.Input{Text: "also"})}, "v2/TurnSteerParams.json"},
		{turnInterruptParams{ThreadID: "t", TurnID: "u"}, "v2/TurnInterruptParams.json"},
		{compactParams{ThreadID: "t"}, "v2/ThreadCompactStartParams.json"},
		{threadListParams{Limit: threadPage}, "v2/ThreadListParams.json"},
		{threadListParams{Cwd: "/w", SearchTerm: "fix", Limit: 1, Cursor: &cursor}, "v2/ThreadListParams.json"},
		{threadSearchParams{SearchTerm: "fix", Limit: threadPage}, "v2/ThreadSearchParams.json"},
		{threadSearchParams{SearchTerm: "fix", Limit: 1, Cursor: &cursor}, "v2/ThreadSearchParams.json"},
		{threadReadParams{ThreadID: "t"}, "v2/ThreadReadParams.json"},
		{threadTurnsParams{ThreadID: "t", Limit: readTurnPage, SortDirection: sortAscending, ItemsView: itemsFull}, "v2/ThreadTurnsListParams.json"},
		{threadTurnsParams{ThreadID: "t", Limit: 1, SortDirection: sortAscending, ItemsView: itemsNotLoaded, Cursor: &cursor}, "v2/ThreadTurnsListParams.json"},
		{answer, "ToolRequestUserInputResponse.json"},
		{decisionResponse{Decision: json.RawMessage(`"acceptForSession"`)}, "CommandExecutionRequestApprovalResponse.json"},
		{decisionResponse{Decision: json.RawMessage(`{"acceptWithExecpolicyAmendment":{"execpolicy_amendment":["rm"]}}`)}, "CommandExecutionRequestApprovalResponse.json"},
		{decisionResponse{Decision: json.RawMessage(`"cancel"`)}, "FileChangeRequestApprovalResponse.json"},
		{granted, "PermissionsRequestApprovalResponse.json"},
		{decisionResponse{Decision: json.RawMessage(`"approved_for_session"`)}, "ApplyPatchApprovalResponse.json"},
		{decisionResponse{Decision: json.RawMessage(`"abort"`)}, "ExecCommandApprovalResponse.json"},
		{elicitationResponse{Action: "accept", Content: json.RawMessage(`{"name":"x"}`)}, "McpServerElicitationRequestResponse.json"},
		{elicitationResponse{Action: "decline"}, "McpServerElicitationRequestResponse.json"},
		{rpcError{Code: codeMethodNotFound, Message: "no"}, "JSONRPCErrorError.json"},
		{fuzzySearchParams{Query: "src", Roots: []string{"/w"}}, "FuzzyFileSearchParams.json"},
	}
}

func readBounded(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxSchemaFile+1))
	if err == nil && len(b) > maxSchemaFile {
		err = fmt.Errorf("%s: longer than %d bytes", path, maxSchemaFile)
	}
	return b, err
}

// checker walks the wire structs and the values the driver sends along the
// schema, collects what does not conform, and records what it used:
// the properties of every object node by its JSON pointer, and the
// definitions it reached, per file.
type checker struct {
	t     *testing.T
	dir   string
	files map[string]any
	props map[string]map[string]map[string]bool // file, object pointer, property
	defs  map[string]map[string]bool            // file, definition
	whole map[string]map[string]bool            // file, pointer of a node kept whole
	errs  []string
}

func newChecker(t *testing.T, dir string) *checker {
	return &checker{
		t: t, dir: dir, files: map[string]any{},
		props: map[string]map[string]map[string]bool{}, defs: map[string]map[string]bool{}, whole: map[string]map[string]bool{},
	}
}

func (c *checker) errorf(format string, args ...any) {
	c.errs = append(c.errs, fmt.Sprintf(format, args...))
}

// root loads a schema file and returns its root.
func (c *checker) root(file string) any {
	if n, ok := c.files[file]; ok {
		return n
	}
	b, err := readBounded(filepath.Join(c.dir, filepath.FromSlash(file)))
	if err != nil {
		c.t.Fatalf("the schema %s: %v", file, err)
	}
	var n any
	if err := json.Unmarshal(b, &n); err != nil {
		c.t.Fatalf("the schema %s: %v", file, err)
	}
	c.files[file] = n
	if c.defs[file] == nil {
		c.defs[file], c.props[file], c.whole[file] = map[string]bool{}, map[string]map[string]bool{}, map[string]bool{}
	}
	return n
}

// deref follows a $ref of node, which names a definition of the same
// file, and records the definition. It returns the node and its pointer.
func (c *checker) deref(file, ptr string, n any) (string, any) {
	for range 16 {
		m, ok := n.(map[string]any)
		if !ok {
			return ptr, n
		}
		ref, ok := m["$ref"].(string)
		if !ok {
			return ptr, n
		}
		name, ok := strings.CutPrefix(ref, "#/definitions/")
		if !ok {
			c.errorf("%s%s: the reference %s is not to a definition", file, ptr, ref)
			return ptr, true
		}
		defs, _ := c.root(file).(map[string]any)["definitions"].(map[string]any)
		def, ok := defs[name]
		if !ok {
			c.errorf("%s%s: no definition %s", file, ptr, name)
			return ptr, true
		}
		c.defs[file][name] = true
		ptr, n = "/definitions/"+escape(name), def
	}
	return ptr, n
}

func escape(name string) string {
	return strings.ReplaceAll(strings.ReplaceAll(name, "~", "~0"), "/", "~1")
}

// alternatives returns the anyOf, oneOf and allOf members of a node, each
// with its pointer, the null alternatives left out.
func alternatives(ptr string, m map[string]any) (ptrs []string, nodes []any) {
	for _, k := range []string{"anyOf", "oneOf", "allOf"} {
		l, _ := m[k].([]any)
		for i, alt := range l {
			if am, ok := alt.(map[string]any); ok && am["type"] == "null" && len(am) == 1 {
				continue
			}
			ptrs = append(ptrs, ptr+"/"+k+"/"+strconv.Itoa(i))
			nodes = append(nodes, alt)
		}
	}
	return ptrs, nodes
}

// types returns the JSON types a node allows, from its type, or from its
// enum or properties when it has none.
func types(m map[string]any) []string {
	switch v := m["type"].(type) {
	case string:
		return []string{v}
	case []any:
		var out []string
		for _, x := range v {
			s, _ := x.(string)
			out = append(out, s)
		}
		return out
	}
	if e, ok := m["enum"].([]any); ok && len(e) > 0 {
		if _, ok := e[0].(string); ok {
			return []string{"string"}
		}
	}
	if _, ok := m["properties"]; ok {
		return []string{"object"}
	}
	return nil
}

var rawMessage = reflect.TypeOf(json.RawMessage(nil))

// checkType checks that the Go type t fits the schema node n at ptr in
// file. A json.RawMessage or an interface takes anything; its node is kept
// whole.
func (c *checker) checkType(file, ptr string, n any, t reflect.Type, path string) {
	if t == rawMessage || t.Kind() == reflect.Interface {
		c.keepWhole(file, ptr, n)
		return
	}
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	ptr, n = c.deref(file, ptr, n)
	m, ok := n.(map[string]any)
	if !ok {
		return // true: anything
	}
	if t.Kind() == reflect.Struct {
		c.checkStruct(file, ptr, m, t, path)
		return
	}
	alts, altNodes := alternatives(ptr, m)
	ts := types(m)
	if len(ts) == 0 && len(alts) > 0 {
		// Any member that fits will do; every member is walked, so that
		// all of them are kept.
		var best []string
		for i := range alts {
			saved := c.errs
			c.errs = nil
			c.checkType(file, alts[i], altNodes[i], t, path)
			errs := c.errs
			c.errs = saved
			if len(errs) == 0 {
				best = nil
				for j := i + 1; j < len(alts); j++ {
					saved := c.errs
					c.checkType(file, alts[j], altNodes[j], t, path)
					c.errs = saved
				}
				return
			}
			if best == nil {
				best = errs
			}
		}
		c.errs = append(c.errs, best...)
		return
	}
	if len(ts) == 0 {
		return // no type: anything
	}
	want := map[reflect.Kind][]string{
		reflect.String: {"string"}, reflect.Bool: {"boolean"},
		reflect.Int: {"integer"}, reflect.Int32: {"integer"}, reflect.Int64: {"integer"},
		reflect.Uint32: {"integer"}, reflect.Uint64: {"integer"},
		reflect.Float64: {"number", "integer"},
		reflect.Slice:   {"array"}, reflect.Map: {"object"},
	}[t.Kind()]
	if !slices.ContainsFunc(want, func(w string) bool { return slices.Contains(ts, w) }) {
		c.errorf("%s: a Go %s, the schema (%s%s) says %v", path, t, file, ptr, ts)
		return
	}
	switch t.Kind() {
	case reflect.Slice:
		if items, ok := m["items"]; ok {
			c.checkType(file, ptr+"/items", items, t.Elem(), path+"[]")
		}
	case reflect.Map:
		if ap, ok := m["additionalProperties"].(map[string]any); ok {
			c.checkType(file, ptr+"/additionalProperties", ap, t.Elem(), path+"{}")
		}
	}
}

// checkStruct checks that every field of a struct is a property of the
// object node, or of one of its members, and fits it in each.
func (c *checker) checkStruct(file, ptr string, m map[string]any, t reflect.Type, path string) {
	if ts := types(m); len(ts) > 0 && !slices.Contains(ts, "object") {
		c.errorf("%s: a Go struct, the schema (%s%s) says %v", path, file, ptr, ts)
		return
	}
	for i := range t.NumField() {
		f := t.Field(i)
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		if !f.IsExported() && name == "" || name == "-" {
			continue
		}
		if name == "" {
			name = f.Name
		}
		cands := c.property(file, ptr, m, name)
		if len(cands) == 0 {
			c.errorf("%s.%s: no property %q in the schema (%s%s)", path, name, name, file, ptr)
			continue
		}
		// A struct that flattens a union (threadItem) holds a field of
		// several members, of a type that may differ by member; it must
		// fit one of them.
		var first []string
		fits := false
		for _, p := range cands {
			saved := c.errs
			c.errs = nil
			c.checkType(file, p.ptr, p.node, f.Type, path+"."+name)
			if len(c.errs) == 0 {
				fits = true
			} else if first == nil {
				first = c.errs
			}
			c.errs = saved
		}
		if !fits {
			c.errs = append(c.errs, first...)
		}
	}
}

type candidate struct {
	ptr  string
	node any
}

// property returns the schema nodes of a property of an object node: its
// own, and those of its members, and records each as used.
func (c *checker) property(file, ptr string, m map[string]any, name string) []candidate {
	var out []candidate
	if props, ok := m["properties"].(map[string]any); ok {
		if p, ok := props[name]; ok {
			c.use(file, ptr, name)
			out = append(out, candidate{ptr + "/properties/" + escape(name), p})
		}
	}
	alts, nodes := alternatives(ptr, m)
	for i := range alts {
		aptr, an := c.deref(file, alts[i], nodes[i])
		if am, ok := an.(map[string]any); ok {
			out = append(out, c.property(file, aptr, am, name)...)
		}
	}
	return out
}

func (c *checker) use(file, ptr, name string) {
	if c.props[file][ptr] == nil {
		c.props[file][ptr] = map[string]bool{}
	}
	c.props[file][ptr][name] = true
}

// keepWhole records a node, and everything it reaches, as used.
func (c *checker) keepWhole(file, ptr string, n any) {
	if c.whole[file][ptr] {
		return
	}
	c.whole[file][ptr] = true
	switch v := n.(type) {
	case map[string]any:
		if ref, ok := v["$ref"].(string); ok {
			dptr, def := c.deref(file, ptr, map[string]any{"$ref": ref})
			c.keepWhole(file, dptr, def)
		}
		for k, x := range v {
			switch k {
			case "properties":
				props, _ := x.(map[string]any)
				for name, p := range props {
					c.use(file, ptr, name)
					c.keepWhole(file, ptr+"/properties/"+escape(name), p)
				}
			case "definitions", "$ref":
			default:
				c.keepWhole(file, ptr+"/"+escape(k), x)
			}
		}
	case []any:
		for i, x := range v {
			c.keepWhole(file, ptr+"/"+strconv.Itoa(i), x)
		}
	}
}

// validate checks a value the driver sends against its schema node: its
// JSON types, enums, minimum lengths, required properties and closed
// objects.
func (c *checker) validate(file, ptr string, n any, v any, path string) {
	b, err := json.Marshal(v)
	if err != nil {
		c.errorf("%s: %v", path, err)
		return
	}
	var j any
	json.Unmarshal(b, &j)
	if errs := c.valid(file, ptr, n, j, path); len(errs) > 0 {
		c.errs = append(c.errs, errs...)
	}
}

func (c *checker) valid(file, ptr string, n any, v any, path string) []string {
	ptr, n = c.deref(file, ptr, n)
	m, ok := n.(map[string]any)
	if !ok {
		return nil
	}
	fail := func(format string, args ...any) []string {
		return []string{fmt.Sprintf("%s: ", path) + fmt.Sprintf(format, args...) + fmt.Sprintf(" (%s%s)", file, ptr)}
	}
	if e, ok := m["enum"].([]any); ok && !slices.ContainsFunc(e, func(x any) bool { return reflect.DeepEqual(x, v) }) {
		return fail("%v is not one of %v", v, e)
	}
	if l, ok := m["allOf"].([]any); ok {
		for i, alt := range l {
			if errs := c.valid(file, ptr+"/allOf/"+strconv.Itoa(i), alt, v, path); errs != nil {
				return errs
			}
		}
	}
	for _, k := range []string{"anyOf", "oneOf"} {
		l, ok := m[k].([]any)
		if !ok {
			continue
		}
		var first []string
		fits := false
		for i, alt := range l {
			errs := c.valid(file, ptr+"/"+k+"/"+strconv.Itoa(i), alt, v, path)
			if errs == nil {
				fits = true
			} else if first == nil {
				first = errs
			}
		}
		if !fits {
			return first
		}
	}
	ts := types(m)
	if len(ts) > 0 && !slices.Contains(ts, jsonType(v)) && !(jsonType(v) == "integer" && slices.Contains(ts, "number")) {
		return fail("a %s, the schema says %v", jsonType(v), ts)
	}
	switch x := v.(type) {
	case string:
		if min, ok := m["minLength"].(float64); ok && float64(len(x)) < min {
			return fail("%q is shorter than %v", x, min)
		}
	case []any:
		if items, ok := m["items"]; ok {
			for i, e := range x {
				if errs := c.valid(file, ptr+"/items", items, e, fmt.Sprintf("%s[%d]", path, i)); errs != nil {
					return errs
				}
			}
		}
	case map[string]any:
		props, _ := m["properties"].(map[string]any)
		req, _ := m["required"].([]any)
		for _, r := range req {
			if _, ok := x[r.(string)]; !ok {
				return fail("the required property %q is missing", r)
			}
		}
		for k, e := range x {
			if p, ok := props[k]; ok {
				c.use(file, ptr, k)
				if errs := c.valid(file, ptr+"/properties/"+escape(k), p, e, path+"."+k); errs != nil {
					return errs
				}
				continue
			}
			switch ap := m["additionalProperties"].(type) {
			case bool:
				if !ap {
					return fail("the property %q is not allowed", k)
				}
			case map[string]any:
				if errs := c.valid(file, ptr+"/additionalProperties", ap, e, path+"."+k); errs != nil {
					return errs
				}
			}
		}
	}
	return nil
}

func jsonType(v any) string {
	switch x := v.(type) {
	case nil:
		return "null"
	case bool:
		return "boolean"
	case float64:
		if x == float64(int64(x)) {
			return "integer"
		}
		return "number"
	case string:
		return "string"
	case []any:
		return "array"
	}
	return "object"
}

// methods checks the methods the driver uses against the method lists of
// the bundle, or of the committed methods.json, and returns them with the
// type of their params, by list.
func (c *checker) methods(dir string) map[string]map[string]string {
	have := map[string]map[string]string{}
	if *schemaBundle != "" {
		for _, l := range methodLists {
			have[l.file] = bundleMethods(c.t, filepath.Join(dir, l.file))
		}
	} else {
		b, err := readBounded(filepath.Join(dir, "methods.json"))
		if err != nil {
			c.t.Fatal(err)
		}
		if err := json.Unmarshal(b, &have); err != nil {
			c.t.Fatalf("methods.json: %v", err)
		}
	}
	out := map[string]map[string]string{}
	for _, l := range methodLists {
		out[l.file] = map[string]string{}
		for _, method := range slices.Sorted(maps.Keys(l.methods)) {
			params, ok := have[l.file][method]
			if !ok {
				c.errorf("%s lists no method %s", l.file, method)
				continue
			}
			if want := l.methods[method]; want != "" && params != want {
				c.errorf("%s: the params of %s are %s, the driver reads %s", l.file, method, params, want)
			}
			out[l.file][method] = params
		}
	}
	return out
}

// bundleMethods reads a method list of the bundle: a oneOf of messages,
// each with its method as an enum of one and its params as a reference.
func bundleMethods(t *testing.T, path string) map[string]string {
	t.Helper()
	b, err := readBounded(path)
	if err != nil {
		t.Fatal(err)
	}
	var list struct {
		OneOf []struct {
			Properties struct {
				Method struct {
					Enum []string `json:"enum"`
				} `json:"method"`
				Params struct {
					Ref string `json:"$ref"`
				} `json:"params"`
			} `json:"properties"`
		} `json:"oneOf"`
	}
	if err := json.Unmarshal(b, &list); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	out := map[string]string{}
	for _, m := range list.OneOf {
		for _, e := range m.Properties.Method.Enum {
			out[e] = strings.TrimPrefix(m.Properties.Params.Ref, "#/definitions/")
		}
	}
	return out
}

// subset returns the files of the subset the structs use: every schema
// file cut to what was used, and methods.json. A definition a kept node
// still refers to is kept whole, until none is missing.
func (c *checker) subset(methods map[string]map[string]string) map[string][]byte {
	out := map[string][]byte{}
	for file := range c.files {
		var cut any
		for {
			cut = c.cut(file, "", c.files[file])
			missing := false
			for _, name := range refs(cut) {
				if !c.defs[file][name] {
					missing = true
					dptr, def := c.deref(file, "", map[string]any{"$ref": "#/definitions/" + name})
					c.keepWhole(file, dptr, def)
				}
			}
			if !missing {
				break
			}
		}
		out[file] = encodeSchema(c.t, cut)
	}
	out["methods.json"] = encodeSchema(c.t, methods)
	return out
}

// cut returns a node with the definitions not reached and the properties
// not used left out.
func (c *checker) cut(file, ptr string, n any) any {
	switch v := n.(type) {
	case map[string]any:
		out := map[string]any{}
		for k, x := range v {
			switch {
			case k == "definitions" && ptr == "":
				defs := map[string]any{}
				for name, d := range x.(map[string]any) {
					if c.defs[file][name] {
						defs[name] = c.cut(file, "/definitions/"+escape(name), d)
					}
				}
				if len(defs) > 0 {
					out[k] = defs
				}
			case k == "properties":
				props := map[string]any{}
				if pm, ok := x.(map[string]any); ok {
					for name, p := range pm {
						if c.props[file][ptr][name] {
							props[name] = c.cut(file, ptr+"/properties/"+escape(name), p)
						}
					}
				}
				out[k] = props
			default:
				out[k] = c.cut(file, ptr+"/"+escape(k), x)
			}
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, x := range v {
			out[i] = c.cut(file, ptr+"/"+strconv.Itoa(i), x)
		}
		return out
	}
	return n
}

// refs returns the definitions a node refers to.
func refs(n any) []string {
	var out []string
	var walk func(any)
	walk = func(n any) {
		switch v := n.(type) {
		case map[string]any:
			if r, ok := v["$ref"].(string); ok {
				out = append(out, strings.TrimPrefix(r, "#/definitions/"))
			}
			for _, x := range v {
				walk(x)
			}
		case []any:
			for _, x := range v {
				walk(x)
			}
		}
	}
	walk(n)
	return out
}

func encodeSchema(t *testing.T, v any) []byte {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// The tests of the checker itself: it must catch what it is there for.

func TestTheSchemaCheckCatchesAFieldTheSchemaLacks(t *testing.T) {
	type bad struct {
		ThreadID string `json:"threadId"`
		TurnID   int    `json:"turnId"`
		Nope     string `json:"nope"`
	}
	c := newChecker(t, filepath.Join("testdata", "schema", TestedVersion))
	c.checkType("v2/TurnInterruptParams.json", "", c.root("v2/TurnInterruptParams.json"), reflect.TypeOf(bad{}), "bad")
	if len(c.errs) != 2 || !strings.Contains(c.errs[0]+c.errs[1], `"nope"`) || !strings.Contains(c.errs[0]+c.errs[1], "turnId") {
		t.Fatalf("the checker found %q", c.errs)
	}
	c.errs = nil
	c.validate("v2/TurnStartParams.json", "", c.root("v2/TurnStartParams.json"), turnStartParams{
		ThreadID: "t", Input: []userInput{}, ApprovalPolicy: "always", SandboxPolicy: sandboxPolicy{Type: sandboxPolicyFull},
	}, "turn")
	if len(c.errs) != 1 || !strings.Contains(c.errs[0], "always") {
		t.Fatalf("an approval policy the schema does not know: %q", c.errs)
	}
}

// A test of the timing the subset does not see: the schema says nothing
// of how long a tool may run, so the config rounds up.
func TestAToolTimeoutIsRoundedUpToWholeSeconds(t *testing.T) {
	for d, want := range map[time.Duration]int64{time.Second: 1, 1500 * time.Millisecond: 2, 15 * time.Minute: 900} {
		if got := secondsOf(d); got != want {
			t.Errorf("secondsOf(%v) = %d, want %d", d, got, want)
		}
	}
}
