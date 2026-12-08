package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/akbxr/tego/internal/llm"
	"github.com/akbxr/tego/internal/tools"
)

// treeProvider answers by the role in the system prompt ("# Your role: x";
// "general" without one) and how many answers the conversation holds. It
// notes what each role's requests carried, and how many ran at once.
type treeProvider struct {
	reply func(role string, round int, req *llm.Request) llm.Message
	delay time.Duration

	mu        sync.Mutex
	cur, peak int
	tools     map[string]string // by role: the tools of its latest request
	system    map[string]string
	schema    map[string]string // by role: its task tool's schema
}

func (p *treeProvider) Name() string { return "fake" }

func (p *treeProvider) Stream(ctx context.Context, req *llm.Request, _ func(llm.Event)) (*llm.Message, error) {
	role := "general"
	if _, after, ok := strings.Cut(req.System, "# Your role: "); ok {
		role, _, _ = strings.Cut(after, "\n")
	}
	round := 0
	for _, m := range req.Messages {
		if m.Role == llm.RoleAssistant {
			round++
		}
	}
	p.mu.Lock()
	p.cur++
	p.peak = max(p.peak, p.cur)
	if p.tools == nil {
		p.tools, p.system, p.schema = map[string]string{}, map[string]string{}, map[string]string{}
	}
	p.tools[role], p.system[role] = toolNames(*req), req.System
	for _, tl := range req.Tools {
		if tl.Name == "task" {
			p.schema[role] = string(tl.Schema)
		}
	}
	p.mu.Unlock()
	defer func() { p.mu.Lock(); p.cur--; p.mu.Unlock() }()
	select {
	case <-time.After(p.delay):
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	m := p.reply(role, round, req)
	return &m, nil
}

func (p *treeProvider) of(role string) (tools, system, schema string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.tools[role], p.system[role], p.schema[role]
}

// said is the text and tool results that came after the last answer.
func said(req *llm.Request) string {
	var out []string
	for _, m := range req.Messages {
		if m.Role == llm.RoleAssistant {
			out = nil
			continue
		}
		for _, b := range m.Blocks {
			out = append(out, b.Text+b.Content)
		}
	}
	return strings.Join(out, "\n")
}

// leadsWorkers is a lead that gives each of prompts to a worker and
// reports what they said; a worker says what it was asked.
func leadsWorkers(prompts ...string) func(string, int, *llm.Request) llm.Message {
	var tasks []map[string]string
	for i, p := range prompts {
		tasks = append(tasks, map[string]string{"name": fmt.Sprintf("W%d", i+1), "prompt": p, "agent": "worker"})
	}
	in, _ := json.Marshal(map[string]any{"tasks": tasks})
	return func(role string, round int, req *llm.Request) llm.Message {
		switch {
		case role == "lead" && round == 0 && strings.Contains(" "+toolNames(*req)+" ", " task "):
			return assistant(call("t1", "task", string(in)))
		case role == "lead":
			return assistant(text("LEAD REPORT\n" + said(req)))
		}
		return assistant(text(role + " did: " + req.Messages[0].Blocks[0].Text))
	}
}

func leadDefs() []AgentDef {
	return []AgentDef{
		{Name: "lead", Description: "Leads the workers", Prompt: "You lead.", Tools: []string{"Agent(worker)", "Read"}},
		{Name: "other", Description: "Something else"},
		{Name: "solo", Description: "Works alone", Prompt: "You work alone.", Tools: []string{"Read"}},
		{Name: "worker", Description: "Does one thing", Prompt: "You work.", Tools: []string{"Read", "Agent", "mcp__docs"}},
	}
}

// A subagent whose agent's tools name the task tool leads subagents of its
// own: they run as the agents it names, in the foreground, and it reports
// once. No other subagent has the tool, and the last layer doesn't either.
func TestLeadRunsItsOwnSubagents(t *testing.T) {
	defs := leadDefs()
	if !defs[0].Leads() || defs[1].Leads() || defs[2].Leads() || (*AgentDef)(nil).Leads() ||
		(&AgentDef{Tools: []string{"Task"}, Disallowed: []string{"Agent"}}).Leads() {
		t.Fatal("which agents lead")
	}
	prov := &treeProvider{reply: leadsWorkers("do 1", "do 2")}
	parent := &Agent{Provider: prov, UI: nopUI{}, System: "BASE"}
	parent.Dynamic = func() []tools.Tool { return []tools.Tool{fakeMCP{"mcp__docs__search", "Search"}} }
	parent.MCPTools = "eager"
	task := &TaskTool{Parent: parent, System: "SUB", Env: &tools.Env{Cwd: t.TempDir()}, Background: &Background{},
		Agents: func() []AgentDef { return defs }}
	out, err := task.Run(context.Background(), json.RawMessage(
		`{"tasks":[{"name":"L","prompt":"lead it","agent":"lead"},{"name":"S","prompt":"alone","agent":"solo"},{"name":"G","prompt":"plain"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"## L (done)\nLEAD REPORT\n## W1 (done)\nworker did: do 1\n\n## W2 (done)\nworker did: do 2", "## S (done)", "## G (done)"} {
		if !strings.Contains(out, want) {
			t.Fatalf("lacks %q:\n%s", want, out)
		}
	}
	leadTools, leadSystem, schema := prov.of("lead")
	if leadTools != "read task" || leadSystem != "SUB\n\n# Your role: lead\nYou lead." {
		t.Fatalf("the lead: tools %q, system %q", leadTools, leadSystem)
	}
	for _, want := range []string{`"enum":["worker"]`, `"required":["name","prompt","agent"]`, "Your tasks run as these only.", "Resume a subagent you started"} {
		if !strings.Contains(schema, want) {
			t.Fatalf("the lead's task schema lacks %q: %s", want, schema)
		}
	}
	if strings.Contains(schema, `"background"`) || strings.Contains(schema, "of this session") {
		t.Fatalf("the lead's task schema: %s", schema)
	}
	// The worker's file names the tool too, but it runs at the last layer.
	// Its tools are what its own file allows, not what its lead's does.
	workerTools, workerSystem, _ := prov.of("worker")
	if workerTools != "read mcp__docs__search" || workerSystem != "SUB\n\n# Your role: worker\nYou work."+lastLayerNote {
		t.Fatalf("the worker: tools %q, system %q", workerTools, workerSystem)
	}
	if got, _, _ := prov.of("solo"); got != "read" {
		t.Fatalf("an agent that doesn't lead: %q", got)
	}
	if got, _, _ := prov.of("general"); strings.Contains(got, "task") || !strings.Contains(got, "mcp__docs__search") {
		t.Fatalf("a subagent without an agent: %q", got)
	}
	subs := parent.Subagents()
	if len(subs) != 3 || len(subs[0].Subs) != 2 || subs[0].Subs[1].Name != "W2" || subs[0].Subs[1].State != SubDone || subs[0].Subs[0].Agent != "worker" || len(subs[1].Subs) != 0 {
		t.Fatalf("the tree: %+v", subs)
	}

	// The lead's own tool: an agent it names, and no background.
	e, err := parent.takeEnded("L")
	if err != nil {
		t.Fatal(err)
	}
	if len(e.sub.ended) != 0 { // both were done: not kept past the lead's run
		t.Fatalf("%d subagents kept by a lead that ended", len(e.sub.ended))
	}
	own := e.sub.tasks
	if _, err := own.Run(context.Background(), json.RawMessage(`{"tasks":[{"name":"W1b","prompt":"more","resume":"W1"}]}`)); err == nil ||
		!strings.Contains(err.Error(), `no subagent "W1" to resume: none of yours is kept`) {
		t.Fatalf("resuming one that isn't kept: %v", err)
	}
	if _, err := own.Run(context.Background(), json.RawMessage(`{"tasks":[{"name":"X","prompt":"p"}]}`)); err == nil ||
		!strings.Contains(err.Error(), "you run as lead, whose tasks run as defined agents only: set agent to one of worker") {
		t.Fatalf("a lead's task without an agent: %v", err)
	}
	if _, err := own.Run(context.Background(), json.RawMessage(`{"tasks":[{"name":"X","prompt":"p","agent":"solo"}]}`)); err == nil ||
		!strings.Contains(err.Error(), `no agent "solo"; defined: worker`) {
		t.Fatalf("an agent the lead doesn't name: %v", err)
	}
	out, err = own.Run(context.Background(), json.RawMessage(`{"tasks":[{"name":"X","prompt":"p","agent":"worker","background":true}]}`))
	if err != nil || !strings.HasPrefix(out, "A subagent's tasks run in the foreground: background was ignored") || !strings.Contains(out, "## X (done)\nworker did: p") {
		t.Fatalf("a lead's background task: %v %s", err, out)
	}
	// While it runs, its subagents are its own to resume.
	if len(e.sub.ended) != 1 || e.sub.ended[0].name != "X" {
		t.Fatalf("kept by the lead in its run: %d", len(e.sub.ended))
	}

	// One layer: nobody leads, and the lead is told.
	task.Depth = 1
	if out, err := task.Run(context.Background(), json.RawMessage(`{"tasks":[{"name":"L1","prompt":"lead it","agent":"lead"}]}`)); err != nil || !strings.Contains(out, "## L1 (done)\nLEAD REPORT") {
		t.Fatalf("one layer: %v %s", err, out)
	}
	if got, system, _ := prov.of("lead"); got != "read" || !strings.HasSuffix(system, "You lead."+lastLayerNote) {
		t.Fatalf("the lead with one layer: %q %q", got, system)
	}
	// Three: the worker, whose file asks for it, leads too.
	task.Depth = 3
	if _, err := task.Run(context.Background(), json.RawMessage(`{"tasks":[{"name":"L3","prompt":"lead it","agent":"lead"}]}`)); err != nil {
		t.Fatal(err)
	}
	if got, system, _ := prov.of("worker"); got != "read task mcp__docs__search" || strings.Contains(system, "No subagents here") {
		t.Fatalf("the worker with three layers: %q", got)
	}
}

// Leads and their subagents run in one pool: no more of them at once than
// it holds, and leads that wait for their subagents don't keep its slots
// from them (three leads in a pool of one would never end).
func TestLeadsShareThePool(t *testing.T) {
	defs := leadDefs()
	for _, background := range []bool{false, true} {
		for _, n := range []int{1, 2} {
			prov := &treeProvider{reply: leadsWorkers("a", "b", "c"), delay: 3 * time.Millisecond}
			parent := &Agent{Provider: prov, UI: nopUI{}}
			bg := &Background{}
			task := &TaskTool{Parent: parent, Env: &tools.Env{Cwd: t.TempDir()}, Concurrency: n, Background: bg,
				Agents: func() []AgentDef { return defs }}
			in, _ := json.Marshal(map[string]any{"background": background, "tasks": []map[string]string{
				{"name": "L1", "prompt": "p", "agent": "lead"}, {"name": "L2", "prompt": "p", "agent": "lead"}, {"name": "L3", "prompt": "p", "agent": "lead"}}})
			done := make(chan error, 1)
			go func() {
				_, err := task.Run(context.Background(), in)
				if err == nil && background {
					err = bg.Wait(context.Background(), nil, 0)
				}
				done <- err
			}()
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(20 * time.Second):
				t.Fatalf("pool of %d (background %v): the leads never ended", n, background)
			}
			subs := parent.Subagents()
			if background {
				subs = bg.Statuses()
			}
			for _, s := range subs {
				if s.State != SubDone || len(s.Subs) != 3 || s.Subs[2].State != SubDone {
					t.Fatalf("pool of %d: %s %s with %d subagents", n, s.Name, s.State, len(s.Subs))
				}
			}
			if prov.peak > n {
				t.Fatalf("pool of %d (background %v): %d ran at once", n, background, prov.peak)
			}
		}
	}
}

// A lead's place among the subagents that run at once.
func TestHoldYieldsToItsOwnTasks(t *testing.T) {
	ctx := context.Background()
	pool := make(chan struct{}, 1)
	lead, child := &hold{pool: pool}, &hold{pool: pool}
	if !lead.take(ctx) || len(pool) != 1 {
		t.Fatal("take")
	}
	// Two task calls of its own at once: the slot goes once, and comes back
	// with the last of them.
	lead.yield()
	lead.yield()
	if len(pool) != 0 || !child.take(ctx) {
		t.Fatal("the slot wasn't given up")
	}
	lead.back(ctx)
	back := make(chan struct{})
	go func() { lead.back(ctx); close(back) }()
	select {
	case <-back:
		t.Fatal("the lead went on while its subagent held the only slot")
	case <-time.After(30 * time.Millisecond):
	}
	child.drop()
	select {
	case <-back:
	case <-time.After(5 * time.Second):
		t.Fatal("the lead never got its slot back")
	}
	lead.drop()
	lead.drop()
	if len(pool) != 0 {
		t.Fatalf("%d slots held at the end", len(pool))
	}
	// A lead that was stopped doesn't wait for one.
	lead.take(ctx)
	lead.yield()
	child.take(ctx)
	stopped, cancel := context.WithCancel(ctx)
	cancel()
	lead.back(stopped)
	lead.drop()
	if len(pool) != 1 {
		t.Fatalf("a stopped lead: %d slots held", len(pool))
	}
}

// A running lead's subagents show under it: in the copies the UI takes, and
// in task_status. The user can message one of them.
func TestLeadsSubagentsShow(t *testing.T) {
	defs := leadDefs()
	release := make(chan struct{})
	prov := &treeProvider{}
	prov.reply = func(role string, round int, req *llm.Request) llm.Message {
		switch {
		case role == "lead" && round == 0:
			return assistant(call("t1", "task", `{"tasks":[{"name":"W1","prompt":"do 1","agent":"worker"}]}`))
		case role == "lead":
			return assistant(text("LEAD REPORT\n" + said(req)))
		case round == 0:
			<-release
			return assistant(call("g1", "glob", `{"pattern":"*.none"}`))
		}
		return assistant(text("worker saw: " + said(req)))
	}
	parent := &Agent{Provider: prov, UI: nopUI{}}
	bg := &Background{}
	task := &TaskTool{Parent: parent, Env: &tools.Env{Cwd: t.TempDir()}, Background: bg, Agents: func() []AgentDef { return defs }}
	if _, err := task.Run(context.Background(), json.RawMessage(`{"background":true,"tasks":[{"name":"L","prompt":"lead it","agent":"lead","minutes":10}]}`)); err != nil {
		t.Fatal(err)
	}
	var w SubagentStatus
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if s := bg.Statuses(); len(s) == 1 && len(s[0].Subs) == 1 && s[0].Subs[0].State == SubRunning {
			w = s[0].Subs[0]
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the worker never showed: %+v", bg.Statuses())
		}
	}
	// It ends before its lead does: 10 minutes less the minute a wrap-up takes.
	if w.Name != "W1" || w.Agent != "worker" || w.Limit > 9*time.Minute || w.Limit < 8*time.Minute+50*time.Second {
		t.Fatalf("the worker: %+v", w)
	}
	status := &TaskStatusTool{BG: bg}
	out, err := status.Run(context.Background(), nil)
	if err != nil || !strings.Contains(out, "t1 L: running") || !strings.Contains(out, " of 10m") || !strings.Contains(out, "\n  └ W1: running · ") {
		t.Fatalf("task_status: %v\n%s", err, out)
	}
	if !w.Tell("use the other file") {
		t.Fatal("the worker took no message")
	}
	close(release)
	if err := bg.Wait(context.Background(), nil, 10*time.Second); err != nil {
		t.Fatal(err)
	}
	s := bg.Statuses()[0]
	if s.State != SubDone || len(s.Subs) != 1 || s.Subs[0].State != SubDone || s.Subs[0].Tell("late") {
		t.Fatalf("after the end: %+v", s)
	}
	if report := bg.Take(); !strings.Contains(report, "LEAD REPORT\n## W1 (done)\nworker saw: ") || !strings.Contains(report, userNote+"use the other file") {
		t.Fatalf("report: %s", report)
	}
	if out, _ := status.Run(context.Background(), nil); strings.Contains(out, "└") {
		t.Fatalf("task_status after the end:\n%s", out)
	}
}

// A lead's subagents end before it does, in time for their reports to be
// part of its own, and stopping the lead stops them.
func TestLeadsLimitReachesItsSubagents(t *testing.T) {
	defs := leadDefs()
	defs[3].Tools = nil // the worker: every tool
	prov := &treeProvider{delay: 50 * time.Millisecond}
	prov.reply = func(role string, round int, req *llm.Request) llm.Message {
		switch {
		case role == "lead" && round == 0:
			return assistant(call("t1", "task", `{"tasks":[{"name":"W","prompt":"render","agent":"worker"}]}`))
		case role == "lead" && strings.Contains(said(req), "go on"):
			return assistant(call("t2", "task", `{"tasks":[{"name":"W","prompt":"finish the frames","resume":"W"}]}`))
		case role == "lead":
			return assistant(text("LEAD REPORT\n" + said(req)))
		case strings.Contains(said(req), "This is your last response"):
			return assistant(text("W REPORT: frames 1 to 3 are done"))
		case strings.Contains(said(req), "finish the frames"):
			return assistant(text(fmt.Sprintf("W FINISHED, with the %d answers it had", round)))
		}
		return assistant(call(fmt.Sprintf("g%d", round), "glob", fmt.Sprintf(`{"pattern":"*.x%d"}`, round)))
	}
	parent := &Agent{Provider: prov, UI: nopUI{}}
	task := &TaskTool{Parent: parent, Env: &tools.Env{Cwd: t.TempDir()}, Agents: func() []AgentDef { return defs }}
	start := time.Now()
	// 3 seconds: its worker has until 2.25, and would never end by itself.
	out, err := task.Run(context.Background(), json.RawMessage(`{"tasks":[{"name":"L","prompt":"lead it","agent":"lead","minutes":0.05}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if took := time.Since(start); took < 2*time.Second || took > 10*time.Second {
		t.Fatalf("took %v", took)
	}
	for _, want := range []string{"LEAD REPORT\n## W (failed: stopped at its time limit of 2s; its report says what is left)\nW REPORT: frames 1 to 3 are done"} {
		if !strings.Contains(out, want) {
			t.Fatalf("lacks %q:\n%s", want, out)
		}
	}

	// The lead is done; the worker its limit cut short is kept for it. Resumed,
	// the lead goes on with that worker and its context.
	out, err = task.Run(context.Background(), json.RawMessage(`{"tasks":[{"name":"L2","prompt":"go on","resume":"L"}]}`))
	if err != nil || !strings.Contains(out, "LEAD REPORT\n## W (done)\nW FINISHED, with the ") || strings.Contains(out, "with the 0 answers") {
		t.Fatalf("the resumed lead: %v\n%s", err, out)
	}

	// Stopped: both end.
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(300*time.Millisecond, cancel)
	start = time.Now()
	out, _ = task.Run(ctx, json.RawMessage(`{"tasks":[{"name":"L","prompt":"lead it","agent":"lead"}]}`))
	if took := time.Since(start); took > 5*time.Second || !strings.Contains(out, "## L (failed: context canceled)") {
		t.Fatalf("stopped after %v:\n%s", took, out)
	}
	if s := parent.Subagents()[0]; s.State != SubFailed || len(s.Subs) != 1 || s.Subs[0].State != SubFailed {
		t.Fatalf("after the stop: %+v", s)
	}
}

// A model a lead's task names resolves as it would for the session; the
// model of the agent above is the lead's own only when the lead runs on it.
func TestLeadsTaskModels(t *testing.T) {
	defs := leadDefs()
	defs[0].Model = "haiku"
	session, haiku := &treeProvider{reply: leadsWorkers("a")}, &treeProvider{reply: leadsWorkers("a")}
	parent := &Agent{Provider: session, ProviderName: "anthropic", Model: "claude-opus-5-5", UI: nopUI{}}
	task := &TaskTool{Parent: parent, Env: &tools.Env{Cwd: t.TempDir()}, Agents: func() []AgentDef { return defs },
		ResolveModel: func(spec string) (SmallModel, error) {
			switch spec {
			case "opus": // the session's own
				return SmallModel{}, nil
			case "haiku":
				return SmallModel{Provider: haiku, ProviderName: "anthropic", Model: "claude-haiku-5-5", Window: 200_000}, nil
			}
			return SmallModel{}, fmt.Errorf("no model %s", spec)
		}}
	run := func(model string) (lead, worker SubagentStatus) {
		t.Helper()
		defs[3].Model = model
		if _, err := task.Run(context.Background(), json.RawMessage(`{"tasks":[{"name":"L","prompt":"lead it","agent":"lead"}]}`)); err != nil {
			t.Fatal(err)
		}
		s := parent.Subagents()[0]
		if len(s.Subs) != 1 {
			t.Fatalf("the lead's subagents: %+v", s)
		}
		return s, s.Subs[0]
	}
	// The worker asks for the session's model, which its lead doesn't run on.
	if lead, worker := run("opus"); lead.Model != "claude-haiku-5-5" || worker.Model != "claude-opus-5-5" {
		t.Fatalf("opus under a haiku lead: lead %q, worker %q", lead.Model, worker.Model)
	}
	if tools, _, _ := session.of("worker"); tools == "" {
		t.Fatal("the worker didn't run on the session's provider")
	}
	// The lead's own model, by name or by none: it runs on the lead's.
	for _, model := range []string{"haiku", "", "inherit"} {
		if _, worker := run(model); worker.Model != "" {
			t.Fatalf("model %q under a haiku lead: %q", model, worker.Model)
		}
	}
}
