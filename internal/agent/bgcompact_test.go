package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/akbxr/tego/internal/llm"
	"github.com/akbxr/tego/internal/tools"
)

// growProvider plays one long turn: every reply says a lot and calls a
// tool, so the context grows by about 5k tokens a round, and its usage is
// the context as sent. A compaction request waits for hold when that is
// set, and fails with fail once.
type growProvider struct {
	mu      sync.Mutex
	rounds  int           // tool rounds before the final answer
	mains   int           // the turn's requests so far
	asked   []llm.Request // compaction requests
	arrived chan struct{} // closed when the first one is in
	hold    chan struct{} // a compaction request answers once this is closed
	release int           // the turn's request (from 1) that closes hold, having seen the compaction request arrive
	await   bool          // the turn's last request answers once the compaction request is in (it stays held)
	fail    error
	stuck   bool // the turn's request `release` never saw it arrive
}

const roundText = 19_200 // chars the model says each round, ~4.8k tokens

func (p *growProvider) Name() string { return "fake" }
func (p *growProvider) Stream(ctx context.Context, req *llm.Request, _ func(llm.Event)) (*llm.Message, error) {
	if req.Class == llm.ClassCompaction {
		r := *req
		r.Messages = slices.Clone(req.Messages)
		p.mu.Lock()
		p.asked = append(p.asked, r)
		n, hold, fail := len(p.asked), p.hold, p.fail
		p.fail = nil
		if n == 1 && p.arrived != nil {
			close(p.arrived)
		}
		p.mu.Unlock()
		if hold != nil && n == 1 {
			select {
			case <-hold:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		if fail != nil {
			return nil, fail
		}
		return &llm.Message{Role: llm.RoleAssistant, Blocks: []llm.Block{text(fmt.Sprintf("SUMMARY %d", n))}, Usage: &llm.Usage{Input: 9000, Output: 300}}, nil
	}
	p.mu.Lock()
	p.mains++
	i := p.mains
	p.mu.Unlock()
	if i == p.release {
		// The turn got here with the summary still being written.
		select {
		case <-p.arrived:
		case <-time.After(10 * time.Second):
			p.mu.Lock()
			p.stuck = true
			p.mu.Unlock()
		}
		close(p.hold)
	}
	u := &llm.Usage{Input: estimateTokens(req.Messages)}
	if i > p.rounds {
		if p.await {
			// The summary is asked for beside the turn: without this the
			// turn may end, and cancel it, before it reaches the provider.
			select {
			case <-p.arrived:
			case <-time.After(10 * time.Second):
			}
		}
		return &llm.Message{Role: llm.RoleAssistant, Blocks: []llm.Block{text("All done.")}, Usage: u}, nil
	}
	say := fmt.Sprintf("step %d: ", i) + strings.Repeat("reasoning about the code ", roundText/25)
	return &llm.Message{Role: llm.RoleAssistant, Usage: u,
		Blocks: []llm.Block{text(say), call(fmt.Sprintf("c%d", i), "look", fmt.Sprintf(`{"at":%d}`, i))}}, nil
}

func (p *growProvider) compactions() []llm.Request {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.asked)
}

type lookTool struct{}

func (lookTool) Def() llm.Tool { return llm.Tool{Name: "look"} }
func (lookTool) Run(_ context.Context, in json.RawMessage) (string, error) {
	return "seen " + string(in), nil
}

// grown is a history of n such rounds after a prompt, as a turn in
// progress has it: it ends with a tool result.
func grown(n int) []llm.Message {
	msgs := []llm.Message{{Role: llm.RoleUser, Blocks: []llm.Block{text("fix the bug")}}}
	for i := 1; i <= n; i++ {
		id := fmt.Sprintf("c%d", i)
		msgs = append(msgs,
			assistant(text(fmt.Sprintf("step %d: ", i)+strings.Repeat("reasoning about the code ", roundText/25)), call(id, "look", fmt.Sprintf(`{"at":%d}`, i))),
			llm.Message{Role: llm.RoleUser, Blocks: []llm.Block{result(id, "seen")}})
	}
	return msgs
}

// near is an agent whose context is between PrepareAt and the threshold
// (100k window: 71k and 83.6k), mid-turn.
func near(prov llm.Provider) *Agent {
	a := &Agent{Provider: prov, UI: &infoUI{}, Model: "m", System: "sys", ContextWindow: 100_000,
		AutoCompact: true, BackgroundCompact: true, Thinking: "off", Tools: []tools.Tool{lookTool{}}}
	a.Messages = grown(15)
	a.LastCtx = a.EstimateContext()
	return a
}

func infosOf(a *Agent) string { return strings.Join(a.UI.(*infoUI).infos, "\n") }

func waitPrepared(t *testing.T, a *Agent) {
	t.Helper()
	if a.prep == nil {
		t.Fatal("no summary was asked for")
	}
	select {
	case <-a.prep.done:
	case <-time.After(10 * time.Second):
		t.Fatal("the background summary never came")
	}
}

// intact fails when a tool call is separated from its result.
func intact(t *testing.T, msgs []llm.Message) {
	t.Helper()
	for i, m := range msgs {
		for _, b := range m.Blocks {
			if b.Type == llm.BlockToolUse && (i+1 >= len(msgs) || msgs[i+1].Blocks[0].ToolUseID != b.ID) {
				t.Fatalf("tool call %s separated from its result", b.ID)
			}
		}
	}
}

func TestPrepareAt(t *testing.T) {
	// With a system prompt and tools of 10k tokens, as tego's are.
	system := strings.Repeat("x", 40_000)
	for _, c := range []struct{ window, want, keep int }{
		{1_000_000, 750_000, 10_000}, // threshold 850k, 100k before it
		{200_000, 145_000, 10_000},   // 170k, an eighth of the window before it
		{100_000, 71_116, 10_000},
		{64_000, 39_616, 11_331}, // 47.6k, 8k before it; kept: what leaves room for those 8k
		{48_000, 0, 0},           // no room for what a turn adds meanwhile
		{0, 0, 0},
	} {
		a := &Agent{ContextWindow: c.window, AutoCompact: true, BackgroundCompact: true, System: system}
		if got := a.PrepareAt(); got != c.want {
			t.Errorf("window %d: PrepareAt = %d, want %d", c.window, got, c.want)
		}
		if c.want == 0 {
			continue
		}
		if got := a.bgKeep(); got != c.keep {
			t.Errorf("window %d: keeps %d tokens, want %d", c.window, got, c.keep)
		}
		// After a background compaction the context is under PrepareAt,
		// with what was kept and what the turn added meanwhile in it.
		after := a.overheadTokens() + bgSummaryRoom + a.bgRoom()
		if after >= c.want || a.bgKeep()+a.bgLead() > a.bgRoom() {
			t.Errorf("window %d: a context of %d after it, with PrepareAt at %d", c.window, after, c.want)
		}
	}
	off := &Agent{ContextWindow: 200_000, AutoCompact: true}
	if off.PrepareAt() != 0 {
		t.Error("PrepareAt without background_compact")
	}
	if a := (&Agent{ContextWindow: 200_000, BackgroundCompact: true}); a.PrepareAt() != 0 {
		t.Error("PrepareAt without auto_compact")
	}
}

// In a turn that fills the context, the summary is asked for before the
// threshold and the turn goes on while it is written; at the threshold the
// history becomes that summary and what came since, with one compaction
// request in all.
func TestBackgroundCompactInATurn(t *testing.T) {
	// Asked for before request 17 (request 16 sent 72.3k tokens, over the
	// 71.1k); request 17 is answered meanwhile, and request 18 finds it
	// still unanswered and lets it go.
	prov := &growProvider{rounds: 21, arrived: make(chan struct{}), hold: make(chan struct{}), release: 18}
	a := &Agent{Provider: prov, UI: &infoUI{}, Model: "m", System: "sys", ContextWindow: 100_000,
		AutoCompact: true, BackgroundCompact: true, Thinking: "off", Tools: []tools.Tool{lookTool{}}}
	if err := a.Run(context.Background(), "fix the bug"); err != nil {
		t.Fatal(err)
	}
	if prov.stuck {
		t.Fatal("the turn reached request 18 without a summary having been asked for")
	}
	asked := prov.compactions()
	if len(asked) != 1 {
		t.Fatalf("%d compaction requests, want 1:\n%s", len(asked), infosOf(a))
	}
	infos := infosOf(a)
	for _, want := range []string{
		"context at 72% (compacts above 83%): writing the summary in the background",
		"summary written in the background, from a transcript",
	} {
		if !strings.Contains(infos, want) {
			t.Fatalf("no %q in:\n%s", want, infos)
		}
	}
	// The summary covers the rounds before the two most recent ones when it
	// was asked for (16 were done): those and all since are kept.
	tr := asked[0].Messages[0].Blocks[0].Text
	if !strings.Contains(tr, "step 14: ") || strings.Contains(tr, "step 15: ") {
		t.Fatal("the summary does not cover steps 1 to 14")
	}
	var history strings.Builder
	for _, m := range a.Messages {
		history.WriteString(textOf(&m))
	}
	h := history.String()
	if !strings.Contains(a.Messages[0].Blocks[0].Text, "SUMMARY 1") || a.Messages[1].Role != llm.RoleAssistant {
		t.Fatalf("the history does not start with the summary and a reply: %.80q", a.Messages[0].Blocks[0].Text)
	}
	if strings.Contains(h, "step 14: ") || !strings.Contains(h, "step 15: ") || !strings.Contains(h, "step 21: ") || !strings.Contains(h, "All done.") {
		t.Fatal("the history does not hold steps 15 to 21 and the answer")
	}
	intact(t, a.Messages)
	if a.prep != nil {
		t.Fatal("the summary is still held after it was used")
	}
	if u := a.Usage(); u.Output < 300 {
		t.Fatalf("the summary's usage was not counted: %+v", u)
	}
}

// Turned off, a turn compacts as before: at the threshold, waiting.
func TestBackgroundCompactOff(t *testing.T) {
	prov := &growProvider{rounds: 21}
	a := &Agent{Provider: prov, UI: &infoUI{}, Model: "m", System: "sys", ContextWindow: 100_000,
		AutoCompact: true, Thinking: "off", Tools: []tools.Tool{lookTool{}}}
	if err := a.Run(context.Background(), "fix the bug"); err != nil {
		t.Fatal(err)
	}
	if n := len(prov.compactions()); n != 1 || strings.Contains(infosOf(a), "background") {
		t.Fatalf("%d compaction requests:\n%s", n, infosOf(a))
	}
}

// A summary that is there is used at once; what was added after it was
// asked for is kept.
func TestPreparedSummaryIsUsed(t *testing.T) {
	prov := &growProvider{}
	a := near(prov)
	a.prepareCompact(context.Background())
	waitPrepared(t, a)
	a.prepareCompact(context.Background()) // once is enough
	more := grown(17)[len(a.Messages):]
	a.Messages = append(a.Messages, more...)
	if err := a.Compact(context.Background(), ""); err != nil {
		t.Fatal(err)
	}
	if n := len(prov.compactions()); n != 1 {
		t.Fatalf("%d compaction requests", n)
	}
	// Two rounds kept when it was asked for, two since.
	if len(a.Messages) != 1+8 || !strings.Contains(a.Messages[0].Blocks[0].Text, "SUMMARY 1") || !strings.Contains(textOf(&a.Messages[1]), "step 14: ") {
		t.Fatalf("%d messages, the first kept one %.40q", len(a.Messages), textOf(&a.Messages[1]))
	}
	intact(t, a.Messages)
	if info := lastInfo(a); !strings.Contains(info, "kept 8 recent messages; summary written in the background, from a transcript") {
		t.Fatal(info)
	}
}

// One still being written at the threshold is waited for, not asked for
// again.
func TestPreparedSummaryIsWaitedFor(t *testing.T) {
	prov := &growProvider{hold: make(chan struct{}), arrived: make(chan struct{})}
	a := near(prov)
	a.prepareCompact(context.Background())
	<-prov.arrived

	// Esc while waiting: the request goes on, for the next try.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := a.Compact(ctx, ""); !errors.Is(err, context.Canceled) || a.prep == nil {
		t.Fatalf("Compact with the turn cancelled = %v, the summary still asked for: %v", err, a.prep != nil)
	}
	go func() {
		time.Sleep(50 * time.Millisecond)
		close(prov.hold)
	}()
	if err := a.Compact(context.Background(), ""); err != nil {
		t.Fatal(err)
	}
	if n := len(prov.compactions()); n != 1 || !strings.Contains(a.Messages[0].Blocks[0].Text, "SUMMARY 1") {
		t.Fatalf("%d compaction requests", n)
	}
	if !strings.Contains(infosOf(a), "waiting for it") {
		t.Fatal(infosOf(a))
	}
}

