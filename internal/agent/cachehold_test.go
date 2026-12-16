package agent

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/akbxr/tego/internal/llm"
	"github.com/akbxr/tego/internal/tools"
)

// holdProvider answers with a tool call, then "done"; the reply to request
// slow (from 1) waits for gate. Its cache has a known lifetime and can be
// read again.
type holdProvider struct {
	mu      sync.Mutex
	reqs    []llm.Request
	warms   []llm.Request
	rounds  int           // tool rounds before the answer
	slow    int           // the request whose reply waits for gate
	gate    chan struct{} // closed by the test
	read    int           // what a cache read finds; -1: nothing
	warmErr error
	warmed  chan struct{} // a read was answered
	noTTL   bool
	small   bool // its replies report a context of 5k tokens
}

func (p *holdProvider) Name() string              { return "fake" }
func (p *holdProvider) KnownCacheTTL(string) bool { return !p.noTTL }
func (p *holdProvider) CanPrewarm(string) bool    { return true }
func (p *holdProvider) streamed() []llm.Request {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.reqs)
}
func (p *holdProvider) warmedWith() []llm.Request {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.warms)
}
func (p *holdProvider) Stream(ctx context.Context, req *llm.Request, _ func(llm.Event)) (*llm.Message, error) {
	p.mu.Lock()
	r := *req
	r.Messages = slices.Clone(req.Messages)
	p.reqs = append(p.reqs, r)
	n := len(p.reqs)
	p.mu.Unlock()
	if n == p.slow {
		select {
		case <-p.gate:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	u := &llm.Usage{Input: 500, CacheRead: 60_000, Output: 100}
	if p.small {
		u.CacheRead = 5_000
	}
	if n > p.rounds {
		return &llm.Message{Role: llm.RoleAssistant, Blocks: []llm.Block{text("done")}, Usage: u}, nil
	}
	return &llm.Message{Role: llm.RoleAssistant, Usage: u, Blocks: []llm.Block{call("c"+string(rune('0'+n)), "wait", `{}`)}}, nil
}

func (p *holdProvider) Prewarm(_ context.Context, req *llm.Request) (llm.Usage, error) {
	p.mu.Lock()
	r := *req
	r.Messages = slices.Clone(req.Messages)
	p.warms = append(p.warms, r)
	p.mu.Unlock()
	defer func() { p.warmed <- struct{}{} }()
	if p.warmErr != nil {
		return llm.Usage{}, p.warmErr
	}
	if p.read < 0 {
		return llm.Usage{Input: 9, CacheWrite: 60_000}, nil
	}
	return llm.Usage{Input: 9, CacheRead: p.read}, nil
}

// gateTool waits for gate when it has one.
type gateTool struct{ gate chan struct{} }

func (gateTool) Def() llm.Tool { return llm.Tool{Name: "wait"} }
func (w gateTool) Run(ctx context.Context, _ json.RawMessage) (string, error) {
	if w.gate != nil {
		select {
		case <-w.gate:
		case <-ctx.Done():
		}
	}
	return "waited", nil
}

// held is an agent with a 60k-token history on prov, a clock the test moves
// and timers it fires: asked gets each wait the hold starts, and a send on
// fire ends the one that is waiting.
type held struct {
	a     *Agent
	prov  *holdProvider
	mu    sync.Mutex
	now   time.Time
	asked chan time.Duration
	fire  chan time.Time
}

func (h *held) clock() time.Time { h.mu.Lock(); defer h.mu.Unlock(); return h.now }
func (h *held) advance(d time.Duration) {
	h.mu.Lock()
	h.now = h.now.Add(d)
	h.mu.Unlock()
}

func newHeld(prov *holdProvider, tool tools.Tool) *held {
	prov.warmed = make(chan struct{}, 100)
	if prov.read == 0 {
		prov.read = 60_000
	}
	h := &held{prov: prov, now: time.Date(2026, 12, 16, 9, 0, 0, 0, time.UTC), asked: make(chan time.Duration, 100), fire: make(chan time.Time)}
	h.a = &Agent{Provider: prov, UI: &infoUI{}, Model: "m", System: "sys", ContextWindow: 1_000_000, Thinking: "off",
		Tools: []tools.Tool{tool}, SessionID: "s-sub", Subagent: true, clock: h.clock,
		after: func(d time.Duration) <-chan time.Time { h.asked <- d; return h.fire },
		Messages: []llm.Message{
			{Role: llm.RoleUser, Blocks: []llm.Block{text(strings.Repeat("the brief ", 24_000))}},
			assistant(text("Understood.")),
		}}
	return h
}

func (h *held) run(t *testing.T) chan error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- h.a.Run(context.Background(), "go on") }()
	return done
}

func (h *held) next(t *testing.T) time.Duration {
	t.Helper()
	select {
	case d := <-h.asked:
		return d
	case <-time.After(5 * time.Second):
		t.Fatal("the hold started no wait")
		return 0
	}
}

