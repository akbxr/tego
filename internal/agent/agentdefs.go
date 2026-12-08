package agent

import (
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/akbxr/tego/internal/llm"
	"github.com/akbxr/tego/internal/tools"
)

// AgentDef is an agent defined in a markdown file, in Claude Code's
// format: agents/<name>.md with name, description, tools and model in its
// frontmatter and its instructions as the body. The task tool runs a task
// as one with "agent": "<name>", and a session runs as one with tego
// --agent <name> (Agent.Role).
type AgentDef struct {
	Name, Description, Path string
	Prompt                  string   // the body: what the agent is and does
	Tools                   []string // tool names it may use; nil: all there are
	Disallowed              []string // tool names it may not use (applied after Tools)
	Model                   string   // "", "inherit", an alias (sonnet, opus, haiku), "small", a subagent_models name, or provider/model
	Thinking                string   // from effort
	MaxTurns                int
	MaxTime                 time.Duration // maxMinutes: a subagent's wall-clock limit; 0: the task tool's
	Worktree                bool          // isolation: worktree
	// InitialPrompt starts a session that runs as the agent (initialPrompt),
	// before what the user typed.
	InitialPrompt string
}

func agentDirs(home, cwd string) []string {
	userHome, _ := os.UserHomeDir()
	dirs := []string{
		filepath.Join(userHome, ".claude", "agents"),
		filepath.Join(userHome, ".agents", "agents"),
		filepath.Join(home, "agents"),
	}
	return append(dirs, projectDirs(cwd, "agents")...)
}

// LoadAgents finds the agent definitions: the user's (~/.claude/agents,
// ~/.agents/agents, ~/.tego/agents), then the project's from the outermost
// folder in to cwd. A later one of the same name wins. Files without a
// description are skipped, as in Claude Code.
func LoadAgents(home, cwd string) []AgentDef {
	byName := map[string]AgentDef{}
	for _, dir := range agentDirs(home, cwd) {
		var paths []string
		filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
			if err == nil && !d.IsDir() && strings.HasSuffix(path, ".md") {
				paths = append(paths, path)
			}
			return nil
		})
		sort.Strings(paths)
		for _, path := range paths {
			if d, ok := parseAgentDef(path); ok {
				byName[d.Name] = d
			}
		}
	}
	out := make([]AgentDef, 0, len(byName))
	for _, d := range byName {
		out = append(out, d)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func parseAgentDef(path string) (AgentDef, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return AgentDef{}, false
	}
	fm, body := splitFrontmatter(string(data))
	d := AgentDef{
		Name:        fm["name"],
		Description: oneLine(fm["description"]),
		Path:        path,
		Prompt:      strings.TrimSpace(body),
		Tools:       fmList(fm["tools"]),
		Disallowed:  fmList(fm["disallowedTools"]),
		Model:       strings.TrimSpace(fm["model"]),
		Thinking:    strings.ToLower(strings.TrimSpace(fm["effort"])),
		Worktree:    strings.EqualFold(strings.TrimSpace(fm["isolation"]), "worktree"),
	}
	if d.Name == "" {
		d.Name = strings.TrimSuffix(filepath.Base(path), ".md")
	}
	d.MaxTurns, _ = strconv.Atoi(strings.TrimSpace(fm["maxTurns"]))
	if m, err := strconv.ParseFloat(strings.TrimSpace(fm["maxMinutes"]), 64); err == nil && m > 0 {
		d.MaxTime = time.Duration(m * float64(time.Minute))
	}
	d.InitialPrompt = strings.TrimSpace(fm["initialPrompt"])
	if !slices.Contains(llm.ThinkingLevels, d.Thinking) {
		d.Thinking = "" // a level tego doesn't know: the session's
	}
	if d.Description == "" || strings.ContainsAny(d.Name, ": \t") || strings.HasPrefix(d.Name, "-") {
		return AgentDef{}, false
	}
	if _, ok := fm["tools"]; ok && d.Tools == nil {
		d.Tools = []string{} // "tools:" with nothing: no tools
	}
	return d, true
}

// fmList is a frontmatter list: "Read, Grep", "[Read, Grep]" or a YAML
// list (which splitFrontmatter joins with commas); nil if empty. What is
// in parentheses stays one item: "Agent(writer, critic), Read".
func fmList(v string) []string {
	v = strings.TrimSpace(strings.Trim(strings.TrimSpace(v), "[]"))
	var out []string
	depth, start := 0, 0
	item := func(end int) {
		if s := strings.Trim(strings.TrimSpace(v[start:end]), `"'`); s != "" {
			out = append(out, s)
		}
		start = end + 1
	}
	for i, r := range v {
		switch {
		case r == '(':
			depth++
		case r == ')' && depth > 0:
			depth--
		case depth == 0 && (r == ',' || r == ' '):
			item(i)
		}
	}
	if start < len(v) {
		item(len(v))
	}
	return out
}

func oneLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// claudeToolNames maps Claude Code's tool names to tego's. Those of the
// session's tools (TodoWrite) match nothing in a subagent, which has no
// such tool; Agent gives one the task tool (lead.go). A tool's own name in
// tego matches too (toolMatches).
var claudeToolNames = map[string][]string{
	"read": {"read"}, "write": {"write"}, "edit": {"edit"}, "multiedit": {"edit"},
	"bash": {"bash", "bash_output"}, "grep": {"grep"}, "glob": {"glob"}, "ls": {"glob"},
	"websearch": {"web_search"}, "webfetch": {"read"}, // read fetches http(s) URLs
	// A session that runs as an agent: task comes with task_status, and
	// checkpoint with rewind.
	"agent": {"task", "task_status"}, "task": {"task", "task_status"},
	"todowrite": {"todo"}, "checkpoint": {"checkpoint", "rewind"},
}

// spawnTools are the names an agent's tools give the task tool by.
var spawnTools = map[string]bool{"agent": true, "task": true}

// generalAgents name the subagent without a definition in an Agent(...)
// list, as Claude Code's built-in one is called.
var generalAgents = map[string]bool{"general-purpose": true, "general": true}

// spawns is which agents a session that runs as d, or a lead, may give
// tasks to, from its tools: "Agent" (or no tools list) any, "Agent(writer,
// critic)" those only. limited: only names; general: a task without an
// agent may run too (Agent(writer, general-purpose)).
func (d *AgentDef) spawns() (names []string, limited, general bool) {
	if d == nil || d.Tools == nil {
		return nil, false, true
	}
	for _, p := range d.Tools {
		base, args, listed := strings.Cut(p, "(")
		if !spawnTools[strings.ToLower(base)] {
			continue
		}
		if !listed {
			return nil, false, true
		}
		limited = true
		for _, n := range fmList(strings.TrimSuffix(strings.TrimSpace(args), ")")) {
			if generalAgents[strings.ToLower(n)] {
				general = true
			} else if !slices.Contains(names, n) {
				names = append(names, n)
			}
		}
	}
	return names, limited, general || !limited
}

// allowOnly are the Claude Code tools whose tego tool does more than they
// do: listed in tools they give it, but disallowed they don't take it away
// (disallowing WebFetch leaves read for local files).
var allowOnly = map[string]bool{"webfetch": true}

// toolMatches says whether a tool named name is one of patterns: a tool name
// in Claude Code's or tego's spelling, "mcp__server" or "mcp__server__*"
// for a server's tools, "mcp__*" for all of MCP, or "Bash(...)" (its
// arguments are not checked: the tool as a whole). deny: patterns that
// take tools away, where allowOnly names match nothing.
func toolMatches(name string, patterns []string, deny bool) bool {
	for _, p := range patterns {
		if i := strings.IndexByte(p, '('); i > 0 {
			p = p[:i]
		}
		switch {
		case strings.HasPrefix(p, "mcp__"):
			if p == "mcp__*" && strings.HasPrefix(name, "mcp__") ||
				strings.HasSuffix(p, "*") && strings.HasPrefix(name, strings.TrimSuffix(p, "*")) ||
				name == p || strings.HasPrefix(name, p+"__") {
				return true
			}
		default:
			p = strings.ToLower(p)
			if deny && allowOnly[p] {
				continue
			}
			if p == name { // tego's own name for it: todo, session_start, an extension's tool
				return true
			}
			for _, n := range claudeToolNames[p] {
				if n == name {
					return true
				}
			}
		}
	}
	return false
}

// allowsTool says whether d lets its agent use the tool named name.
func (d *AgentDef) allowsTool(name string) bool {
	if d.Tools != nil && !toolMatches(name, d.Tools, false) {
		return false
	}
	return !toolMatches(name, d.Disallowed, true)
}

// filterTools is ts without the tools d doesn't allow (nil d: all of ts).
func (d *AgentDef) filterTools(ts []tools.Tool) []tools.Tool {
	if d == nil || d.Tools == nil && d.Disallowed == nil {
		return ts
	}
	out := ts[:0:0]
	for _, t := range ts {
		if d.allowsTool(t.Def().Name) {
			out = append(out, t)
		}
	}
	return out
}

// apply makes sub one of d's: its instructions, tools, turn limit and
// thinking level. Its model is chosen with the task's (pickModels).
func (d *AgentDef) apply(sub *Agent) {
	sub.System = d.systemPrompt(sub.System)
	sub.Tools = d.filterTools(sub.Tools)
	if dyn := sub.Dynamic; dyn != nil && (d.Tools != nil || d.Disallowed != nil) {
		sub.Dynamic = func() []tools.Tool { return d.filterTools(dyn()) }
	}
	if d.MaxTurns > 0 { // above or below subagent_max_turns
		sub.MaxTurns = d.MaxTurns
	}
	if d.MaxTime > 0 {
		sub.MaxTime = d.MaxTime
	}
	if d.Thinking != "" {
		sub.Thinking = d.Thinking
	}
}

// systemPrompt is a subagent's system prompt with d's instructions.
func (d *AgentDef) systemPrompt(base string) string {
	if d.Prompt == "" {
		return base
	}
	return base + "\n\n# Your role: " + d.Name + "\n" + d.Prompt
}

// sessionPrompt is the system prompt of a session that runs as d (nil:
// base): tego's own, then d's instructions, which hold where the two differ.
func (d *AgentDef) sessionPrompt(base string) string {
	if d == nil || d.Prompt == "" {
		return base
	}
	return base + "\n\n# Your role: " + d.Name + "\nThis session runs as the agent " + d.Name +
		". Its instructions follow; where they differ from the general rules above, they hold.\n\n" + d.Prompt
}
