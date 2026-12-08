package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/akbxr/tego/internal/agent"
)

func TestTodoPanel(t *testing.T) {
	todos := []agent.Todo{
		{Content: "read", Status: "completed", Phase: "Review"},
		{Content: "fix a", Status: "in_progress", Phase: "Fix"},
		{Content: "fix b", Status: "pending", Phase: "Fix"},
		{Content: "test", Status: "pending", Phase: "Verify"},
	}
	got := strings.Join(todoPanel(palette{}, todos, true), "\n")
	// Only the phase being worked on is expanded.
	want := " TODO 1/4\n  ├─ 1. Review · 1/1\n  ├─ 2. Fix · 0/2\n  │  ├─ ▸ fix a\n  │  └─ ○ fix b\n  ├─ 3. Verify · 0/1\n  └─────"
	if got != want {
		t.Fatalf("panel:\n%s\nwant:\n%s", got, want)
	}
	// An unfinished list shows even in a turn that didn't touch it.
	if p := todoPanel(palette{}, todos, false); len(p) == 0 {
		t.Fatal("unfinished list hidden")
	}
	for i := range todos {
		todos[i].Status = "completed"
	}
	// A finished list shows only in the turn that finished it, not in
	// later turns of the session (or while idle).
	if p := todoPanel(palette{}, todos, false); p != nil {
		t.Fatalf("old finished list shown: %q", p)
	}
	if p := todoPanel(palette{}, todos, true); len(p) == 0 {
		t.Fatal("list hidden in the turn that finished it")
	}
}

