package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/akbxr/tego/internal/llm"
	"github.com/akbxr/tego/internal/tools"
)

// An agent's tools list keeps what is in parentheses together, and
// Agent(...) names the agents a session that runs as it gives tasks to.
func TestAgentToolLists(t *testing.T) {
	if got := fmt.Sprintf("%q", fmList("Agent(writer, critic), Read,Bash  mcp__blender")); got != `["Agent(writer, critic)" "Read" "Bash" "mcp__blender"]` {
		t.Fatalf("fmList: %s", got)
	}
	if got := fmt.Sprintf("%q", fmList(`["Read", 'Bash(git *)']`)); got != `["Read" "Bash(git *)"]` {
		t.Fatalf("fmList quoted: %s", got)
	}
	cases := []struct {
		tools            []string
		names            string
		limited, general bool
	}{
		{nil, "[]", false, true},
		{[]string{"Read", "Agent"}, "[]", false, true},
		{[]string{"Agent(writer, critic)", "Read"}, "[writer critic]", true, false},
		{[]string{"Task(writer)", "task(critic, writer)"}, "[writer critic]", true, false},
		{[]string{"Agent(writer, general-purpose)"}, "[writer]", true, true},
		{[]string{"Read"}, "[]", false, true}, // no task tool at all: nothing to limit
	}
	for _, c := range cases {
		d := &AgentDef{Tools: c.tools}
		names, limited, general := d.spawns()
		if fmt.Sprint(names) != c.names || limited != c.limited || general != c.general {
			t.Errorf("%q: %v limited %v general %v", c.tools, names, limited, general)
		}
	}
	if _, limited, general := (*AgentDef)(nil).spawns(); limited || !general {
		t.Error("no agent limits the tasks")
	}

	dir := t.TempDir()
	path := filepath.Join(dir, "orchestrator.md")
	os.WriteFile(path, []byte("---\nname: orchestrator\ndescription: Leads the others\ntools: Agent(writer, critic), Read, TodoWrite\n"+
		"model: opus\neffort: high\nmaxMinutes: 20\ninitialPrompt: Read plan.md and start.\n---\nYou lead.\n"), 0o644)
	d, ok := parseAgentDef(path)
	if !ok || d.MaxTime != 20*time.Minute || d.InitialPrompt != "Read plan.md and start." || d.Thinking != "high" ||
		fmt.Sprintf("%q", d.Tools) != `["Agent(writer, critic)" "Read" "TodoWrite"]` {
		t.Fatalf("parsed %+v", d)
	}
	if got := d.MissingAgents([]AgentDef{{Name: "writer"}}); fmt.Sprint(got) != "[critic]" {
		t.Fatalf("missing %v", got)
	}
}

