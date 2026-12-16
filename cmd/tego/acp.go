package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/akbxr/tego/internal/acp"
	"github.com/akbxr/tego/internal/agent"
	"github.com/akbxr/tego/internal/auth"
	"github.com/akbxr/tego/internal/config"
	imgs "github.com/akbxr/tego/internal/images"
	"github.com/akbxr/tego/internal/llm"
	"github.com/akbxr/tego/internal/lsp"
	"github.com/akbxr/tego/internal/mcp"
	"github.com/akbxr/tego/internal/session"
	"github.com/akbxr/tego/internal/stats"
	"github.com/akbxr/tego/internal/tools"
	"github.com/akbxr/tego/internal/undo"
)

// tego acp: tego as an Agent Client Protocol agent, for editors that run
// agents as subprocesses (Zed, JetBrains, Neovim, Emacs…). The editor sends
// prompts over stdin and shows what tego does from session/update
// notifications on stdout; nothing else may be written to stdout. Sessions
// are tego's own, in ~/.tego/sessions, so the terminal can resume them.
//
// When the editor offers it, files are read and written through its buffers
// (unsaved changes included, edits show up as they are made) and commands
// run in its terminals.
//
// A session runs what the terminal's does around the agent: extensions,
// file snapshots for /undo, background tasks and the prompt cache
// keep-alive. ACP has no turn the agent starts by itself, so what would
// start one in the terminal (a background task's report, a prompt an
// extension sends) runs right after the running prompt, or else with the
// next one.

func cmdACP(cfg *config.Config, store *auth.Store, in io.Reader, out io.Writer) error {
	s := newACPServer(cfg, store, out)
	defer s.closeAll()
	defer s.listenPeers().Close()
	return s.conn.Serve(context.Background(), in)
}

type acpServer struct {
	cfg   *config.Config
	store *auth.Store
	conn  *acp.Conn
	caps  acp.ClientCapabilities

	mu       sync.Mutex
	sessions map[string]*acpSession
	folders  map[string]string // agent session id (requests) -> project folder, for the stats

	// provider, when set, is every session's model (tests).
	provider llm.Provider
}

func newACPServer(cfg *config.Config, store *auth.Store, out io.Writer) *acpServer {
	s := &acpServer{cfg: cfg, store: store, sessions: map[string]*acpSession{}, folders: map[string]string{}}
	s.conn = acp.NewConn(out, s.handle)
	log := stats.OpenLog(cfg.Dir)
	llm.SetRequestHook(func(st llm.RequestStat) {
		s.mu.Lock()
		folder := s.folders[st.SessionID]
		s.mu.Unlock()
		log.Add(stats.RequestRecord(st, folder))
	})
	return s
}

func (s *acpServer) closeAll() {
	s.mu.Lock()
	all := make([]*acpSession, 0, len(s.sessions))
	for _, sess := range s.sessions {
		all = append(all, sess)
	}
	s.sessions = map[string]*acpSession{}
	s.mu.Unlock()
	for _, sess := range all {
		sess.close()
	}
}

func decodeParams[T any](params json.RawMessage) (T, error) {
	var v T
	if len(params) > 0 {
		if err := json.Unmarshal(params, &v); err != nil {
			return v, &acp.Error{Code: acp.CodeInvalidParams, Message: err.Error()}
		}
	}
	return v, nil
}

func (s *acpServer) handle(ctx context.Context, method string, params json.RawMessage, notification bool) (any, error) {
	switch method {
	case "initialize":
		req, err := decodeParams[acp.InitializeRequest](params)
		if err != nil {
			return nil, err
		}
		s.caps = req.ClientCapabilities
		return acp.InitializeResponse{
			ProtocolVersion: acp.ProtocolVersion,
			AgentCapabilities: acp.AgentCapabilities{
				LoadSession:         true,
				PromptCapabilities:  acp.PromptCapabilities{Image: true, EmbeddedContext: true},
				MCPCapabilities:     acp.MCPCapabilities{HTTP: true, SSE: true},
				SessionCapabilities: acp.SessionCapabilities{List: &struct{}{}, Resume: &struct{}{}, Close: &struct{}{}},
			},
			AuthMethods: []acp.AuthMethod{},
			AgentInfo:   &acp.Implementation{Name: "tego", Title: "tego", Version: version},
			Meta:        map[string]any{"steering": map[string]any{"supported": true}}, // steerMethod
		}, nil
	case "authenticate":
		return struct{}{}, nil
	case "session/new":
		req, err := decodeParams[acp.NewSessionRequest](params)
		if err != nil {
			return nil, err
		}
		sess, err := s.open(req.Cwd, req.MCPServers, "")
		if err != nil {
			return nil, err
		}
		setup := sess.setup()
		setup.SessionID = sess.id
		return acp.Reply{Result: setup, Then: sess.announce}, nil
	case "session/load", "session/resume":
		req, err := decodeParams[acp.LoadSessionRequest](params)
		if err != nil {
			return nil, err
		}
		sess, err := s.open(req.Cwd, req.MCPServers, req.SessionID)
		if err != nil {
			return nil, err
		}
		if method == "session/load" {
			sess.replay() // the whole conversation, before the response
		}
		return acp.Reply{Result: sess.setup(), Then: sess.announce}, nil
	case "session/list":
		req, err := decodeParams[acp.ListSessionsRequest](params)
		if err != nil {
			return nil, err
		}
		return s.list(req.Cwd)
	case "session/close":
		req, err := decodeParams[acp.SessionRef](params)
		if err != nil {
			return nil, err
		}
		s.mu.Lock()
		sess := s.sessions[req.SessionID]
		delete(s.sessions, req.SessionID)
		s.mu.Unlock()
		if sess != nil {
			sess.close()
		}
		return struct{}{}, nil
	case "session/cancel":
		req, _ := decodeParams[acp.SessionRef](params)
		if sess := s.session(req.SessionID); sess != nil {
			sess.cancelPrompt()
		}
		return nil, nil
	case "session/prompt":
		req, err := decodeParams[acp.PromptRequest](params)
		if err != nil {
			return nil, err
		}
		sess := s.session(req.SessionID)
		if sess == nil {
			return nil, unknownSession(req.SessionID)
		}
		resp, sent, err := sess.promptReply(ctx, req.Prompt)
		return acp.Reply{Result: resp, Then: sent}, err
	case steerMethod:
		req, err := decodeParams[steerRequest](params)
		if err != nil {
			return nil, err
		}
		if len(req.Prompt) == 0 {
			return nil, &acp.Error{Code: acp.CodeInvalidParams, Message: "prompt is empty"}
		}
		sess := s.session(req.SessionID)
		if sess == nil {
			return nil, unknownSession(req.SessionID)
		}
		return sess.steerExt(req), nil
	case "session/set_mode":
		req, err := decodeParams[acp.SetModeRequest](params)
		if err != nil {
			return nil, err
		}
		sess := s.session(req.SessionID)
		if sess == nil {
			return nil, unknownSession(req.SessionID)
		}
		return struct{}{}, sess.setMode(req.ModeID)
	case "session/set_config_option":
		req, err := decodeParams[acp.SetConfigOptionRequest](params)
		if err != nil {
			return nil, err
		}
		sess := s.session(req.SessionID)
		if sess == nil {
			return nil, unknownSession(req.SessionID)
		}
		var value string
		if err := json.Unmarshal(req.Value, &value); err != nil {
			return nil, &acp.Error{Code: acp.CodeInvalidParams, Message: "value must be a string"}
		}
		if err := sess.setConfig(req.ConfigID, value); err != nil {
			return nil, err
		}
		return acp.SetConfigOptionResponse{ConfigOptions: sess.configOptions()}, nil
	}
	if notification {
		return nil, nil
	}
	return nil, &acp.Error{Code: acp.CodeMethodNotFound, Message: "method not found: " + method}
}

