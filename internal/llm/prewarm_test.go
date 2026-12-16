package llm

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// A keep-alive goes out unstreamed with max_tokens 0, its breakpoint on the
// last block it keeps (not the placeholder), and reports its usage.
func TestPrewarmBody(t *testing.T) {
	var body map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		json.Unmarshal(b, &body)
		io.WriteString(w, `{"id":"msg_1","content":[],"stop_reason":"max_tokens","usage":{"input_tokens":9,"output_tokens":0,"cache_read_input_tokens":18000,"cache_creation_input_tokens":40}}`)
	}))
	defer srv.Close()
	var stats []RequestStat
	SetRequestHook(func(s RequestStat) { stats = append(stats, s) })
	defer SetRequestHook(nil)

	p := &anthropicProvider{name: "anthropic", base: srv.URL, key: "k"}
	msgs := []Message{
		{Role: RoleUser, Blocks: []Block{{Type: BlockText, Text: "read the notes"}}},
		{Role: RoleAssistant, Blocks: []Block{{Type: BlockText, Text: "done"}}},
		{Role: RoleUser, Blocks: []Block{{Type: BlockText, Text: "warmup"}}},
	}
	req := &Request{Model: "claude-haiku-5-5", System: "sys", Messages: msgs, Thinking: "low",
		LongCache: true, Class: ClassKeepAlive, CachePrefix: 2, MaxTokens: 4096}
	if !CanPrewarm(p, req.Model) {
		t.Fatal("anthropic cannot prewarm")
	}
	u, err := Prewarm(context.Background(), p, req)
	if err != nil {
		t.Fatal(err)
	}
	if u.CacheRead != 18000 || u.CacheWrite != 40 || u.Input != 9 {
		t.Fatalf("usage %+v", u)
	}
	if body["stream"] != false || body["max_tokens"] != float64(0) {
		t.Fatalf("stream %v, max_tokens %v", body["stream"], body["max_tokens"])
	}
	wire, _ := json.Marshal(body["messages"])
	s := string(wire)
	if strings.Count(s, "cache_control") != 1 || !strings.Contains(s, `"cache_control":{"ttl":"1h","type":"ephemeral"},"text":"done"`) {
		t.Fatalf("breakpoint not on the last kept block: %s", s)
	}
	if len(stats) != 1 || stats[0].Class != ClassKeepAlive || stats[0].Usage.CacheRead != 18000 || stats[0].Err != "" {
		t.Fatalf("stats %+v", stats)
	}

	// Not a keep-alive request: refused before sending.
	req.Class = ClassMain
	if _, err := p.Prewarm(context.Background(), req); err == nil {
		t.Fatal("a main request was sent as a keep-alive")
	}
	// A fixed thinking budget cannot go with max_tokens 0.
	req.Class, req.Model, req.Thinking = ClassKeepAlive, "claude-sonnet-4-5", "high"
	if _, err := p.Prewarm(context.Background(), req); err == nil || !strings.Contains(err.Error(), "max_tokens 0") {
		t.Fatalf("legacy thinking: %v", err)
	}
}

// A pool keeps alive on the account the session used last.
func TestPoolPrewarmUsesTheSessionsAccount(t *testing.T) {
	a, b := &fakePrewarmer{name: "a"}, &fakePrewarmer{name: "b"}
	pool := NewPool("anthropic", StrategyFallback, []PoolMember{{Label: "a", Provider: a}, {Label: "b", Provider: b}})
	pool.sessions["s1"] = 1
	Prewarm(context.Background(), pool, &Request{SessionID: "s1"})
	Prewarm(context.Background(), pool, &Request{SessionID: "other"})
	if a.n != 1 || b.n != 1 {
		t.Fatalf("a %d, b %d", a.n, b.n)
	}
	if !CanPrewarm(pool, "m") || CanPrewarm(NewPool("x", "", []PoolMember{{Provider: &openaiProvider{}}}), "m") {
		t.Fatal("CanPrewarm")
	}
}

