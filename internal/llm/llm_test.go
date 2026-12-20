package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"testing"
)

func TestXXHash64(t *testing.T) {
	cases := []struct {
		in   string
		seed uint64
		want uint64
	}{
		{"", 0, 0xef46db3751d8e999},
		{"a", 0, 0xd24ec4f1a98c6e5b},
		{"abc", 0, 0x44bc2cf5ad770999},
		{"Nobody inspects the spammish repetition", 0, 0xfbcea83c8a378bf1},
		{"xxhash", 20141025, 0xb559b98d844e0635},
		// Computed with Bun.hash.xxHash64.
		{"hello world, this is a longer input of more than 32 bytes!", billingSeed, 0xab9285e8efdb2ddb},
	}
	for _, c := range cases {
		if got := xxHash64([]byte(c.in), c.seed); got != c.want {
			t.Errorf("xxHash64(%q, %#x) = %#016x, want %#016x", c.in, c.seed, got, c.want)
		}
	}
}

func TestSSEReader(t *testing.T) {
	in := ": comment\r\n" +
		"event: one\n" +
		"data: {\"a\":1}\n" +
		"\n" +
		"data: line1\n" +
		"data:line2\n" +
		"id: 7\n" +
		"\n" +
		"\n" +
		"event: ignored-no-data\n" +
		"\n" +
		"data: " + strings.Repeat("x", 100000) + "\n" +
		"\n" +
		"data: tail-without-blank-line"
	r := newSSEReader(strings.NewReader(in))
	type ev struct{ event, data string }
	want := []ev{
		{"one", `{"a":1}`},
		{"", "line1\nline2"},
		{"", strings.Repeat("x", 100000)},
		{"", "tail-without-blank-line"},
	}
	for i, w := range want {
		e, err := r.Next()
		if err != nil {
			t.Fatalf("event %d: %v", i, err)
		}
		if e.Event != w.event || string(e.Data) != w.data {
			t.Fatalf("event %d = (%q, %.40q), want (%q, %.40q)", i, e.Event, e.Data, w.event, w.data)
		}
	}
	if _, err := r.Next(); err != io.EOF {
		t.Fatalf("want EOF, got %v", err)
	}
}

func TestBillingHeader(t *testing.T) {
	const prefix = "x-anthropic-billing-header: cc_version=2.1.280."
	// chars at 4,7,20 = "o", "t", "i"; reference: Bun.SHA256.hash("59cf53e54c78oti2.1.280").
	aux := billingHeader("Hello, this is the first message", "2.1.280", &ccTurn{class: ClassAuxiliary})
	if want := prefix + "e51; cc_entrypoint=cli; cch=00000;"; aux != want {
		t.Errorf("auxiliary header %q, want %q", aux, want)
	}
	main := billingHeader("Hello, this is the first message", "2.1.280", &ccTurn{class: ClassMain, promptID: "p-1", promptIndex: 2, prevReq: "req_9"})
	if want := prefix + "e51; cc_entrypoint=cli; cch=00000; cc_prev_req=req_9; cc_prompt_id=p-1; cc_turn_origin=human; cc_prompt_index=2; cc_turn_index=2;"; main != want {
		t.Errorf("main header %q, want %q", main, want)
	}
	sub := billingHeader("Hello, this is the first message", "2.1.280", &ccTurn{class: ClassSubagent})
	if !strings.HasSuffix(sub, "cch=00000; cc_is_subagent=true;") {
		t.Errorf("subagent header %q", sub)
	}
	if jsCharAt("ab", 5) != "0" || jsCharAt("a😀b", 1) != "\uFFFD" || jsCharAt("a😀b", 3) != "b" {
		t.Error("jsCharAt UTF-16 semantics broken")
	}
}

