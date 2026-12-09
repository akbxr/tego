package main

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/akbxr/tego/internal/agent"
	"github.com/akbxr/tego/internal/config"
	"github.com/akbxr/tego/internal/lineedit"
	"github.com/akbxr/tego/internal/llm"
)

// chatUI is a terminal UI without colours or markdown, in the chat view.
func chatUI(out io.Writer) *termUI {
	u := &termUI{out: out, diag: out, atBOL: true, width: func() int { return 80 }}
	u.chat.Store(true)
	return u
}

// The chat view shows what the model answers and nothing of how it got
// there: no thinking, no calls and no results, and one line for the run of
// calls. The footer names the step meanwhile.
func TestChatViewShowsAnswersOnly(t *testing.T) {
	var out bytes.Buffer
	u := chatUI(&out)
	read := json.RawMessage(`{"path":"/p/a.go"}`)
	bash := json.RawMessage(`{"command":"go test ./...\necho done"}`)
	mcp := json.RawMessage(`{"body":"{\"request\":1}"}`)

	u.AfterPrompt()
	u.OnThinking("I should read the file first.")
	if got := u.currentStep(); got != "thinking" {
		t.Fatalf("step while it thinks: %q", got)
	}
	u.OnToolStart("read")
	if got := u.currentStep(); got != "read" {
		t.Fatalf("step while it writes the call: %q", got)
	}
	u.OnTurnEnd(&llm.Message{})
	u.OnToolCall("read", read)
	if got := u.currentStep(); got != "read /p/a.go" {
		t.Fatalf("step while the call runs: %q", got)
	}
	u.OnToolResult("read", read, "1\tpackage a\n2\tfunc A() {}", false)
	if got := u.currentStep(); got != "" {
		t.Fatalf("step after the result: %q", got)
	}
	u.OnToolCall("bash", bash)
	if cmd, _, _ := u.runningBash(); cmd != "go test ./... …" || u.currentStep() != "bash go test ./... …" {
		t.Fatalf("running %q, step %q", cmd, u.currentStep())
	}
	u.OnToolOutput("bash", []byte("ok  \tp\t0.1s\n"))
	u.OnToolResult("bash", bash, "FAIL p\n[exit code 1]", true)
	if cmd, _, _ := u.runningBash(); cmd != "" {
		t.Fatalf("the command's footer state outlived its result: %q", cmd)
	}
	u.OnToolStart("mcp__roblox-studio__open_cloud_invoke")
	if got := u.currentStep(); got != "open_cloud_invoke (roblox-studio)" {
		t.Fatalf("an MCP call's step: %q", got)
	}
	u.OnToolCall("mcp__roblox-studio__open_cloud_invoke", mcp)
	if got := u.currentStep(); got != "open_cloud_invoke (roblox-studio)" {
		t.Fatalf("an MCP call's step with its input: %q", got)
	}
	u.OnToolResult("mcp__roblox-studio__open_cloud_invoke", mcp, "POST https://apis.roblox.com → 200 OK", false)
	u.OnThinking("Now I know.")
	u.OnText("The test ")
	if got := u.currentStep(); got != "" {
		t.Fatalf("step while it answers: %q", got)
	}
	u.OnText("fails.")
	u.OnTurnEnd(&llm.Message{})
	u.Finish()

	// The blank line after the prompt, the run's line, the answer.
	if got, want := out.String(), "\n⋯ 3 tool calls\n\nThe test fails.\n"; got != want {
		t.Fatalf("shown:\n%q\nwant:\n%q", got, want)
	}

	// Text, then calls, then text: two paragraphs with the run between them,
	// and a run the turn ends on is said too. A notice comes after the calls
	// before it.
	out.Reset()
	u.OnText("Looking.")
	u.OnThinking("hm")
	u.OnTurnEnd(&llm.Message{})
	u.OnToolCall("read", read)
	u.OnToolResult("read", read, "x", false)
	u.OnText("Found it, fixing.")
	u.OnTurnEnd(&llm.Message{})
	u.OnToolCall("read", read)
	u.OnToolResult("read", read, "x", false)
	u.OnInfo("anthropic: switching to b@example.com")
	u.OnToolCall("read", read)
	u.OnToolResult("read", read, "x", false)
	u.Finish()
	want := "\nLooking.\n⋯ 1 tool call\n\nFound it, fixing.\n⋯ 1 tool call\nanthropic: switching to b@example.com\n⋯ 1 tool call\n"
	if got := out.String(); got != want {
		t.Fatalf("shown:\n%q\nwant:\n%q", got, want)
	}

	// The full view has no step: each call is on screen where it happens.
	// A switch back while the call runs has it.
	u.setChat(false)
	u.OnToolCall("read", read)
	if got := u.currentStep(); got != "" {
		t.Fatalf("step in the full view: %q", got)
	}
	u.setChat(true)
	if got := u.currentStep(); got != "read /p/a.go" {
		t.Fatalf("step after switching back: %q", got)
	}
}