// A session that runs as an agent has the agent's instructions in every
// request's system prompt and only the tools it lists; its tasks run as
// the agents it names. Its subagents are not limited by it.
func TestSessionRunsAsAgent(t *testing.T) {
	defs := []AgentDef{
		{Name: "critic", Description: "Reviews a draft", Prompt: "You review."},
		{Name: "orchestrator", Description: "Leads", Prompt: "You lead.",
			Tools: []string{"Agent(writer, critic)", "Read", "Bash", "TodoWrite", "mcp__blender"}},
		{Name: "other", Description: "Something else"},
		{Name: "writer", Description: "Writes a draft", Prompt: "You write."},
	}
	prov := &countingProvider{}
	env := &tools.Env{Cwd: t.TempDir()}
	parent := &Agent{Provider: prov, UI: nopUI{}, System: "BASE", MCPTools: "eager"}
	task := &TaskTool{Parent: parent, System: "SUB", Env: env, Agents: func() []AgentDef { return defs }}
	parent.Tools = append(tools.Builtins(env), task, &TaskStatusTool{BG: &Background{}}, &TodoTool{Parent: parent}, &CheckpointTool{Parent: parent})
	parent.Dynamic = func() []tools.Tool {
		return []tools.Tool{fakeMCP{"mcp__blender__render", "Render"}, fakeMCP{"mcp__docs__search", "Search"}}
	}
	all := toolNames(llm.Request{Tools: parent.toolDefs()})
	if !strings.Contains(all, "write") || !strings.Contains(all, "mcp__docs__search") || !strings.Contains(task.agentProperty(), `"other"`) {
		t.Fatalf("without an agent: %s", all)
	}

	parent.Role = &defs[1]
	if got := toolNames(llm.Request{Tools: parent.toolDefs()}); got != "read bash bash_output task task_status todo mcp__blender__render" {
		t.Fatalf("tools as orchestrator: %s", got)
	}
	if parent.tool("write") != nil || parent.tool("mcp__docs__search") != nil || parent.tool("read") == nil {
		t.Fatal("a tool the agent doesn't list can be called")
	}
	if err := parent.Run(context.Background(), "go"); err != nil {
		t.Fatal(err)
	}
	if s := prov.last.System; !strings.HasPrefix(s, "BASE\n\n# Your role: orchestrator\nThis session runs as the agent orchestrator.") || !strings.HasSuffix(s, "\n\nYou lead.") {
		t.Fatalf("system prompt: %q", s)
	}

	// Its tasks: the agents it names, and one of them each.
	schema := string(task.Def().Schema)
	if !strings.Contains(schema, `"enum":["critic","writer"]`) || !strings.Contains(schema, `"required":["name","prompt","agent"]`) ||
		strings.Contains(schema, "Omit for a general subagent") {
		t.Fatalf("schema: %s", schema)
	}
	run := func(task *TaskTool, spec map[string]any) (string, error) {
		in, _ := json.Marshal(map[string]any{"tasks": []map[string]any{spec}})
		return task.Run(context.Background(), in)
	}
	if _, err := run(task, map[string]any{"name": "A", "prompt": "p"}); err == nil ||
		!strings.Contains(err.Error(), "runs as orchestrator, whose tasks run as defined agents only: set agent to one of writer, critic") {
		t.Fatalf("a task without an agent: %v", err)
	}
	if _, err := run(task, map[string]any{"name": "A", "prompt": "p", "agent": "other"}); err == nil || !strings.Contains(err.Error(), `no agent "other"; defined: critic, writer`) {
		t.Fatalf("an agent it doesn't name: %v", err)
	}
	out, err := run(task, map[string]any{"name": "A", "prompt": "p", "agent": "writer"})
	if err != nil || !strings.Contains(out, "## A (done)") {
		t.Fatalf("task as writer: %v %s", err, out)
	}
	// The subagent: its own role, every subagent tool, nothing of the session's.
	if s := prov.last.System; s != "SUB\n\n# Your role: writer\nYou write." {
		t.Fatalf("subagent's system prompt: %q", s)
	}
	if got := toolNames(*prov.last); !strings.Contains(got, "write") || !strings.Contains(got, "mcp__docs__search") || strings.Contains(got, "task") {
		t.Fatalf("subagent's tools: %s", got)
	}

	// general-purpose in the list: a task needs no agent.
	parent.Role = &AgentDef{Name: "lead", Tools: []string{"Agent(writer, general-purpose)"}}
	schema = string(task.Def().Schema)
	if !strings.Contains(schema, `"enum":["writer"]`) || !strings.Contains(schema, `"required":["name","prompt"]`) {
		t.Fatalf("schema with general-purpose: %s", schema)
	}
	if out, err := run(task, map[string]any{"name": "B", "prompt": "p"}); err != nil || !strings.Contains(out, "## B (done)") {
		t.Fatalf("a general task: %v %s", err, out)
	}

	// No tools list: every agent but itself.
	parent.Role = &defs[1]
	defs[1].Tools = nil
	if schema := string(task.Def().Schema); !strings.Contains(schema, `"enum":["critic","other","writer"]`) {
		t.Fatalf("schema without a tools list: %s", schema)
	}
}

// tickProvider calls glob in every response and moves the clock on by
// step with each request; it notes what the requests ended with.
type tickProvider struct {
	now      *time.Time
	step     time.Duration
	requests int
	lastSeen []string
}

func (p *tickProvider) Name() string { return "fake" }

func (p *tickProvider) Stream(_ context.Context, req *llm.Request, _ func(llm.Event)) (*llm.Message, error) {
	p.requests++
	*p.now = p.now.Add(p.step)
	last := req.Messages[len(req.Messages)-1]
	p.lastSeen = append(p.lastSeen, last.Blocks[len(last.Blocks)-1].Text)
	in, _ := json.Marshal(map[string]string{"pattern": fmt.Sprintf("*.x%d", p.requests)})
	return &llm.Message{Role: llm.RoleAssistant, StopReason: "tool_use", Blocks: []llm.Block{
		{Type: llm.BlockText, Text: fmt.Sprintf("REPORT after %d", p.requests)},
		{Type: llm.BlockToolUse, ID: fmt.Sprintf("c%d", p.requests), Name: "glob", Input: in},
	}}, nil
}