func TestPatchBilling(t *testing.T) {
	body := func(model, maxTokens, text string) []byte {
		return []byte(`{"model":"` + model + `","messages":[{"role":"user","content":[{"type":"text","text":"` + text + `"}]}],` +
			`"system":[{"type":"text","text":"x-anthropic-billing-header: cc_version=2.1.296.abc; cc_entrypoint=cli; cch=00000;"}],` +
			`"max_tokens":` + maxTokens + `,"stream":true}`)
	}
	cch := func(b []byte) string {
		if !patchBilling(b) {
			t.Fatalf("patch not applied: %s", b)
		}
		i := bytes.Index(b, []byte("cch=")) + 4
		return string(b[i : i+5])
	}
	// Claude Code leaves the model and max_tokens out of the hash, so
	// switching either keeps cch; any other change moves it.
	base := cch(body("claude-opus-5-5", "128000", "say hi"))
	if got := cch(body("claude-haiku-4-5", "64", "say hi")); got != base {
		t.Errorf("model/max_tokens changed cch: %s vs %s", got, base)
	}
	if got := cch(body("claude-opus-5-5", "128000", "say ho")); got == base {
		t.Errorf("content change kept cch %s", got)
	}
	if got, want := string(billingHashInput(body("m", "5", "x"))), `{"model":"","messages":[{"role":"user","content":[{"type":"text","text":"x"}]}],"system":[{"type":"text","text":"x-anthropic-billing-header: cc_version=2.1.296.abc; cc_entrypoint=cli; cch=00000;"}],"stream":true}`; got != want {
		t.Errorf("hash input = %s", got)
	}
	// Missing anchor / placeholder too far away are left alone.
	far := []byte(`{"system":[{"type":"text","text":"x-anthropic-billing-header:` + strings.Repeat(" ", 200) + `cch=00000"}]}`)
	if patchBilling(far) || patchBilling([]byte(`{"system":"cch=00000"}`)) {
		t.Fatal("patched without a valid anchor")
	}
}

func TestAnthropicOAuthBody(t *testing.T) {
	p := &anthropicProvider{name: "anthropic", base: "x", oauth: staticToken("tok")}
	req := &Request{
		Model:     "claude-opus-4-6",
		System:    "SYS",
		SessionID: "sess",
		Thinking:  ThinkingHigh,
		Tools:     []Tool{{Name: "read", Description: "d"}},
		Messages: []Message{
			{Role: RoleUser, Blocks: []Block{{Type: BlockText, Text: "<b>hi</b> there"}}},
			{Role: RoleAssistant, Blocks: []Block{
				{Type: BlockThinking, Text: "foreign"},
				{Type: BlockThinking, Text: "mine", Signature: "sig"},
				{Type: BlockToolUse, ID: "t1", Name: "read"},
			}},
			{Role: RoleUser, Blocks: []Block{{Type: BlockToolResult, ToolUseID: "t1", Content: "ok"}}},
			{Role: RoleUser, Blocks: []Block{{Type: BlockText, Text: "next"}}},
		},
	}
	body, err := p.buildBody(req, "2.1.280", p.turn(context.Background(), req.SessionID, "", req.Messages))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(body, []byte(`"system":[{"type":"text","text":"x-anthropic-billing-header: cc_version=2.1.280.`)) {
		t.Fatalf("billing anchor missing: %s", body)
	}
	if bytes.Contains(body, []byte("cch=00000")) || !bytes.Contains(body, []byte("<b>hi</b>")) {
		t.Fatalf("placeholder unpatched or HTML escaped: %s", body)
	}
	// Two prompts so far: the billing header names the second one.
	if !bytes.Contains(body, []byte("cc_turn_origin=human; cc_prompt_index=2; cc_turn_index=2;")) {
		t.Fatalf("prompt position missing: %s", body)
	}
	// Re-zeroing the placeholder must reproduce the embedded hash.
	i := bytes.Index(body, []byte("cch=")) + 4
	got := string(body[i : i+5])
	copy(body[i:i+5], "00000")
	if want := fmt.Sprintf("%05x", xxHash64(billingHashInput(body), billingSeed)&0xfffff); got != want {
		t.Fatalf("cch=%s, want %s", got, want)
	}
	var r struct {
		System []struct {
			Text         string          `json:"text"`
			CacheControl json.RawMessage `json:"cache_control"`
		} `json:"system"`
		Messages []struct {
			Role    string           `json:"role"`
			Content []map[string]any `json:"content"`
		} `json:"messages"`
		Tools        []map[string]any `json:"tools"`
		Thinking     map[string]any   `json:"thinking"`
		OutputConfig map[string]any   `json:"output_config"`
		MaxTokens    int              `json:"max_tokens"`
	}
	if err := json.Unmarshal(body, &r); err != nil {
		t.Fatal(err)
	}
	if len(r.System) != 3 || r.System[1].Text != claudeCodeInstruction || r.System[2].Text != "SYS" || r.System[2].CacheControl == nil {
		t.Fatalf("system blocks wrong: %+v", r.System)
	}
	if len(r.Messages) != 3 {
		t.Fatalf("want 3 merged messages, got %d", len(r.Messages))
	}
	asst := r.Messages[1].Content
	if len(asst) != 2 || asst[0]["type"] != "thinking" || asst[1]["name"] != "_read" {
		t.Fatalf("assistant content wrong: %v", asst)
	}
	last := r.Messages[2].Content
	if len(last) != 2 || last[0]["type"] != "tool_result" || last[1]["cache_control"] == nil {
		t.Fatalf("final user content wrong: %v", last)
	}
	if r.Tools[0]["name"] != "_read" || r.Tools[0]["cache_control"] == nil {
		t.Fatalf("tools wrong: %v", r.Tools)
	}
	if r.Thinking["type"] != "adaptive" || r.OutputConfig["effort"] != "high" || r.MaxTokens != 64000 {
		t.Fatalf("thinking wrong: %v %v %d", r.Thinking, r.OutputConfig, r.MaxTokens)
	}
}

