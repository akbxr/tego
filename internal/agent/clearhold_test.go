package agent

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/akbxr/tego/internal/llm"
	"github.com/akbxr/tego/internal/tools"
)

// sizedTool answers with chars characters.
type sizedTool struct {
	name  string
	chars int
}

func (s sizedTool) Def() llm.Tool { return llm.Tool{Name: s.name} }
func (s sizedTool) Run(context.Context, json.RawMessage) (string, error) {
	return strings.Repeat("x", s.chars), nil
}

// passes are the numbers of results cleared after each pass of s.
func passes(t *testing.T, s *clearingServer) []int {
	t.Helper()
	var out []int
	for i := 1; i < len(s.cleared); i++ {
		if s.cleared[i] < s.cleared[i-1] {
			t.Fatalf("request %d cleared less than the one before: %v", i, s.cleared)
		}
		if s.cleared[i] != s.cleared[i-1] {
			out = append(out, s.cleared[i])
		}
	}
	if s.rewrites != len(out) {
		t.Fatalf("%d passes, %d cache rewrites: %v", len(out), s.rewrites, s.cleared)
	}
	return out
}

// A subagent whose context is mostly what cannot be cleared (thinking,
// what it wrote), with results the server takes for five times their size
// (images): the first trigger left alone passed every 16 tool uses, writing
// 200-500k tokens again to drop 40k. Held, a pass comes when the tool uses
// have doubled.
func TestClearingPassesPutOff(t *testing.T) {
	s := &clearingServer{featured: featured{clears: true}, perResult: 2_500, other: 5_000, calls: 90, overcount: 5, write: 1.25}
	a := &Agent{Provider: s, UI: nopUI{}, AutoCompact: true, ContextWindow: 1_000_000, Subagent: true,
		Tools: []tools.Tool{sizedTool{"bash", 10_000}}}
	if err := a.Run(context.Background(), "go"); err != nil {
		t.Fatal(err)
	}
	got := passes(t, s)
	if len(got) != 3 || got[1] != 2*got[0] || got[2] != 2*got[1] || s.fixedPasses <= len(got) {
		t.Fatalf("passes cleared %v; the first trigger alone passed %d times", got, s.fixedPasses)
	}
	if s.cost >= s.fixedCost*0.95 {
		t.Fatalf("cost %.0fk, with the first trigger alone %.0fk", s.cost/1000, s.fixedCost/1000)
	}
	t.Logf("%d requests: %.0fk input-token equivalents, %.0fk with the first trigger alone (%.0f%% less)", s.prompts, s.cost/1000, s.fixedCost/1000, 100-100*s.cost/s.fixedCost)
}

// Where the passes free what they should (results of text, which the
// server counts as they are), the trigger is left alone: the same passes
// at the same cost as before.
func TestClearingLeftAloneWhereItPays(t *testing.T) {
	for _, c := range []struct{ perResult, other, calls int }{{10_000, 500, 120}, {3_000, 3_000, 140}, {6_000, 1_000, 200}} {
		s := &clearingServer{featured: featured{clears: true}, perResult: c.perResult, other: c.other, calls: c.calls, write: 2}
		a := &Agent{Provider: s, UI: nopUI{}, AutoCompact: true, ContextWindow: 1_000_000, LongCache: true,
			Tools: []tools.Tool{sizedTool{"bash", c.perResult * 4}}}
		if err := a.Run(context.Background(), "go"); err != nil {
			t.Fatal(err)
		}
		if got := passes(t, s); len(got) < 2 || len(got) != s.fixedPasses || s.cost != s.fixedCost || a.clearHeld || a.clearUses != a.clearBase {
			t.Fatalf("%+v: passes cleared %v (the first trigger alone: %d), cost %.0fk against %.0fk, held %v", c, got, s.fixedPasses, s.cost/1000, s.fixedCost/1000, a.clearHeld)
		}
	}
}

