package llm

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
)

// copilotModelsJSON is GET /models as Copilot's API answered in December
// 2026, cut to the fields read and to one model of each kind.
const copilotModelsJSON = `{"data":[
 {"id":"claude-haiku-4.5","model_picker_enabled":true,"policy":{"state":"enabled"},"supported_endpoints":["/chat/completions","/v1/messages"],
  "capabilities":{"type":"chat","limits":{"max_context_window_tokens":144000,"max_output_tokens":32000,"max_prompt_tokens":128000,
   "vision":{"max_prompt_image_size":3145728,"max_prompt_images":5}},"supports":{"max_thinking_budget":32000,"min_thinking_budget":1024,"tool_calls":true,"vision":true}}},
 {"id":"claude-opus-5.5","policy":{"state":"disabled"},"supported_endpoints":["/v1/messages","/chat/completions"],
  "capabilities":{"type":"chat","limits":{"max_output_tokens":128000,"max_prompt_tokens":1000000},"supports":{"adaptive_thinking":true,"tool_calls":true}}},
 {"id":"claude-sonnet-5.5","model_picker_enabled":true,"policy":{"state":"enabled"},"supported_endpoints":["/v1/messages","/chat/completions"],
  "capabilities":{"type":"chat","limits":{"max_output_tokens":128000,"max_prompt_tokens":936000},"supports":{"adaptive_thinking":true,"tool_calls":true}}},
 {"id":"gpt-6-luna","policy":{"state":"enabled"},"supported_endpoints":["/responses","ws:/responses"],
  "capabilities":{"type":"chat","limits":{"max_context_window_tokens":1000000,"max_output_tokens":128000,"max_prompt_tokens":872000},
   "supports":{"reasoning_effort":["none","low","medium","high","xhigh","max"],"tool_calls":true,"vision":true}}},
 {"id":"mai-code-1.1-flash","policy":{"state":"enabled"},"supported_endpoints":["/responses"],
  "capabilities":{"type":"chat","limits":{"max_output_tokens":128000,"max_prompt_tokens":128000},"supports":{"reasoning_effort":["low","medium","high"],"tool_calls":true}}},
 {"id":"kimi-k3","policy":{"state":"enabled"},"supported_endpoints":["/chat/completions"],
  "capabilities":{"type":"chat","limits":{"max_output_tokens":131072,"max_prompt_tokens":917504},"supports":{"reasoning_effort":["low","high","max"],"tool_calls":true}}},
 {"id":"gpt-4.1-2025-04-14","policy":{"state":"enabled"},
  "capabilities":{"type":"chat","limits":{"max_output_tokens":16384,"max_prompt_tokens":64000},"supports":{"tool_calls":true,"vision":true}}},
 {"id":"gpt-4.1","policy":{"state":"enabled"},
  "capabilities":{"type":"chat","limits":{"max_output_tokens":16384,"max_prompt_tokens":64000},"supports":{"tool_calls":true,"vision":true}}},
 {"id":"gpt-4-0613","capabilities":{"type":"chat","limits":{"max_output_tokens":4096,"max_prompt_tokens":32768},"supports":{"tool_calls":true}}},
 {"id":"gpt-4","capabilities":{"type":"chat","limits":{"max_output_tokens":4096,"max_prompt_tokens":32768},"supports":{"tool_calls":true}}},
 {"id":"gpt-41-copilot","capabilities":{"type":"completion","limits":{},"supports":{}}},
 {"id":"text-embedding-3-small","capabilities":{"type":"embeddings","limits":{},"supports":{}}},
 {"id":"gpt-6-luna-decisions","supported_endpoints":["/v1/decisions"],"capabilities":{"type":"decisions","limits":{"max_prompt_tokens":872000},"supports":{}}}
]}`

