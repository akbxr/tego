package agent

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/akbxr/tego/internal/llm"
	"github.com/akbxr/tego/internal/tools"
)

// judge answers watchdog checks with a fixed verdict.
type judge struct {
	mu      sync.Mutex
	answer  string
	prompts []string
	caps    []int // max_tokens of each check
	cut     bool  // it thinks to the output limit and never answers
}

func (j *judge) Name() string { return "judge" }

func (j *judge) Stream(_ context.Context, req *llm.Request, _ func(llm.Event)) (*llm.Message, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if req.System != watchdogSystem || req.Class != llm.ClassAuxiliary || len(req.Tools) != 0 {
		panic("not a watchdog request")
	}
	j.prompts, j.caps = append(j.prompts, req.Messages[0].Blocks[0].Text), append(j.caps, req.MaxTokens)
	if j.cut {
		return &llm.Message{Role: llm.RoleAssistant, StopReason: "max_tokens", Blocks: []llm.Block{{Type: llm.BlockThinking, Signature: "s"}},
			Usage: &llm.Usage{Input: 1000, Output: req.MaxTokens}}, nil
	}
	return &llm.Message{Role: llm.RoleAssistant, Blocks: []llm.Block{{Type: llm.BlockText, Text: j.answer}},
		Usage: &llm.Usage{Input: 1000, Output: 10}}, nil
}

func watchedTask(t *testing.T, prov llm.Provider, j *judge, every int) *TaskTool {
	return &TaskTool{Parent: &Agent{Provider: prov, UI: nopUI{}}, Env: &tools.Env{Cwd: t.TempDir()}, Watchdog: every,
		Small: func() (SmallModel, bool) { return SmallModel{Provider: j, Model: "small"}, true }}
}