// While a request is in flight, a read of its cache goes to the account it
// was sent to, which is not the one the session's turn before used.
func TestPoolPrewarmFollowsTheRequestInFlight(t *testing.T) {
	a := &fakePrewarmer{name: "a"}
	b := &fakePrewarmer{name: "b", gate: make(chan struct{}), asked: make(chan struct{})}
	pool := NewPool("anthropic", StrategyRoundRobin, []PoolMember{{Label: "a", Provider: a}, {Label: "b", Provider: b}})
	prompt := &Request{SessionID: "s1", Messages: []Message{{Role: RoleUser, Blocks: []Block{{Type: BlockText, Text: "hi"}}}}}
	if _, err := pool.Stream(context.Background(), prompt, nil); err != nil { // on a
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { defer close(done); pool.Stream(context.Background(), prompt, nil) }() // a new prompt: on b
	<-b.asked
	Prewarm(context.Background(), pool, &Request{SessionID: "s1"})
	if a.n != 0 || b.n != 1 {
		t.Fatalf("in flight on b: read a %d, b %d", a.n, b.n)
	}
	close(b.gate)
	<-done
	Prewarm(context.Background(), pool, &Request{SessionID: "s1"})
	if a.n != 0 || b.n != 2 || len(pool.asking) != 0 {
		t.Fatalf("answered by b: read a %d, b %d; %d in flight", a.n, b.n, len(pool.asking))
	}
}

// A read of a subagent's cache goes out as a subagent's request.
func TestPrewarmAsASubagent(t *testing.T) {
	var class, system []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			System []struct{ Text string } `json:"system"`
		}
		b, _ := io.ReadAll(r.Body)
		json.Unmarshal(b, &body)
		class = append(class, r.Header.Get("x-claude-code-request-class")+"/"+r.Header.Get("x-claude-code-agent-type"))
		system = append(system, body.System[0].Text)
		io.WriteString(w, `{"id":"msg_1","content":[],"stop_reason":"max_tokens","usage":{"input_tokens":9,"cache_read_input_tokens":18000}}`)
	}))
	defer srv.Close()
	p := &anthropicProvider{name: "anthropic", base: srv.URL, oauth: staticToken("tok")}
	msgs := []Message{
		{Role: RoleUser, Blocks: []Block{{Type: BlockText, Text: "read the notes"}}},
		{Role: RoleAssistant, Blocks: []Block{{Type: BlockText, Text: "done"}}},
		{Role: RoleUser, Blocks: []Block{{Type: BlockText, Text: "warmup"}}},
	}
	for _, keeps := range []string{ClassSubagent, "", ClassMain} {
		req := &Request{Model: "claude-haiku-5-5", SessionID: "s-" + keeps, Messages: msgs, Class: ClassKeepAlive, KeepsClass: keeps, CachePrefix: 2}
		if _, err := p.Prewarm(context.Background(), req); err != nil {
			t.Fatal(err)
		}
	}
	if class[0] != ClassSubagent+"/"+claudeSubagentType || class[1] != ClassMain+"/" || class[2] != ClassMain+"/" {
		t.Fatalf("sent as %q", class)
	}
	if !strings.Contains(system[0], "cc_is_subagent=true;") || strings.Contains(system[1], "cc_is_subagent") {
		t.Fatalf("billing headers %q", system[:2])
	}
}

type fakePrewarmer struct {
	name  string
	n     int
	gate  chan struct{} // a second Stream waits for it
	asked chan struct{} // ... having sent on this
}

func (f *fakePrewarmer) Name() string { return f.name }
func (f *fakePrewarmer) Stream(context.Context, *Request, func(Event)) (*Message, error) {
	if f.gate != nil {
		f.asked <- struct{}{}
		<-f.gate
	}
	return &Message{Role: RoleAssistant}, nil
}
func (f *fakePrewarmer) CanPrewarm(string) bool { return true }
func (f *fakePrewarmer) Prewarm(context.Context, *Request) (Usage, error) {
	f.n++
	return Usage{}, nil
}