// A subagent near its time limit is told to wrap up, and at it writes its
// report: its next response is its last, and the calls in it don't run.
func TestSubagentTimeLimit(t *testing.T) {
	now := time.Now()
	prov := &tickProvider{now: &now, step: 3 * time.Minute}
	a := &Agent{Provider: prov, UI: nopUI{}, Subagent: true, MaxTime: 10 * time.Minute,
		Tools: tools.Builtins(&tools.Env{Cwd: t.TempDir()}), clock: func() time.Time { return now }}
	err := a.Run(context.Background(), "work")
	if err == nil || err.Error() != "stopped at its time limit of 10m; its report says what is left" {
		t.Fatalf("err %v", err)
	}
	// Requests at 0, 3, 6 and 9 minutes, and the last at 12.
	if prov.requests != 5 {
		t.Fatalf("%d requests: %q", prov.requests, prov.lastSeen)
	}
	// It knows its limit from the first request, and the time used with each
	// one after.
	if s := prov.lastSeen[0]; !strings.HasPrefix(s, "<system-reminder>Limits of this run: 10m on the clock. The time used shows before each of your requests, as \"elapsed <used>s / <limit>s\".") {
		t.Fatalf("start note: %q", s)
	}
	if prov.lastSeen[1] != "<system-reminder>elapsed 180s / 600s</system-reminder>" || prov.lastSeen[2] != "<system-reminder>elapsed 360s / 600s</system-reminder>" {
		t.Fatalf("elapsed lines: %q", prov.lastSeen[1:3])
	}
	if s := prov.lastSeen[3]; !strings.Contains(s, "You have 1m left of your time limit of 10m. Start wrapping up") {
		t.Fatalf("wrap-up note: %q", s)
	}
	if strings.Contains(prov.lastSeen[2], "time limit") || strings.Contains(prov.lastSeen[4], "Start wrapping up") {
		t.Fatalf("notes: %q", prov.lastSeen)
	}
	if s := prov.lastSeen[4]; !strings.Contains(s, "You have reached your time limit of 10m. This is your last response") {
		t.Fatalf("last note: %q", s)
	}
	if a.LastText() != "REPORT after 5" {
		t.Fatalf("report %q", a.LastText())
	}
	// The session's own agent has no limit, whatever MaxTime says.
	b := &Agent{Provider: &countingProvider{}, UI: nopUI{}, MaxTime: time.Nanosecond, MaxTurns: 9}
	if err := b.Run(context.Background(), "hi"); err != nil || len(reminders(b.Messages)) != 0 {
		t.Fatalf("the session's agent: %v, reminders %q", err, reminders(b.Messages))
	}
	// A request limit alone is told too, as the backstop it is; none, nothing.
	c := &Agent{Provider: &countingProvider{}, UI: nopUI{}, Subagent: true, MaxTurns: 150}
	if err := c.Run(context.Background(), "hi"); err != nil {
		t.Fatal(err)
	}
	if r := reminders(c.Messages); len(r) != 1 || r[0] != "<system-reminder>Limit of this run: 150 requests, a backstop most tasks end far below. Near it you are told to wrap up.</system-reminder>" {
		t.Fatalf("a request limit alone: %q", r)
	}
	c = &Agent{Provider: &countingProvider{}, UI: nopUI{}, Subagent: true}
	if err := c.Run(context.Background(), "hi"); err != nil || len(reminders(c.Messages)) != 0 {
		t.Fatalf("no limits: %v, reminders %q", err, reminders(c.Messages))
	}
	for d, want := range map[time.Duration]string{20 * time.Minute: "20m", 90 * time.Minute: "1h30m", time.Hour: "1h", 45 * time.Second: "45s", 10 * time.Minute: "10m", 150 * time.Second: "2m30s"} {
		if got := fmtLimit(d); got != want {
			t.Errorf("fmtLimit(%v) = %q, want %q", d, got, want)
		}
	}
}

// waitTool runs until its context ends, as a long command does.
type waitTool struct{ ended chan error }