func TestAnthropicLongCacheTTL(t *testing.T) {
	p := &anthropicProvider{name: "anthropic", base: "x", oauth: staticToken("tok")}
	req := &Request{Model: "claude-sonnet-4-5", System: "SYS", Tools: []Tool{{Name: "read"}},
		Messages: []Message{{Role: RoleUser, Blocks: []Block{{Type: BlockText, Text: "hi"}}}}}
	body, err := p.buildBody(req, "2.1.280", p.turn(context.Background(), "s", "", req.Messages))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(body, []byte(`"ttl"`)) {
		t.Fatalf("short-lived request asked for a 1h cache: %s", body)
	}
	req.LongCache = true
	body, _ = p.buildBody(req, "2.1.280", p.turn(context.Background(), "s", "", req.Messages))
	// Every breakpoint (system, tools, last user message) uses the same 1h
	// TTL: the API rejects a 1h entry after a 5m one.
	if n, m := bytes.Count(body, []byte(`"cache_control"`)), bytes.Count(body, []byte(`"cache_control":{"type":"ephemeral","ttl":"1h"}`)); n == 0 || n != m {
		t.Fatalf("%d breakpoints, %d with 1h ttl: %s", n, m, body)
	}
}

func TestAnthropicThinkingSelection(t *testing.T) {
	th, oc := anthropicThinking("claude-sonnet-4-5-20250929", ThinkingMedium)
	if th.Type != "enabled" || th.BudgetTokens != 12000 || oc != nil {
		t.Errorf("legacy: %+v %+v", th, oc)
	}
	th, oc = anthropicThinking("claude-opus-5-5", ThinkingLow)
	if th.Type != "adaptive" || th.Display != "summarized" || oc.Effort != "low" {
		t.Errorf("adaptive: %+v %+v", th, oc)
	}
	if th, _ := anthropicThinking("claude-opus-4-6", ThinkingLow); th.Display != "" {
		t.Errorf("4.6 should not request display: %+v", th)
	}
	// Fable is of the newest generation: without display its thinking
	// comes back empty, and it takes context editing and deferred tools.
	p := &anthropicProvider{}
	for _, m := range []string{"claude-fable-5-2", "claude-fable-5", "claude-fable-latest"} {
		if th, _ := anthropicThinking(m, ThinkingHigh); th.Display != "summarized" {
			t.Errorf("%s: %+v", m, th)
		}
		if !p.ClearsToolResults(m) || !p.DefersTools(m) {
			t.Errorf("%s: no context editing or deferred tools", m)
		}
	}
	if th, oc := anthropicThinking("claude-opus-4-6", ThinkingOff); th != nil || oc != nil {
		t.Error("off should omit thinking")
	}
	if n := anthropicMaxTokens("claude-haiku-4-5", 0, ThinkingOff, nil); n != 16000 {
		t.Errorf("haiku max tokens = %d", n)
	}
}