// When it failed, the compaction asks again, as it would have.
func TestPreparedSummaryFailed(t *testing.T) {
	prov := &growProvider{fail: errors.New("overloaded")}
	a := near(prov)
	a.prepareCompact(context.Background())
	waitPrepared(t, a)
	if err := a.Compact(context.Background(), ""); err != nil {
		t.Fatal(err)
	}
	if n := len(prov.compactions()); n != 2 || !strings.Contains(a.Messages[0].Blocks[0].Text, "SUMMARY 2") {
		t.Fatalf("%d compaction requests", n)
	}
	if infos := infosOf(a); !strings.Contains(infos, "the background summary failed (overloaded): summarising now") || strings.Contains(lastInfo(a), "background") {
		t.Fatal(infos)
	}
}

// It stands for the messages it was asked for: not for another history.
func TestPreparedSummaryOfAnotherHistory(t *testing.T) {
	t.Run("a new history", func(t *testing.T) {
		prov := &growProvider{hold: make(chan struct{}), arrived: make(chan struct{})}
		a := near(prov)
		a.prepareCompact(context.Background())
		<-prov.arrived
		p := a.prep
		a.SetHistory(grown(3))
		if a.prep != nil {
			t.Fatal("still held after the history was replaced")
		}
		select {
		case <-p.done: // its request was stopped
		case <-time.After(10 * time.Second):
			t.Fatal("its request still runs")
		}
		if !errors.Is(p.err, context.Canceled) {
			t.Fatalf("err = %v", p.err)
		}
	})
	t.Run("a changed message", func(t *testing.T) {
		prov := &growProvider{}
		a := near(prov)
		a.prepareCompact(context.Background())
		waitPrepared(t, a)
		// As after a rewind to before the point it covers.
		m := a.Messages[3]
		m.Blocks = []llm.Block{text("another way"), call("other", "look", `{}`)}
		a.Messages[3] = m
		a.Messages[4] = llm.Message{Role: llm.RoleUser, Blocks: []llm.Block{result("other", "seen")}}
		a.checkPrepared()
		if a.prep != nil {
			t.Fatal("still held")
		}
	})
	t.Run("found at the threshold", func(t *testing.T) {
		prov := &growProvider{}
		a := near(prov)
		a.prepareCompact(context.Background())
		waitPrepared(t, a)
		a.Messages = slices.Clone(a.Messages)
		a.Messages[4] = llm.Message{Role: llm.RoleUser, Blocks: []llm.Block{result("other", "seen")}}
		if err := a.Compact(context.Background(), ""); err != nil {
			t.Fatal(err)
		}
		if n := len(prov.compactions()); n != 2 || !strings.Contains(a.Messages[0].Blocks[0].Text, "SUMMARY 2") || strings.Contains(lastInfo(a), "background") {
			t.Fatalf("%d compaction requests: %s", n, lastInfo(a))
		}
	})
}

