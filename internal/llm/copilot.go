package llm

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// GitHub Copilot: a GitHub token is the bearer of every request, with no
// exchange for a session token (as OpenCode and omp do it now). The
// account's plan decides the API host and the models; each model names the
// APIs that serve it, and a request goes to the richest of them: Anthropic
// Messages for Claude, OpenAI Responses for GPT-5 and later, Chat
// Completions for the rest.
const (
	CopilotKind        = "github-copilot"
	copilotDefaultBase = "https://api.githubcopilot.com"
	// X-GitHub-Api-Version of the Copilot API. With it /models reports a
	// model's whole window and the endpoints that serve it. Not for
	// api.github.com, which checks the header against its own versions.
	copilotAPIVersion  = "2026-08-01"
	copilotUserVersion = "2025-04-01" // ... and the one for api.github.com/copilot_internal/user

	copilotModelsFresh = time.Hour       // the model list is read again after this
	copilotModelsRetry = time.Minute     // ... and after this when the read failed
	copilotLookup      = 5 * time.Second // the longest a request waits for the account or its models
)

// copilotGitHubAPI is the GitHub REST API (a variable for tests).
var copilotGitHubAPI = "https://api.github.com"

// ClientVersion is tego's version, set by main: the User-Agent of the
// providers tego talks to as itself.
var ClientVersion = "dev"

func userAgent() string { return "tego/" + ClientVersion }

// CopilotAccount is what GitHub reports about the Copilot access of the
// account a token belongs to.
type CopilotAccount struct {
	Login    string
	Plan     string // "individual", "business", ...
	Endpoint string // the plan's API host, "" when not reported
	// ChatEnabled is nil when the answer doesn't say; false means the
	// account cannot use Copilot's models.
	ChatEnabled *bool
	// CanSignUp: an account without Copilot that may take the free plan.
	CanSignUp bool
	Limits    []UsageLimit
}

type copilotQuota struct {
	Entitlement      float64  `json:"entitlement"`
	PercentRemaining *float64 `json:"percent_remaining"`
	Remaining        float64  `json:"remaining"`
	Unlimited        bool     `json:"unlimited"`
	TokenBilling     bool     `json:"token_based_billing"`
}

type copilotUserPayload struct {
	Login       string `json:"login"`
	Plan        string `json:"copilot_plan"`
	ChatEnabled *bool  `json:"chat_enabled"`
	CanSignUp   bool   `json:"can_signup_for_limited"`
	Endpoints   struct {
		API string `json:"api"`
	} `json:"endpoints"`
	ResetDate string                  `json:"quota_reset_date_utc"`
	Quotas    map[string]copilotQuota `json:"quota_snapshots"`
}

// FetchCopilotAccount asks GitHub about the Copilot access of token's
// account: who it is, the API host of its plan, and its monthly quotas.
// api is the GitHub REST API to ask ("": api.github.com).
func FetchCopilotAccount(ctx context.Context, api, token string) (*CopilotAccount, error) {
	if api == "" {
		api = copilotGitHubAPI
	}
	h := http.Header{}
	h.Set("Accept", "application/json")
	h.Set("Authorization", "Bearer "+token)
	h.Set("User-Agent", userAgent())
	h.Set("X-GitHub-Api-Version", copilotUserVersion)
	var p copilotUserPayload
	if err := usageRequest(ctx, http.MethodGet, strings.TrimRight(api, "/")+"/copilot_internal/user", nil, h, &p); err != nil {
		return nil, err
	}
	a := &CopilotAccount{Login: p.Login, Plan: p.Plan, ChatEnabled: p.ChatEnabled, CanSignUp: p.CanSignUp}
	if e := strings.TrimRight(strings.TrimSpace(p.Endpoints.API), "/"); strings.HasPrefix(e, "https://") {
		a.Endpoint = e
	}
	resets := parseTime(p.ResetDate)
	// The quotas an account can run out of, premium requests first.
	for _, q := range []struct{ id, label string }{
		{"premium_interactions", "Premium requests"}, {"chat", "Chat"}, {"completions", "Completions"},
	} {
		s, ok := p.Quotas[q.id]
		if !ok || s.Unlimited || s.PercentRemaining == nil {
			continue
		}
		label := q.label
		if q.id == "premium_interactions" && s.TokenBilling {
			label = "AI credits" // the account pays by tokens, not by request
		}
		l := UsageLimit{Label: label + " (Monthly)", Window: "Monthly", Used: min(max(1-*s.PercentRemaining/100, 0), 1), ResetsAt: resets}
		if s.Entitlement > 0 {
			l.Detail = fmt.Sprintf("%g / %g", s.Entitlement-s.Remaining, s.Entitlement)
		}
		a.Limits = append(a.Limits, l)
	}
	return a, nil
}

