// Package config loads ~/.tego/config.json and resolves model specs to providers.
package config

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/akbxr/tego/internal/auth"
	"github.com/akbxr/tego/internal/llm"
	"github.com/akbxr/tego/internal/stats"
)

type Config struct {
	Model           string                         `json:"model,omitempty"`                // provider/model-id
	Thinking        string                         `json:"thinking,omitempty"`             // off|low|medium|high|xhigh|max
	Fast            bool                           `json:"fast,omitempty"`                 // fast mode on models that have it (/fast)
	Permissions     string                         `json:"permissions,omitempty"`          // yolo (default) | edits | ask: which tool calls wait for approval
	Agent           string                         `json:"agent,omitempty"`                // the agent new sessions run as (agents/<name>.md): its instructions, tools, model and effort ("": none; tego --agent)
	WebModel        string                         `json:"web_model,omitempty"`            // model for native web_search (default: provider-specific)
	SmallModel      string                         `json:"small_model,omitempty"`          // cheaper model for side work: titles, web search, subagents given "small" (provider/model, a model of the session's provider, or "off"; default per provider)
	Subagents       int                            `json:"subagents,omitempty"`            // subagents running at once (default 8); more tasks queue
	SubagentTurns   *int                           `json:"subagent_max_turns,omitempty"`   // requests a subagent may make (default 150; 0: no limit); on the last it writes its report
	SubagentCheck   *int                           `json:"subagent_watchdog,omitempty"`    // requests between checks that a subagent is getting somewhere (default 40; 0: none)
	SubagentMinutes float64                        `json:"subagent_max_minutes,omitempty"` // how long a subagent may take when its task and its agent set no limit (default 0: no limit); at it, it writes its report
	SubagentDepth   int                            `json:"subagent_depth,omitempty"`       // layers of subagents below the session (default 2: a subagent whose agent's tools name Agent leads its own; 1: none does)
	SubagentMerge   bool                           `json:"subagent_merge,omitempty"`       // merge the commits of a worktree subagent that succeeded into the session's branch
	SubagentModel   string                         `json:"subagent_model,omitempty"`       // the model of a task that names none: an alias (opus), provider/model or a subagent_models name ("": the session's)
	SessionMessages bool                           `json:"session_messages,omitempty"`     // open sessions take messages from other sessions (session_send), and an idle terminal session starts a turn to answer
	MCPTools        string                         `json:"mcp_tools,omitempty"`            // "auto" (default: deferred behind tool_search on Claude, elsewhere above ~2k tokens), "lazy", "eager"
	MCPIdle         string                         `json:"mcp_idle,omitempty"`             // local MCP servers stop after this long unused and start at their next call (default "10m"; "off": run all session)
	StreamIdle      string                         `json:"stream_idle_timeout,omitempty"`  // a response silent this long is given up and asked again (default "5m"; "off": wait for it however long)
	Accounts        string                         `json:"accounts,omitempty"`             // with several logins per provider: "fallback" (default: switch on limits), "round-robin" or "expiring" (the account whose weekly quota runs out unused soonest)
	View            string                         `json:"view,omitempty"`                 // "chat": the terminal shows prompts and answers only, a run of tool calls as one line (/view, Ctrl+O); default "full"
	Icons           string                         `json:"icons,omitempty"`                // status-line icons: "nerd" (Nerd Font glyphs) or "unicode" (default)
	Notify          string                         `json:"notify,omitempty"`               // "off" disables the notification (sound) when a turn finishes
	UpdateCheck     string                         `json:"update_check,omitempty"`         // "off" stops the daily check for a newer release
	Gzip            *bool                          `json:"gzip_requests,omitempty"`        // compress large request bodies to the hosts known to take that (default on)
	LSP             *bool                          `json:"lsp,omitempty"`                  // check edits with the installed language servers (default on)
	Slim            *bool                          `json:"slim_sessions,omitempty"`        // write a session file again without its dead weight when it is opened (default on)
	Transcribe      bool                           `json:"transcribe,omitempty"`           // transcribe audio with a local whisper for models that can't hear (default off: a whisper loads a model of a GB or more)
	LSPServers      map[string]json.RawMessage     `json:"lsp_servers,omitempty"`          // add or change servers by name; false turns a built-in one off (lsp.Specs)
	ContextWindow   int                            `json:"context_window,omitempty"`
	MaxOutput       int                            `json:"max_output_tokens,omitempty"` // a response's limit, thinking included (default by model; at most the model's)
	AutoCompact     *bool                          `json:"auto_compact,omitempty"`
	CompactAt       int                            `json:"compact_at_percent,omitempty"`  // auto-compact above this % of the window (default: window - max(15%, 16k))
	KeepRecent      int                            `json:"compact_keep_tokens,omitempty"` // recent tokens kept verbatim when compacting (default 20000)
	BgCompact       *bool                          `json:"background_compact,omitempty"`  // near the threshold, ask for the summary while the turn goes on, so the compaction has no wait (default on)
	IdleCompact     *bool                          `json:"idle_compact,omitempty"`        // after a break the prompt cache did not survive, compact a long context rather than cache it all again (default on)
	IdleTokens      int                            `json:"idle_compact_tokens,omitempty"` // how long: above this many tokens (default 200000)
	KeepAlive       string                         `json:"cache_keepalive,omitempty"`     // keep the prompt cache warm while idle: "auto" (default), a duration such as "8h", or "off"
	SubModels       map[string]SubagentModel       `json:"subagent_models,omitempty"`
	Providers       map[string]*llm.ProviderConfig `json:"providers,omitempty"`
	// Prices override or add API prices ($ per million tokens) for tego
	// stats, keyed by model id or "provider/model".
	Prices map[string]stats.Price `json:"prices,omitempty"`

	Dir string `json:"-"` // ~/.tego

	saved map[string]json.RawMessage // the keys as loaded or last saved (Save)
}