// Old output elided since leaves the messages what they were.
func TestPreparedSummarySurvivesElision(t *testing.T) {
	prov := &growProvider{}
	a := near(prov)
	a.Messages = grown(12)
	// Rounds with output worth eliding.
	for i := 2; i < 12; i += 2 {
		m := a.Messages[i]
		m.Blocks = []llm.Block{result(m.Blocks[0].ToolUseID, strings.Repeat("output line\n", 1000))}
		a.Messages[i] = m
	}
	a.LastCtx = a.EstimateContext()
	a.prepareCompact(context.Background())
	waitPrepared(t, a)
	if n, _ := a.elide(0); n != 5 {
		t.Fatalf("elided %d blocks", n)
	}
	if err := a.Compact(context.Background(), ""); err != nil {
		t.Fatal(err)
	}
	if n := len(prov.compactions()); n != 1 || !strings.Contains(lastInfo(a), "written in the background") {
		t.Fatalf("%d compaction requests: %s", n, lastInfo(a))
	}
	// It was written from the output as it was.
	if tr := prov.compactions()[0].Messages[0].Blocks[0].Text; !strings.Contains(tr, "output line") {
		t.Fatal("the summary was asked for without the output")
	}
}

// With too much added since, the compacted context would be near the
// threshold again: the compaction summarises anew, and before one, another
// summary is asked for.
func TestPreparedSummaryTooOld(t *testing.T) {
	prov := &growProvider{}
	a := near(prov)
	a.prepareCompact(context.Background())
	waitPrepared(t, a)
	first := a.prep
	a.Messages = append(a.Messages, assistant(text(strings.Repeat("a very long answer ", 13_000)))) // ~62k tokens
	a.LastCtx = a.CompactAt() - 1000
	a.prepareCompact(context.Background())
	if a.prep == nil || a.prep == first {
		t.Fatal("no other summary was asked for")
	}
	waitPrepared(t, a)
	if n := len(prov.compactions()); n != 2 {
		t.Fatalf("%d compaction requests", n)
	}

	a.Messages = append(a.Messages, llm.Message{Role: llm.RoleUser, Blocks: []llm.Block{text("go on")}},
		assistant(text(strings.Repeat("a very long answer ", 13_000))))
	if err := a.Compact(context.Background(), ""); err != nil {
		t.Fatal(err)
	}
	if n := len(prov.compactions()); n != 3 || strings.Contains(lastInfo(a), "background") || a.prep != nil {
		t.Fatalf("%d compaction requests: %s", n, lastInfo(a))
	}
}