// What was streamed and hidden is still recorded, so a switch to the full
// view mid-turn shows it.
func TestChatViewRecordsWhatItHides(t *testing.T) {
	var out bytes.Buffer
	u := chatUI(&out)
	grep := json.RawMessage(`{"pattern":"needle"}`)
	u.OnThinking("let me think")
	u.OnText("Hello")
	live := u.takeLive(true)
	if len(live) != 2 || live[0].kind != liveThinking || live[0].text != "let me think" {
		t.Fatalf("live %+v", live)
	}
	u.OnTurnEnd(&llm.Message{})
	u.OnToolCall("grep", grep)
	u.OnToolResult("grep", grep, "a.go:3:needle", false)
	live = u.takeLive(false)
	u.setChat(false)
	out.Reset()
	u.showLive(live)
	if s := out.String(); !strings.Contains(s, "a.go:3:needle") || strings.Contains(s, "⋯") {
		t.Fatalf("the full view shows:\n%q", s)
	}
}

func viewHistory() []llm.Message {
	read := json.RawMessage(`{"path":"/p/a.go"}`)
	return []llm.Message{
		{Role: llm.RoleUser, Blocks: []llm.Block{{Type: llm.BlockText, Text: "why does it fail?"}}},
		{Role: llm.RoleAssistant, Blocks: []llm.Block{
			{Type: llm.BlockThinking, Text: "Read the file first."},
			{Type: llm.BlockText, Text: "Looking."},
			{Type: llm.BlockToolUse, ID: "1", Name: "read", Input: read},
			{Type: llm.BlockToolUse, ID: "2", Name: "grep", Input: json.RawMessage(`{"pattern":"needle"}`)},
		}},
		{Role: llm.RoleUser, Blocks: []llm.Block{
			{Type: llm.BlockToolResult, ToolUseID: "1", Content: "1\tpackage a"},
			{Type: llm.BlockToolResult, ToolUseID: "2", Content: "a.go:3:needle"},
		}},
		{Role: llm.RoleAssistant, Blocks: []llm.Block{{Type: llm.BlockText, Text: "A nil map."}}},
		{Role: llm.RoleUser, Blocks: []llm.Block{{Type: llm.BlockText, Text: "fix it"}}},
		{Role: llm.RoleAssistant, Blocks: []llm.Block{{Type: llm.BlockToolUse, ID: "3", Name: "read", Input: read}}},
		{Role: llm.RoleUser, Blocks: []llm.Block{{Type: llm.BlockToolResult, ToolUseID: "3", Content: "1\tpackage a"}}},
	}
}

func viewApp(t *testing.T, out *bytes.Buffer) *app {
	t.Helper()
	a := &app{cfg: &config.Config{Dir: t.TempDir()}, cwd: "/p", interactive: true, out: out,
		ui:  &termUI{out: out, diag: out, atBOL: true, width: func() int { return 80 }},
		tui: lineedit.Offscreen(lineedit.Options{}, io.Discard)}
	a.status = newStatusBar(palette{}, a.cwd, iconPresets["unicode"])
	a.ag = &agent.Agent{Model: "m", ProviderName: "fake", UI: a.ui, Messages: viewHistory()}
	a.ui.beforeStream, a.ui.toolRun = a.redrawIfResized, a.toolRunning
	return a
}

