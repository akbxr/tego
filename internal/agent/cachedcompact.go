package agent

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/akbxr/tego/internal/llm"
)

// Cached compaction (as Claude Code's, and pi-cached-compaction): the
// summary is asked for as the next turn of the conversation itself, the
// last request repeated byte for byte with one instruction after it. The
// provider reads nearly all of it from the prompt cache at about a tenth of
// the input price, and the model writing the summary sees everything,
// whole tool output included, where a transcript cuts each result to 2,000
// characters and drops the middle of a long session. When the request
// can't be shown to repeat the last one, the cache may have expired, or the
// transcript costs less, the transcript way runs instead.

// sentRequest is a request as sent, to repeat it.
type sentRequest struct {
	req      llm.Request // its fields but Messages
	provider llm.Provider
	n        int      // how many messages it sent
	sum      [32]byte // of those messages
	at       time.Time
	usage    llm.Usage // the reply's
	// extends: its messages begin with the previous request's, unchanged
	extends bool
}

func (a *Agent) noteSent(req *llm.Request) sentRequest {
	s := sentRequest{req: *req, provider: a.Provider, n: len(req.Messages)}
	prev := a.sent.n
	var head [32]byte
	s.sum, head = hashMessagesAt(req.Messages, min(prev, s.n))
	s.extends = prev > 0 && prev <= s.n && head == a.sent.sum
	s.req.Messages = nil
	return s
}

func (s sentRequest) answered(at time.Time, u *llm.Usage) sentRequest {
	s.at = at
	if u != nil {
		s.usage = *u
	}
	return s
}

// hashMessages covers what of the messages goes to the provider.
func hashMessages(msgs []llm.Message) [32]byte {
	sum, _ := hashMessagesAt(msgs, 0)
	return sum
}

// hashMessagesAt is hashMessages of msgs and, in the same pass, of
// msgs[:n].
func hashMessagesAt(msgs []llm.Message, n int) (all, head [32]byte) {
	h := sha256.New()
	enc := json.NewEncoder(h)
	for i := range msgs {
		if i == n {
			h.Sum(head[:0])
		}
		m := &msgs[i]
		_ = enc.Encode(struct {
			R llm.Role
			P string
			B []llm.Block
		}{m.Role, m.Provider, m.Blocks})
	}
	h.Sum(all[:0])
	if n >= len(msgs) {
		head = all
	}
	return all, head
}

// sameProvider: providers are pointers; anything else never compares equal.
func sameProvider(a, b llm.Provider) bool {
	if a == nil || b == nil {
		return false
	}
	va, vb := reflect.ValueOf(a), reflect.ValueOf(b)
	return va.Kind() == reflect.Pointer && vb.Kind() == reflect.Pointer && va.Type() == vb.Type() && va.Pointer() == vb.Pointer()
}

const (
	// implicitCacheWarm is how long a cache without a known lifetime
	// (OpenAI, Codex, Gemini) is taken to be warm: OpenAI keeps one 5 to
	// 10 minutes idle.
	implicitCacheWarm = 4 * time.Minute
	// summaryRoom is the room the summary needs after the conversation.
	summaryRoom = 12_000
	// thinkingCost is a guess at the thinking the summary turn does, in
	// input-token terms (output costs about 5x input): it must run at the
	// conversation's thinking level, as changing that misses the cache.
	thinkingCost = 10_000
)

// warmFor is how long after s was answered its prompt cache is taken to be
// still there, with a margin.
func (a *Agent) warmFor(s sentRequest) time.Duration {
	if !llm.KnownCacheTTL(a.Provider, a.Model) {
		return implicitCacheWarm
	}
	warm := 5 * time.Minute
	if s.req.LongCache {
		warm = time.Hour
	}
	return warm - warm/10 // a miss rewrites the whole context
}

// cachedRequest is the request that asks for the summary as the
// conversation's next turn, or nil and why not when the transcript way
// should run (no reason: nothing was sent yet). own gives the request its
// own copy of every message's blocks, for one sent while the turn goes on
// (which may elide old blocks meanwhile).
func (a *Agent) cachedRequest(ctx context.Context, tail []llm.Message, focus, transcript string, own bool) (*llm.Request, string) {
	s := a.sent
	switch {
	case s.n == 0 || s.at.IsZero():
		return nil, "" // nothing sent yet this session: nothing cached to read
	case s.n >= len(a.Messages) || a.Messages[s.n].Role != llm.RoleAssistant:
		return nil, "the history changed since the last request"
	case s.req.Model != a.Model || !sameProvider(s.provider, a.Provider):
		return nil, "the model changed"
	case s.usage.CacheRead+s.usage.CacheWrite == 0:
		return nil, "the provider reported no prompt cache"
	}
	if a.now().Sub(s.at) > a.warmFor(s) {
		return nil, "the prompt cache has expired"
	}
	prompt := s.usage.Input + s.usage.CacheRead + s.usage.CacheWrite
	instr := cachedInstruction(a.Messages, tail, focus)
	if instr == "" {
		return nil, "the first kept message has no text to point at"
	}
	fresh := estimateTokens(a.Messages[s.n:]) + len(instr)/4
	if a.ContextWindow > 0 && prompt+fresh+summaryRoom > a.ContextWindow {
		return nil, "the window has no room for it"
	}
	// Reading everything at a tenth of the price against the cut-down
	// transcript at full price. Seeing the whole conversation is worth up
	// to half again as much, or 10k tokens more: a session of big file
	// reads has a small transcript, as it cuts each read to 2,000 chars.
	cost := prompt/10 + fresh
	if s.req.Thinking != "" && s.req.Thinking != "off" {
		cost += thinkingCost
	}
	if plain := len(transcript)/4 + len(summaryPrompt)/4; cost > max(plain+plain/2, plain+10_000) {
		return nil, "cheaper here"
	}
	if hashMessages(a.Messages[:s.n]) != s.sum {
		return nil, "the history changed since the last request"
	}

	req := s.req
	req.Messages = make([]llm.Message, 0, len(a.Messages)+1)
	for _, m := range a.Messages {
		if own {
			m.Blocks = slices.Clone(m.Blocks)
		}
		req.Messages = append(req.Messages, m)
	}
	req.Messages = append(req.Messages, llm.Message{Role: llm.RoleUser, Blocks: []llm.Block{{Type: llm.BlockText, Text: instr}}})
	req.Class = llm.ClassCompaction
	req.CachePrefix = s.n
	req.Messages = a.mediaBudget(a.audioAsText(ctx, a.videoAsFrames(ctx, req.Messages)), false)
	return &req, ""
}