func runWorker(t *testing.T, task *TaskTool) string {
	t.Helper()
	in, _ := json.Marshal(map[string]any{"tasks": []map[string]string{{"name": "Worker", "prompt": "fix the build"}}})
	out, err := task.Run(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// Stuck twice in a row: told once, then it writes its report and stops.
func TestWatchdogStopsAStuckSubagent(t *testing.T) {
	prov := &busyProvider{stopAt: 400} // would stop by itself much later
	j := &judge{answer: "STUCK: it runs the same glob over and over"}
	out := runWorker(t, watchedTask(t, prov, j, 3))
	if !strings.Contains(out, "failed: stopped by the watchdog, no progress: it runs the same glob over and over") {
		t.Fatalf("report:\n%s", out)
	}
	if prov.requests >= 400 {
		t.Fatal("ran to the end")
	}
	var warned, final bool
	for _, s := range prov.lastSeen {
		warned = warned || strings.Contains(s, "A check of your latest requests found no real progress")
		final = final || strings.Contains(s, "A second check found no real progress") && strings.Contains(s, "This is your last response")
	}
	if !warned || !final {
		t.Fatalf("warned %v, final %v", warned, final)
	}
	// It judged the task and the calls made since the last check.
	if len(j.prompts) < 2 || !strings.Contains(j.prompts[0], "<task>\nfix the build\n</task>") || !strings.Contains(j.prompts[0], "→ glob") {
		t.Fatalf("prompts %q", j.prompts)
	}
	if strings.Contains(j.prompts[1], "*.x1 ") || strings.Contains(j.prompts[1], "*.x1\n") {
		t.Fatalf("second check saw the first's requests again:\n%s", j.prompts[1])
	}
}

// Progress: it goes on to the end, checked along the way.
func TestWatchdogLetsProgressGoOn(t *testing.T) {
	prov := &busyProvider{stopAt: 30}
	j := &judge{answer: "PROGRESS"}
	out := runWorker(t, watchedTask(t, prov, j, 5))
	if prov.requests != 30 || !strings.Contains(out, "(done)\nall done") {
		t.Fatalf("%d requests:\n%s", prov.requests, out)
	}
	// Checks run beside the subagent: on a fast machine it can end before
	// the first one has asked.
	deadline := time.Now().Add(5 * time.Second)
	for j.count() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if j.count() == 0 {
		t.Fatal("never checked")
	}
}

// A check that brings no verdict counts as progress, as it did, but says
// so: at a cap of 100 tokens a model that thinks first often never got to
// its answer, and the watchdog then watched nothing without anyone knowing.
func TestWatchdogSaysWhenACheckBringsNoVerdict(t *testing.T) {
	j := &judge{cut: true}
	w := &Watchdog{Every: 3, Provider: j, Model: "small", Task: "fix the build"}
	v := w.check(context.Background(), "→ glob *.x1\n  ✓ none", 3)
	if v.stuck || v.lost != "the check hit its output limit before answering" || v.usage == nil {
		t.Fatalf("verdict %+v", v)
	}
	// Room for the thinking that comes before the one line.
	if len(j.caps) != 1 || j.caps[0] != sideMaxTokens || sideMaxTokens < 2000 {
		t.Fatalf("output caps %v", j.caps)
	}
	j.cut, j.answer = false, ""
	if v := w.check(context.Background(), "x", 3); v.lost != "the check's answer was empty" {
		t.Fatalf("an empty answer: %+v", v)
	}
	j.answer = "STUCK: same glob again"
	if v := w.check(context.Background(), "x", 3); !v.stuck || v.lost != "" {
		t.Fatalf("a verdict: %+v", v)
	}
	stopped, cancel := context.WithCancel(context.Background())
	cancel()
	if v := w.check(stopped, "x", 3); v.lost != "" || v.stuck {
		t.Fatalf("a check nobody waits for: %+v", v)
	}

	// The subagent's log has the line; it goes on.
	ui := &infoUI{}
	a := &Agent{UI: ui, Watchdog: &Watchdog{Every: 3, ch: make(chan verdict, 1)}}
	a.Watchdog.ch <- verdict{lost: "the check hit its output limit before answering"}
	if stop, _ := a.watchdogTurn(context.Background(), 2); stop {
		t.Fatal("stopped on a check with no verdict")
	}
	if len(ui.infos) != 1 || ui.infos[0] != "watchdog: no verdict (the check hit its output limit before answering); counted as progress" {
		t.Fatalf("infos %q", ui.infos)
	}
}

func (j *judge) count() int {
	j.mu.Lock()
	defer j.mu.Unlock()
	return len(j.prompts)
}

func TestParseVerdict(t *testing.T) {
	for answer, want := range map[string]verdict{
		"PROGRESS":                     {},
		"progress, it fixed two tests": {},
		"STUCK: same error again":      {stuck: true, reason: "same error again"},
		"**STUCK** - drifted to docs":  {stuck: true, reason: "drifted to docs"},
		"stuck — loops\nmore":          {stuck: true, reason: "loops"},
		"STUCK":                        {stuck: true, reason: "no reason given"},
		"":                             {},
	} {
		if got := parseVerdict(answer, nil); got != want {
			t.Errorf("%q: %+v, want %+v", answer, got, want)
		}
	}
}

func TestWatchdogDigestKeepsTheNewest(t *testing.T) {
	var msgs []llm.Message
	for i := range 400 {
		in, _ := json.Marshal(map[string]string{"command": "make " + strings.Repeat("x", 50) + string(rune('a'+i%26))})
		msgs = append(msgs,
			llm.Message{Role: llm.RoleAssistant, Blocks: []llm.Block{{Type: llm.BlockText, Text: "trying again"}, {Type: llm.BlockToolUse, Name: "bash", Input: in}}},
			llm.Message{Role: llm.RoleUser, Blocks: []llm.Block{{Type: llm.BlockToolResult, Content: "error: no rule\nmore", IsError: true}}})
	}
	d := watchdogDigest(msgs)
	if len(d) > 12500 || !strings.HasPrefix(d, "[") || !strings.Contains(d, "earlier lines left out]") ||
		!strings.HasSuffix(d, "  ✗ error: no rule") || !strings.Contains(d, "→ ") {
		t.Fatalf("digest (%d bytes):\n%s", len(d), d[:300])
	}
}