func savedView(t *testing.T, a *app) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(a.cfg.Dir, "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	var c struct {
		View string `json:"view"`
	}
	if err := json.Unmarshal(data, &c); err != nil {
		t.Fatal(err)
	}
	return c.View
}

// /view and Ctrl+O draw the conversation again in the view chosen, from the
// history, and save the choice.
func TestViewSwitchRedrawsTheConversation(t *testing.T) {
	var out bytes.Buffer
	a := viewApp(t, &out)
	a.viewCommand("chat")
	s := out.String()
	_, conv, _ := strings.Cut(s, "ctrl+o chat view\n") // after the banner
	want := "\n❯ why does it fail?\n\nLooking.\n⋯ 2 tool calls\n\nA nil map.\n\n❯ fix it\n⋯ 1 tool call\n\n" +
		"chat view: thinking is hidden, and a run of tool calls is one line (/view or Ctrl+O shows them)\n"
	if conv != want {
		t.Fatalf("the chat view:\n%q\nwant:\n%q", conv, want)
	}
	if savedView(t, a) != "chat" || a.viewName() != "chat" {
		t.Fatalf("saved %q, view %q", savedView(t, a), a.viewName())
	}

	// The same view again: nothing is drawn again.
	out.Reset()
	a.viewCommand("chat")
	if s := out.String(); s != "chat view (/view or Ctrl+O switches)\n" {
		t.Fatalf("the same view: %q", s)
	}

	// Without an argument it switches: the full view has all of it.
	out.Reset()
	a.viewCommand("")
	s = out.String()
	for _, want := range []string{"❯ why does it fail?", "Read the file first.", "Looking.", "● read /p/a.go", "│ 1\tpackage a", `● grep "needle"`, "A nil map.", "full view: thinking and tool calls are shown"} {
		if !strings.Contains(s, want) {
			t.Errorf("the full view lacks %q:\n%s", want, s)
		}
	}
	if strings.Contains(s, "⋯") || savedView(t, a) != "" {
		t.Fatalf("saved %q, shown:\n%s", savedView(t, a), s)
	}
	out.Reset()
	a.viewCommand("thread")
	if s := out.String(); !strings.Contains(s, "usage: /view [chat|full]") || a.viewName() != "full" {
		t.Fatalf("an unknown view: %q", s)
	}
}