// cachedInstruction is the turn that asks for the summary. With a kept
// tail, it quotes where the tail starts: the model sees the tail too, and
// must leave it out.
func cachedInstruction(msgs, tail []llm.Message, focus string) string {
	var b strings.Builder
	b.WriteString("<compaction-request>\nStop here: this conversation is being compacted to free context, and the work goes on afterwards from your summary. Do not call any tools and do not go on with the task; reply with the summary only, and do not mention this request in it.\n\n")
	if len(tail) == 0 {
		b.WriteString("Summarise the whole conversation above.")
	} else {
		which := pointAt(tail[0])
		if which == "" {
			return ""
		}
		nth := 1
		for _, m := range msgs[:len(msgs)-len(tail)] {
			if pointAt(m) == which {
				nth++
			}
		}
		b.WriteString("Summarise the conversation before " + which)
		if nth > 1 {
			fmt.Fprintf(&b, " (occurrence %d of such a message, not an earlier one", nth)
			// Counting alone goes wrong (a model took the 2nd of 4 for the
			// 4th, and two rounds were in neither summary nor history).
			if after := endOf(msgs[len(msgs)-len(tail)-1]); after != "" {
				b.WriteString("; it comes right after " + after)
			}
			b.WriteString(")")
		}
		fmt.Fprintf(&b, ". That message and the %d after it are kept word for word right after your summary, so leave out everything from that message on: what it and later messages read, found, said or did is not part of the summary, and that work is not done yet as far as the summary goes. Describe the current state as it was just before that message.", len(tail)-1)
	}
	b.WriteString(" Write a dense, factual handoff with exactly these sections (write \"none\" for an empty one):\n\n")
	b.WriteString(summarySections)
	if focus != "" {
		b.WriteString("\n\nFocus especially on: " + focus)
	}
	b.WriteString("\n</compaction-request>")
	return b.String()
}

// pointAt describes a message to point at it: how its text begins, or for
// a message of only tool calls, the first call. "" when it has neither.
func pointAt(m llm.Message) string {
	whose := "the user message"
	if m.Role == llm.RoleAssistant {
		whose = "your message"
	}
	text := ""
	for _, bl := range m.Blocks {
		switch bl.Type {
		case llm.BlockText:
			t := strings.Join(strings.Fields(bl.Text), " ")
			if t != "" && text == "" {
				text = t
			}
			// A prompt's own words rather than a reminder put before them.
			if t != "" && !strings.HasPrefix(t, "<system-reminder>") {
				return whose + " that begins: «" + begin(t, 160) + "»"
			}
		case llm.BlockToolUse:
			if m.Role == llm.RoleAssistant && text == "" {
				in := strings.Join(strings.Fields(string(bl.Input)), " ")
				return "your message that calls the " + bl.Name + " tool with «" + begin(in, 160) + "»"
			}
		}
	}
	if text != "" {
		return whose + " that begins: «" + begin(text, 160) + "»"
	}
	return ""
}

// endOf describes the message before a cut, to tell the cut from earlier
// messages like the one it is at: how its last tool result begins, or as
// pointAt.
func endOf(m llm.Message) string {
	for i := len(m.Blocks) - 1; i >= 0; i-- {
		if bl := m.Blocks[i]; bl.Type == llm.BlockToolResult {
			if t := strings.Join(strings.Fields(begin(bl.Content, 2000)), " "); t != "" {
				return "the tool result that begins: «" + begin(t, 160) + "»"
			}
			return ""
		}
	}
	return pointAt(m)
}

// uniqueCutTries is how many boundaries after a cut uniqueCut looks at.
const uniqueCutTries = 8

// uniqueCut moves a cut to the next boundary (an assistant message or a
// typed prompt) that no message before it reads like, when the one it is
// at has such a double: the request for the summary points at the cut by
// how its message begins, and "the 4th message that calls sleep 3" is a
// count a model gets wrong. A little less is kept then. With no such
// boundary near, the cut stays.
func (a *Agent) uniqueCut(cut int) int {
	if cut <= 0 || cut >= len(a.Messages) {
		return cut
	}
	seen := map[string]bool{}
	for _, m := range a.Messages[:cut] {
		seen[pointAt(m)] = true
	}
	for i, tries := cut, 0; i < len(a.Messages) && tries < uniqueCutTries; i++ {
		m := a.Messages[i]
		w := pointAt(m)
		if m.Role == llm.RoleAssistant || isPrompt(m) {
			if w != "" && !seen[w] {
				return i
			}
			tries++
		}
		seen[w] = true
	}
	return cut
}

// begin is s's first n runes, and "…" when there is more.
func begin(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}
