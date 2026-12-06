package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/akbxr/tego/internal/acp"
	"github.com/akbxr/tego/internal/agent"
	"github.com/akbxr/tego/internal/auth"
	"github.com/akbxr/tego/internal/llm"
	"github.com/akbxr/tego/internal/session"
)

func roleApp(t *testing.T) *app {
	t.Helper()
	a := peerApp(t, watchingProvider{})
	store, err := auth.Open(filepath.Join(a.cfg.Dir, "auth.json"))
	if err != nil {
		t.Fatal(err)
	}
	a.store = store
	a.ag.ProviderName, a.ag.Thinking = "fake", "medium"
	a.agentDefs = []agent.AgentDef{
		{Name: "orchestrator", Description: "Leads the writers", Prompt: "You lead.", Model: "ollama/qwen3:high",
			Tools: []string{"Agent(writer, critic)", "Read"}},
		{Name: "writer", Description: "Writes", Thinking: "low"},
	}
	return a
}

func TestAgentFlag(t *testing.T) {
	for _, c := range []struct {
		args  []string
		agent string
		set   bool
	}{
		{[]string{"--agent", "orchestrator", "go"}, "orchestrator", true},
		{[]string{"--agent=none"}, "", true},
		{[]string{"-p", "go"}, "", false},
	} {
		o, err := parseArgs(c.args)
		if err != nil || o.agent != c.agent || o.agentSet != c.set {
			t.Errorf("%v: agent %q set %v err %v", c.args, o.agent, o.agentSet, err)
		}
	}
	if _, err := parseArgs([]string{"--agent"}); err == nil {
		t.Error("--agent without a name")
	}
	// "/agent" and enter runs /agent, not /agents, which it is a prefix of.
	a := roleApp(t)
	if s := a.suggest("/agent"); len(s) < 2 || s[0].Label != "agent" || s[1].Label != "agents" {
		t.Errorf("/agent suggests %+v", s)
	}
	if s := a.suggest("/agents"); len(s) == 0 || s[0].Label != "agents" {
		t.Errorf("/agents suggests %+v", s)
	}
}

// A session runs as a defined agent: its instructions and tools, and its
// model and effort unless -m and -t chose those. /agent changes it, and a
// restart keeps it.
func TestSessionAgent(t *testing.T) {
	a := roleApp(t)
	// The config's agent that isn't defined here is said; --agent's is an error.
	if note, err := a.startAgent("ghost", false); err != nil || !strings.Contains(note, `agent "ghost" (config.json) isn't defined here`) || a.ag.Role != nil || a.homeAgent != "" {
		t.Fatalf("config's unknown agent: %q %v", note, err)
	}
	if _, err := a.startAgent("ghost", true); err == nil || !strings.Contains(err.Error(), `no agent "ghost"; defined: orchestrator, writer`) {
		t.Fatalf("--agent ghost: %v", err)
	}
	note, err := a.startAgent("orchestrator", true)
	if err != nil || !strings.Contains(note, "agent orchestrator: its tools name agents that aren't defined: critic") {
		t.Fatalf("start as orchestrator: %q %v", note, err)
	}
	if a.roleName() != "orchestrator" || a.ag.ProviderName != "ollama" || a.ag.Model != "qwen3" || a.ag.Thinking != "high" {
		t.Fatalf("role %q on %s/%s at %s", a.roleName(), a.ag.ProviderName, a.ag.Model, a.ag.Thinking)
	}
	if a.ag.Session.Agent() != "orchestrator" || *a.roleLabel.Load() != "orchestrator" || a.homeAgent != "orchestrator" {
		t.Fatalf("recorded %q, home %q", a.ag.Session.Agent(), a.homeAgent)
	}
	if got := strings.Join(a.restartArgs(), " "); !strings.HasSuffix(got, "--agent orchestrator") {
		t.Fatalf("restart args: %s", got)
	}

	// -m and -t chose: the agent's model and effort don't replace them.
	a.pinModel, a.pinThinking = true, true
	a.ag.Model, a.ag.Thinking = "other", "low"
	if _, err := a.applyAgent("orchestrator", false); err != nil || a.ag.Model != "other" || a.ag.Thinking != "low" {
		t.Fatalf("pinned: %s at %s (%v)", a.ag.Model, a.ag.Thinking, err)
	}
	// Asked for with /agent, they apply.
	reply, changed := a.agentReply("orchestrator")
	if !changed || a.ag.Model != "qwen3" || a.ag.Thinking != "high" ||
		!strings.HasPrefix(reply, "this session runs as orchestrator now · ollama/qwen3 · thinking high (") {
		t.Fatalf("/agent orchestrator: %q, %s at %s", reply, a.ag.Model, a.ag.Thinking)
	}
	// An agent without a model keeps the session's; its effort applies.
	if reply, _ := a.agentReply("writer"); a.ag.Model != "qwen3" || a.ag.Thinking != "low" || reply != "this session runs as writer now · ollama/qwen3 · thinking low" {
		t.Fatalf("/agent writer: %q", reply)
	}

	if reply, changed := a.agentReply(""); changed || !strings.Contains(reply, "This session runs as writer.") || !strings.Contains(reply, "- orchestrator: Leads the writers") {
		t.Fatalf("/agent: %q", reply)
	}
	if reply, changed := a.agentReply("ghost"); changed || !strings.Contains(reply, `no agent "ghost"`) || a.roleName() != "writer" {
		t.Fatalf("/agent ghost: %q", reply)
	}
	reply, changed = a.agentReply("none")
	if !changed || a.ag.Role != nil || a.ag.Session.Agent() != "" || a.homeAgent != "" || a.roleLabel.Load() != nil || reply != "this session runs as no agent now" {
		t.Fatalf("/agent none: %q", reply)
	}
	a.cfg.Agent = "orchestrator" // the config's default, which /agent none overrode
	if got := strings.Join(a.restartArgs(), " "); !strings.HasSuffix(got, "--agent none") {
		t.Fatalf("restart args after /agent none: %s", got)
	}
}