func unknownSession(id string) error {
	return &acp.Error{Code: acp.CodeNotFound, Message: "unknown session " + id}
}

func (s *acpServer) session(id string) *acpSession {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sessions[id]
}

// list is session/list: the sessions of cwd, or of every project.
func (s *acpServer) list(cwd string) (acp.ListSessionsResponse, error) {
	var infos []session.Info
	var err error
	if cwd != "" {
		infos, err = session.List(s.cfg.Dir, cwd)
	} else {
		infos, err = session.ListAll(s.cfg.Dir)
	}
	if err != nil {
		return acp.ListSessionsResponse{}, err
	}
	out := acp.ListSessionsResponse{Sessions: []acp.SessionInfo{}}
	for _, in := range infos {
		dir := in.Cwd
		if dir == "" {
			dir = cwd
		}
		out.Sessions = append(out.Sessions, acp.SessionInfo{SessionID: in.ID, Cwd: dir, Title: in.Preview,
			UpdatedAt: in.Modified.UTC().Format(time.RFC3339)})
	}
	return out, nil
}

// acpSession is one conversation with the editor: an agent, its tego
// session file and MCP servers.
type acpSession struct {
	srv  *acpServer
	id   string // the tego session's id
	cwd  string
	ag   *agent.Agent
	app  *app // what the session shares with the terminal: models, extensions, undo, background tasks
	env  *tools.Env
	mcp  *mcp.Manager
	lsp  *lsp.Manager // nil when off
	plan atomic.Bool

	// life ends when the session closes: the keep-alive stops, and the
	// extensions' questions to the editor are dropped.
	life      context.Context
	stop      context.CancelFunc
	kaStopped chan struct{} // closed when the keep-alive loop ended; nil: none
	asks      atomic.Int64  // the extensions' questions, for their ids
	announced chan struct{} // closed once the editor was told about the session
	announce1 sync.Once

	mu        sync.Mutex
	subs      map[string]string // running subagents' sessions, by agent.SubagentSessions key
	subCalls  map[string]string // the session of each running subagent's tool call
	run       *acpRun           // the running prompt; nil when idle
	steers    []acpSteer        // prompts sent during the run, for it (acp_steer.go)
	waiting   []*acpRun         // prompts that run after it, in order: commands, and those sent after a cancel
	kaDone    chan struct{}     // closed when the keep-alive in flight ends; nil: none
	queued    []string          // prompts extensions sent, run after the running prompt
	mcpWaited bool
	titling   bool
	title     string // the session's (its Session.Title is written from the titling goroutine)
	commands  map[string]agent.Command
	skills    []agent.Skill
	before    map[string]*string // a write call's file before it ran (nil: a new file), for its diff
	terms     map[string]string  // tool call -> the editor terminal showing it
}