// max_tokens leaves room to think and answer, within what the model can
// write; the config's max_output_tokens wins, capped the same way.
func TestAnthropicMaxTokens(t *testing.T) {
	adaptive := &aThinking{Type: "adaptive"}
	for _, c := range []struct {
		model     string
		requested int
		level     string
		thinking  *aThinking
		want      int
	}{
		{"claude-opus-5-5", 0, ThinkingHigh, adaptive, 64000},
		{"claude-opus-5-5", 0, ThinkingMedium, adaptive, 64000},
		{"claude-opus-5-5", 0, ThinkingXHigh, adaptive, 128000},
		{"claude-opus-5-5", 0, ThinkingMax, adaptive, 128000},
		{"claude-sonnet-5-5", 0, ThinkingOff, nil, 64000},
		{"claude-haiku-5-5", 0, ThinkingOff, nil, 64000},
		{"claude-fable-5-1", 0, ThinkingHigh, adaptive, 64000},
		{"claude-opus-4-6", 0, ThinkingMax, adaptive, 128000},
		{"claude-sonnet-4-6", 0, ThinkingHigh, adaptive, 32000},
		{"claude-sonnet-4-6", 0, ThinkingMax, adaptive, 64000},
		{"claude-opus-4-1", 0, ThinkingMax, nil, 32000},
		{"claude-3-5-sonnet-latest", 0, ThinkingOff, nil, 8192},
		{"glm-5", 0, ThinkingHigh, nil, 32000}, // unknown: the old defaults
		{"glm-5", 0, ThinkingMax, nil, 64000},
		{"glm-5", 200000, ThinkingHigh, nil, 200000},
		// The config's value, within the model's limit.
		{"claude-opus-5-5", 20000, ThinkingMax, adaptive, 20000},
		{"claude-opus-5-5", 500000, ThinkingHigh, adaptive, 128000},
		{"claude-sonnet-4-5", 100000, ThinkingHigh, nil, 64000},
		// A thinking budget always leaves room for the answer.
		{"claude-sonnet-4-5", 0, ThinkingMax, &aThinking{Type: "enabled", BudgetTokens: 48000}, 64000},
		{"claude-sonnet-4-5", 10000, ThinkingHigh, &aThinking{Type: "enabled", BudgetTokens: 24000}, 28096},
	} {
		if got := anthropicMaxTokens(c.model, c.requested, c.level, c.thinking); got != c.want {
			t.Errorf("%s requested %d at %s: %d, want %d", c.model, c.requested, c.level, got, c.want)
		}
	}
	if anthropicStopReason("model_context_window_exceeded") != StopContextFull || anthropicStopReason("max_tokens") != "max_tokens" {
		t.Error("stop reasons")
	}
}