// Presets are the built-in providers. User config entries with the same
// name override individual fields.
var Presets = map[string]llm.ProviderConfig{
	"anthropic":          {Kind: "anthropic", KeyEnv: "ANTHROPIC_API_KEY"},
	"openai":             {Kind: "openai", KeyEnv: "OPENAI_API_KEY"},
	"openai-codex":       {Kind: "openai-codex"},
	"google-antigravity": {Kind: "google-antigravity"},
	"github-copilot":     {Kind: "github-copilot", KeyEnv: "COPILOT_GITHUB_TOKEN"},
	"openrouter":         {Kind: "openai", BaseURL: "https://openrouter.ai/api/v1", KeyEnv: "OPENROUTER_API_KEY"},
	"groq":               {Kind: "openai", BaseURL: "https://api.groq.com/openai/v1", KeyEnv: "GROQ_API_KEY"},
	"deepseek":           {Kind: "openai", BaseURL: "https://api.deepseek.com/v1", KeyEnv: "DEEPSEEK_API_KEY"},
	"gemini":             {Kind: "openai", BaseURL: "https://generativelanguage.googleapis.com/v1beta/openai", KeyEnv: "GEMINI_API_KEY"},
	"xai":                {Kind: "openai", BaseURL: "https://api.x.ai/v1", KeyEnv: "XAI_API_KEY"},
	"mistral":            {Kind: "openai", BaseURL: "https://api.mistral.ai/v1", KeyEnv: "MISTRAL_API_KEY"},
	"zai":                {Kind: "openai", BaseURL: "https://api.z.ai/api/coding/paas/v4", KeyEnv: "ZAI_API_KEY"},
	"opencode":           {Kind: "openai", BaseURL: "https://opencode.ai/zen/v1", KeyEnv: "OPENCODE_API_KEY"},
	"ollama":             {Kind: "openai", BaseURL: "http://localhost:11434/v1"},
}

// OAuthProviders support `tego login <name>` with a subscription.
var OAuthProviders = []string{"anthropic", "openai-codex", "google-antigravity", "github-copilot"}