// open starts a session in cwd: a new one, or the tego session with id.
func (s *acpServer) open(cwd string, servers []acp.MCPServer, id string) (*acpSession, error) {
	if !filepath.IsAbs(cwd) {
		return nil, &acp.Error{Code: acp.CodeInvalidParams, Message: "cwd must be an absolute path"}
	}
	cfg := s.cfg
	spec, err := cfg.DefaultModel(s.store)
	if err != nil && s.provider == nil {
		return nil, &acp.Error{Code: acp.CodeAuthRequired, Message: err.Error()}
	}
	sess := &acpSession{srv: s, cwd: cwd, before: map[string]*string{}, terms: map[string]string{}, subs: map[string]string{}, subCalls: map[string]string{},
		commands: agent.LoadCommands(cfg.Dir, cwd)}
	sess.life, sess.stop = context.WithCancel(context.Background())
	sess.announced = make(chan struct{})
	env := &tools.Env{Cwd: cwd}
	if s.caps.FS.ReadTextFile && s.caps.FS.WriteTextFile {
		env.Files = sess
	}
	if s.caps.Terminal {
		env.Terminal = sess
	}
	// The editor's own language servers report to the editor, not to the
	// agent, so tego runs its own for the edits it makes.
	if sess.lsp, _ = newLSP(cfg, cwd, nil); sess.lsp != nil {
		env.LSP = sess.lsp
	}
	files := agent.LoadContextFiles(cfg.Dir, cwd)
	skills := agent.LoadSkills(cfg.Dir, cwd)
	sess.skills = skills
	ag := &agent.Agent{
		System:            agent.SystemPrompt(cwd, files, skills, agent.Interactive),
		Folder:            cwd,
		Env:               func() string { return agent.EnvNote(cwd) },
		Notices:           env.ShellNotices,
		Thinking:          firstNonEmpty(cfg.Thinking, llm.ThinkingMedium),
		Fast:              cfg.Fast,
		MaxOutputTokens:   cfg.MaxOutput,
		AutoCompact:       cfg.AutoCompactEnabled(),
		CompactPercent:    cfg.CompactAt,
		KeepRecent:        cfg.KeepRecent,
		IdleCompactAt:     cfg.IdleCompactAt(),
		BackgroundCompact: cfg.BackgroundCompactEnabled(),
		UI:                sess,
		SessionID:         uuid4(),
		LongCache:         true, // an editor session pauses between prompts like the terminal's
		Plan:              &sess.plan,
		Perms:             agent.NewPermissions(firstNonEmpty(cfg.Permissions, agent.PermYolo)),
		CacheWritePremium: statsPrices(cfg).CacheWritePremium,
		CacheReadRatio:    statsPrices(cfg).CacheReadRatio,
	}
	ag.Approve = sess.approve
	ag.Steer = sess.takeSteering // prompts sent during a turn steer it
	// Kept warm between prompts as in the terminal (keepAlive below).
	ag.KeepAlive, ag.KeepAliveAuto = cfg.CacheKeepAlive()
	ap := &app{cfg: cfg, store: s.store, cwd: cwd, ag: ag, env: env, skills: skills, agentDefs: agent.LoadAgents(cfg.Dir, cwd),
		undo: undo.Open(cfg.Dir, cwd), notice: sess.OnInfo}
	undo.MaintainSoon(cfg.Dir)
	ap.takesMessages = s.cfg.SessionMessages
	ap.setupTools(files)
	ap.bg.OnDone = sess.backgroundDone
	ap.bg.Wakes = false             // a report waits for the next prompt: a turn that needs it waits for it
	ap.pinModel = s.provider != nil // a test's provider stays
	log := stats.OpenLog(cfg.Dir)
	ag.ToolStat = func(name string, isErr, subagent bool) {
		class := llm.ClassMain
		if subagent {
			class = llm.ClassSubagent
		}
		log.Add(stats.Record{Kind: "tool", TS: time.Now().UnixMilli(), Folder: cwd, Class: class, Tool: name, ToolError: isErr})
	}
	if s.provider != nil {
		ag.Provider, ag.ProviderName, ag.Model, ag.ContextWindow = s.provider, "fake", "model", 200_000
	} else if err := ap.setModel(spec); err != nil {
		return nil, &acp.Error{Code: acp.CodeAuthRequired, Message: err.Error()}
	}
	sess.ag, sess.app, sess.env = ag, ap, env

	if id == "" {
		f, err := session.New(cfg.Dir, cwd)
		if err != nil {
			return nil, err
		}
		ag.Session = f
	} else {
		path, err := session.Find(cfg.Dir, cwd, id)
		if err != nil {
			return nil, &acp.Error{Code: acp.CodeNotFound, Message: err.Error()}
		}
		slimOnOpen(cfg, path, func(string, ...any) {})
		f, msgs, err := session.Open(path)
		if err != nil {
			return nil, err
		}
		ag.Session = f
		ag.SetHistory(msgs)
	}
	sess.id, sess.title = ag.Session.ID, ag.Session.Title
	// The agent it runs as (role.go): the config's for a new session, the
	// one its file records for a loaded one. /agent changes it.
	role, roleNote := cfg.Agent, ""
	if id != "" {
		role = ag.Session.Agent()
	}
	if role != "" {
		if note, err := ap.applyAgent(role, false); err != nil {
			roleNote = fmt.Sprintf("agent %q isn't defined here: this session runs without it", role)
		} else {
			ap.homeAgent = role
			_ = ag.Session.SetAgent(role)
			if note != "" {
				roleNote = "agent " + role + ": " + note
			}
		}
	}
	if roleNote != "" {
		go func() {
			select {
			case <-sess.announced:
				sess.OnInfo(roleNote)
			case <-sess.life.Done():
			}
		}()
	}

	cfgs, err := mcp.LoadConfig(cfg.Dir, cwd)
	if err != nil {
		cfgs = nil
	}
	opts := mcpOptions(cfg)
	opts.Elicit = sess.elicit
	sess.mcp = mcp.StartWith(mergeMCP(cfgs, servers), cwd, filepath.Join(cfg.Dir, "logs"), opts)
	ag.Dynamic = sess.mcp.Tools
	if untrusted := untrustedMCP(sess.mcp); len(untrusted) > 0 {
		go func() {
			select {
			case <-sess.announced:
			case <-sess.life.Done():
				return
			}
			sess.OnInfo(fmt.Sprintf("this project has %s not trusted yet (%s): /mcp shows them, /mcp trust runs them",
				plural(len(untrusted), "MCP server"), strings.Join(untrusted, ", ")))
		}()
	}
	if untrusted := ap.loadExtensions(acpExtHost{sess}); ap.ext != nil {
		go sess.watchExtensions(untrusted)
	}
	ag.MCPTools = cfg.MCPTools

	s.mu.Lock()
	if old := s.sessions[sess.id]; old != nil { // loaded again: the newest wins
		defer old.close()
	}
	s.sessions[sess.id] = sess
	s.folders[ag.SessionID] = cwd
	s.mu.Unlock()
	if ag.KeepAlive > 0 {
		sess.kaStopped = make(chan struct{})
		go sess.keepAlive()
	}
	return sess, nil
}

// mergeMCP adds the editor's MCP servers to tego's own; the editor's win
// on a name both have.
func mergeMCP(own []mcp.ServerConfig, servers []acp.MCPServer) []mcp.ServerConfig {
	names := map[string]bool{}
	var out []mcp.ServerConfig
	for _, sv := range servers {
		c := mcp.ServerConfig{Name: sv.Name, Source: "editor"}
		switch sv.Type {
		case "http", "sse":
			c.Type, c.URL, c.Headers = sv.Type, sv.URL, map[string]string{}
			for _, h := range sv.Headers {
				c.Headers[h.Name] = h.Value
			}
		default:
			c.Type, c.Command, c.Args, c.Env = "stdio", sv.Command, sv.Args, map[string]string{}
			for _, e := range sv.Env {
				c.Env[e.Name] = e.Value
			}
		}
		names[sv.Name] = true
		out = append(out, c)
	}
	for _, c := range own {
		if !names[c.Name] {
			out = append(out, c)
		}
	}
	return out
}

func (sess *acpSession) close() {
	sess.cancelPrompt()
	sess.stop()
	if sess.kaStopped != nil {
		<-sess.kaStopped
	}
	sess.app.bg.Close(10 * time.Second)
	sess.env.KillShells() // a dev server must not outlive the thread
	sess.lsp.Close()
	sess.app.ext.Close() // session_end, then they stop
	if sess.mcp != nil {
		sess.mcp.Close()
	}
	sess.app.closedNotices()
	sess.app.snapshotted() // its git, cut off at exit, could leave a lock
	s := sess.ag.Session
	s.Close()
	if len(sess.ag.Messages) == 0 {
		_ = os.Remove(s.Path) // a thread opened and left empty: no session to list
	}
}

func (sess *acpSession) notify(update any) {
	id := sess.id
	if c, ok := update.(acp.ToolCall); ok {
		id = sess.callSession(c.ToolCallID) // a subagent's call goes to its session
	}
	sess.notifyTo(id, update)
}