func TestUpperEffortLevels(t *testing.T) {
	// Anthropic: the table in platform.claude.com/docs/en/build-with-claude/effort.
	for _, c := range []struct{ model, level, want string }{
		{"claude-opus-5-5", ThinkingMax, "max"},
		{"claude-opus-5-5", ThinkingXHigh, "xhigh"},
		{"claude-sonnet-5-5", ThinkingXHigh, "xhigh"},
		{"claude-haiku-5-5", ThinkingMax, "max"},
		{"claude-fable-5-1", ThinkingXHigh, "xhigh"},
		{"claude-mythos-preview", ThinkingMax, "max"},
		{"claude-mythos-preview", ThinkingXHigh, "high"}, // max but no xhigh
		{"claude-opus-4-7", ThinkingXHigh, "xhigh"},
		{"claude-opus-4-6", ThinkingMax, "max"},
		{"claude-opus-4-6", ThinkingXHigh, "high"}, // "not every model that supports max supports xhigh"
		{"claude-sonnet-4-6", ThinkingXHigh, "high"},
		{"claude-sonnet-4-6", ThinkingMax, "max"},
		{"claude-haiku-4-5", ThinkingMax, "high"},
		{"claude-opus-5-5", ThinkingHigh, "high"},
	} {
		if got := anthropicEffort(c.model, c.level); got != c.want {
			t.Errorf("anthropic %s %s: %q, want %q", c.model, c.level, got, c.want)
		}
	}
	// Budget-mode models: the top levels get the larger budgets.
	if th, oc := anthropicThinking("claude-sonnet-4-5-20250929", ThinkingMax); th.BudgetTokens != 48000 || oc != nil {
		t.Errorf("legacy max: %+v %+v", th, oc)
	}
	// xhigh and max get room to think (the docs: start at 64k).
	for level, want := range map[string]int{ThinkingMax: 128000, ThinkingXHigh: 128000, ThinkingHigh: 64000} {
		p := &anthropicProvider{name: "anthropic", base: "x"}
		body, err := p.buildBody(&Request{Model: "claude-opus-5-5", Thinking: level,
			Messages: []Message{{Role: RoleUser, Blocks: []Block{{Type: BlockText, Text: "hi"}}}}}, "", nil)
		if err != nil {
			t.Fatal(err)
		}
		var r struct {
			MaxTokens int `json:"max_tokens"`
		}
		json.Unmarshal(body, &r)
		if r.MaxTokens != want {
			t.Errorf("%s: max_tokens %d, want %d", level, r.MaxTokens, want)
		}
	}
	// OpenAI and Codex: xhigh from GPT-5.2, max from GPT-5.6.
	for _, c := range []struct{ model, level, want string }{
		{"gpt-5.6", ThinkingMax, "max"},
		{"gpt-6-luna", ThinkingMax, "max"},
		{"gpt-6.3-astra", ThinkingMax, "max"},
		{"gpt-6.3-astra", ThinkingXHigh, "xhigh"},
		{"gpt-6.3-astra", ThinkingOff, ""},
		{"gpt-5.4", ThinkingMax, "xhigh"},
		{"gpt-5.2-codex", ThinkingXHigh, "xhigh"},
		{"gpt-5.1", ThinkingMax, "high"},
		{"o3", ThinkingXHigh, "high"},
		{"gpt-5.6", ThinkingOff, ""},
		{"gpt-5.6", ThinkingMedium, "medium"},
		{"gemini-4-neon", ThinkingMax, "high"},
	} {
		if got := openaiEffort(c.model, c.level); got != c.want {
			t.Errorf("openai %s %s: %q, want %q", c.model, c.level, got, c.want)
		}
	}
	// reasoning_effort goes to reasoning models only: OpenAI's and Gemini (Google's
	// endpoint, AI Studio and Gemini app proxies, OpenRouter's google/gemini-*).
	for _, c := range []struct{ model, level, want string }{
		{"gemini-4-neon", ThinkingHigh, "high"},
		{"google/gemini-3.8-flash", ThinkingMedium, "medium"},
		{"gemini-4-neon", ThinkingOff, ""},
		{"openai/gpt-5.6", ThinkingLow, "low"},
		// Every GPT from 5 on, not only those named gpt-5.
		{"gpt-6.3-astra", ThinkingXHigh, "xhigh"},
		{"openai/gpt-6.3-astra", ThinkingMax, "max"},
		{"gpt-6-luna", ThinkingLow, "low"},
		{"gpt-4.1", ThinkingHigh, ""},
		{"gpt-4o", ThinkingHigh, ""},
		{"llama-4-maverick", ThinkingHigh, ""},
	} {
		body, err := openaiBody(&Request{Model: c.model, Thinking: c.level,
			Messages: []Message{{Role: RoleUser, Blocks: []Block{{Type: BlockText, Text: "hi"}}}}}, false)
		if err != nil {
			t.Fatal(err)
		}
		var r struct {
			ReasoningEffort string `json:"reasoning_effort"`
		}
		json.Unmarshal(body, &r)
		if r.ReasoningEffort != c.want {
			t.Errorf("openai body %s %s: reasoning_effort %q, want %q", c.model, c.level, r.ReasoningEffort, c.want)
		}
	}
	// Antigravity stops at high: max runs as the HIGH level.
	if tg := resolveAntigravityModel("gemini-3.8-flash", ThinkingMax, 0); tg.wire != "gemini-3.8-flash-tiered" || tg.thinking == nil || tg.thinking.ThinkingLevel != "HIGH" {
		t.Errorf("antigravity max: %q", tg.wire)
	}
	if got := EffectiveThinking(&antigravityProvider{}, "claude-opus-5-5", ThinkingMax); got != ThinkingHigh {
		t.Errorf("EffectiveThinking antigravity: %q", got)
	}
	if got := EffectiveThinking(&antigravityProvider{}, "gemini-4-neon", ThinkingMax); got != ThinkingXHigh {
		t.Errorf("EffectiveThinking antigravity gemini-4-neon: %q", got)
	}
	if got := EffectiveThinking(&anthropicProvider{}, "claude-opus-4-6", ThinkingXHigh); got != ThinkingHigh {
		t.Errorf("EffectiveThinking opus 4.6: %q", got)
	}
}

