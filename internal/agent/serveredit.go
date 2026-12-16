package agent

import (
	"fmt"
	"sort"

	"github.com/akbxr/tego/internal/llm"
)

// Server-side clearing of old tool results (Anthropic context editing,
// clear_tool_uses), as Claude Code does it: the trigger counts tool uses.
// Once the prompt passes clearTrigger tokens, tego sets the trigger just
// below the number of tool uses so far; the server clears all but the last
// clearKeep results, and then nothing more until that many tool uses have
// piled up again, so the turns in between keep hitting the cache. Each
// pass rewrites the cache once, so a pass must also free clearAtLeast
// tokens. When the cache has expired anyway, the trigger is set afresh.
//
// The trigger was a token count before: most of a long session (text,
// thinking, edit inputs) cannot be cleared, so the prompt stayed above it,
// the server cleared a little more on every new tool use, and sessions past
// 600k tokens rewrote the whole cache again and again (127 times in three
// days, ~$450 of cache writes at API prices).
//
// Passes that free little are put off. The server keeps nothing between
// requests: reading the history from the start, it clears all but the last
// clearKeep results each time clearUses+1 tool uses stand uncleared, if
// that frees clearAtLeast by its own count, which takes an image for 3 to
// 10 times its tokens. So where results are images it passes every
// clearUses-5 tool uses whatever that frees: a subagent that reached 200k
// tokens with 26 tool uses (thinking, images) wrote its 220-300k context
// again every 13 requests to drop 18-59k of it.
//
// After a pass that has cleared C results, the trigger C+5 clears those
// same C in one pass (the cached prompt is read as before) and none more
// until 2C+6 tool uses; and one 3 below the tool uses so far passes now.
// Both measured, with excluded tools between. So once a pass has freed
// less than clearAtLeast as counted here, tego holds the trigger at C+5
// until a pass would free that much and the results it clears have cost as
// much in cache reads as writing the rest of the context again will (the
// point where a pass pays whatever comes after), though no sooner than the
// first trigger would have passed, and at once when the context nears the
// point where old output is dropped here. Where passes free what they
// should, the trigger is left alone as before.
const (
	clearTrigger = 200_000 // tokens before the first pass
	clearAtLeast = 80_000
	clearKeep    = 6  // most recent tool uses always kept
	clearBelow   = 3  // the trigger is this far below the tool uses so far
	clearMinUses = 20 // fewer clearable tool uses: not worth a pass
)

// clearPolicy is sent with every request; providers that cannot clear
// server-side ignore it. nil until the prompt passes clearTrigger.
func (a *Agent) clearPolicy() *llm.ClearPolicy {
	if !a.AutoCompact || a.ContextWindow <= 0 {
		return nil
	}
	at := min(clearTrigger, a.CompactAt()*elideSoftRatio/100)
	switch {
	case (a.clearUses == 0 || a.cacheIdle() > 0) && a.LastCtx > at:
		// The first time the prompt is past at, and once the cache has
		// expired (a pass then costs nothing): a pass now, if it clears more
		// than is cleared.
		if n := a.clearableSince(0) - clearBelow; n > clearKeep && n >= clearMinUses && n-clearKeep+1 > a.cleared {
			a.clearUses, a.clearBase, a.clearCarry = n, n, 0
		}
	case a.clearUses > 0 && a.cleared > 0 && a.clearHeld:
		a.clearUses = a.heldTrigger()
	}
	if a.clearUses == 0 {
		return nil
	}
	return &llm.ClearPolicy{TriggerToolUses: a.clearUses, ClearAtLeast: min(clearAtLeast, at/2), Keep: clearKeep, Exclude: clearExempt()}
}

// heldTrigger is the trigger after a pass: the one that clears what is
// cleared and no more, or, when a pass pays now, the one that starts it.
func (a *Agent) heldTrigger() int {
	hold := a.cleared + clearKeep - 1
	uses := a.clearableSince(0)
	pass := uses - clearBelow
	if pass <= hold {
		return hold // nothing more to clear
	}
	freed := a.resultTokens(a.cleared, pass-clearKeep+1)
	r, w := 0.1, 1.25
	if a.CacheReadRatio != nil {
		if v := a.CacheReadRatio(a.ProviderName, a.Model); v > 0 {
			r = v
		}
	}
	if a.LongCache {
		w = 2
	}
	// As the first trigger would: once that many stand uncleared, and the
	// pass frees clearAtLeast. (The server counts what one pass from the
	// start frees, which a pass started here always does: counted here.)
	if uses-a.cleared > a.clearBase && freed >= a.clearGuard() {
		rewrite := float64(a.LastCtx-freed) * (w - r)
		near := a.LastCtx*4 >= a.CompactAt()*elideSoftRatio/100*3
		if near || a.clearCarry >= rewrite {
			a.clearCarry = 0
			return pass
		}
	}
	a.clearCarry += float64(freed) * r
	return hold
}