// Put off, a pass does not wait for the tool uses to double when it pays
// sooner: once it would free what a pass should, and the results it clears
// have cost in cache reads what writing the rest again does. Never sooner
// than the first trigger would have passed.
func TestClearingPassesWhenItPays(t *testing.T) {
	s := &clearingServer{featured: featured{clears: true}, perResult: 4_000, other: 2_000, calls: 150, overcount: 5, write: 2}
	a := &Agent{Provider: s, UI: nopUI{}, AutoCompact: true, ContextWindow: 1_000_000, LongCache: true,
		Tools: []tools.Tool{sizedTool{"bash", 16_000}}}
	if err := a.Run(context.Background(), "go"); err != nil {
		t.Fatal(err)
	}
	got := passes(t, s)
	t.Logf("%d requests, passes %v (first trigger alone: %d): %.0fk input-token equivalents, %.0fk with the first trigger alone", s.prompts, got, s.fixedPasses, s.cost/1000, s.fixedCost/1000)
	if len(got) < 4 || len(got) >= s.fixedPasses {
		t.Fatalf("passes cleared %v; the first trigger alone passed %d times", got, s.fixedPasses)
	}
	early := false
	for i := 1; i < len(got); i++ {
		if got[i]-got[i-1] <= a.clearBase-clearKeep {
			t.Fatalf("pass %d came sooner than the first trigger (%d) would have: %v", i, a.clearBase, got)
		}
		early = early || got[i] < 2*got[i-1]
	}
	if !early {
		t.Fatalf("every pass waited for the tool uses to double: %v", got)
	}
	if s.cost > s.fixedCost {
		t.Fatalf("cost %.0fk, with the first trigger alone %.0fk", s.cost/1000, s.fixedCost/1000)
	}
	t.Logf("%d requests, passes %v: %.0fk input-token equivalents, %.0fk with the first trigger alone", s.prompts, got, s.cost/1000, s.fixedCost/1000)
}