func copilotUsage(ctx context.Context, token string) (*UsageReport, error) {
	a, err := FetchCopilotAccount(ctx, "", token)
	if err != nil {
		return nil, err
	}
	return &UsageReport{Email: a.Login, Limits: a.Limits}, nil
}

// copilotModel is one entry of the Copilot API's GET /models.
type copilotModel struct {
	ID        string   `json:"id"`
	Picker    bool     `json:"model_picker_enabled"`
	Endpoints []string `json:"supported_endpoints"`
	Policy    *struct {
		State string `json:"state"`
	} `json:"policy"`
	Capabilities struct {
		Type   string `json:"type"`
		Limits struct {
			Prompt int `json:"max_prompt_tokens"`
			Output int `json:"max_output_tokens"`
			Vision *struct {
				Images int `json:"max_prompt_images"`
				Size   int `json:"max_prompt_image_size"`
			} `json:"vision"`
		} `json:"limits"`
		Supports struct {
			ToolCalls      *bool    `json:"tool_calls"`
			Adaptive       bool     `json:"adaptive_thinking"`
			ThinkingBudget int      `json:"max_thinking_budget"`
			Efforts        []string `json:"reasoning_effort"`
		} `json:"supports"`
	} `json:"capabilities"`
}

// usable: a chat model the account may use that calls tools and says how
// much it reads and writes. Embedding and completion models, and those an
// organisation or the user turned off, are left out.
func (m *copilotModel) usable() bool {
	c := &m.Capabilities
	return (c.Type == "" || c.Type == "chat") && (m.Policy == nil || m.Policy.State != "disabled") &&
		c.Limits.Prompt > 0 && c.Limits.Output > 0 && c.Supports.ToolCalls != nil && *c.Supports.ToolCalls
}

// copilotDatedRe matches a dated snapshot of a model: gpt-4o-2024-11-20,
// gpt-4-0613.
var copilotDatedRe = regexp.MustCompile(`^(.+)-(?:\d{4}-\d{2}-\d{2}|\d{4})$`)

// copilotRoute is the API a model is asked through.
type copilotRoute int

const (
	copilotChat      copilotRoute = iota // POST /chat/completions
	copilotResponses                     // POST /responses
	copilotMessages                      // POST /v1/messages
)

func (r copilotRoute) path() string {
	switch r {
	case copilotMessages:
		return "/v1/messages"
	case copilotResponses:
		return "/responses"
	}
	return "/chat/completions"
}

// copilotRouteFor picks the API for model: Messages where it is served
// (Claude: prompt caching and thinking as Anthropic has them), else
// Responses, else Chat Completions. m is nil when the model list could not
// be read or lacks the model; then, and for the older models that name no
// endpoint, the id decides: Copilot serves GPT-5 and later (but GPT-5
// mini), Grok and MAI Code on Responses only.
func copilotRouteFor(model string, m *copilotModel) copilotRoute {
	if m != nil {
		has := func(e string) bool {
			for _, s := range m.Endpoints {
				if s == e {
					return true
				}
			}
			return false
		}
		switch {
		case has("/v1/messages"):
			return copilotMessages
		case has("/responses"):
			return copilotResponses
		case has("/chat/completions"):
			return copilotChat
		}
	}
	id := strings.ToLower(model)
	if g := gptVersionRe.FindStringSubmatch(id); g != nil && strings.HasPrefix(id, "gpt-") {
		if major, _ := strconv.Atoi(g[1]); major >= 5 && !strings.HasPrefix(id, "gpt-5-mini") {
			return copilotResponses
		}
	}
	if strings.HasPrefix(id, "grok-") || strings.HasPrefix(id, "mai-code-") {
		return copilotResponses
	}
	return copilotChat
}

type copilotProvider struct {
	name    string
	fixed   string // the API host from the login or the config ("": ask GitHub)
	key     string // a GitHub token given as a key (COPILOT_GITHUB_TOKEN, tego login --key)
	oauth   TokenSource
	headers map[string]string
	claude  *anthropicProvider // encodes the Messages requests

	mu      sync.Mutex
	base    string // the host found for a token without one
	models  map[string]*copilotModel
	order   []string
	listed  time.Time
	listErr error
	listing chan struct{} // closed when the read of the model list in flight ends
}