func (sess *acpSession) notifyTo(id string, update any) {
	_ = sess.srv.conn.Notify("session/update", acp.SessionNotification{SessionID: id, Update: update})
}

// announce tells the editor what the session offers beyond the prompt.
func (sess *acpSession) announce() {
	sess.announceCommands()
	sess.mu.Lock()
	t := sess.title
	sess.mu.Unlock()
	if t != "" {
		sess.notify(acp.SessionInfoUpdate{SessionUpdate: "session_info_update", Title: t})
	}
	sess.sendPlan()
	sess.announce1.Do(func() { close(sess.announced) })
}

// Modes: tego's permission modes, and plan mode.
var acpModes = []acp.Mode{
	{ID: agent.PermYolo, Name: "Run everything", Description: "Edits and commands run without asking"},
	{ID: agent.PermEdits, Name: "Ask before commands", Description: "Edits run; shell commands and MCP tools that change things ask first"},
	{ID: agent.PermAsk, Name: "Ask before changes", Description: "Edits, commands and MCP tools that change things ask first"},
	{ID: "plan", Name: "Plan", Description: "Investigate and propose a plan; change nothing"},
}

func (sess *acpSession) setup() acp.SessionSetup {
	return acp.SessionSetup{Modes: &acp.ModeState{CurrentModeID: sess.mode(), AvailableModes: acpModes},
		ConfigOptions: sess.configOptions()}
}

func (sess *acpSession) mode() string {
	if sess.plan.Load() {
		return "plan"
	}
	return sess.ag.Perms.Mode()
}

func (sess *acpSession) setMode(id string) error {
	switch {
	case id == "plan":
		sess.plan.Store(true)
	case agent.ValidPermission(id):
		sess.plan.Store(false)
		sess.ag.Perms.SetMode(id)
	default:
		return &acp.Error{Code: acp.CodeInvalidParams, Message: "unknown mode " + id}
	}
	return nil
}

// configOptions: the model and the thinking level.
func (sess *acpSession) configOptions() []acp.ConfigOption {
	current := sess.ag.ProviderName + "/" + sess.ag.Model
	models := []acp.SelectOption{}
	seen := map[string]bool{}
	add := func(spec string) {
		if !seen[spec] {
			seen[spec] = true
			models = append(models, acp.SelectOption{Value: spec, Name: spec})
		}
	}
	add(current)
	for _, spec := range cachedModels(sess.srv.cfg, sess.srv.store) {
		add(spec)
	}
	levels := make([]acp.SelectOption, len(llm.ThinkingLevels))
	for i, l := range llm.ThinkingLevels {
		levels[i] = acp.SelectOption{Value: l, Name: l}
	}
	return []acp.ConfigOption{
		{ID: "model", Name: "Model", Category: "model", Type: "select", CurrentValue: current, Options: models},
		{ID: "thinking", Name: "Thinking", Category: "thought_level", Type: "select",
			CurrentValue: firstNonEmpty(sess.ag.Thinking, llm.ThinkingOff), Options: levels},
	}
}

// cachedModels lists the models tego last fetched (models.json), for the
// providers with credentials, without asking the providers now.
func cachedModels(cfg *config.Config, store *auth.Store) []string {
	cache := map[string]modelCacheEntry{}
	if data, err := os.ReadFile(filepath.Join(cfg.Dir, "models.json")); err == nil {
		_ = json.Unmarshal(data, &cache)
	}
	var out []string
	for _, p := range cfg.ProviderNames() {
		if !cfg.Available(p, store) {
			continue
		}
		models := cache[p].Models
		if len(models) == 0 {
			if m := config.DefaultModelFor(p); m != "" {
				models = []string{m}
			}
		}
		for _, m := range models {
			out = append(out, p+"/"+m)
		}
	}
	return out
}

func (sess *acpSession) setConfig(id, value string) error {
	sess.mu.Lock() // not while the keep-alive reads the model
	defer sess.mu.Unlock()
	switch id {
	case "model":
		if err := sess.app.setModel(value); err != nil {
			return &acp.Error{Code: acp.CodeInvalidParams, Message: err.Error()}
		}
	case "thinking":
		if !slices.Contains(llm.ThinkingLevels, value) {
			return &acp.Error{Code: acp.CodeInvalidParams, Message: "unknown thinking level " + value}
		}
		sess.ag.Thinking = value
	default:
		return &acp.Error{Code: acp.CodeInvalidParams, Message: "unknown option " + id}
	}
	return nil
}

// acpRun is a prompt that runs, or waits to. done is closed, with resp and
// err set, when it ended; the prompts that steered it get the same answer.
type acpRun struct {
	ctx    context.Context
	cancel context.CancelFunc
	ready  chan struct{} // closed when it becomes the session's running prompt
	done   chan struct{}
	sent   chan struct{}   // closed once its answer was sent to the editor
	after  <-chan struct{} // the previous run's sent: this one starts after it
	once   sync.Once
	resp   acp.PromptResponse
	err    error
}

// cancelPrompt is session/cancel: the running prompt stops, and so do the
// ones waiting for it, which were sent before the cancel.
func (sess *acpSession) cancelPrompt() {
	sess.mu.Lock()
	defer sess.mu.Unlock()
	if sess.run != nil {
		sess.run.cancel()
	}
	for _, w := range sess.waiting {
		w.cancel()
	}
}

// prompt is session/prompt: one turn, streamed as updates, and what came
// for the session meanwhile (followUps). A prompt sent while another runs
// steers that one (acp_steer.go), unless that one was cancelled or it is a
// command: then it runs next.
func (sess *acpSession) prompt(ctx context.Context, blocks []acp.ContentBlock) (acp.PromptResponse, error) {
	resp, sent, err := sess.promptReply(ctx, blocks)
	sent()
	return resp, err
}