// keep gives the session a message, so that its file stays when it is left.
func keep(t *testing.T, a *app) string {
	t.Helper()
	m := llm.Message{Role: llm.RoleUser, Blocks: []llm.Block{{Type: llm.BlockText, Text: "hi"}}}
	if err := a.ag.Session.Append(m); err != nil {
		t.Fatal(err)
	}
	a.ag.Messages = []llm.Message{m}
	return a.ag.Session.Path
}

// The session file records its agent: resumed, the session goes on as it,
// whatever the app ran as before. --agent wins for the session a start
// opens, and a new session runs as the agent tego was started as.
func TestResumedSessionKeepsItsAgent(t *testing.T) {
	a := roleApp(t)
	a.agentDefs[0].Model = "" // the session's model
	if _, err := a.startAgent("orchestrator", true); err != nil {
		t.Fatal(err)
	}
	orch := keep(t, a)

	a.homeAgent = "" // as after /agent none
	if err := a.newSession(); err != nil {
		t.Fatal(err)
	}
	if a.ag.Role != nil || a.ag.Session.Agent() != "" {
		t.Fatalf("a new session runs as %q", a.roleName())
	}
	plain := keep(t, a)

	if err := a.resume(orch); err != nil {
		t.Fatal(err)
	}
	if a.roleName() != "orchestrator" || a.ag.Thinking != "medium" {
		t.Fatalf("the resumed session runs as %q", a.roleName())
	}
	if err := a.resume(plain); err != nil || a.ag.Role != nil {
		t.Fatalf("a session without an agent runs as %q (%v)", a.roleName(), err)
	}

	// tego --agent writer -r <orchestrator's session>
	w := "writer"
	a.agentOnce = &w
	if err := a.resume(orch); err != nil || a.roleName() != "writer" || a.ag.Session.Agent() != "writer" || a.agentOnce != nil {
		t.Fatalf("--agent on a resume: %q, recorded %q (%v)", a.roleName(), a.ag.Session.Agent(), err)
	}
	if err := a.resume(plain); err != nil {
		t.Fatal(err)
	}

	// The agent's file is gone: the session goes on without it, and keeps
	// the record for when the file is back.
	a.agentDefs = a.agentDefs[:1]
	if err := a.resume(orch); err != nil || a.ag.Role != nil {
		t.Fatalf("an agent that is gone: %q (%v)", a.roleName(), err)
	}
	a.closeSession()
	if s, _, err := session.Open(orch); err != nil || s.Agent() != "writer" {
		t.Fatalf("the record: %v", err)
	} else {
		s.Close()
	}
}