// The trigger after a pass.
func TestHeldTrigger(t *testing.T) {
	// 60 tool uses of 4k tokens each, 20 cleared by a pass started at 25.
	agent := func() *Agent {
		a := &Agent{AutoCompact: true, ContextWindow: 1_000_000, Messages: toolTurns(60, "bash"),
			clearUses: 25, clearBase: 25, cleared: 20, clearHeld: true, LastCtx: 300_000, lastReply: time.Now()}
		for i := range a.Messages {
			if b := &a.Messages[i].Blocks[0]; b.Type == llm.BlockToolResult {
				b.Content = strings.Repeat("x", 16_000)
			}
		}
		return a
	}
	a := agent()
	if got := a.resultTokens(20, 52); got < 32*4_000 || got > 32*4_100 {
		t.Fatalf("results 21 to 52: %d tokens", got)
	}
	// Held at what clears those 20 again in one pass, while the results a
	// pass would clear (32 of 4k) have not cost what writing the rest
	// (300k less them, at 1.15) would.
	if p := a.clearPolicy(); p.TriggerToolUses != 25 || a.clearCarry < 12_000 || a.clearCarry > 13_000 {
		t.Fatalf("trigger %d, carried %.0f", p.TriggerToolUses, a.clearCarry)
	}
	a.cleared = 22 // as the server said
	if p := a.clearPolicy(); p.TriggerToolUses != 27 {
		t.Fatalf("22 cleared: trigger %d", p.TriggerToolUses)
	}
	// They have: a pass, 3 below the tool uses so far.
	a = agent()
	a.clearCarry = 200_000
	if p := a.clearPolicy(); p.TriggerToolUses != 57 || a.clearCarry != 0 {
		t.Fatalf("a pass that pays: trigger %d, carried %.0f", p.TriggerToolUses, a.clearCarry)
	}
	for name, set := range map[string]func(a *Agent){
		// ... but not sooner than the first trigger would have passed,
		"first trigger": func(a *Agent) { a.clearBase = 40 },
		// nor for less than a pass has to free,
		"little to free": func(a *Agent) { a.cleared = 45 },
		// nor before it has cost that (twice the input price to write here).
		"1-hour cache": func(a *Agent) { a.LongCache = true },
	} {
		a = agent()
		a.clearCarry = 200_000
		set(a)
		if p := a.clearPolicy(); p.TriggerToolUses != a.cleared+clearKeep-1 {
			t.Errorf("%s: trigger %d with %d cleared", name, p.TriggerToolUses, a.cleared)
		}
	}
	// Near the point where tego drops old output itself: as before, a pass
	// as soon as the first trigger would have passed.
	a = agent()
	a.LastCtx = 460_000
	if p := a.clearPolicy(); p.TriggerToolUses != 57 {
		t.Fatalf("near the elision point: trigger %d", p.TriggerToolUses)
	}
	// The cache has expired: a pass costs nothing, if it clears more.
	a = agent()
	a.lastReply = time.Now().Add(-2 * time.Hour)
	if p := a.clearPolicy(); p.TriggerToolUses != 57 || a.clearBase != 57 {
		t.Fatalf("cold cache: trigger %d, base %d", p.TriggerToolUses, a.clearBase)
	}
	a = agent()
	a.lastReply, a.cleared, a.clearUses = time.Now().Add(-2*time.Hour), 54, 59
	if p := a.clearPolicy(); p.TriggerToolUses != 59 {
		t.Fatalf("cold cache with nothing more to clear: trigger %d", p.TriggerToolUses)
	}
	// A pass the server made resets what was carried.
	a = agent()
	a.UI, a.clearCarry = nopUI{}, 50_000
	a.noteServerEdits(&llm.Message{ClearedToolUses: 40})
	if a.clearCarry != 0 || a.cleared != 40 {
		t.Fatalf("after a pass: carried %.0f, cleared %d", a.clearCarry, a.cleared)
	}
	// The trigger is held from the first pass that freed less than a pass
	// should (10 results of 4k here, of the 80k), and left alone until one.
	a = agent()
	a.UI, a.clearHeld = nopUI{}, false
	if p := a.clearPolicy(); p.TriggerToolUses != 25 || a.clearCarry != 0 {
		t.Fatalf("not held: trigger %d, carried %.0f", p.TriggerToolUses, a.clearCarry)
	}
	a.noteServerEdits(&llm.Message{ClearedToolUses: 42}) // 22 more: 88k
	if a.clearHeld {
		t.Fatal("held after a pass that freed 88k")
	}
	a.noteServerEdits(&llm.Message{ClearedToolUses: 52})
	if p := a.clearPolicy(); !a.clearHeld || p.TriggerToolUses != 57 {
		t.Fatalf("after a pass that freed 40k: held %v, trigger %d", a.clearHeld, p.TriggerToolUses)
	}
}

// A resumed history goes by the lowest trigger it was sent with.
func TestRestoredClearBase(t *testing.T) {
	reply := func(cleared, trigger int) llm.Message {
		return llm.Message{Role: llm.RoleAssistant, Usage: &llm.Usage{}, ClearedToolUses: cleared, ClearTrigger: trigger}
	}
	user := llm.Message{Role: llm.RoleUser, Blocks: []llm.Block{text("go")}}
	a := &Agent{UI: nopUI{}}
	a.SetHistory([]llm.Message{user, reply(0, 0), user, reply(18, 23), user, reply(36, 23), user, reply(36, 41), user})
	if a.clearUses != 41 || a.clearBase != 23 || a.cleared != 36 || a.clearCarry != 0 || !a.clearHeld {
		t.Fatalf("trigger %d, base %d, cleared %d, held %v", a.clearUses, a.clearBase, a.cleared, a.clearHeld)
	}
	// One never held is not held when resumed.
	a.SetHistory([]llm.Message{user, reply(0, 0), user, reply(18, 23), user, reply(36, 23), user})
	if a.clearUses != 23 || a.clearBase != 23 || a.clearHeld {
		t.Fatalf("trigger %d, base %d, held %v", a.clearUses, a.clearBase, a.clearHeld)
	}
}