// Mid-turn the agent's goroutine owns the history: the conversation is
// drawn again while a tool runs, or before the next thing the response
// streams, as after a resize.
func TestViewSwitchMidTurn(t *testing.T) {
	var out bytes.Buffer
	a := viewApp(t, &out)
	a.cancel = func() {}

	// A tool runs: drawn again at once, with the results that are not in
	// the history yet.
	grep := json.RawMessage(`{"pattern":"x"}`)
	a.ag.Messages = append(a.ag.Messages, llm.Message{Role: llm.RoleAssistant, Blocks: []llm.Block{
		{Type: llm.BlockToolUse, ID: "4", Name: "grep", Input: grep}, {Type: llm.BlockToolUse, ID: "5", Name: "bash", Input: json.RawMessage(`{"command":"make"}`)}}})
	a.ui.OnToolCall("grep", grep)
	a.ui.OnToolResult("grep", grep, "a.go:1:x", false)
	a.ui.OnToolCall("bash", json.RawMessage(`{"command":"make"}`))
	out.Reset()
	a.setView(true)
	s := out.String()
	if !strings.Contains(s, "❯ fix it\n") || strings.Contains(s, "● grep") || strings.Contains(s, "a.go:1:x") || a.redrawWanted.Load() {
		t.Fatalf("drawn again while a tool runs:\n%q", s)
	}
	if cmd, _, _ := a.ui.runningBash(); cmd != "make" {
		t.Fatalf("the running command's footer state: %q", cmd)
	}
	a.ui.OnToolResult("bash", json.RawMessage(`{"command":"make"}`), "ok", false)
	a.ag.Messages = append(a.ag.Messages, llm.Message{Role: llm.RoleUser, Blocks: []llm.Block{
		{Type: llm.BlockToolResult, ToolUseID: "4", Content: "a.go:1:x"}, {Type: llm.BlockToolResult, ToolUseID: "5", Content: "ok"}}})

	// The response streams: drawn again before its next delta. The calls
	// since the last prompt are one run, in the history by now.
	a.ui.resetLive()
	a.ui.OnThinking("so ")
	out.Reset()
	a.setView(false)
	if out.Len() != 0 || !a.redrawWanted.Load() {
		t.Fatalf("nothing can be drawn between two deltas: %q", out.String())
	}
	a.ui.OnThinking("it works")
	s = out.String()
	if !strings.Contains(s, `● grep "x"`) || !strings.Contains(s, "so it works") || a.redrawWanted.Load() {
		t.Fatalf("the full view, before the next delta:\n%q", s)
	}
	out.Reset()
	a.setView(true)
	a.ui.OnText("Done.")
	a.ui.OnTurnEnd(&llm.Message{})
	a.ui.Finish()
	if s := out.String(); !strings.HasSuffix(s, "\n❯ fix it\n⋯ 3 tool calls\n\nDone.\n") || strings.Contains(s, "so it works") {
		t.Fatalf("the chat view, before the next delta:\n%q", s)
	}
}

// The chat view's footer: the status line says the view is on, the
// activity line names the step, and the live boxes of a running command or
// a file being written stay out. A call that waits for approval shows.
func TestChatViewFooter(t *testing.T) {
	var out bytes.Buffer
	a := viewApp(t, &out)
	a.footerAgent.Store(a.ag)
	a.status.chat, a.status.step = a.ui.chat.Load, a.ui.currentStep
	a.status.update(func(s *statusInfo) { s.busy, s.busySince, s.model = true, time.Now(), "Opus 5.5" })
	bash := json.RawMessage(`{"command":"go test ./internal/agent ./cmd/tego ./internal/llm -count=1 -race -run TestSomethingLong"}`)

	a.ui.OnToolCall("bash", bash)
	if box := strings.Join(a.panel(100), "\n"); !strings.Contains(box, "Bash: go test") {
		t.Fatalf("the full view's live box:\n%s", box)
	}
	if line := a.status.activity(100); strings.Contains(line, "bash") || strings.Contains(strings.Join(a.status.status(100), "\n"), "chat view") {
		t.Fatalf("the full view's footer: %q", line)
	}

	a.ui.setChat(true)
	a.ui.OnToolCall("bash", bash)
	if box := a.panel(100); len(box) != 0 {
		t.Fatalf("a live box in the chat view:\n%s", strings.Join(box, "\n"))
	}
	line := a.status.activity(100)
	if !strings.Contains(line, " Working… 0.") || !strings.Contains(line, " · bash go test ./internal/agent ./cmd/tego ./internal/llm… · ") || !strings.Contains(line, "esc to interrupt") {
		t.Fatalf("activity %q", line)
	}
	if narrow := a.status.activity(50); !strings.Contains(narrow, " · bash go test ./…") {
		t.Fatalf("on a narrow terminal: %q", narrow)
	}
	if st := strings.Join(a.status.status(100), "\n"); !strings.Contains(st, "☰ chat view") {
		t.Fatalf("status %q", st)
	}
	a.ui.showApproval(agent.Approval{Tool: "bash", Input: bash}, "")
	if box := strings.Join(a.panel(100), "\n"); !strings.Contains(box, "waiting for approval") {
		t.Fatalf("the call that waits for approval:\n%s", box)
	}
}