func (waitTool) Def() llm.Tool {
	return llm.Tool{Name: "render", Description: "Render", Schema: json.RawMessage(`{"type":"object"}`)}
}

func (w waitTool) Run(ctx context.Context, _ json.RawMessage) (string, error) {
	select {
	case <-ctx.Done():
		w.ended <- context.Cause(ctx)
		return "", ctx.Err()
	case <-time.After(10 * time.Second):
		return "rendered", nil
	}
}

// A call still running at the limit is stopped, a call made after it
// doesn't run, and the subagent still gets its last response.
func TestTimeLimitStopsRunningCalls(t *testing.T) {
	w := waitTool{ended: make(chan error, 1)}
	prov := &recorder{replies: []llm.Message{
		assistant(call("r1", "render", `{}`)),
		assistant(text("render was stopped at frame 3; resume from there")),
	}}
	a := &Agent{Provider: prov, UI: nopUI{}, Subagent: true, MaxTime: 150 * time.Millisecond, Tools: []tools.Tool{w}}
	start := time.Now()
	err := a.Run(context.Background(), "render it")
	if err == nil || err.Error() != "stopped at its time limit of 150ms; its report says what is left" {
		t.Fatalf("err %v", err)
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Fatalf("took %v", took)
	}
	if cause := <-w.ended; cause != errTimeUp {
		t.Fatalf("the call's context ended with %v", cause)
	}
	r := reminders(a.Messages)
	if len(r) != 2 || !strings.Contains(r[0], "Limits of this run: 150ms on the clock") || !strings.Contains(r[1], "Calls still running then were stopped. This is your last response") {
		t.Fatalf("reminders %q", r)
	}
	if a.LastText() != "render was stopped at frame 3; resume from there" {
		t.Fatalf("report %q", a.LastText())
	}
	// A call that comes once the limit has passed.
	ctx, cancel := context.WithDeadlineCause(context.Background(), time.Now().Add(-time.Second), errTimeUp)
	defer cancel()
	if _, res, ok := a.prepare(ctx, llm.Block{ID: "x", Name: "render"}); ok || res.Content != "This render call did not run: your time limit was reached." {
		t.Fatalf("prepare past the limit: %v %q", ok, res.Content)
	}
}

// A task's limit is its own "minutes", else its agent's maxMinutes, else
// the task tool's.
func TestTaskTimeLimitSources(t *testing.T) {
	defs := []AgentDef{{Name: "render", Description: "Renders", MaxTime: 20 * time.Minute}}
	parent := &Agent{Provider: &slowProvider{}, UI: nopUI{}} // safe for the tasks' parallel requests
	tool := &TaskTool{Parent: parent, Env: &tools.Env{Cwd: t.TempDir()}, MaxTime: time.Hour, Agents: func() []AgentDef { return defs }}
	in := `{"tasks":[{"name":"A","prompt":"p"},{"name":"B","prompt":"p","agent":"render"},{"name":"C","prompt":"p","agent":"render","minutes":5},{"name":"D","prompt":"p","minutes":0.5}]}`
	if _, err := tool.Run(context.Background(), json.RawMessage(in)); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, s := range parent.Subagents() {
		got = append(got, s.Name+" "+fmtLimit(s.Limit))
	}
	if fmt.Sprint(got) != "[A 1h B 20m C 5m D 30s]" {
		t.Fatalf("limits %v", got)
	}
	if schema := string(tool.Def().Schema); !strings.Contains(schema, `"minutes":{"type":"number"`) || !strings.Contains(schema, "Default: 1h.") {
		t.Fatalf("schema: %s", schema)
	}
	tool.MaxTime = 0
	if schema := string(tool.Def().Schema); !strings.Contains(schema, "Omit for no limit.") {
		t.Fatalf("schema without a default: %s", schema)
	}
	// A resumed subagent keeps its limit, or takes the new one.
	if _, err := tool.Run(context.Background(), json.RawMessage(`{"tasks":[{"name":"C2","prompt":"more","resume":"C"},{"name":"D2","prompt":"more","resume":"D","minutes":2}]}`)); err != nil {
		t.Fatal(err)
	}
	got = nil
	for _, s := range parent.Subagents() {
		got = append(got, s.Name+" "+fmtLimit(s.Limit))
	}
	if fmt.Sprint(got) != "[C2 5m D2 2m]" { // under the names of the tasks that resumed them
		t.Fatalf("limits after resume %v", got)
	}
}