func newCopilotProvider(name, base, key string, headers map[string]string, oauth TokenSource) *copilotProvider {
	return &copilotProvider{name: name, fixed: base, key: key, headers: headers, oauth: oauth,
		claude: &anthropicProvider{name: name, plain: true}}
}

func (p *copilotProvider) Name() string { return p.name }

// ModelsVaryByAccount: a plan brings its own models, so a pool asks each
// account for its list.
func (p *copilotProvider) ModelsVaryByAccount() bool { return true }

func (p *copilotProvider) token(ctx context.Context) (string, error) {
	if p.oauth != nil {
		return p.oauth.Token(ctx)
	}
	if p.key == "" {
		return "", fmt.Errorf("%s: not logged in (run `tego login %s`)", p.name, p.name)
	}
	return p.key, nil
}

// baseURL is the API host of the token's account: the one the login
// stored, else what GitHub reports now (asked once), else the common one.
func (p *copilotProvider) baseURL(ctx context.Context, token string) string {
	if p.fixed != "" {
		return p.fixed
	}
	p.mu.Lock()
	base := p.base
	p.mu.Unlock()
	if base != "" {
		return base
	}
	base = copilotDefaultBase
	lctx, cancel := context.WithTimeout(ctx, copilotLookup)
	a, err := FetchCopilotAccount(lctx, "", token)
	cancel()
	if err != nil && ctx.Err() != nil {
		return base // stopped: ask again next time
	}
	if err == nil && a.Endpoint != "" {
		base = a.Endpoint
	}
	p.mu.Lock()
	p.base = base
	p.mu.Unlock()
	return base
}

// header is the headers of a request to the Copilot API, as tego itself.
// The config's headers come last: an organisation that lets only some
// clients in can be given the Copilot-Integration-Id it expects.
func (p *copilotProvider) header(token string) http.Header {
	h := http.Header{}
	h.Set("Authorization", "Bearer "+token)
	h.Set("User-Agent", userAgent())
	h.Set("X-GitHub-Api-Version", copilotAPIVersion)
	setHeaders(h, p.headers)
	return h
}

// copilotInitiator says who a request is from. Copilot counts a premium
// request for what the user starts, not for what the agent sends on its
// own after it: tool results, subagents, titles, compactions.
func copilotInitiator(req *Request) (initiator, interaction string) {
	switch req.Class {
	case ClassSubagent:
		return "agent", "conversation-subagent"
	case ClassCompaction:
		return "agent", "conversation-compaction"
	case ClassAuxiliary, ClassKeepAlive:
		return "agent", "conversation-background"
	}
	if isNewTurn(req) {
		return "user", "conversation-agent"
	}
	return "agent", "conversation-agent"
}

func hasImages(msgs []Message) bool {
	for i := range msgs {
		for j := range msgs[i].Blocks {
			b := &msgs[i].Blocks[j]
			if b.Type == BlockImage || len(b.Images) > 0 {
				return true
			}
		}
	}
	return false
}

func (p *copilotProvider) requestHeader(token string, req *Request, route copilotRoute) http.Header {
	h := http.Header{}
	h.Set("Content-Type", "application/json")
	h.Set("Accept", "text/event-stream")
	h.Set("Openai-Intent", "conversation-edits")
	initiator, interaction := copilotInitiator(req)
	h.Set("X-Initiator", initiator)
	h.Set("X-Interaction-Type", interaction)
	if req.SessionID != "" {
		h.Set("X-Interaction-Id", req.SessionID)
	}
	if hasImages(req.Messages) {
		h.Set("Copilot-Vision-Request", "true")
	}
	if route == copilotMessages {
		h.Set("anthropic-version", anthropicVersion)
	}
	for k, v := range p.header(token) {
		h[k] = v
	}
	return h
}