// Default model per provider when only the provider is known.
var defaultModels = map[string]string{
	"anthropic":          "claude-sonnet-5-5",
	"openai":             "gpt-5",
	"openai-codex":       "gpt-6-luna", // the one every ChatGPT plan has, the free one too; the backend refuses gpt-5.6 now
	"google-antigravity": "gemini-3.8-flash",
	"github-copilot":     "gpt-4.1", // the model every plan includes; /model lists the plan's others
	"openrouter":         "anthropic/claude-sonnet-4.5",
	"deepseek":           "deepseek-chat",
	"gemini":             "gemini-2.5-pro",
}

// DefaultModelFor is the fallback model id for a provider ("" if none).
func DefaultModelFor(provider string) string { return defaultModels[provider] }

// defaultSmallModels are the cheaper models for side work of the providers
// that have one (on the same account, so a subscription covers them).
var defaultSmallModels = map[string]string{
	"anthropic":          "claude-haiku-5-5",
	"google-antigravity": "gemini-3.5-flash-lite",
}

// DefaultSmallModelFor is a provider's default small model ("" if none).
func DefaultSmallModelFor(provider string) string { return defaultSmallModels[provider] }

// DefaultSubagentTurns is the requests a subagent may make unless
// subagent_max_turns says otherwise.
const DefaultSubagentTurns = 150

// SubagentMaxTurns is the requests a subagent may make; 0: no limit.
func (c *Config) SubagentMaxTurns() int {
	if c.SubagentTurns == nil || *c.SubagentTurns < 0 {
		return DefaultSubagentTurns
	}
	return *c.SubagentTurns
}

// SubagentMaxTime is how long a subagent may take by default; 0: no limit.
func (c *Config) SubagentMaxTime() time.Duration {
	if c.SubagentMinutes <= 0 {
		return 0
	}
	return time.Duration(c.SubagentMinutes * float64(time.Minute))
}

// DefaultSubagentWatchdog is the requests between a subagent's progress
// checks unless subagent_watchdog says otherwise.
const DefaultSubagentWatchdog = 40

// SubagentWatchdog is the requests between a subagent's progress checks;
// 0: none.
func (c *Config) SubagentWatchdog() int {
	if c.SubagentCheck == nil || *c.SubagentCheck < 0 {
		return DefaultSubagentWatchdog
	}
	return *c.SubagentCheck
}

// SmallModelSpec is the provider/model spec of the cheaper model for side
// work in a session on provider, "" for none (the session's model does it).
func (c *Config) SmallModelSpec(provider string) string {
	switch m := c.SmallModel; {
	case m == "off":
		return ""
	case m == "":
		if d := defaultSmallModels[provider]; d != "" {
			return provider + "/" + d
		}
		if c.Kind(provider) == "anthropic" { // a proxy or gateway for Anthropic's API
			return provider + "/" + defaultSmallModels["anthropic"]
		}
		return ""
	case strings.Contains(m, "/"):
		return m
	default:
		return provider + "/" + m // a model of the session's provider
	}
}

func Dir() string {
	if d := os.Getenv("TEGO_HOME"); d != "" {
		return d
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".tego")
}

func Load() (*Config, error) {
	dir := Dir()
	c := &Config{Dir: dir}
	data, err := os.ReadFile(filepath.Join(dir, "config.json"))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			_, c.saved, _ = c.keys()
			return c, nil
		}
		return nil, err
	}
	if err := json.Unmarshal(data, c); err != nil {
		return nil, fmt.Errorf("config.json: %w", err)
	}
	if err := c.validateSubagentModels(); err != nil {
		return nil, fmt.Errorf("config.json: %w", err)
	}
	_, c.saved, _ = c.keys()
	return c, nil
}