func TestOpenRouterCacheUsage(t *testing.T) {
	// OpenRouter reports writes and reads inside prompt_tokens.
	stream := `data: {"choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10339,"completion_tokens":60,"prompt_tokens_details":{"cached_tokens":8000,"cache_write_tokens":2300}}}

data: [DONE]
`
	msg, err := parseOpenAIStream(context.Background(), "openrouter", strings.NewReader(stream), func(Event) {})
	if err != nil {
		t.Fatal(err)
	}
	if u := msg.Usage; u.Input != 39 || u.CacheRead != 8000 || u.CacheWrite != 2300 || u.Output != 60 {
		t.Fatalf("usage %+v", u)
	}
}

func TestOpenRouterCaching(t *testing.T) {
	type body struct {
		CacheControl *aCacheControl `json:"cache_control"`
		SessionID    string         `json:"session_id"`
	}
	build := func(model string, openRouter, long bool) body {
		raw, err := openaiBody(&Request{Model: model, SessionID: "sess-1", LongCache: long,
			Messages: []Message{{Role: RoleUser, Blocks: []Block{{Type: BlockText, Text: "hi"}}}}}, openRouter)
		if err != nil {
			t.Fatal(err)
		}
		var b body
		json.Unmarshal(raw, &b)
		return b
	}
	for _, c := range []struct {
		model      string
		openRouter bool
		long       bool
		wantCache  string // "" none, else the TTL ("5m" for the default)
		wantSess   bool
	}{
		{"anthropic/claude-sonnet-5", true, false, "5m", true},
		{"anthropic/claude-opus-5-5", true, true, "1h", true}, // interactive: an hour, as with Anthropic direct
		{"~anthropic/claude-sonnet-latest", true, false, "5m", true},
		{"google/gemini-3.8-flash", true, true, "5m", true}, // a marker, but no 1h TTL outside Claude
		{"qwen/qwen3-coder-plus", true, false, "5m", true},
		{"openai/gpt-5.6", true, false, "", true},              // caches on its own
		{"deepseek/deepseek-v4", true, false, "", true},        // likewise
		{"anthropic/claude-sonnet-5", false, false, "", false}, // a non-OpenRouter endpoint gets neither
	} {
		b := build(c.model, c.openRouter, c.long)
		got := ""
		if b.CacheControl != nil {
			got = b.CacheControl.TTL
			if got == "" {
				got = "5m"
			}
			if b.CacheControl.Type != "ephemeral" {
				t.Errorf("%s: cache type %q", c.model, b.CacheControl.Type)
			}
		}
		if got != c.wantCache || (b.SessionID != "") != c.wantSess {
			t.Errorf("%s (openrouter=%v long=%v): cache %q session %q", c.model, c.openRouter, c.long, got, b.SessionID)
		}
	}
	or := &openaiProvider{base: "https://openrouter.ai/api/v1"}
	if !KnownCacheTTL(or, "anthropic/claude-opus-5-5") || KnownCacheTTL(or, "openai/gpt-5.6") ||
		KnownCacheTTL(&openaiProvider{base: "http://localhost:1234/v1"}, "anthropic/claude-opus-5-5") {
		t.Error("KnownCacheTTL through OpenRouter")
	}
}