// roleRecorder notes the system prompt and tools of the session's requests.
type roleRecorder struct {
	*scripted
	system, tools string
}

func (r *roleRecorder) Stream(ctx context.Context, req *llm.Request, onEvent func(llm.Event)) (*llm.Message, error) {
	if req.Class == llm.ClassMain {
		names := make([]string, len(req.Tools))
		for i, tl := range req.Tools {
			names[i] = tl.Name
		}
		r.mu.Lock()
		r.system, r.tools = req.System, strings.Join(names, " ")
		r.mu.Unlock()
	}
	return r.scripted.Stream(ctx, req, onEvent)
}

// In an editor /agent makes the session run as an agent, and the session
// loaded again is that agent still.
func TestACPSessionRunsAsAgent(t *testing.T) {
	home, project := t.TempDir(), t.TempDir()
	t.Setenv("HOME", t.TempDir()) // no agents of the user's
	def := filepath.Join(project, ".tego", "agents", "orchestrator.md")
	if err := os.MkdirAll(filepath.Dir(def), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(def, []byte("---\nname: orchestrator\ndescription: Leads the writers\ntools: Read, Agent\n---\nYou lead.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	model := &roleRecorder{scripted: &scripted{}}
	ed := startACP(t, home, model)
	var setup acp.SessionSetup
	if err := ed.call("session/new", acp.NewSessionRequest{Cwd: project, MCPServers: []acp.MCPServer{}}, &setup); err != nil {
		t.Fatal(err)
	}
	prompt := func(ed *editor, text string) string {
		t.Helper()
		ed.mu.Lock()
		ed.updates = nil
		ed.mu.Unlock()
		var resp acp.PromptResponse
		if err := ed.call("session/prompt", acp.PromptRequest{SessionID: setup.SessionID, Prompt: []acp.ContentBlock{acp.Text(text)}}, &resp); err != nil {
			t.Fatalf("%s: %v", text, err)
		}
		var out strings.Builder
		for _, u := range ed.seen("agent_message_chunk") {
			out.WriteString(u["content"].(map[string]any)["text"].(string))
		}
		return out.String()
	}
	if out := prompt(ed, "/agent"); !strings.Contains(out, "runs as no agent") || !strings.Contains(out, "- orchestrator: Leads the writers") {
		t.Fatalf("/agent: %q", out)
	}
	if out := prompt(ed, "/agent orchestrator"); !strings.Contains(out, "this session runs as orchestrator now") {
		t.Fatalf("/agent orchestrator: %q", out)
	}
	if len(ed.seen("config_option_update")) != 1 {
		t.Fatal("the editor wasn't told the options again")
	}
	prompt(ed, "go")
	model.mu.Lock()
	system, tools := model.system, model.tools
	model.mu.Unlock()
	if !strings.HasSuffix(system, "\n\nYou lead.") || !strings.Contains(system, "# Your role: orchestrator") || tools != "read task task_status" {
		t.Fatalf("as orchestrator: tools %q, system …%q", tools, system[max(0, len(system)-120):])
	}

	model2 := &roleRecorder{scripted: &scripted{}}
	ed2 := startACP(t, home, model2)
	if err := ed2.call("session/load", acp.LoadSessionRequest{SessionID: setup.SessionID, Cwd: project, MCPServers: []acp.MCPServer{}}, &setup); err != nil {
		t.Fatal(err)
	}
	prompt(ed2, "go on")
	model2.mu.Lock()
	system, tools = model2.system, model2.tools
	model2.mu.Unlock()
	if !strings.HasSuffix(system, "\n\nYou lead.") || tools != "read task task_status" {
		t.Fatalf("loaded again: tools %q", tools)
	}
}