// Save writes the keys this process changed since it loaded or last saved
// the file, and leaves the rest of the file as it is: what another session
// or the user wrote since, and keys of a newer tego this one doesn't know.
// (A session open for days once put back the whole config it had started
// with when its model was changed.)
func (c *Config) Save() error {
	if err := os.MkdirAll(c.Dir, 0o700); err != nil {
		return err
	}
	order, now, err := c.keys()
	if err != nil {
		return err
	}
	path := filepath.Join(c.Dir, "config.json")
	data, _ := os.ReadFile(path)
	fileOrder, file, err := objectKeys(data)
	if err != nil { // no file, or not one to keep
		fileOrder, file = nil, map[string]json.RawMessage{}
	}
	for _, k := range order {
		if _, had := file[k]; !had && !bytes.Equal(now[k], c.saved[k]) {
			fileOrder = append(fileOrder, k)
		}
		if !bytes.Equal(now[k], c.saved[k]) {
			file[k] = now[k]
		}
	}
	for k := range c.saved {
		if _, still := now[k]; !still {
			delete(file, k) // set back to its default
		}
	}
	var out bytes.Buffer
	out.WriteString("{")
	n := 0
	for _, k := range fileOrder {
		v, ok := file[k]
		if !ok {
			continue
		}
		if n++; n > 1 {
			out.WriteString(",")
		}
		name, _ := json.Marshal(k)
		out.WriteString("\n  " + string(name) + ": ")
		if json.Indent(&out, v, "  ", "  ") != nil {
			out.Write(v)
		}
	}
	if n > 0 {
		out.WriteString("\n")
	}
	out.WriteString("}\n")
	if err := os.WriteFile(path, out.Bytes(), 0o600); err != nil {
		return err
	}
	c.saved = now
	return nil
}