func TestParseAnthropicStream(t *testing.T) {
	stream := `event: message_start
data: {"type":"message_start","message":{"id":"msg_1","usage":{"input_tokens":10,"cache_read_input_tokens":5,"output_tokens":1}}}

event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"hmm"}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"SIG"}}

event: content_block_stop
data: {"type":"content_block_stop","index":0}

event: content_block_start
data: {"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}

event: content_block_delta
data: {"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"Hi"}}

event: content_block_start
data: {"type":"content_block_start","index":2,"content_block":{"type":"tool_use","id":"tu","name":"_read","input":{}}}

event: content_block_delta
data: {"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"{\"path\":"}}

event: content_block_delta
data: {"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"\"a\"}"}}

event: content_block_stop
data: {"type":"content_block_stop","index":2}

event: content_block_start
data: {"type":"content_block_start","index":3,"content_block":{"type":"tool_use","id":"tu2","name":"_ls","input":{}}}

event: content_block_stop
data: {"type":"content_block_stop","index":3}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":42}}

event: message_stop
data: {"type":"message_stop"}

`
	var evs []Event
	var msgID string
	msg, err := parseAnthropicStream(context.Background(), strings.NewReader(stream), true, func(e Event) { evs = append(evs, e) }, &msgID)
	if err != nil {
		t.Fatal(err)
	}
	if msg.StopReason != "tool_use" || msg.Usage.Input != 10 || msg.Usage.CacheRead != 5 || msg.Usage.Output != 42 || msgID != "msg_1" {
		t.Fatalf("meta wrong: %+v %+v", msg, msg.Usage)
	}
	if len(msg.Blocks) != 4 || msg.Blocks[0].Text != "hmm" || msg.Blocks[0].Signature != "SIG" || msg.Blocks[1].Text != "Hi" {
		t.Fatalf("blocks wrong: %+v", msg.Blocks)
	}
	if b := msg.Blocks[2]; b.Name != "read" || string(b.Input) != `{"path":"a"}` {
		t.Fatalf("tool wrong: %+v", b)
	}
	if string(msg.Blocks[3].Input) != "{}" {
		t.Fatalf("empty tool input = %s", msg.Blocks[3].Input)
	}
	if len(evs) != 7 || evs[0].Type != EvStarted || evs[3].Type != EvToolCall || evs[3].ToolName != "read" {
		t.Fatalf("events wrong: %+v", evs)
	}
	// The call's arguments arrive as they are written, after its EvToolCall.
	if evs[4].Type != EvToolDelta || evs[5].Type != EvToolDelta || evs[4].ToolID != "tu" ||
		evs[4].Text+evs[5].Text != `{"path":"a"}` || evs[6].Type != EvToolCall {
		t.Fatalf("tool deltas wrong: %+v", evs[4:])
	}

	// Truncated stream: partial tool call is dropped, text kept.
	cut := stream[:strings.Index(stream, `"partial_json":"\"a\"}"`)]
	cut = cut[:strings.LastIndex(cut, "event:")]
	msg, err = parseAnthropicStream(context.Background(), strings.NewReader(cut), true, func(Event) {}, nil)
	if err == nil || len(msg.Blocks) != 2 || msg.Blocks[1].Text != "Hi" {
		t.Fatalf("truncated: err=%v blocks=%+v", err, msg.Blocks)
	}
}

type staticToken string

func (s staticToken) Token(context.Context) (string, error) { return string(s), nil }

func TestEagerInputOnlyForWriteAndEdit(t *testing.T) {
	p := &anthropicProvider{name: "anthropic", base: "x"}
	var tools []Tool
	for _, n := range []string{"read", "write", "edit", "bash"} {
		tools = append(tools, Tool{Name: n, Schema: []byte(`{"type":"object"}`)})
	}
	body, err := p.buildBody(&Request{Model: "claude-sonnet-5-5", Tools: tools,
		Messages: []Message{{Role: RoleUser, Blocks: []Block{{Type: BlockText, Text: "hi"}}}}}, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	var r struct {
		Tools []struct {
			Name  string `json:"name"`
			Eager bool   `json:"eager_input_streaming"`
		} `json:"tools"`
	}
	json.Unmarshal(body, &r)
	for _, tl := range r.Tools {
		if want := tl.Name == "write" || tl.Name == "edit"; tl.Eager != want {
			t.Errorf("%s: eager %v", tl.Name, tl.Eager)
		}
	}
}

func TestMaxMedia(t *testing.T) {
	pool := NewPool("anthropic", StrategyFallback, []PoolMember{{Label: "a", Provider: &anthropicProvider{}}, {Label: "b", Provider: &anthropicProvider{}}})
	if n, b := MaxMedia(pool, "claude-opus-5-5"); n != 600 || b != 30<<20 {
		t.Errorf("anthropic pool: %d images, %d bytes", n, b)
	}
	// Antigravity takes 128 MiB a request: media get 100 of it.
	if n, b := MaxMedia(&antigravityProvider{}, "gemini-3.8-flash"); n != 0 || b != 100<<20 {
		t.Errorf("antigravity gemini: %d, %d", n, b)
	}
	if n, b := MaxMedia(&antigravityProvider{}, "claude-opus-4-6"); n != 600 || b != 30<<20 {
		t.Errorf("antigravity claude: %d %d", n, b)
	}
	if n, b := MaxMedia(&codexProvider{}, "gpt-5"); n != 1500 || b != 400<<20 {
		t.Errorf("codex: %d %d", n, b)
	}
}