// load reads the account's model list when there is none or it is old. One
// read runs at a time; others wait for it.
func (p *copilotProvider) load(ctx context.Context, force bool) error {
	p.mu.Lock()
	if wait := p.listing; wait != nil {
		p.mu.Unlock()
		select {
		case <-wait:
		case <-ctx.Done():
			return ctx.Err()
		}
		p.mu.Lock()
		err := p.listErr
		p.mu.Unlock()
		return err
	}
	fresh := copilotModelsFresh
	if p.listErr != nil {
		fresh = copilotModelsRetry
	}
	if !force && !p.listed.IsZero() && time.Since(p.listed) < fresh {
		err := p.listErr
		p.mu.Unlock()
		return err
	}
	done := make(chan struct{})
	p.listing = done
	p.mu.Unlock()

	var page struct {
		Data []*copilotModel `json:"data"`
	}
	token, err := p.token(ctx)
	if err == nil {
		h := p.header(token)
		h.Set("Accept", "application/json")
		err = getJSON(ctx, p.name, p.baseURL(ctx, token)+"/models", h, &page)
	}
	p.mu.Lock()
	if err == nil {
		p.models, p.order = make(map[string]*copilotModel, len(page.Data)), nil
		var ids []string
		for _, m := range page.Data {
			if m == nil || m.ID == "" || !m.usable() {
				continue
			}
			if _, dup := p.models[m.ID]; !dup {
				ids = append(ids, m.ID)
			}
			p.models[m.ID] = m
		}
		// The list offers a model once: gpt-4o, not its dated snapshots
		// too (those still answer when asked for by name).
		for _, id := range ids {
			if d := copilotDatedRe.FindStringSubmatch(id); d != nil && p.models[d[1]] != nil {
				continue
			}
			p.order = append(p.order, id)
		}
		// What Copilot's own picker offers first; the API's order within.
		sort.SliceStable(p.order, func(a, b int) bool { return p.models[p.order[a]].Picker && !p.models[p.order[b]].Picker })
	}
	if err == nil || ctx.Err() == nil { // a read the caller gave up on is tried again
		p.listed, p.listErr = time.Now(), err
	}
	p.listing = nil
	p.mu.Unlock()
	close(done)
	return err
}

// info is what the account's model list says about model, read first when
// it has not been (at most copilotLookup long); nil when it says nothing.
func (p *copilotProvider) info(ctx context.Context, model string) *copilotModel {
	lctx, cancel := context.WithTimeout(ctx, copilotLookup)
	_ = p.load(lctx, false)
	cancel()
	return p.known(model)
}

// known is info without a read.
func (p *copilotProvider) known(model string) *copilotModel {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.models[model]
}

// ListModels lists the chat models the account may use.
func (p *copilotProvider) ListModels(ctx context.Context) ([]string, error) {
	if err := p.load(ctx, true); err != nil {
		return nil, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.order...), nil
}

// ContextWindow is the most tokens a prompt to model may have on this
// account (Copilot's windows are its own: Claude Haiku 4.5 reads 128k
// here), 0 when the list does not say.
func (p *copilotProvider) ContextWindow(ctx context.Context, model string) int {
	if m := p.info(ctx, model); m != nil {
		return m.Capabilities.Limits.Prompt
	}
	return 0
}

// MaxMedia: what the model's entry says of images, once the list is read.
func (p *copilotProvider) MaxMedia(model string) (images, bytes int) {
	m := p.known(model)
	if m == nil || m.Capabilities.Limits.Vision == nil {
		return 0, 0
	}
	v := m.Capabilities.Limits.Vision
	return v.Images, v.Images * v.Size / 3 * 4 // base64 of that many images of the largest size
}

// KnownCacheTTL: on Messages the cache breakpoints carry their lifetime.
func (p *copilotProvider) KnownCacheTTL(model string) bool {
	return copilotRouteFor(model, p.known(model)) == copilotMessages
}

// ImplicitPrefixCache: the OpenAI APIs cache prompt prefixes on their own.
func (p *copilotProvider) ImplicitPrefixCache(model string) bool {
	return copilotRouteFor(model, p.known(model)) != copilotMessages
}

// effort is the reasoning effort model takes for level: of the efforts its
// entry lists, else what its id says (ok false: leave it to the id).
func (m *copilotModel) effort(level string) (string, bool) {
	if m == nil || len(m.Capabilities.Supports.Efforts) == 0 {
		return "", false
	}
	return clampThinking(level, m.Capabilities.Supports.Efforts...), true
}

func (p *copilotProvider) Stream(ctx context.Context, req *Request, onEvent func(Event)) (*Message, error) {
	m := p.info(ctx, req.Model)
	route := copilotRouteFor(req.Model, m)
	body, err := p.body(req, route, m)
	if err != nil {
		return nil, err
	}
	return streamWithRetry(ctx, p.name, req, onEvent, func(ctx context.Context, emit func(Event)) (*Message, error) {
		token, err := p.token(ctx)
		if err != nil {
			return nil, err
		}
		resp, err := postJSON(ctx, p.name, p.baseURL(ctx, token)+route.path(), body, p.requestHeader(token, req, route))
		if err != nil {
			return nil, copilotError(err, req.Model)
		}
		defer resp.Body.Close()
		switch route {
		case copilotMessages:
			var id string
			return parseAnthropicStream(ctx, resp.Body, false, emit, &id)
		case copilotResponses:
			return parseCodexStream(ctx, p.name, resp.Body, emit)
		}
		return parseOpenAIStream(ctx, p.name, resp.Body, emit)
	})
}