// promptReply is prompt for a request the editor sent: call sent once its
// answer went out, so the prompt that runs next streams nothing before it
// (the editor would take it for this turn's).
func (sess *acpSession) promptReply(ctx context.Context, blocks []acp.ContentBlock) (resp acp.PromptResponse, sent func(), err error) {
	text, images := promptContent(blocks)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	run := &acpRun{ctx: ctx, cancel: cancel, ready: make(chan struct{}), done: make(chan struct{}), sent: make(chan struct{})}
	sent = func() { run.once.Do(func() { close(run.sent) }) }
	sess.mu.Lock()
	switch cur := sess.run; {
	case cur == nil:
		sess.run = run
		close(run.ready)
	case cur.ctx.Err() == nil && !isSlashCommand(text):
		sess.addSteerLocked(text, images)
		sess.mu.Unlock()
		sess.ag.SteerArrived() // a task_status or bash_output wait ends for it
		<-cur.done
		return cur.resp, sent, cur.err
	default:
		sess.waiting = append(sess.waiting, run)
	}
	sess.mu.Unlock()
	if !sess.awaitTurn(run) {
		return acp.PromptResponse{StopReason: "cancelled"}, sent, nil
	}
	defer func() {
		sess.mu.Lock()
		if sess.run == run {
			sess.endRunLocked(run, resp, err)
		}
		sess.mu.Unlock()
	}()
	if run.after != nil {
		select {
		case <-run.after:
		case <-ctx.Done():
		}
	}
	if ctx.Err() != nil { // cancelled as it waited
		return acp.PromptResponse{StopReason: "cancelled"}, sent, nil
	}
	sess.mu.Lock()
	keepAlive := sess.kaDone
	sess.mu.Unlock()
	if keepAlive != nil {
		<-keepAlive // the agent is the turn's once the keep-alive in flight ended
	}

	if resp, err = sess.runPrompt(ctx, text, images); err != nil {
		return resp, sent, err
	}
	resp, err = sess.followUps(ctx, run, resp)
	return resp, sent, err
}

// awaitTurn waits until run is the running prompt; false when it was
// cancelled before.
func (sess *acpSession) awaitTurn(run *acpRun) bool {
	select {
	case <-run.ready:
		return true
	case <-run.ctx.Done():
	}
	sess.mu.Lock()
	defer sess.mu.Unlock()
	if i := slices.Index(sess.waiting, run); i >= 0 {
		sess.waiting = slices.Delete(sess.waiting, i, i+1)
		return false
	}
	return true // it became the running one meanwhile
}

// endRunLocked ends the running prompt, answering the prompts that steered
// it too, and starts the next waiting one.
func (sess *acpSession) endRunLocked(run *acpRun, resp acp.PromptResponse, err error) {
	run.resp, run.err = resp, err
	// Steering it never took: it was cancelled or failed, as their
	// answers say.
	sess.steers = nil
	close(run.done)
	sess.run = nil
	if len(sess.waiting) > 0 {
		sess.run, sess.waiting = sess.waiting[0], sess.waiting[1:]
		sess.run.after = run.sent
		close(sess.run.ready)
		return
	}
	if err == nil && resp.StopReason == "cancelled" {
		err = context.Canceled
	}
	sess.app.idleNotices(err) // idle: tell the sessions waiting for that
}

// runPrompt runs what the editor sent: a command, or a prompt for the agent.
func (sess *acpSession) runPrompt(ctx context.Context, text string, images []llm.Block) (acp.PromptResponse, error) {
	if strings.HasPrefix(text, "/") {
		r, ok := sess.slash(ctx, text)
		if r.newCommands {
			sess.announceCommands()
		}
		switch {
		case !ok: // not a command: an ordinary prompt
		case r.job != nil:
			return result(ctx, r.job(ctx))
		case r.prompt != "":
			text = r.prompt
		default:
			sess.OnText(r.reply)
			return acp.PromptResponse{StopReason: "end_turn"}, nil
		}
	}
	sess.app.peers.hops.Store(0) // the user's prompt: a new chain of session messages
	sess.app.goalFresh()
	return sess.turn(ctx, text, images)
}

// turn sends a prompt to the agent as the terminal's runTurn does: through
// the extensions, with the files snapshotted for /undo.
func (sess *acpSession) turn(ctx context.Context, text string, images []llm.Block) (acp.PromptResponse, error) {
	if strings.TrimSpace(text) == "" && len(images) == 0 {
		return acp.PromptResponse{StopReason: "end_turn"}, nil
	}
	sess.waitMCP()
	sess.maybeTitle(text)
	err := sess.app.extTurn(ctx, text, func(ctx context.Context, prompt string) error {
		return sess.ag.Run(ctx, prompt, images...)
	})
	if errors.Is(err, agent.ErrRefused) { // the stop reason says refusal; this says what follows
		sess.OnInfo(err.Error() + ". Going on from here may be refused again: rephrase the request in a new session or after rewinding.")
	}
	return result(ctx, err)
}

// followUps runs, once a prompt ended well, what would start a turn of its
// own in the terminal: steering sent too late for the turn, the reports of
// background tasks that ended after its last request, and prompts
// extensions sent, and the turns an extension's stop handler or the goal
// asks for. The session is idle (and what comes later waits for the next
// prompt) only when none is left.
func (sess *acpSession) followUps(ctx context.Context, run *acpRun, resp acp.PromptResponse) (acp.PromptResponse, error) {
	checked := false // since the latest turn
	for resp.StopReason == "end_turn" {
		sess.mu.Lock()
		var reports, next string
		var steer *acpSteer
		switch {
		case len(sess.steers) > 0: // sent as the turn ended: the next turn's, as in the terminal
			steer, sess.steers = &sess.steers[0], sess.steers[1:]
			if len(sess.steers) == 0 {
				sess.ag.SteerTaken()
			}
		case sess.app.bg.Pending():
			reports = sess.app.bg.Take()
		case len(sess.queued) > 0:
			next, sess.queued = sess.queued[0], sess.queued[1:]
		case !checked && !sess.plan.Load() && sess.app.continues():
			sess.mu.Unlock()
			checked = true
			if next := sess.app.continuation(ctx); next != "" {
				var err error
				if resp, err = result(ctx, sess.app.runContinuation(ctx, next)); err != nil {
					return resp, err
				}
				checked = false
			} else if ctx.Err() != nil {
				resp = acp.PromptResponse{StopReason: stopReason(ctx, nil)}
			}
			continue
		default:
			sess.endRunLocked(run, resp, nil)
			sess.mu.Unlock()
			return resp, nil
		}
		sess.mu.Unlock()
		checked = false
		var err error
		switch {
		case steer != nil: // not shown: the editor showed it when it was sent
			resp, err = sess.turn(ctx, steer.text, steer.images)
		case reports != "":
			resp, err = result(ctx, sess.ag.Run(ctx, backgroundPrompt(reports)))
		default:
			sess.notify(acp.Chunk{SessionUpdate: "user_message_chunk", Content: acp.Text(next)})
			resp, err = sess.turn(ctx, next, nil)
		}
		if err != nil {
			return resp, err
		}
	}
	return resp, nil
}