const (
	copilotChatSSE = "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"chat ok\",\"role\":\"assistant\"}}]}\n\n" +
		"data: {\"choices\":[{\"finish_reason\":\"stop\",\"index\":0,\"delta\":{\"content\":null}}],\"usage\":{\"completion_tokens\":2,\"prompt_tokens\":14," +
		"\"prompt_tokens_details\":{\"cached_tokens\":4}},\"copilot_usage\":{\"total_nano_aiu\":0}}\n\n" +
		"data: [DONE]\n\n"
	copilotResponsesSSE = "data: {\"type\":\"response.output_item.added\",\"item\":{\"id\":\"m1\",\"type\":\"message\"}}\n\n" +
		"data: {\"type\":\"response.output_text.delta\",\"item_id\":\"m1\",\"delta\":\"responses ok\"}\n\n" +
		"data: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\",\"usage\":{\"input_tokens\":20,\"output_tokens\":3,\"input_tokens_details\":{\"cached_tokens\":8}}}}\n\n"
	copilotMessagesSSE = "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m\",\"usage\":{\"input_tokens\":9,\"cache_read_input_tokens\":5}}}\n\n" +
		"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n" +
		"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"messages ok\"}}\n\n" +
		"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n" +
		"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":4}}\n\n" +
		"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
)

type copilotHit struct {
	path   string
	header http.Header
	body   map[string]any
	raw    string
}

// fakeCopilot is the Copilot API of one account: it lists models, and
// answers each of the three APIs in that API's stream.
type fakeCopilot struct {
	*httptest.Server
	mu      sync.Mutex
	hits    []copilotHit
	lists   int
	refuses map[string]bool // models it answers model_not_supported for
}