func (h *held) read(t *testing.T) {
	t.Helper()
	select {
	case <-h.prov.warmed:
	case <-time.After(5 * time.Second):
		t.Fatal("no cache read went out")
	}
}

const holdEvery = 5*time.Minute - 5*time.Minute/cacheHoldMargin // 4m22.5s

// A reply that takes longer than the cache lives: the request's prompt is
// read again before the cache's end, as a request of the same kind, and the
// next request finds it.
func TestCacheHeldThroughALongReply(t *testing.T) {
	prov := &holdProvider{rounds: 1, slow: 1, gate: make(chan struct{})}
	h := newHeld(prov, gateTool{})
	done := h.run(t)
	if d := h.next(t); d != holdEvery {
		t.Fatalf("the first read waits %s, want %s", d, holdEvery)
	}
	h.advance(holdEvery)
	h.fire <- h.clock()
	h.read(t)
	if d := h.next(t); d != holdEvery {
		t.Fatalf("the second read waits %s", d)
	}
	close(prov.gate)
	if err := <-done; err != nil {
		t.Fatal(err)
	}

	sent, warms := prov.streamed(), prov.warmedWith()
	if len(sent) != 2 || len(warms) != 1 {
		t.Fatalf("%d requests, %d cache reads", len(sent), len(warms))
	}
	w, first := warms[0], sent[0]
	n := len(first.Messages)
	if w.Class != llm.ClassKeepAlive || w.KeepsClass != llm.ClassSubagent || w.CachePrefix != n || len(w.Messages) != n+1 {
		t.Fatalf("class %q of %q, prefix %d, %d messages (the request had %d)", w.Class, w.KeepsClass, w.CachePrefix, len(w.Messages), n)
	}
	if !reflect.DeepEqual(w.Messages[:n], first.Messages) || w.Messages[n].Blocks[0].Text != keepAlivePrompt {
		t.Fatal("not the request's messages and the placeholder")
	}
	if w.System != first.System || !reflect.DeepEqual(w.Tools, first.Tools) || w.Model != first.Model || w.Thinking != first.Thinking ||
		w.LongCache != first.LongCache || w.SessionID != first.SessionID || !reflect.DeepEqual(w.ClearToolResults, first.ClearToolResults) {
		t.Fatal("the read's fields differ from the request's")
	}
	if info := strings.Join(h.a.UI.(*infoUI).infos, "\n"); !strings.Contains(info, "kept the prompt cache alive through a long step: 1 read of ~60k tokens, instead of writing them again") {
		t.Fatalf("info %q", info)
	}
	// The read is in the totals: two replies and it.
	if h.a.Total.CacheRead != 3*60_000 || h.a.Total.Input != 2*500+9 {
		t.Fatalf("total %+v", h.a.Total)
	}
	// The wait the second request cut short, and one for each request since.
	if len(h.asked) != 1 {
		t.Fatalf("%d waits left", len(h.asked))
	}
}

// A tool that runs longer than the cache lives: read as often as it takes,
// and the next request does not take the cache for cold.
func TestCacheHeldThroughALongTool(t *testing.T) {
	prov := &holdProvider{rounds: 1}
	tool := gateTool{gate: make(chan struct{})}
	h := newHeld(prov, tool)
	done := h.run(t)
	start := h.clock()
	for range 3 {
		if d := h.next(t); d != holdEvery {
			t.Fatalf("a read waits %s", d)
		}
		h.advance(holdEvery)
		h.fire <- h.clock()
		h.read(t)
	}
	h.next(t)
	h.advance(time.Minute)
	close(tool.gate)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if n := len(prov.warmedWith()); n != 3 {
		t.Fatalf("%d cache reads in %s", n, h.clock().Sub(start))
	}
	info := strings.Join(h.a.UI.(*infoUI).infos, "\n")
	if !strings.Contains(info, "3 reads of ~60k tokens") || strings.Contains(info, "prompt cache expired") {
		t.Fatalf("info %q", info)
	}
}

