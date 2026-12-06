package main

import (
	"fmt"
	"strings"

	"github.com/akbxr/tego/internal/agent"
	"github.com/akbxr/tego/internal/lineedit"
	"github.com/akbxr/tego/internal/session"
)

// A session can run as a defined agent (agents/<name>.md, Claude Code's
// format): tego --agent <name>, "agent" in config.json, or /agent. Its
// instructions join the system prompt, its tools and disallowedTools limit
// the session's tools, Agent(a, b) among them names the agents its tasks
// may run as, and its model and effort are the session's unless -m and -t
// say otherwise. The session file records the agent, so a resumed session
// goes on as it.

// noAgent reports the names that mean no agent.
func noAgent(name string) bool {
	switch strings.ToLower(name) {
	case "", "none", "off":
		return true
	}
	return false
}

// roleName is the agent the session runs as, "" if none.
func (a *app) roleName() string {
	if r := a.ag.Role; r != nil {
		return r.Name
	}
	return ""
}

// applyAgent makes the session run as the agent named name ("": as none):
// its instructions and tools, and its model and effort. asked: the user
// asked for the agent just now (/agent); otherwise a model or level that
// -m or -t chose stays (a /restart passes both). note says what did not
// apply. The session file is the caller's to tell (session.SetAgent).
func (a *app) applyAgent(name string, asked bool) (note string, err error) {
	if name == "" {
		a.ag.Role = nil
		a.roleLabel.Store(nil)
		return "", nil
	}
	d := agent.FindAgent(a.agentDefs, name)
	if d == nil {
		names := make([]string, len(a.agentDefs))
		for i, d := range a.agentDefs {
			names[i] = d.Name
		}
		if len(names) == 0 {
			return "", fmt.Errorf("no agent %q: no agents are defined (.tego/agents/<name>.md, or .claude/agents)", name)
		}
		return "", fmt.Errorf("no agent %q; defined: %s", name, strings.Join(names, ", "))
	}
	a.ag.Role = d
	a.roleLabel.Store(&d.Name)
	var notes []string
	spec, level := a.roleModel(d)
	if spec != "" && (asked || !a.pinModel) {
		if err := a.setModel(spec); err != nil {
			level = ""
			notes = append(notes, fmt.Sprintf("its model %s can't run (%v), so it runs on %s", d.Model, err, a.modelLabel()))
		}
	}
	if d.Thinking != "" { // effort, over a level the model's name carries
		level = d.Thinking
	}
	if level != "" && (asked || !a.pinThinking) {
		a.ag.Thinking = level
	}
	if missing := d.MissingAgents(a.agentDefs); len(missing) > 0 {
		notes = append(notes, "its tools name agents that aren't defined: "+strings.Join(missing, ", "))
	}
	return strings.Join(notes, "; "), nil
}

func (a *app) modelLabel() string {
	if a.ag.Provider == nil {
		return "no model yet"
	}
	return a.ag.ProviderName + "/" + a.ag.Model
}

// roleModel is the model and thinking level d asks for as a session's
// agent ("": the session's own): provider/model, a Claude alias or a
// subagent_models name, with an optional ":level". "inherit" and "small"
// (a subagent's choice) leave the session's.
func (a *app) roleModel(d *agent.AgentDef) (spec, level string) {
	m := strings.TrimSpace(d.Model)
	switch strings.ToLower(m) {
	case "", "inherit", "main", "default", "small":
		return "", ""
	}
	m, level = agent.SplitModelLevel(m)
	if named, ok := a.cfg.SubModels[m]; ok {
		var l string
		m, l = agent.SplitModelLevel(named.Model)
		level = firstNonEmpty(level, named.Thinking, l)
	}
	if id := claudeAliases[strings.ToLower(m)]; id != "" {
		if strings.HasPrefix(a.ag.Model, "claude-"+strings.ToLower(m)) {
			return "", level // of that family already, as in Claude Code
		}
		prov := "anthropic"
		if a.cfg.Kind(a.ag.ProviderName) == "anthropic" { // a gateway for Anthropic's API
			prov = a.ag.ProviderName
		}
		m = prov + "/" + id
	}
	return m, level
}