// The box of a call being written stands above the TODO panel, where the
// finished box will be printed.
func TestLiveBoxAboveTodoPanel(t *testing.T) {
	u, _ := boxUI(80)
	ag := &agent.Agent{}
	in, _ := json.Marshal(map[string]any{"todos": []agent.Todo{{Content: "fix it", Status: "in_progress"}}})
	if _, err := (&agent.TodoTool{Parent: ag}).Run(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	a := &app{ui: u, status: newStatusBar(palette{}, "/p", iconPresets["unicode"])}
	a.footerAgent.Store(ag)
	stream(u, "w1", "write", `{"path":"/p/main.go","content":"package main\n`)
	aged(u)
	got := strings.Join(a.panel(80), "\n")
	box, todo := strings.Index(got, "Write: main.go"), strings.Index(got, "TODO")
	if box < 0 || todo < 0 || box > todo {
		t.Fatalf("live box not above the TODO panel:\n%s", got)
	}
}

func TestAgentsPanel(t *testing.T) {
	start := time.Now().Add(-3 * time.Second)
	subs := []agent.SubagentStatus{
		{Name: "Done", State: agent.SubDone, Started: start, Ended: start.Add(time.Second)},
		{Name: "Run", State: agent.SubRunning, Started: start, Tools: 2, Last: "read /w/a.go"},
		{Name: "Wait", State: agent.SubQueued},
	}
	got := strings.Join(agentsPanel(palette{}, subs, 100, "/w"), "\n")
	for _, want := range []string{"Subagents 1 running · 1 queued", "├─ ", " Run · 3.", "2 tools", "│  └ read a.go", "○ Wait · queued", "└─ ✓ Done · 1.0s"} {
		if !strings.Contains(got, want) {
			t.Fatalf("panel lacks %q:\n%s", want, got)
		}
	}
	// Running rows come first.
	if strings.Index(got, "Run") > strings.Index(got, "Wait") || strings.Index(got, "Wait") > strings.Index(got, "Done") {
		t.Fatalf("order:\n%s", got)
	}
	subs[1].State = agent.SubDone
	subs[2].State = agent.SubDone
	if p := agentsPanel(palette{}, subs, 100, "/w"); p != nil {
		t.Fatalf("panel after the task: %q", p)
	}
}

// A lead's own subagents show under it while it runs: counted with the
// rest, one level in, and within the panel's rows. /agents lists them all.
func TestAgentsPanelShowsALeadsSubagents(t *testing.T) {
	start := time.Now().Add(-5 * time.Second)
	run := func(name, last string) agent.SubagentStatus {
		return agent.SubagentStatus{Name: name, State: agent.SubRunning, Started: start, Last: last}
	}
	ep1 := run("Episode1", "task Writer, Critic")
	ep1.Agent = "lead"
	ep1.Subs = []agent.SubagentStatus{
		{Name: "Critic", State: agent.SubQueued},
		run("Writer", "write /w/notes/ep1.md"),
	}
	done := agent.SubagentStatus{Name: "Episode0", State: agent.SubDone, Started: start, Ended: start.Add(time.Second),
		Subs: []agent.SubagentStatus{{Name: "OldWriter", State: agent.SubDone, Started: start, Ended: start.Add(time.Second)}}}
	subs := []agent.SubagentStatus{done, ep1, run("Solo", "grep foo")}
	got := agentsPanel(palette{}, subs, 100, "/w")
	want := []string{
		" Subagents 3 running · 1 queued",
		"  ├─ ", // Episode1 (lead), then its own
		"  │  ├─ ",
		"  │  │  └ write notes/ep1.md",
		"  │  └─ ○ Critic · queued",
		"  ├─ ", // Solo
		"  │  └ grep foo",
		"  └─ ✓ Episode0 · 1.0s",
	}
	if len(got) != len(want) {
		t.Fatalf("%d rows:\n%s", len(got), strings.Join(got, "\n"))
	}
	for i, w := range want {
		if !strings.HasPrefix(got[i], w) {
			t.Fatalf("row %d is %q, want %q…:\n%s", i, got[i], w, strings.Join(got, "\n"))
		}
	}
	if !strings.Contains(got[1], "Episode1 (lead)") || !strings.Contains(got[2], "Writer") || strings.Contains(strings.Join(got, "\n"), "OldWriter") ||
		strings.Contains(strings.Join(got, "\n"), "task Writer, Critic") {
		t.Fatalf("panel:\n%s", strings.Join(got, "\n"))
	}

	// More than the panel's rows, at any level: the rest is counted.
	for i := range 6 {
		ep1.Subs = append(ep1.Subs, run(fmt.Sprintf("Extra%d", i), ""))
	}
	got = agentsPanel(palette{}, []agent.SubagentStatus{ep1, run("Solo", "")}, 100, "/w")
	all := strings.Join(got, "\n")
	if n := strings.Count(all, "Extra"); n != panelAgents-2 || !strings.Contains(all, "  │  └─ … 3 more") || !strings.Contains(all, "  └─ … 1 more") {
		t.Fatalf("%d extra rows:\n%s", n, all)
	}

	nodes := flattenAgents(subs, "", 0)
	var paths []string
	for _, n := range nodes {
		paths = append(paths, fmt.Sprintf("%d %s", n.depth, n.path))
	}
	if strings.Join(paths, "; ") != "0 Episode0; 1 Episode0 › OldWriter; 0 Episode1; 1 Episode1 › Critic; 1 Episode1 › Writer; 0 Solo" {
		t.Fatalf("flattened: %v", paths)
	}
}

// A task call that has ended stays out of the panel: background tasks
// started after it show alone (its finished subagents did come back, as if
// part of them).
func TestPanelSubagentsDropsAnEndedCall(t *testing.T) {
	start := time.Now().Add(-time.Hour)
	ended := []agent.SubagentStatus{{Name: "PFShotStamps", State: agent.SubDone, Started: start, Ended: start.Add(time.Minute)}}
	bg := []agent.SubagentStatus{{Name: "LPDirectorRules", ID: "t26", State: agent.SubRunning, Started: time.Now()}}
	got := strings.Join(agentsPanel(palette{}, panelSubagents(ended, bg), 100, "/w"), "\n")
	if !strings.Contains(got, "LPDirectorRules") || strings.Contains(got, "PFShotStamps") {
		t.Fatalf("panel:\n%s", got)
	}
	// While the call runs, its finished subagents show beside the running ones.
	running := append(ended, agent.SubagentStatus{Name: "Other", State: agent.SubRunning, Started: time.Now()})
	got = strings.Join(agentsPanel(palette{}, panelSubagents(running, bg), 100, "/w"), "\n")
	for _, want := range []string{"PFShotStamps", "Other", "LPDirectorRules"} {
		if !strings.Contains(got, want) {
			t.Fatalf("panel lacks %q:\n%s", want, got)
		}
	}
	if len(panelSubagents(ended, nil)) != 0 {
		t.Fatal("an ended call alone shows")
	}
}

func TestTaskBoxReplay(t *testing.T) {
	u := &termUI{out: io.Discard, diag: io.Discard, atBOL: true, width: func() int { return 60 }}
	// The live state belongs to a later call: the box must use the output.
	u.subagents = func() []agent.SubagentStatus {
		return []agent.SubagentStatus{{Name: "Other", Prompt: "x", State: agent.SubDone}}
	}
	in := json.RawMessage(`{"tasks":[{"name":"A","prompt":"look at a"},{"name":"B","prompt":"look at b"}]}`)
	out := "## A (done)\nfine\n\n## B (failed: boom)\n(no report)"
	box := u.taskBox(in, out, false)
	for _, want := range []string{"Task: 2 agents", "• A  look at a", "✓ A", "✗ B", "boom", "✗ 1 failed"} {
		if !strings.Contains(box, want) {
			t.Fatalf("box lacks %q:\n%s", want, box)
		}
	}
	if strings.Contains(box, "Other") {
		t.Fatalf("box used another call's subagents:\n%s", box)
	}

	// A call refused before it ran shows why, not the last call's
	// subagents, even when they had the same prompt.
	u.subagents = func() []agent.SubagentStatus {
		return []agent.SubagentStatus{{Name: "Earlier", Prompt: "look at a", State: agent.SubDone}}
	}
	in = json.RawMessage(`{"tasks":[{"name":"A","prompt":"look at a"}]}`)
	box = u.taskBox(in, "task A: model nowhere/x: not logged in to nowhere. Name another model, or omit model", true)
	for _, want := range []string{"• A  look at a", "not logged in to nowhere", "✗ failed"} {
		if !strings.Contains(box, want) {
			t.Fatalf("box lacks %q:\n%s", want, box)
		}
	}
	if strings.Contains(box, "Earlier") {
		t.Fatalf("box used the last call's subagents:\n%s", box)
	}
}