// clearGuard is the least a pass has to free: half the prompt size clearing
// starts at, at most clearAtLeast.
func (a *Agent) clearGuard() int {
	return min(clearAtLeast, min(clearTrigger, a.CompactAt()*elideSoftRatio/100)/2)
}

// resultTokens estimates the tokens in the results of the clearable tool
// uses after the first from and up to the first to, in history order.
func (a *Agent) resultTokens(from, to int) int {
	ids := map[string]bool{}
	n := 0
	for _, m := range a.Messages {
		for _, b := range m.Blocks {
			if b.Type == llm.BlockToolUse && !elideKeep[b.Name] && b.Name != "tool_search" {
				if n++; n > from && n <= to {
					ids[b.ID] = true
				}
			}
		}
	}
	var results []llm.Block
	for _, m := range a.Messages {
		for _, b := range m.Blocks {
			if b.Type == llm.BlockToolResult && ids[b.ToolUseID] {
				results = append(results, b)
			}
		}
	}
	return estimateTokens([]llm.Message{{Blocks: results}})
}

// clearExempt are the tools whose results are never cleared.
func clearExempt() []string {
	keep := make([]string, 0, len(elideKeep)+1)
	for name := range elideKeep {
		keep = append(keep, name)
	}
	// A search result loads deferred tools by reference; clearing it would
	// unload them.
	keep = append(keep, "tool_search")
	sort.Strings(keep)
	return keep
}

// clearableSince counts the tool calls in Messages[from:] whose results the
// server may clear.
func (a *Agent) clearableSince(from int) int {
	n := 0
	for _, m := range a.Messages[min(max(from, 0), len(a.Messages)):] {
		for _, b := range m.Blocks {
			if b.Type == llm.BlockToolUse && !elideKeep[b.Name] && b.Name != "tool_search" {
				n++
			}
		}
	}
	return n
}

// restoreClearTrigger picks up the trigger a resumed (or rewound) history
// was sent with, so its next request clears the same results and hits the
// cache, and what the server had cleared by then: the clearing is not news
// again, and reads before it are not taken as still visible.
func (a *Agent) restoreClearTrigger() {
	a.clearUses, a.cleared, a.clearMark, a.clearBase, a.clearCarry, a.clearHeld = 0, 0, 0, 0, 0, false
	// The first trigger: the lowest the history was sent with (holding one
	// only raises it).
	for _, m := range a.Messages {
		if t := m.ClearTrigger; t > 0 && (a.clearBase == 0 || t < a.clearBase) {
			a.clearBase = t
		}
	}
	// Held, if the last trigger is not that one.
	defer func() { a.clearHeld = a.clearUses != a.clearBase }()
	trigger := false
	for i := len(a.Messages) - 1; i >= 0; i-- {
		m := a.Messages[i]
		if m.Role != llm.RoleAssistant || m.Usage == nil {
			continue
		}
		if !trigger {
			a.clearUses, trigger = m.ClearTrigger, true
		}
		if m.ClearedToolUses > 0 {
			a.cleared, a.clearMark = m.ClearedToolUses, i
			return
		}
	}
}

// noteServerEdits reports server-side edits once each: the server
// re-applies the clearing on every request, so only growth is news.
func (a *Agent) noteServerEdits(m *llm.Message) {
	if m.ClearedToolUses > a.cleared {
		a.UI.OnInfo(fmt.Sprintf("old tool output cleared by the provider: %d tool result(s) so far (~%.1fk tokens)",
			m.ClearedToolUses, float64(m.ClearedTokens)/1000))
		a.clearCarry = 0 // a pass: what it cleared is carried no more
		// It freed less than a pass should (the server counted more): the
		// next ones are put off (heldTrigger).
		if !a.clearHeld && a.clearUses > 0 && a.resultTokens(a.cleared, m.ClearedToolUses) < a.clearGuard() {
			a.clearHeld = true
		}
	}
	if m.ClearedToolUses > 0 || m.ClearedTokens > 0 {
		a.cleared = m.ClearedToolUses
		a.clearMark = len(a.Messages) // any result sent so far may be gone
	}
	// Thinking the provider dropped (the history before it changed) stays
	// in the history: the provider drops it the same way on every request,
	// at no token cost, while removing it would change the prefix the
	// request just cached and write all of it again.
}