// result is the response to a prompt that ended with err; an error that is
// not the prompt's end (cancelled, out of turns) fails the request.
func result(ctx context.Context, err error) (acp.PromptResponse, error) {
	if ctx.Err() == nil && err != nil && !strings.HasPrefix(err.Error(), "stopped after") && !errors.Is(err, agent.ErrRefused) {
		return acp.PromptResponse{}, err
	}
	return acp.PromptResponse{StopReason: stopReason(ctx, err)}, nil
}

// keepAlive keeps the prompt cache warm between prompts, as the terminal's
// REPL does (keepalive.go): each second, while no prompt runs, it asks the
// agent whether a refresh is due and sends it. A prompt that starts waits
// for the refresh in flight.
func (sess *acpSession) keepAlive() {
	defer close(sess.kaStopped)
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		select {
		case <-sess.life.Done():
			return
		case <-tick.C:
		}
		sess.mu.Lock()
		if sess.run != nil {
			sess.mu.Unlock()
			continue
		}
		req := sess.ag.KeepAliveDue()
		if req == nil {
			sess.mu.Unlock()
			continue
		}
		done := make(chan struct{})
		sess.kaDone = done
		p := sess.ag.Provider
		sess.mu.Unlock()

		start := time.Now()
		ctx, cancel := context.WithTimeout(sess.life, keepAliveTimeout)
		u, err := llm.Prewarm(ctx, p, req)
		cancel()
		sess.mu.Lock()
		sess.ag.KeepAliveDone(req, start, u, err)
		sess.kaDone = nil
		sess.mu.Unlock()
		close(done)
	}
}

// backgroundDone says in the thread that a background task ended. Its
// report goes with the running prompt's next request, or right after it
// (followUps); when idle, with the next prompt.
func (sess *acpSession) backgroundDone(id string) {
	line, _, ok := backgroundLine(sess.app.bg, id)
	if !ok {
		return
	}
	sess.mu.Lock()
	idle := sess.run == nil
	sess.mu.Unlock()
	if idle {
		line += "; the agent gets its report with your next prompt"
	}
	sess.OnInfo(line)
}

func stopReason(ctx context.Context, err error) string {
	switch {
	case ctx.Err() != nil:
		return "cancelled"
	case errors.Is(err, agent.ErrRefused):
		return "refusal"
	case err != nil:
		return "max_turn_requests"
	}
	return "end_turn"
}

// promptContent turns the editor's prompt into tego's: text, with embedded
// files inline and linked ones named, plus images.
func promptContent(blocks []acp.ContentBlock) (string, []llm.Block) {
	var text []string
	var images []llm.Block
	for _, b := range blocks {
		switch b.Type {
		case "text":
			text = append(text, b.Text)
		case "image":
			img, _, err := imgs.FromBlock(llm.Block{Type: llm.BlockImage, MediaType: b.MimeType, Data: b.Data}, "attached image")
			if err != nil {
				text = append(text, fmt.Sprintf("[%v]", err))
				continue
			}
			images = append(images, img)
		case "resource":
			if r := b.Resource; r != nil && r.Text != "" {
				text = append(text, fmt.Sprintf("<file path=%q>\n%s\n</file>", uriPath(r.URI), r.Text))
			}
		case "resource_link":
			text = append(text, "@"+uriPath(b.URI))
		}
	}
	return strings.Join(text, "\n"), images
}

// uriPath is a file URI's path, anything else as is.
func uriPath(uri string) string {
	if u, err := url.Parse(uri); err == nil && u.Scheme == "file" {
		return u.Path
	}
	return uri
}

// waitMCP gives MCP servers still connecting a head start before the first
// request, as the terminal does.
func (sess *acpSession) waitMCP() {
	sess.mu.Lock()
	waited := sess.mcpWaited
	sess.mcpWaited = true
	sess.mu.Unlock()
	if waited {
		return
	}
	for _, st := range sess.mcp.Status() {
		if st.State == "connecting" {
			sess.mcp.Wait(10 * time.Second)
			return
		}
	}
}

// maybeTitle names the session after its first prompt, in the background.
func (sess *acpSession) maybeTitle(prompt string) {
	sess.mu.Lock()
	if sess.titling || sess.title != "" {
		sess.mu.Unlock()
		return
	}
	sess.titling = true
	sess.mu.Unlock()
	p, model := sess.ag.Provider, sess.ag.Model
	if s, ok := sess.app.small(); ok {
		p, model = s.Provider, s.Model
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
		defer cancel()
		title, err := agent.GenerateTitle(ctx, p, model, prompt)
		if err != nil || title == "" {
			return
		}
		sess.mu.Lock()
		sess.title = title
		sess.mu.Unlock()
		_ = sess.ag.Session.SetTitle(title)
		sess.notify(acp.SessionInfoUpdate{SessionUpdate: "session_info_update", Title: title, UpdatedAt: time.Now().UTC().Format(time.RFC3339)})
	}()
}

// The agent's UI: everything becomes session/update notifications.

func (sess *acpSession) OnText(delta string) {
	sess.notify(acp.Chunk{SessionUpdate: "agent_message_chunk", Content: acp.Text(delta)})
}

func (sess *acpSession) OnThinking(delta string) {
	sess.notify(acp.Chunk{SessionUpdate: "agent_thought_chunk", Content: acp.Text(delta)})
}

func (sess *acpSession) OnInfo(msg string) {
	sess.notify(acp.Chunk{SessionUpdate: "agent_thought_chunk", Content: acp.Text("\n\n_" + msg + "_\n\n")})
}

// OnStreamRestart: the editor joins the message's chunks into one text, so
// the notice goes in it, between the cut-off part and the new answer.
func (sess *acpSession) OnStreamRestart(note string) {
	sess.notify(acp.Chunk{SessionUpdate: "agent_message_chunk", Content: acp.Text("\n\n_(" + note + ")_\n\n")})
}

func (sess *acpSession) OnToolStart(string)                                 {}
func (sess *acpSession) OnToolCall(string, json.RawMessage)                 {}
func (sess *acpSession) OnToolResult(string, json.RawMessage, string, bool) {}
func (sess *acpSession) OnTurnEnd(*llm.Message)                             {}

// LiveSubagents: a subagent's calls show as tool calls (OnCall*), not as
// lines of text.
func (sess *acpSession) LiveSubagents() bool { return true }

// Subagent sessions (agent.SubagentSessions), for an editor that shows
// them (clientCapabilities.subagents): each subagent run is announced on
// the session as a session of its own, which gets its task, its answer,
// its thinking and its tool calls. Without that capability nothing is sent
// and its calls show in the session, labelled with its name.

func (sess *acpSession) subagentSessions() bool { return sess.srv.caps.Subagents != nil }