// /compact <focus> wants a summary of its own.
func TestCompactWithFocusLeavesThePreparedSummary(t *testing.T) {
	prov := &growProvider{}
	a := near(prov)
	a.prepareCompact(context.Background())
	waitPrepared(t, a)
	if err := a.Compact(context.Background(), "the parser"); err != nil {
		t.Fatal(err)
	}
	asked := prov.compactions()
	if len(asked) != 2 || !strings.Contains(asked[1].System, "Focus especially on: the parser") || a.prep != nil {
		t.Fatalf("%d compaction requests", len(asked))
	}
}

// Below PrepareAt, at or over the threshold, or with nothing to say it
// should, no summary is asked for.
func TestNoSummaryAheadOfTime(t *testing.T) {
	for name, set := range map[string]func(a *Agent){
		"below":      func(a *Agent) { a.LastCtx = a.PrepareAt() },
		"over":       func(a *Agent) { a.LastCtx = a.CompactAt() + 1 },
		"off":        func(a *Agent) { a.BackgroundCompact = false },
		"no compact": func(a *Agent) { a.AutoCompact = false },
		"small": func(a *Agent) {
			a.ContextWindow, a.System = 48_000, strings.Repeat("x", 40_000)
			a.LastCtx = a.CompactAt() - 100
		},
		"one message": func(a *Agent) { a.Messages = a.Messages[:1] },
	} {
		prov := &growProvider{}
		a := near(prov)
		set(a)
		a.prepareCompact(context.Background())
		if a.prep != nil {
			t.Errorf("%s: a summary was asked for", name)
			waitPrepared(t, a)
		}
	}
}