// Changed lists, sorted, the keys whose value in config.json is not what
// this process loaded or last saved: changed by hand or by another
// session since. Nil when the file can't be read.
func (c *Config) Changed() []string {
	data, err := os.ReadFile(filepath.Join(c.Dir, "config.json"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil
	}
	var now Config
	if len(data) > 0 && json.Unmarshal(data, &now) != nil {
		return nil // being written, or broken: Load says so
	}
	_, vals, err := now.keys()
	if err != nil {
		return nil
	}
	var out []string
	for k, v := range vals {
		if !bytes.Equal(v, c.saved[k]) {
			out = append(out, k)
		}
	}
	for k := range c.saved {
		if _, ok := vals[k]; !ok {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

// keys is the config as the keys of its file, in the file's order.
func (c *Config) keys() ([]string, map[string]json.RawMessage, error) {
	data, err := json.Marshal(c)
	if err != nil {
		return nil, nil, err
	}
	return objectKeys(data)
}

// objectKeys reads a JSON object's keys in order, and their values.
func objectKeys(data []byte) ([]string, map[string]json.RawMessage, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return nil, nil, errors.New("not a JSON object")
	}
	var order []string
	vals := map[string]json.RawMessage{}
	for dec.More() {
		t, err := dec.Token()
		if err != nil {
			return nil, nil, err
		}
		k, _ := t.(string)
		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			return nil, nil, err
		}
		if _, dup := vals[k]; !dup {
			order = append(order, k)
		}
		vals[k] = v
	}
	return order, vals, nil
}

func (c *Config) AutoCompactEnabled() bool { return c.AutoCompact == nil || *c.AutoCompact }

// BackgroundCompactEnabled is background_compact: on unless set to false.
func (c *Config) BackgroundCompactEnabled() bool { return c.BgCompact == nil || *c.BgCompact }

// GzipEnabled reports whether large request bodies go compressed.
func (c *Config) GzipEnabled() bool { return c.Gzip == nil || *c.Gzip }

// SlimEnabled is slim_sessions: on unless set to false.
func (c *Config) SlimEnabled() bool { return c.Slim == nil || *c.Slim }

// LSPEnabled is lsp: on unless set to false.
func (c *Config) LSPEnabled() bool { return c.LSP == nil || *c.LSP }

// DefaultIdleCompactTokens is the context size above which a return from a
// break compacts (as Claude Code's idle compaction).
const DefaultIdleCompactTokens = 200_000

// DefaultKeepAlive is the longest cache_keepalive "auto" keeps a prompt
// cache warm.
const DefaultKeepAlive = 12 * time.Hour

// CacheKeepAlive is cache_keepalive: how long idle the prompt cache is kept
// warm at most (0 = off), and whether it also stops once that would cost
// more than a cold cache ("auto", the default).
func (c *Config) CacheKeepAlive() (time.Duration, bool) {
	switch c.KeepAlive {
	case "off", "never", "0":
		return 0, false
	}
	if d, err := time.ParseDuration(c.KeepAlive); err == nil && d > 0 {
		return d, false
	}
	return DefaultKeepAlive, true
}

// DefaultMCPIdle is how long a local MCP server may sit unused before it
// is stopped.
const DefaultMCPIdle = 10 * time.Minute

// MCPIdleAfter is mcp_idle: 0 when off, DefaultMCPIdle when unset or
// not a duration.
func (c *Config) MCPIdleAfter() time.Duration {
	switch c.MCPIdle {
	case "off", "never", "0":
		return 0
	}
	if d, err := time.ParseDuration(c.MCPIdle); err == nil && d > 0 {
		return d
	}
	return DefaultMCPIdle
}

// StreamIdleTimeout is stream_idle_timeout: 0 when off, llm.DefaultStreamIdle
// when unset or not a duration.
func (c *Config) StreamIdleTimeout() time.Duration {
	switch c.StreamIdle {
	case "off", "never", "0":
		return 0
	}
	if d, err := time.ParseDuration(c.StreamIdle); err == nil && d > 0 {
		return d
	}
	return llm.DefaultStreamIdle
}

// IdleCompactAt is the context size above which a return from a break the
// prompt cache did not survive compacts; 0 = never.
func (c *Config) IdleCompactAt() int {
	if c.IdleCompact != nil && !*c.IdleCompact {
		return 0
	}
	if c.IdleTokens > 0 {
		return c.IdleTokens
	}
	return DefaultIdleCompactTokens
}

// ProviderNames lists presets plus user-defined providers.
func (c *Config) ProviderNames() []string {
	set := map[string]bool{}
	for n := range Presets {
		set[n] = true
	}
	for n := range c.Providers {
		set[n] = true
	}
	out := make([]string, 0, len(set))
	for n := range set {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

func (c *Config) providerConfig(name string) (llm.ProviderConfig, bool) {
	pc, ok := Presets[name]
	if u, uok := c.Providers[name]; uok && u != nil {
		ok = true
		if u.Kind != "" {
			pc.Kind = u.Kind
		}
		if u.BaseURL != "" {
			pc.BaseURL = u.BaseURL
		}
		if u.APIKey != "" {
			pc.APIKey = u.APIKey
		}
		if u.KeyEnv != "" {
			pc.KeyEnv = u.KeyEnv
		}
		if len(u.Headers) > 0 {
			pc.Headers = u.Headers
		}
	}
	if pc.Kind == "" {
		pc.Kind = "openai"
	}
	pc.Name = name
	return pc, ok
}

// Kind returns the provider's wire kind ("anthropic", "openai",
// "openai-codex", "google-antigravity", "github-copilot"), or "" for
// unknown providers.
func (c *Config) Kind(name string) string {
	if pc, ok := c.providerConfig(name); ok {
		return pc.Kind
	}
	return ""
}

// Available reports whether a provider has credentials (or needs none).
func (c *Config) Available(name string, store *auth.Store) bool {
	pc, ok := c.providerConfig(name)
	if !ok {
		return false
	}
	oauthOnly := pc.Kind == "openai-codex" || pc.Kind == "google-antigravity" // subscription login only
	for _, cred := range store.Accounts(name) {
		if cred.Type == "oauth" || (!oauthOnly && cred.Key != "") {
			return true
		}
	}
	if oauthOnly {
		return false
	}
	if pc.APIKey != "" || (pc.KeyEnv != "" && os.Getenv(pc.KeyEnv) != "") {
		return true
	}
	return pc.KeyEnv == "" && pc.BaseURL != "" // keyless endpoints (ollama, local proxies)
}

// ParseModel splits "provider/model". A bare model id gets a provider guessed
// from its name, falling back to the first available provider.
func (c *Config) ParseModel(spec string, store *auth.Store) (provider, model string, err error) {
	spec = strings.TrimSpace(spec)
	if spec == "" {
		return "", "", errors.New("empty model")
	}
	if p, m, ok := strings.Cut(spec, "/"); ok {
		if _, known := c.providerConfig(p); known {
			if m == "" {
				m = defaultModels[p]
			}
			return p, m, nil
		}
	}
	if _, known := c.providerConfig(spec); known {
		if m := defaultModels[spec]; m != "" {
			return spec, m, nil
		}
		return "", "", fmt.Errorf("provider %q needs an explicit model: %s/<model-id>", spec, spec)
	}
	lower := strings.ToLower(spec)
	var guesses []string
	switch {
	case strings.HasPrefix(lower, "claude"):
		guesses = []string{"anthropic", "openrouter"}
	case strings.HasPrefix(lower, "gpt") || strings.HasPrefix(lower, "o1") || strings.HasPrefix(lower, "o3") || strings.HasPrefix(lower, "o4") || strings.HasPrefix(lower, "codex"):
		guesses = []string{"openai-codex", "openai", "openrouter"}
	case strings.HasPrefix(lower, "gemini"):
		guesses = []string{"gemini", "google-antigravity", "openrouter"}
	case strings.HasPrefix(lower, "deepseek"):
		guesses = []string{"deepseek", "openrouter"}
	case strings.HasPrefix(lower, "grok"):
		guesses = []string{"xai", "openrouter"}
	case strings.HasPrefix(lower, "glm"):
		guesses = []string{"zai", "openrouter"}
	}
	for _, g := range guesses {
		if c.Available(g, store) {
			return g, spec, nil
		}
	}
	if len(guesses) > 0 {
		return guesses[0], spec, nil
	}
	return "", "", fmt.Errorf("cannot infer provider for %q; use provider/model", spec)
}

// DefaultModel picks the configured model, else the first provider with credentials.
func (c *Config) DefaultModel(store *auth.Store) (string, error) {
	if c.Model != "" {
		return c.Model, nil
	}
	if m := os.Getenv("TEGO_MODEL"); m != "" {
		return m, nil
	}
	for _, p := range []string{"anthropic", "openai-codex", "google-antigravity", "github-copilot", "openai", "openrouter", "gemini", "deepseek"} {
		if c.Available(p, store) {
			return p + "/" + defaultModels[p], nil
		}
	}
	return "", errors.New("no model configured and no credentials found.\n" +
		"  Log in:     tego login anthropic   (Claude Pro/Max)  |  tego login openai-codex  (ChatGPT)\n" +
		"              tego login google-antigravity  (Gemini / Claude via a Google account)\n" +
		"              tego login github-copilot      (GitHub Copilot)\n" +
		"  Or set e.g. ANTHROPIC_API_KEY / OPENAI_API_KEY / OPENROUTER_API_KEY,\n" +
		"  or pick a model:  tego -m ollama/qwen3-coder")
}

// NewProvider builds a provider instance with resolved credentials. With
// several stored accounts it returns an *llm.Pool that switches accounts
// on limits (and rotates them with "accounts": "round-robin", or picks by
// weekly quota with "expiring").
func (c *Config) NewProvider(name string, store *auth.Store) (llm.Provider, error) {
	pc, ok := c.providerConfig(name)
	if !ok {
		return nil, fmt.Errorf("unknown provider %q (known: %s)", name, strings.Join(c.ProviderNames(), ", "))
	}
	accts := store.Accounts(name)
	if len(accts) <= 1 {
		var cred *auth.Credential
		if len(accts) == 1 {
			cred = &accts[0]
		}
		return c.accountProvider(pc, name, cred, store)
	}
	members := make([]llm.PoolMember, 0, len(accts))
	var firstErr error
	for i := range accts {
		p, err := c.accountProvider(pc, name, &accts[i], store)
		if err != nil {
			firstErr = cmp.Or(firstErr, err)
			continue
		}
		m := llm.PoolMember{Label: accts[i].Label(), Provider: p}
		if c.Accounts == llm.StrategyExpiring && accts[i].Type == "oauth" {
			kind, cred := c.Kind(name), accts[i]
			key := LimitKey(name, cred)
			m.Usage = func(ctx context.Context) (*llm.UsageReport, error) {
				k := c.Limits().Usage(ctx, key, LimitsEvery(kind), func(ctx context.Context) (*llm.UsageReport, error) {
					token, err := store.TokenSource(name, cred.ID).Token(ctx)
					if err != nil {
						return nil, err
					}
					return llm.FetchLimits(ctx, kind, token, cred.ProjectID)
				})
				if k.Report == nil {
					return nil, cmp.Or(k.Failed, errors.New("no limits known yet"))
				}
				return k.Report, nil
			}
		}
		members = append(members, m)
	}
	switch len(members) {
	case 0:
		return nil, firstErr
	case 1:
		return members[0].Provider, nil
	}
	return llm.NewPool(name, c.Accounts, members), nil
}

// Limits is the store of every account's subscription limits, shared by
// all tego processes; nil without a tego directory.
func (c *Config) Limits() *llm.LimitStore {
	if c.Dir == "" {
		return nil
	}
	return llm.Limits(filepath.Join(c.Dir, "limits.json"))
}

// LimitKey names an account in the limits store.
func LimitKey(provider string, cred auth.Credential) string {
	return provider + "/" + cmp.Or(cred.ID, cred.Email)
}

// LimitsEvery is how old an account's limits get before its usage
// endpoint is asked again: Anthropic's refuses all but a few calls, and
// the answers report its limits anyway.
func LimitsEvery(kind string) time.Duration {
	if kind == "anthropic" {
		return llm.LimitsEvery
	}
	return 5 * time.Minute
}

// accountProvider builds the provider for one account (cred nil: env key
// or keyless endpoint).
func (c *Config) accountProvider(pc llm.ProviderConfig, name string, cred *auth.Credential, store *auth.Store) (llm.Provider, error) {
	if cred != nil {
		switch cred.Type {
		case "oauth":
			pc.OAuth = store.TokenSource(name, cred.ID)
			pc.ProjectID = cred.ProjectID
			if pc.Kind == llm.CopilotKind && pc.BaseURL == "" {
				pc.BaseURL = cred.Endpoint // the API host of the account's plan
			}
			if pc.Kind == "anthropic" {
				pc.DeviceID = DeviceID(c.Dir)
				if limits := c.Limits(); limits != nil {
					key := LimitKey(name, *cred)
					pc.OnLimits = func(l []llm.UsageLimit) { limits.Record(key, l, "answer") }
				}
			}
		case "api_key":
			if pc.APIKey == "" && (pc.KeyEnv == "" || os.Getenv(pc.KeyEnv) == "") {
				pc.APIKey = cred.Key
			}
		}
	}
	if pc.Kind == "openai-codex" && pc.OAuth == nil {
		return nil, errors.New("openai-codex requires `tego login openai-codex`")
	}
	if pc.Kind == "openai-codex" && c.Dir != "" {
		pc.CacheDir = filepath.Join(c.Dir, "cache") // its model catalogue: a start does not wait for the windows
	}
	if pc.Kind == "google-antigravity" && (pc.OAuth == nil || pc.ProjectID == "") {
		return nil, errors.New("google-antigravity requires `tego login google-antigravity`")
	}
	return llm.New(pc)
}

var (
	deviceMu  sync.Mutex
	deviceIDs = map[string]string{}
)

// DeviceID returns this installation's random 64-hex-char id, kept in
// <dir>/device_id and created on first use (Claude Code keeps the same kind
// of id as its userID).
func DeviceID(dir string) string {
	deviceMu.Lock()
	defer deviceMu.Unlock()
	if id, ok := deviceIDs[dir]; ok {
		return id
	}
	path := filepath.Join(dir, "device_id")
	id := ""
	if b, err := os.ReadFile(path); err == nil {
		if s := strings.TrimSpace(string(b)); len(s) == 64 {
			if _, err := hex.DecodeString(s); err == nil {
				id = s
			}
		}
	}
	if id == "" {
		var b [32]byte
		_, _ = rand.Read(b[:])
		id = hex.EncodeToString(b[:])
		if err := os.MkdirAll(dir, 0o700); err == nil {
			_ = os.WriteFile(path, []byte(id+"\n"), 0o600)
		}
	}
	deviceIDs[dir] = id
	return id
}

// ContextWindowFor returns the configured window or a model-based guess.
func (c *Config) ContextWindowFor(provider, model string) int {
	if c.ContextWindow > 0 {
		return c.ContextWindow
	}
	m := strings.ToLower(model)
	switch {
	case provider == "github-copilot":
		// Copilot's windows are its own and come from its model list
		// (llm.ContextWindow); this is for when that could not be read.
		if strings.HasPrefix(m, "gpt-4") || strings.HasPrefix(m, "gpt-3") {
			return 64_000
		}
		return 128_000
	case provider == "google-antigravity" && strings.HasPrefix(m, "claude"):
		return 250_000 // Claude served through Antigravity
	case provider == "google-antigravity" && strings.HasPrefix(m, "gpt-oss"):
		return 131_072
	case strings.Contains(m, "gemini"):
		return 1_000_000
	case strings.Contains(m, "claude"):
		return claudeWindow(m)
	case provider == "openai-codex" || strings.Contains(m, "codex"):
		// The ChatGPT Codex backend. Its catalogue says each model's
		// (llm.ContextWindow: 500k for some); this is for when that could
		// not be read.
		return 272_000
	case strings.Contains(m, "chat-latest"):
		return 128_000
	case strings.HasPrefix(m, "gpt-5"):
		if v := gptMinor(m); v >= 4 && !strings.Contains(m, "mini") && !strings.Contains(m, "nano") && !strings.Contains(m, "cyber") {
			return 1_050_000
		}
		return 400_000
	case strings.HasPrefix(m, "gpt-6"):
		return 1_050_000
	case strings.Contains(m, "gpt-4.1"):
		return 1_000_000
	case provider == "ollama":
		return 32_000
	}
	return 128_000
}

var claudeGenRe = regexp.MustCompile(`(opus|sonnet|haiku|fable|mythos)-(\d+)(?:-(\d{1,2}))?(?:$|-)`)

// claudeWindow: 1M tokens from the 4.6 generation on
// (and Sonnet 4.5), 200k for older models.
func claudeWindow(m string) int {
	g := claudeGenRe.FindStringSubmatch(m)
	if g == nil || strings.Contains(m, "claude-3") {
		return 200_000
	}
	major, _ := strconv.Atoi(g[2])
	minor := 0
	if g[3] != "" {
		minor, _ = strconv.Atoi(g[3])
	}
	switch {
	case major >= 5, major == 4 && minor >= 6:
		return 1_000_000
	case g[1] == "sonnet" && major == 4 && minor == 5:
		return 1_000_000
	}
	return 200_000
}

// gptMinor parses N from "gpt-5.N…" (0 when absent).
func gptMinor(m string) int {
	rest := strings.TrimPrefix(m, "gpt-5.")
	if rest == m {
		return 0
	}
	n := 0
	for _, r := range rest {
		if r < '0' || r > '9' {
			break
		}
		n = n*10 + int(r-'0')
	}
	return n
}