// callSession is the session a tool call shows in.
func (sess *acpSession) callSession(callID string) string {
	sess.mu.Lock()
	defer sess.mu.Unlock()
	if child, ok := sess.subCalls[callID]; ok {
		return child
	}
	return sess.id
}

func (sess *acpSession) child(key string) string {
	sess.mu.Lock()
	defer sess.mu.Unlock()
	return sess.subs[key]
}

func (sess *acpSession) SubagentStarted(key string, info agent.SubagentInfo) {
	if !sess.subagentSessions() {
		return
	}
	child := sess.id + "/" + key
	sess.mu.Lock()
	sess.subs[key] = child
	sess.mu.Unlock()
	desc := info.Model
	if info.Agent != "" && info.Agent != info.Name {
		desc = info.Agent + " · " + desc
	}
	sess.notify(acp.SubagentUpdate{SessionUpdate: "subagent_update", SessionID: child, Title: info.Name,
		Description: desc, State: acp.SubagentState{State: "running"}, Cwd: info.Cwd})
}

func (sess *acpSession) SubagentPrompt(key, text string) {
	if child := sess.child(key); child != "" {
		sess.notifyTo(child, acp.Chunk{SessionUpdate: "user_message_chunk", Content: acp.Text(text)})
	}
}

func (sess *acpSession) SubagentCall(key, callID string) {
	if child := sess.child(key); child != "" {
		sess.mu.Lock()
		sess.subCalls[callID] = child
		sess.mu.Unlock()
	}
}

func (sess *acpSession) SubagentText(key, delta string) {
	if child := sess.child(key); child != "" {
		sess.notifyTo(child, acp.Chunk{SessionUpdate: "agent_message_chunk", Content: acp.Text(delta)})
	}
}

func (sess *acpSession) SubagentThinking(key, delta string) {
	if child := sess.child(key); child != "" {
		sess.notifyTo(child, acp.Chunk{SessionUpdate: "agent_thought_chunk", Content: acp.Text(delta)})
	}
}

func (sess *acpSession) SubagentEnded(key string, err error) {
	sess.mu.Lock()
	child := sess.subs[key]
	delete(sess.subs, key)
	for id, c := range sess.subCalls {
		if c == child {
			delete(sess.subCalls, id)
		}
	}
	sess.mu.Unlock()
	if child == "" {
		return
	}
	st := acp.SubagentState{State: "idle", StopReason: "end_turn"}
	switch {
	case errors.Is(err, context.Canceled):
		st.StopReason = "cancelled"
	case err != nil:
		st.StopReason, st.Error = "error", &acp.Error{Code: -32603, Message: err.Error()}
	}
	sess.notify(acp.SubagentUpdate{SessionUpdate: "subagent_update", SessionID: child, State: st})
}

// toolKind is the ACP kind of a tool, which picks its icon.
func toolKind(name string) string {
	switch name {
	case "read":
		return "read"
	case "edit", "write":
		return "edit"
	case "grep", "glob", "multi_grep", "tool_search":
		return "search"
	case "bash", "bash_output":
		return "execute"
	case "web_search":
		return "fetch"
	case "todo", "task", "checkpoint", "rewind":
		return "think"
	}
	return "other"
}

type callInput struct {
	Path    string `json:"path"`
	Content string `json:"content"`
	oldNew
	Edits []oldNew `json:"edits"`
}

type oldNew struct {
	OldString string `json:"old_string"`
	NewString string `json:"new_string"`
}

func (sess *acpSession) abs(p string) string {
	if p == "" || filepath.IsAbs(p) {
		return p
	}
	return filepath.Join(sess.cwd, p)
}

func (sess *acpSession) OnCallStart(agentName, id, name string, input json.RawMessage) {
	title := tools.Summary(name, input)
	if agentName != "" && sess.callSession(id) == sess.id { // not in its own session
		title = "[" + agentName + "] " + title
	}
	var in callInput
	_ = json.Unmarshal(input, &in)
	call := acp.ToolCall{SessionUpdate: "tool_call", ToolCallID: id, Title: title, Kind: toolKind(name), Status: "pending", RawInput: input}
	if p := sess.abs(in.Path); p != "" && (name == "read" || name == "edit" || name == "write") {
		call.Locations = []acp.Location{{Path: p}}
	}
	if name == "write" && in.Path != "" { // its diff needs the file as it was
		var before *string
		if data, err := sess.readForDiff(sess.abs(in.Path)); err == nil {
			before = &data
		}
		sess.mu.Lock()
		sess.before[id] = before
		sess.mu.Unlock()
	}
	sess.notify(call)
}

func (sess *acpSession) readForDiff(p string) (string, error) {
	if sess.env.Files != nil {
		if _, err := os.Stat(p); err != nil {
			return "", err
		}
		return sess.ReadText(context.Background(), p)
	}
	data, err := os.ReadFile(p)
	return string(data), err
}

func (sess *acpSession) OnCallRunning(_, id string) {
	sess.notify(acp.ToolCall{SessionUpdate: "tool_call_update", ToolCallID: id, Status: "in_progress"})
}

// outputMax bounds the tool output shown in the editor; the model gets it all.
const outputMax = 16 << 10

func (sess *acpSession) OnCallEnd(_, id, name string, input json.RawMessage, output string, isErr bool) {
	upd := acp.ToolCall{SessionUpdate: "tool_call_update", ToolCallID: id, Status: "completed"}
	if isErr {
		upd.Status = "failed"
	}
	var in callInput
	_ = json.Unmarshal(input, &in)
	sess.mu.Lock()
	before, hadBefore := sess.before[id]
	delete(sess.before, id)
	term := sess.terms[id]
	delete(sess.terms, id)
	sess.mu.Unlock()
	switch {
	case !isErr && name == "edit":
		edits := in.Edits
		if len(edits) == 0 {
			edits = []oldNew{in.oldNew}
		}
		for _, e := range edits {
			old, nw := e.OldString, e.NewString
			upd.Content = append(upd.Content, acp.ToolCallContent{Type: "diff", Path: sess.abs(in.Path), OldText: &old, NewText: &nw})
		}
	case !isErr && name == "write" && hadBefore:
		content := in.Content
		upd.Content = []acp.ToolCallContent{{Type: "diff", Path: sess.abs(in.Path), OldText: before, NewText: &content}}
	case term != "":
		upd.Content = []acp.ToolCallContent{{Type: "terminal", TerminalID: term}}
	default:
		if len(output) > outputMax {
			output = output[:outputMax] + "\n…"
		}
		block := acp.Text("```\n" + output + "\n```")
		upd.Content = []acp.ToolCallContent{{Type: "content", Content: &block}}
	}
	sess.notify(upd)
	if name == "todo" {
		sess.sendPlan()
	}
}