// Where the cache is read, the summary is asked for as the conversation's
// next turn, in a request with its own copy of the messages.
func TestPreparedSummaryReadsTheCache(t *testing.T) {
	prov := &cacheProvider{}
	a := cachedSession(t, prov)
	a.AutoCompact, a.BackgroundCompact = true, true
	a.LastCtx = a.CompactAt() - 1000
	n := len(prov.reqs)
	a.prepareCompact(context.Background())
	waitPrepared(t, a)
	if len(prov.reqs) != n+1 {
		t.Fatalf("%d requests for it", len(prov.reqs)-n)
	}
	got := prov.reqs[n]
	if got.Class != llm.ClassCompaction || got.CachePrefix == 0 || len(got.Messages) != len(a.Messages)+1 {
		t.Fatalf("class %q, prefix %d, %d messages", got.Class, got.CachePrefix, len(got.Messages))
	}
	for i := range a.Messages {
		if &got.Messages[i].Blocks[0] == &a.Messages[i].Blocks[0] {
			t.Fatalf("message %d shares its blocks with the history", i)
		}
	}
	if err := a.Compact(context.Background(), ""); err != nil {
		t.Fatal(err)
	}
	if info := lastInfo(a); len(prov.reqs) != n+1 || !strings.Contains(info, "summary written in the background, from the conversation, 98% of ~40k tokens read from the prompt cache") {
		t.Fatalf("%d requests: %s", len(prov.reqs)-n, info)
	}
	if !strings.Contains(a.Messages[0].Blocks[0].Text, "CACHED SUMMARY") {
		t.Fatal(a.Messages[0].Blocks[0].Text)
	}
}