// startAgent is the agent tego starts as: --agent (strict: one that isn't
// defined is an error) or the config's (it starts without it, and says so).
func (a *app) startAgent(name string, strict bool) (note string, err error) {
	a.homeAgent = name
	if name == "" {
		return "", nil
	}
	note, err = a.applyAgent(name, false)
	if err != nil {
		if strict {
			return "", err
		}
		a.homeAgent = ""
		return fmt.Sprintf("agent %q (config.json) isn't defined here: running without it", name), nil
	}
	_ = a.ag.Session.SetAgent(name)
	if note != "" {
		note = "agent " + name + ": " + note
	}
	return note, nil
}

// roleForNew gives a new session the agent new sessions run as: a resumed
// session may have left the app running as another.
func (a *app) roleForNew(s *session.Session) {
	if a.roleName() != a.homeAgent {
		if _, err := a.applyAgent(a.homeAgent, false); err != nil {
			_, _ = a.applyAgent("", false)
		}
	}
	_ = s.SetAgent(a.roleName())
}

// roleForResumed makes the app run as the agent the session file s records
// (the --agent of this start instead, for the session it opens), before s
// becomes the app's session. as is " as agent X" for the resume line, or
// says what became of an agent that is gone.
func (a *app) roleForResumed(s *session.Session) (as string) {
	want := s.Agent()
	if a.agentOnce != nil {
		want, a.agentOnce = *a.agentOnce, nil
	}
	if want != a.roleName() {
		if _, err := a.applyAgent(want, false); err != nil {
			_, _ = a.applyAgent("", false)
			// The record stays: with the agent's file back, a resume is it again.
			return fmt.Sprintf("; its agent %q isn't defined here any more, so it goes on without one", want)
		}
	}
	_ = s.SetAgent(want) // an --agent that replaced the file's
	if want == "" {
		return ""
	}
	return " as agent " + want
}

// agentReply is /agent with a name: the session runs as that agent from
// now on ("none": as none), new sessions too. Without a name it lists the
// agents. The reply is for the user.
func (a *app) agentReply(name string) (reply string, changed bool) {
	if name == "" {
		if len(a.agentDefs) == 0 {
			return "No agents are defined. Put one in .tego/agents/<name>.md (Claude Code's format; .claude/agents works too), then /agent <name>.", false
		}
		var b strings.Builder
		cur := a.roleName()
		if cur == "" {
			b.WriteString("This session runs as no agent. /agent <name> runs it as one of:\n")
		} else {
			fmt.Fprintf(&b, "This session runs as %s. /agent <name> changes that, /agent none ends it:\n", cur)
		}
		for _, d := range a.agentDefs {
			fmt.Fprintf(&b, "- %s: %s\n", d.Name, oneLineCut(d.Description, 120))
		}
		return strings.TrimRight(b.String(), "\n"), false
	}
	if noAgent(name) {
		name = ""
	}
	note, err := a.applyAgent(name, true)
	if err != nil {
		return err.Error(), false
	}
	a.homeAgent = name
	if err := a.ag.Session.SetAgent(name); err != nil {
		note = strings.TrimPrefix(note+"; not recorded in the session file, so a resume won't keep it: "+err.Error(), "; ")
	}
	if name == "" {
		return "this session runs as no agent now", true
	}
	reply = fmt.Sprintf("this session runs as %s now · %s · thinking %s", name, a.modelLabel(), a.ag.Thinking)
	if note != "" {
		reply += " (" + note + ")"
	}
	return reply, true
}

// agentCommand is /agent in the terminal: with a name it switches, alone
// it asks which.
func (a *app) agentCommand(args string) {
	name := strings.TrimSpace(args)
	if name == "" {
		if len(a.agentDefs) == 0 {
			reply, _ := a.agentReply("")
			a.ui.Dim("%s", reply)
			return
		}
		items := []lineedit.PickItem{{Label: "none", Detail: "tego as it is, with every tool"}}
		sel := 0
		for i, d := range a.agentDefs {
			items = append(items, lineedit.PickItem{Label: d.Name, Detail: d.Description})
			if d.Name == a.roleName() {
				sel = i + 1
			}
		}
		idx, err := a.tui.Pick("Run this session as", items, "", sel)
		if err != nil || idx < 0 {
			return
		}
		name = items[idx].Label
	}
	reply, changed := a.agentReply(name)
	if !changed {
		a.ui.Errorf("%s", reply)
		return
	}
	a.ui.Dim("%s", reply)
}