// What a hold did is taken in when it ends: its usage, and the time the
// cache was last read.
func TestReleaseCache(t *testing.T) {
	at := time.Date(2026, 12, 16, 9, 0, 0, 0, time.UTC)
	ended := func(h *cacheHold) *cacheHold {
		h.cancel, h.done = func() {}, make(chan struct{})
		close(h.done)
		return h
	}
	a := &Agent{UI: &infoUI{}, lastReply: at, clock: func() time.Time { return at.Add(6 * time.Minute) }}
	a.warm = ended(&cacheHold{used: []llm.Usage{{Input: 9, CacheRead: 50_000}}, last: at.Add(4 * time.Minute)})
	a.releaseCache()
	if a.warm != nil || a.warmOff || !a.lastReply.Equal(at.Add(4*time.Minute)) || a.Total.CacheRead != 50_000 || a.cacheIdle() != 0 {
		t.Fatalf("after a read: off %v, last reply %s, total %+v, idle %s", a.warmOff, a.lastReply, a.Total, a.cacheIdle())
	}
	// A read from before the reply does not move it back.
	a.warm = ended(&cacheHold{used: []llm.Usage{{CacheRead: 1}}, last: at})
	a.releaseCache()
	if !a.lastReply.Equal(at.Add(4 * time.Minute)) {
		t.Fatal("the last reply moved back")
	}
	for name, h := range map[string]*cacheHold{
		"lost":   {lost: true, used: []llm.Usage{{CacheWrite: 50_000}}},
		"failed": {err: errors.New("no")},
	} {
		a.warmOff = false
		a.warm = ended(h)
		a.releaseCache()
		if !a.warmOff {
			t.Errorf("%s: more holds in this run", name)
		}
	}
	a.releaseCache() // none: nothing
}

// A read that finds no cache, fails, or comes too late (the machine slept)
// is the last of the run.
func TestCacheHoldGivesUp(t *testing.T) {
	for name, c := range map[string]struct {
		set   func(*holdProvider)
		late  time.Duration
		reads int
	}{
		"no cache": {func(p *holdProvider) { p.read = -1 }, 0, 1},
		"refused":  {func(p *holdProvider) { p.warmErr = errors.New("HTTP 429") }, 0, 1},
		"asleep":   {func(*holdProvider) {}, time.Hour, 0},
	} {
		prov := &holdProvider{rounds: 3, slow: 1, gate: make(chan struct{})}
		c.set(prov)
		h := newHeld(prov, gateTool{})
		done := h.run(t)
		h.next(t)
		h.advance(holdEvery + c.late)
		h.fire <- h.clock()
		if c.reads > 0 {
			h.read(t)
		}
		// Its goroutine has ended: the reply's end does not wait on it.
		close(prov.gate)
		if err := <-done; err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if n := len(prov.warmedWith()); n != c.reads {
			t.Errorf("%s: %d reads", name, n)
		}
		if len(h.asked) != 0 || !h.a.warmOff {
			t.Errorf("%s: %d more waits after it (off %v)", name, len(h.asked), h.a.warmOff)
		}
		if info := strings.Join(h.a.UI.(*infoUI).infos, "\n"); strings.Contains(info, "kept the prompt cache alive") {
			t.Errorf("%s: info %q", name, info)
		}
	}
}

// No hold where it cannot pay: a small context, a cache whose lifetime is
// not known, or a provider that cannot read one again.
func TestNoCacheHold(t *testing.T) {
	for name, set := range map[string]func(h *held){
		"small":  func(h *held) { h.a.Messages, h.prov.small = nil, true },
		"no ttl": func(h *held) { h.prov.noTTL = true },
	} {
		h := newHeld(&holdProvider{rounds: 2}, gateTool{})
		set(h)
		if err := <-h.run(t); err != nil {
			t.Fatal(err)
		}
		if len(h.asked) != 0 {
			t.Errorf("%s: a hold was started", name)
		}
	}
	// Where it can: one for each request.
	h := newHeld(&holdProvider{rounds: 2}, gateTool{})
	if err := <-h.run(t); err != nil {
		t.Fatal(err)
	}
	if len(h.asked) != 3 || len(h.prov.warmedWith()) != 0 {
		t.Errorf("%d holds for 3 requests, %d reads", len(h.asked), len(h.prov.warmedWith()))
	}
}

// As many reads as cost less than writing the context again.
func TestCacheHoldBudget(t *testing.T) {
	a := &Agent{}
	if b := a.cacheHoldBudget(); b != 11 { // 1.25 against a tenth
		t.Errorf("5-minute cache: %d", b)
	}
	a.LongCache = true
	if b := a.cacheHoldBudget(); b != 19 { // 2 against a tenth
		t.Errorf("1-hour cache: %d", b)
	}
	a.CacheReadRatio = func(string, string) float64 { return 0.5 }
	if b := a.cacheHoldBudget(); b != 3 {
		t.Errorf("a read at half the input price: %d", b)
	}
	// The budget ends a hold.
	prov := &holdProvider{rounds: 1}
	tool := gateTool{gate: make(chan struct{})}
	h := newHeld(prov, tool)
	h.a.CacheReadRatio = func(string, string) float64 { return 0.5 } // (1.25-0.5)/0.5: one read
	done := h.run(t)
	h.next(t)
	h.advance(holdEvery)
	h.fire <- h.clock()
	h.read(t)
	close(tool.gate)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if len(prov.warmedWith()) != 1 || len(h.asked) != 1 { // the second request's own wait
		t.Fatalf("%d reads, %d waits left", len(prov.warmedWith()), len(h.asked))
	}
}