// copilotError turns "model_not_supported" into a model the account lacks
// (a 404, which a pool answers by trying another account): Copilot says it
// for a model outside the account's plan, and for one the app the token is
// from may not use.
func copilotError(err error, model string) error {
	var ae *APIError
	if !errors.As(err, &ae) || ae.Status != http.StatusBadRequest || !strings.Contains(ae.Body, "model_not_supported") {
		return err
	}
	return &APIError{Provider: ae.Provider, Status: http.StatusNotFound, Header: ae.Header,
		Body: model + " is not available to this login (model_not_supported): the account's plan, or the app its token is from, does not include it"}
}

func (p *copilotProvider) body(req *Request, route copilotRoute, m *copilotModel) ([]byte, error) {
	r := *req
	if m != nil && r.MaxTokens > m.Capabilities.Limits.Output {
		r.MaxTokens = m.Capabilities.Limits.Output
	}
	switch route {
	case copilotMessages:
		return p.messagesBody(&r, m)
	case copilotResponses:
		effort, ok := m.effort(r.Thinking)
		if !ok {
			effort = openaiEffort(r.Model, r.Thinking)
		}
		return responsesBody(&r, effort, p.name, false)
	}
	if effort, ok := m.effort(r.Thinking); ok {
		return openaiBodyEffort(&r, false, effort)
	}
	return openaiBody(&r, false)
}

// ownThinking is msgs without the thinking of other providers' answers:
// its signature is good only where it was made.
func ownThinking(msgs []Message, provider string) []Message {
	var out []Message
	for i := range msgs {
		m := &msgs[i]
		if m.Role != RoleAssistant || m.Provider == "" || m.Provider == provider {
			continue
		}
		for j := range m.Blocks {
			if m.Blocks[j].Type != BlockThinking {
				continue
			}
			if out == nil {
				out = append([]Message(nil), msgs...)
			}
			kept := make([]Block, 0, len(m.Blocks))
			for _, b := range m.Blocks {
				if b.Type != BlockThinking {
					kept = append(kept, b)
				}
			}
			out[i].Blocks = kept
			break
		}
	}
	if out == nil {
		return msgs
	}
	return out
}

// messagesBody encodes req for Copilot's Messages API with the encoder of
// Anthropic's own, less what only Anthropic's API is known to take: no
// one-hour cache, no context editing, no tool streaming options.
//
// The encoder reads a model's abilities from an id spelled Anthropic's
// way, so it gets claude-haiku-4-5 for Copilot's claude-haiku-4.5, and the
// body goes out with Copilot's id.
func (p *copilotProvider) messagesBody(req *Request, m *copilotModel) ([]byte, error) {
	r := *req
	r.Model = strings.ReplaceAll(req.Model, ".", "-")
	r.LongCache, r.ClearToolResults = false, nil
	r.Messages = ownThinking(req.Messages, p.name)
	if m != nil {
		// A thinking budget the model takes, with room left to answer in.
		limit := m.Capabilities.Limits.Output
		if b := m.Capabilities.Supports.ThinkingBudget; b > 0 && anthropicLegacyThinking(r.Model) {
			for ThinkingRank(r.Thinking) > ThinkingRank(ThinkingLow) && (thinkingBudgets[r.Thinking] > b || thinkingBudgets[r.Thinking]+4096 > limit) {
				r.Thinking = ThinkingLevels[ThinkingRank(r.Thinking)-1]
			}
		}
		thinking, _ := anthropicThinking(r.Model, r.Thinking)
		if anthropicMaxTokens(r.Model, r.MaxTokens, r.Thinking, thinking) > limit {
			r.MaxTokens = limit
		}
	}
	body, err := p.claude.buildBodySpeed(&r, "", nil, false)
	if err != nil || r.Model == req.Model {
		return body, err
	}
	head, wire := []byte(`{"model":"`+r.Model+`"`), []byte(`{"model":"`+req.Model+`"`)
	if !bytes.HasPrefix(body, head) {
		return nil, fmt.Errorf("%s: the request for %s does not start with its model", p.name, req.Model)
	}
	return append(wire, body[len(head):]...), nil
}