// A subagent's summary is dropped when its run ends, the request for it
// still unanswered.
func TestSubagentDropsItsSummary(t *testing.T) {
	prov := &growProvider{rounds: 16, hold: make(chan struct{}), arrived: make(chan struct{}), await: true}
	a := &Agent{Provider: prov, UI: &infoUI{}, Model: "m", System: "sys", ContextWindow: 100_000, Subagent: true,
		AutoCompact: true, BackgroundCompact: true, Thinking: "off", Tools: []tools.Tool{lookTool{}}}
	if err := a.Run(context.Background(), "fix the bug"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-prov.arrived:
	default:
		t.Fatal("no summary was asked for")
	}
	if a.prep != nil {
		t.Fatal("still held after the run")
	}
}

func TestSkeleton(t *testing.T) {
	msgs := grown(3)
	base := skeleton(msgs)
	// Elision's changes: a stubbed result, a stubbed argument, thinking gone.
	same := slices.Clone(msgs)
	same[2] = llm.Message{Role: llm.RoleUser, Blocks: []llm.Block{result("c1", "[elided look output: 1 lines, 4 B]")}}
	m := same[1]
	m.Blocks = []llm.Block{m.Blocks[0], call("c1", "look", `{"at":"[elided at: 1 lines, 4 B]"}`)}
	same[1] = m
	if skeleton(same) != base {
		t.Error("elision changes the skeleton")
	}
	for name, change := range map[string]func(ms []llm.Message){
		"another call":   func(ms []llm.Message) { ms[1].Blocks = []llm.Block{ms[1].Blocks[0], call("x", "look", `{}`)} },
		"another result": func(ms []llm.Message) { ms[2].Blocks = []llm.Block{result("x", "seen")} },
		"another answer": func(ms []llm.Message) { ms[1].Blocks = []llm.Block{text("no"), ms[1].Blocks[1]} },
		"another role":   func(ms []llm.Message) { ms[0].Role = llm.RoleAssistant },
	} {
		other := slices.Clone(msgs)
		change(other)
		if skeleton(other) == base {
			t.Errorf("%s: the same skeleton", name)
		}
	}
	if skeleton(msgs[:5]) == base {
		t.Error("fewer messages: the same skeleton")
	}
}