func newFakeCopilot(t *testing.T) *fakeCopilot {
	t.Helper()
	f := &fakeCopilot{refuses: map[string]bool{}}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer gho_tok" {
			http.Error(w, `{"error":{"message":"bad token"}}`, http.StatusUnauthorized)
			return
		}
		if r.URL.Path == "/models" {
			f.mu.Lock()
			f.lists++
			f.mu.Unlock()
			if r.Header.Get("X-GitHub-Api-Version") != copilotAPIVersion {
				http.Error(w, "no version", http.StatusBadRequest)
				return
			}
			io.WriteString(w, copilotModelsJSON)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		hit := copilotHit{path: r.URL.Path, header: r.Header.Clone(), raw: string(raw)}
		_ = json.Unmarshal(raw, &hit.body)
		f.mu.Lock()
		f.hits = append(f.hits, hit)
		refused := f.refuses[hit.body["model"].(string)]
		f.mu.Unlock()
		if refused {
			w.WriteHeader(http.StatusBadRequest)
			io.WriteString(w, `{"error":{"message":"The requested model is not supported.","code":"model_not_supported","param":"model","type":"invalid_request_error"}}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		switch r.URL.Path {
		case "/chat/completions":
			io.WriteString(w, copilotChatSSE)
		case "/responses":
			io.WriteString(w, copilotResponsesSSE)
		case "/v1/messages":
			io.WriteString(w, copilotMessagesSSE)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(f.Close)
	return f
}

func (f *fakeCopilot) last(t *testing.T) copilotHit {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.hits) == 0 {
		t.Fatal("no request reached the API")
	}
	return f.hits[len(f.hits)-1]
}

func (f *fakeCopilot) provider(t *testing.T) *copilotProvider {
	t.Helper()
	p, err := New(ProviderConfig{Kind: CopilotKind, BaseURL: f.URL, OAuth: staticToken("gho_tok")})
	if err != nil {
		t.Fatal(err)
	}
	return p.(*copilotProvider)
}

func textOf(m *Message) string {
	var s strings.Builder
	for _, b := range m.Blocks {
		if b.Type == BlockText {
			s.WriteString(b.Text)
		}
	}
	return s.String()
}

// The list offers the chat models the account may use, once each: no
// embedding or completion models, none turned off, no dated snapshot of a
// model that is listed. What Copilot's picker offers comes first.
func TestCopilotListsModels(t *testing.T) {
	f := newFakeCopilot(t)
	p := f.provider(t)
	ids, err := p.ListModels(context.Background())
	want := []string{"claude-haiku-4.5", "claude-sonnet-5.5", "gpt-6-luna", "mai-code-1.1-flash", "kimi-k3", "gpt-4.1", "gpt-4"}
	if err != nil || !reflect.DeepEqual(ids, want) {
		t.Fatalf("models %q, %v\nwant   %q", ids, err, want)
	}
	// A prompt may be as long as the account's entry says, not as the
	// model's name suggests; a snapshot left out of the list still has one.
	for model, window := range map[string]int{"claude-haiku-4.5": 128000, "gpt-6-luna": 872000, "gpt-4.1": 64000, "gpt-4.1-2025-04-14": 64000, "claude-opus-5.5": 0, "nope": 0} {
		if got := ContextWindow(context.Background(), p, model); got != window {
			t.Errorf("window of %s = %d, want %d", model, got, window)
		}
	}
	if n, b := MaxMedia(p, "claude-haiku-4.5"); n != 5 || b != 5*3145728/3*4 {
		t.Errorf("media of claude-haiku-4.5: %d images, %d bytes", n, b)
	}
	if !KnownCacheTTL(p, "claude-haiku-4.5") || HasImplicitCache(p, "claude-haiku-4.5") || KnownCacheTTL(p, "gpt-6-luna") || !HasImplicitCache(p, "gpt-6-luna") {
		t.Error("the cache of a Messages model has its lifetime written; the others cache on their own")
	}
	if ClearsToolResults(p, "claude-sonnet-5.5") || DefersTools(p, "claude-sonnet-5.5") || CanPrewarm(p, "claude-sonnet-5.5") {
		t.Error("claims a feature only Anthropic's own API is known to have")
	}
	// The levels /model shows as in effect are the model's own.
	for _, c := range []struct{ model, level, want string }{
		{"kimi-k3", ThinkingXHigh, ThinkingHigh}, {"kimi-k3", ThinkingMax, ThinkingMax}, {"mai-code-1.1-flash", ThinkingMax, ThinkingHigh}, {"gpt-6-luna", ThinkingXHigh, ThinkingXHigh},
	} {
		if got := EffectiveThinking(p, c.model, c.level); got != c.want {
			t.Errorf("%s at %s runs at %q, want %q", c.model, c.level, got, c.want)
		}
	}
	// One read serves them all (ListModels reads again: /model's refresh).
	if f.lists != 1 {
		t.Errorf("the model list was read %d times", f.lists)
	}
}

func TestCopilotRoutes(t *testing.T) {
	eps := func(e ...string) *copilotModel { return &copilotModel{Endpoints: e} }
	for _, c := range []struct {
		model string
		m     *copilotModel
		want  copilotRoute
	}{
		{"claude-haiku-4.5", eps("/chat/completions", "/v1/messages"), copilotMessages},
		{"gpt-6-luna", eps("/responses", "ws:/responses"), copilotResponses},
		{"kimi-k3", eps("/chat/completions"), copilotChat},
		{"gpt-4.1", eps(), copilotChat}, // names no endpoint: by its id
		{"gpt-5.3-codex", nil, copilotResponses},
		{"gpt-6-luna", nil, copilotResponses},
		{"gpt-5-mini", nil, copilotChat},
		{"gpt-4o", nil, copilotChat},
		{"mai-code-2", nil, copilotResponses},
		{"grok-code-fast-1", nil, copilotResponses},
		{"gemini-3.5-pro", nil, copilotChat},
		{"claude-sonnet-5", nil, copilotChat}, // the list not read: every Claude model is on Chat Completions too
	} {
		if got := copilotRouteFor(c.model, c.m); got != c.want {
			t.Errorf("%s: route %q, want %q", c.model, got.path(), c.want.path())
		}
	}
}

// Each API gets the request in its own shape, as tego, with who started
// it: the user's prompt is theirs, what the agent sends after is not.
func TestCopilotStreamsOnThreeAPIs(t *testing.T) {
	f := newFakeCopilot(t)
	p := f.provider(t)
	ClientVersion = "9.9.9"
	t.Cleanup(func() { ClientVersion = "dev" })
	send := func(req *Request) (*Message, copilotHit) {
		t.Helper()
		msg, err := p.Stream(context.Background(), req, nil)
		if err != nil {
			t.Fatalf("%s: %v", req.Model, err)
		}
		return msg, f.last(t)
	}

	// Chat Completions, a new prompt with an image.
	req := prompt("sess-1")
	req.Model, req.Thinking, req.System = "kimi-k3", ThinkingMedium, "be brief"
	req.Messages[0].Blocks = append(req.Messages[0].Blocks, Block{Type: BlockImage, MediaType: "image/png", Data: "aGk="})
	msg, hit := send(req)
	if textOf(msg) != "chat ok" || msg.Usage.Input != 10 || msg.Usage.CacheRead != 4 || msg.Usage.Output != 2 || msg.Provider != CopilotKind {
		t.Errorf("chat answer %q, usage %+v, provider %q", textOf(msg), msg.Usage, msg.Provider)
	}
	h := hit.header
	if hit.path != "/chat/completions" || h.Get("Authorization") != "Bearer gho_tok" || h.Get("User-Agent") != "tego/9.9.9" ||
		h.Get("X-GitHub-Api-Version") != copilotAPIVersion || h.Get("Openai-Intent") != "conversation-edits" ||
		h.Get("X-Initiator") != "user" || h.Get("X-Interaction-Type") != "conversation-agent" || h.Get("X-Interaction-Id") != "sess-1" ||
		h.Get("Copilot-Vision-Request") != "true" || h.Get("anthropic-version") != "" || h.Get("Copilot-Integration-Id") != "" {
		t.Errorf("chat request to %s with %v", hit.path, h)
	}
	// medium is not one of kimi-k3's efforts (low, high, max): low.
	if hit.body["model"] != "kimi-k3" || hit.body["reasoning_effort"] != "low" || hit.body["stream"] != true {
		t.Errorf("chat body %s", hit.raw)
	}

	// Responses, after a tool result: the agent's own request. Reasoning
	// another backend encrypted stays behind; Copilot's own goes back.
	req = toolRound("sess-1")
	req.Model, req.Thinking = "gpt-6-luna", ThinkingXHigh
	req.Messages[1].Provider = "openai-codex"
	req.Messages[1].Blocks = append([]Block{{Type: BlockThinking, Text: "theirs", Encrypted: "enc-codex"}}, req.Messages[1].Blocks...)
	req.Messages = append(req.Messages,
		Message{Role: RoleAssistant, Provider: CopilotKind, Blocks: []Block{{Type: BlockThinking, Text: "ours", Encrypted: "enc-copilot"}, {Type: BlockToolUse, ID: "t2", Name: "bash"}}},
		Message{Role: RoleUser, Blocks: []Block{{Type: BlockToolResult, ToolUseID: "t2", Text: "ok"}}})
	msg, hit = send(req)
	if textOf(msg) != "responses ok" || msg.Usage.Input != 12 || msg.Usage.CacheRead != 8 {
		t.Errorf("responses answer %q, usage %+v", textOf(msg), msg.Usage)
	}
	if hit.path != "/responses" || hit.header.Get("X-Initiator") != "agent" || hit.header.Get("X-Interaction-Type") != "conversation-agent" || hit.header.Get("Copilot-Vision-Request") != "" {
		t.Errorf("responses request to %s with %v", hit.path, hit.header)
	}
	if r, _ := hit.body["reasoning"].(map[string]any); r["effort"] != "xhigh" || hit.body["store"] != false ||
		strings.Contains(hit.raw, "enc-codex") || !strings.Contains(hit.raw, "enc-copilot") || hit.body["prompt_cache_key"] != "sess-1" {
		t.Errorf("responses body %s", hit.raw)
	}

	// Messages: Copilot's id on the wire, the abilities of the model it
	// names. Haiku 4.5 thinks on a budget, which fits under its 32k of
	// output here; none of what only Anthropic's API takes.
	req = prompt("sess-1")
	req.Class, req.Model, req.Thinking, req.System, req.LongCache = ClassSubagent, "claude-haiku-4.5", ThinkingMax, "be brief", true
	req.ClearToolResults = &ClearPolicy{TriggerToolUses: 10, Keep: 3}
	req.Tools = []Tool{{Name: "write", Description: "writes"}}
	req.Messages = append([]Message{
		{Role: RoleUser, Blocks: []Block{{Type: BlockText, Text: "earlier"}}},
		{Role: RoleAssistant, Provider: "anthropic", Blocks: []Block{{Type: BlockThinking, Text: "theirs", Signature: "sig-anthropic"}, {Type: BlockText, Text: "done"}}},
	}, req.Messages...)
	msg, hit = send(req)
	if textOf(msg) != "messages ok" || msg.Usage.Input != 9 || msg.Usage.CacheRead != 5 || msg.Usage.Output != 4 || msg.StopReason != "end_turn" {
		t.Errorf("messages answer %q, usage %+v, stop %q", textOf(msg), msg.Usage, msg.StopReason)
	}
	h = hit.header
	if hit.path != "/v1/messages" || h.Get("Authorization") != "Bearer gho_tok" || h.Get("X-Api-Key") != "" || h.Get("anthropic-version") != anthropicVersion ||
		h.Get("anthropic-beta") != "" || h.Get("X-Initiator") != "agent" || h.Get("X-Interaction-Type") != "conversation-subagent" {
		t.Errorf("messages request to %s with %v", hit.path, h)
	}
	th, _ := hit.body["thinking"].(map[string]any)
	if !strings.HasPrefix(hit.raw, `{"model":"claude-haiku-4.5",`) || th["type"] != "enabled" || th["budget_tokens"] != float64(24000) || hit.body["max_tokens"] != float64(32000) {
		t.Errorf("messages body starts %s; thinking %v, max_tokens %v", hit.raw[:60], th, hit.body["max_tokens"])
	}
	for _, not := range []string{"eager_input_streaming", "block_binding", "context_management", `"ttl"`, "sig-anthropic", "defer_loading", "diagnostics"} {
		if strings.Contains(hit.raw, not) {
			t.Errorf("messages body has %s: %s", not, hit.raw)
		}
	}
	if !strings.Contains(hit.raw, `"cache_control":{"type":"ephemeral"}`) {
		t.Errorf("messages body marks nothing for the cache: %s", hit.raw)
	}

	// A model that thinks adaptively takes its effort as Anthropic's does.
	req = prompt("s")
	req.Model, req.Thinking = "claude-sonnet-5.5", ThinkingHigh
	_, hit = send(req)
	th, _ = hit.body["thinking"].(map[string]any)
	oc, _ := hit.body["output_config"].(map[string]any)
	if th["type"] != "adaptive" || oc["effort"] != "high" || hit.body["model"] != "claude-sonnet-5.5" {
		t.Errorf("adaptive body %s", hit.raw)
	}

	// Titles and compactions are the agent's too.
	for class, want := range map[string]string{ClassAuxiliary: "conversation-background", ClassCompaction: "conversation-compaction"} {
		req = prompt("s")
		req.Model, req.Class = "gpt-4.1", class
		_, hit = send(req)
		if hit.path != "/chat/completions" || hit.header.Get("X-Initiator") != "agent" || hit.header.Get("X-Interaction-Type") != want {
			t.Errorf("%s request to %s with %v", class, hit.path, hit.header)
		}
	}

	// The config's headers win: an organisation's own integration id.
	p.headers = map[string]string{"Copilot-Integration-Id": "vscode-chat"}
	req = prompt("s")
	req.Model = "gpt-4.1"
	if _, hit = send(req); hit.header.Get("Copilot-Integration-Id") != "vscode-chat" {
		t.Errorf("headers %v", hit.header)
	}
}

// "model_not_supported" is a model this login lacks: told as that, and in
// a pool the request goes on to an account that has it.
func TestCopilotModelNotSupported(t *testing.T) {
	noRetryWait(t)
	a, b := newFakeCopilot(t), newFakeCopilot(t)
	a.refuses["gpt-6-luna"] = true
	req := prompt("s")
	req.Model = "gpt-6-luna"
	_, err := a.provider(t).Stream(context.Background(), req, nil)
	var ae *APIError
	if !errors.As(err, &ae) || ae.Status != http.StatusNotFound || IsAccountLimit(err) ||
		!strings.Contains(err.Error(), "gpt-6-luna is not available to this login (model_not_supported)") {
		t.Fatalf("err = %v", err)
	}
	if len(a.hits) != 1 {
		t.Fatalf("%d requests: a model the login lacks is not asked for again", len(a.hits))
	}

	pool := NewPool(CopilotKind, StrategyFallback, []PoolMember{{Label: "free", Provider: a.provider(t)}, {Label: "pro", Provider: b.provider(t)}})
	var notes []string
	pool.OnSwitch = func(s string) { notes = append(notes, s) }
	msg, err := pool.Stream(context.Background(), req, nil)
	if err != nil || textOf(msg) != "responses ok" {
		t.Fatalf("msg %+v, err %v", msg, err)
	}
	if len(notes) != 1 || notes[0] != "github-copilot: gpt-6-luna isn't offered on free; using pro" {
		t.Fatalf("notes %q", notes)
	}
	// Each account's list is its own, and the pool reads both.
	if ids, err := pool.ListModels(context.Background()); err != nil || len(ids) != 7 {
		t.Fatalf("models %q, %v", ids, err)
	}
	if got := ContextWindow(context.Background(), pool, "gpt-6-luna"); got != 872000 {
		t.Fatalf("the pool's window: %d", got)
	}
}

// A GitHub token given as a key has no API host stored with it: GitHub is
// asked for the account's, once. The same answer is the account's usage.
func TestCopilotKeyFindsItsHost(t *testing.T) {
	f := newFakeCopilot(t)
	asked := 0
	github := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked++
		if r.URL.Path != "/copilot_internal/user" || r.Header.Get("Authorization") != "Bearer gho_tok" || r.Header.Get("X-GitHub-Api-Version") != copilotUserVersion {
			http.Error(w, `{"message":"Bad credentials"}`, http.StatusUnauthorized)
			return
		}
		io.WriteString(w, `{"login":"octo","copilot_plan":"individual","chat_enabled":true,"endpoints":{"api":"`+strings.Replace(f.URL, "http://", "https://", 1)+`/"},
			"quota_reset_date_utc":"2027-01-01T00:00:00.000Z","token_based_billing":true,"quota_snapshots":{
			"chat":{"percent_remaining":100.0,"unlimited":true,"entitlement":0},
			"premium_interactions":{"percent_remaining":62.5,"unlimited":false,"entitlement":200,"remaining":125,"token_based_billing":true}}}`)
	}))
	defer github.Close()
	old := copilotGitHubAPI
	copilotGitHubAPI = github.URL
	t.Cleanup(func() { copilotGitHubAPI = old })

	a, err := FetchCopilotAccount(context.Background(), "", "gho_tok")
	if err != nil || a.Login != "octo" || a.Plan != "individual" || a.ChatEnabled == nil || !*a.ChatEnabled || !strings.HasPrefix(a.Endpoint, "https://127.0.0.1:") || strings.HasSuffix(a.Endpoint, "/") {
		t.Fatalf("account %+v, %v", a, err)
	}
	r, err := FetchUsage(context.Background(), CopilotKind, "gho_tok", "")
	if err != nil || r.Email != "octo" || len(r.Limits) != 1 {
		t.Fatalf("usage %+v, %v", r, err)
	}
	if l := r.Limits[0]; l.Label != "AI credits (Monthly)" || l.Window != "Monthly" || l.Used != 0.375 || l.Detail != "75 / 200" || l.ResetsAt.Format("2006-01-02") != "2027-01-01" {
		t.Fatalf("limit %+v", l)
	}
	if _, err := FetchCopilotAccount(context.Background(), "", "wrong"); err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("err with a bad token: %v", err)
	}

	// The provider: the host GitHub names (here over plain HTTP for the test).
	p, err := New(ProviderConfig{Kind: CopilotKind, APIKey: "gho_tok"})
	if err != nil {
		t.Fatal(err)
	}
	cp := p.(*copilotProvider)
	asked = 0
	if got := cp.baseURL(context.Background(), "gho_tok"); !strings.HasPrefix(got, "https://127.0.0.1:") {
		t.Fatalf("host %q", got)
	}
	cp.baseURL(context.Background(), "gho_tok")
	if asked != 1 {
		t.Fatalf("GitHub asked %d times for the host", asked)
	}
	// Without an answer, the common host; with one from the login, that.
	copilotGitHubAPI = "http://127.0.0.1:1"
	p2, _ := New(ProviderConfig{Kind: CopilotKind, APIKey: "gho_tok"})
	if got := p2.(*copilotProvider).baseURL(context.Background(), "gho_tok"); got != copilotDefaultBase {
		t.Fatalf("host without an answer %q", got)
	}
	p3, _ := New(ProviderConfig{Kind: CopilotKind, BaseURL: "https://api.business.githubcopilot.com/", OAuth: staticToken("gho_tok")})
	if got := p3.(*copilotProvider).baseURL(context.Background(), "gho_tok"); got != "https://api.business.githubcopilot.com" {
		t.Fatalf("host from the login %q", got)
	}
	if _, err := New(ProviderConfig{Kind: CopilotKind, Name: "github-copilot", KeyEnv: "COPILOT_GITHUB_TOKEN_UNSET_IN_TESTS"}); err == nil || !strings.Contains(err.Error(), "tego login github-copilot") {
		t.Fatalf("err without a login: %v", err)
	}
}