// sendPlan shows the todo list as the editor's plan.
func (sess *acpSession) sendPlan() {
	todos, _ := sess.ag.TodoState()
	if len(todos) == 0 {
		return
	}
	entries := make([]acp.PlanEntry, len(todos))
	for i, t := range todos {
		content := t.Content
		if t.Phase != "" {
			content = t.Phase + ": " + content
		}
		entries[i] = acp.PlanEntry{Content: content, Priority: "medium", Status: t.Status}
	}
	sess.notify(acp.PlanUpdate{SessionUpdate: "plan", Entries: entries})
}

// approve asks the editor about a call the permission mode holds back.
func (sess *acpSession) approve(ctx context.Context, req agent.Approval) (agent.Decision, error) {
	title := req.Summary
	if req.Agent != "" {
		title = "[" + req.Agent + "] " + title
	}
	opts := []acp.PermissionOption{{OptionID: "allow", Name: "Allow", Kind: "allow_once"}}
	if req.Rule != "" {
		opts = append(opts, acp.PermissionOption{OptionID: "always", Name: "Always allow " + req.Rule + " in this session", Kind: "allow_always"})
	}
	opts = append(opts, acp.PermissionOption{OptionID: "reject", Name: "Reject", Kind: "reject_once"})
	var resp acp.PermissionResponse
	err := sess.srv.conn.Call(ctx, "session/request_permission", acp.PermissionRequest{
		SessionID: sess.id,
		ToolCall:  acp.ToolCall{ToolCallID: req.CallID, Title: title, Kind: toolKind(req.Tool), Status: "pending", RawInput: req.Input},
		Options:   opts,
	}, &resp)
	if err != nil {
		return agent.Decision{}, err
	}
	switch resp.Outcome.OptionID {
	case "allow":
		return agent.Decision{Allow: true}, nil
	case "always":
		return agent.Decision{Allow: true, Always: true}, nil
	}
	return agent.Decision{}, nil // rejected, or the prompt was cancelled
}

// The editor's buffers (tools.TextFiles).

func (sess *acpSession) ReadText(ctx context.Context, path string) (string, error) {
	var resp acp.ReadTextFileResponse
	err := sess.srv.conn.Call(ctx, "fs/read_text_file", acp.ReadTextFileRequest{SessionID: sess.id, Path: path}, &resp)
	return resp.Content, err
}

func (sess *acpSession) WriteText(ctx context.Context, path, content string) error {
	return sess.srv.conn.Call(ctx, "fs/write_text_file", acp.WriteTextFileRequest{SessionID: sess.id, Path: path, Content: content}, nil)
}

// The editor's terminal (tools.Terminal): the command shows live in its
// tool call.

func (sess *acpSession) Run(ctx context.Context, command, cwd string, timeout time.Duration, limit int) (tools.TerminalResult, error) {
	conn := sess.srv.conn
	shell := "bash"
	if _, err := os.Stat("/bin/bash"); err != nil {
		shell = "sh"
	}
	var created acp.CreateTerminalResponse
	owner := sess.callSession(tools.CallID(ctx)) // a subagent's command shows in its session
	if err := conn.Call(ctx, "terminal/create", acp.CreateTerminalRequest{
		SessionID: owner, Command: shell, Args: []string{"-c", command}, Cwd: cwd, OutputByteLimit: limit,
		Env: []acp.EnvVariable{{Name: "PAGER", Value: "cat"}, {Name: "GIT_PAGER", Value: "cat"}, {Name: "NO_COLOR", Value: "1"}},
	}, &created); err != nil {
		return tools.TerminalResult{}, err
	}
	ref := acp.TerminalRef{SessionID: owner, TerminalID: created.TerminalID}
	// Released (the editor keeps showing its output) whatever happens.
	defer func() { _ = conn.Call(context.Background(), "terminal/release", ref, nil) }()
	if id := tools.CallID(ctx); id != "" {
		sess.mu.Lock()
		sess.terms[id] = created.TerminalID
		sess.mu.Unlock()
		sess.notify(acp.ToolCall{SessionUpdate: "tool_call_update", ToolCallID: id,
			Content: []acp.ToolCallContent{{Type: "terminal", TerminalID: created.TerminalID}}})
	}

	exited := make(chan error, 1)
	wctx, stopWait := context.WithCancel(context.Background())
	defer stopWait()
	go func() { exited <- conn.Call(wctx, "terminal/wait_for_exit", ref, nil) }()
	var res tools.TerminalResult
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case err := <-exited:
		if err != nil {
			return res, err
		}
	case <-timer.C:
		res.TimedOut = true
		_ = conn.Call(context.Background(), "terminal/kill", ref, nil)
	case <-ctx.Done():
		_ = conn.Call(context.Background(), "terminal/kill", ref, nil)
	}
	var out acp.TerminalOutputResponse
	if err := conn.Call(context.Background(), "terminal/output", ref, &out); err != nil {
		return res, err
	}
	res.Output, res.Truncated = out.Output, out.Truncated
	if st := out.ExitStatus; st != nil {
		if st.ExitCode != nil {
			res.ExitCode = *st.ExitCode
		}
		res.Signal = st.Signal
	}
	return res, nil
}

// replay sends a loaded session's conversation to the editor.
func (sess *acpSession) replay() {
	msgs := sess.ag.Messages
	results := map[string]llm.Block{}
	for _, m := range msgs {
		for _, b := range m.Blocks {
			if b.Type == llm.BlockToolResult {
				results[b.ToolUseID] = b
			}
		}
	}
	for _, m := range msgs {
		for _, b := range m.Blocks {
			switch {
			case b.Type == llm.BlockText && m.Role == llm.RoleUser:
				if strings.HasPrefix(b.Text, "<system-reminder>") {
					continue
				}
				sess.notify(acp.Chunk{SessionUpdate: "user_message_chunk", Content: acp.Text(b.Text)})
			case b.Type == llm.BlockText:
				sess.notify(acp.Chunk{SessionUpdate: "agent_message_chunk", Content: acp.Text(b.Text)})
			case b.Type == llm.BlockThinking && b.Text != "":
				sess.notify(acp.Chunk{SessionUpdate: "agent_thought_chunk", Content: acp.Text(b.Text)})
			case b.Type == llm.BlockToolUse:
				r := results[b.ID]
				sess.OnCallStart("", b.ID, b.Name, b.Input)
				sess.OnCallEnd("", b.ID, b.Name, b.Input, r.Content, r.IsError)
			}
		}
	}
	sess.sendPlan()
}
