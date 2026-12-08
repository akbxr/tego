package agent

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/akbxr/tego/internal/llm"
	"github.com/akbxr/tego/internal/tools"
)

// thinkingOnly is a reply that ends the turn with thinking and nothing else.
func thinkingOnly() llm.Message {
	return llm.Message{Role: llm.RoleAssistant, StopReason: "end_turn", Blocks: []llm.Block{{Type: llm.BlockThinking, Signature: "sig"}}}
}

func emptyTurns(msgs []llm.Message) int {
	n := 0
	for _, m := range msgs {
		if m.Role == llm.RoleAssistant && strings.TrimSpace(textOf(&m)) == "" && len(toolUses(m)) == 0 {
			n++
		}
	}
	return n
}

func toolUses(m llm.Message) []llm.Block {
	var out []llm.Block
	for _, b := range m.Blocks {
		if b.Type == llm.BlockToolUse {
			out = append(out, b)
		}
	}
	return out
}

// A reply with no text and no tool call is not an answer: it stays out of
// the history and the model is asked once more. What it says then ends the
// turn.
func TestEmptyReplyIsAskedAgain(t *testing.T) {
	ui := &infoUI{}
	prov := &recorder{replies: []llm.Message{
		assistant(text("Let me look."), call("t1", "bash", `{"command":"ls"}`)),
		thinkingOnly(),
		assistant(text("Nothing there.")),
	}}
	a := &Agent{Provider: prov, UI: ui, Tools: []tools.Tool{namedTool{name: "bash"}}}
	if err := a.Run(context.Background(), "find it"); err != nil {
		t.Fatal(err)
	}
	if len(prov.replies) != 0 || emptyTurns(a.Messages) != 0 || a.LastText() != "Nothing there." {
		t.Fatalf("%d replies left, %d empty turns kept, answer %q", len(prov.replies), emptyTurns(a.Messages), a.LastText())
	}
	if r := reminders(a.Messages); len(r) != 1 || !strings.Contains(r[0], "Your last reply was empty: it had no text and no tool call.") {
		t.Fatalf("reminders %q", r)
	}
	if got := lastUserText(prov.seen[2]); !strings.Contains(got, "If you are done, write your answer now") {
		t.Fatalf("the third request ended with %q", got)
	}
	if len(ui.infos) != 1 || ui.infos[0] != "empty reply (no text, no tool call): asking the model again" {
		t.Fatalf("infos %q", ui.infos)
	}

	// A reply with no blocks at all is one too, and so is one that only
	// stopped for a tool call it never wrote. A reply the output limit cut
	// off has its own way on.
	for _, m := range []llm.Message{{StopReason: "end_turn"}, {StopReason: "tool_use"}, {StopReason: "end_turn", Blocks: []llm.Block{text(" \n")}}} {
		if !emptyReply(&m) {
			t.Errorf("%+v is an empty reply", m)
		}
	}
	for _, m := range []llm.Message{{StopReason: "max_tokens"}, {StopReason: llm.StopContextFull}, {StopReason: "end_turn", Blocks: []llm.Block{text("ok")}}} {
		if emptyReply(&m) {
			t.Errorf("%+v is not an empty reply", m)
		}
	}
}

// Empty again after it was asked: the run ends with an error that says so,
// and neither empty reply is in the history. /retry asks once more.
func TestEmptyReplyTwiceEndsTheRun(t *testing.T) {
	prov := &recorder{replies: []llm.Message{thinkingOnly(), {Role: llm.RoleAssistant, StopReason: "end_turn"}, assistant(text("Here it is."))}}
	a := &Agent{Provider: prov, UI: nopUI{}}
	err := a.Run(context.Background(), "say it")
	if !errors.Is(err, ErrEmptyReply) || emptyTurns(a.Messages) != 0 {
		t.Fatalf("err %v, %d empty turns kept", err, emptyTurns(a.Messages))
	}
	if last := a.Messages[len(a.Messages)-1]; last.Role != llm.RoleUser || len(reminders(a.Messages)) != 1 {
		t.Fatalf("the history ends with %+v", last)
	}
	if err := a.Continue(context.Background()); err != nil || a.LastText() != "Here it is." {
		t.Fatalf("continued: %v, %q", err, a.LastText())
	}
}

// A subagent whose last reply is empty: asked again, its report is what it
// then writes, not a line from the middle of its work. Empty twice, the
// task fails and says why.
func TestSubagentsEmptyReply(t *testing.T) {
	run := func(replies ...llm.Message) string {
		t.Helper()
		parent := &Agent{Provider: &recorder{replies: replies}, UI: nopUI{}}
		task := &TaskTool{Parent: parent, Env: &tools.Env{Cwd: t.TempDir()}}
		out, err := task.Run(context.Background(), json.RawMessage(`{"tasks":[{"name":"A","prompt":"look for it"}]}`))
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	looking := assistant(text("I'll look in the build folder first."), call("g1", "glob", `{"pattern":"*.none"}`))
	if out := run(looking, thinkingOnly(), assistant(text("REPORT: nothing matches."))); !strings.Contains(out, "## A (done)\nREPORT: nothing matches.") {
		t.Fatalf("asked again:\n%s", out)
	}
	out := run(looking, thinkingOnly(), thinkingOnly())
	if !strings.Contains(out, "## A (failed: the model ended its turn with no text and no tool call, twice") || !strings.Contains(out, `[resume: "A" goes on with its context]`) {
		t.Fatalf("empty twice:\n%s", out)
	}
}
