package agent

import "github.com/akbxr/tego/internal/tools"

// A session can run as a defined agent (Agent.Role, tego --agent): an
// orchestrator, say, whose file says how it leads its subagents. Its
// instructions are part of the system prompt, so a compaction doesn't
// summarise them away as it would a runbook the model read; its tools
// and disallowedTools limit what the session can call; and Agent(a, b)
// among its tools names the agents its tasks may run as (task.go).

// system is the system prompt requests carry: System, then the
// instructions of the agent the session runs as.
func (a *Agent) system() string { return a.Role.sessionPrompt(a.System) }

// dynamic is the Dynamic tools the session's agent allows.
func (a *Agent) dynamic() []tools.Tool {
	if a.Dynamic == nil {
		return nil
	}
	return a.Role.filterTools(a.Dynamic())
}

// SplitModelLevel splits the ":level" thinking suffix off a model spec, as
// an agent's model may carry one ("anthropic/claude-opus-5-5:xhigh").
func SplitModelLevel(spec string) (model, level string) { return splitLevel(spec) }

// MissingAgents are the agents d's tools name (Agent(writer, critic)) that
// defs doesn't define: tasks can't run as them.
func (d *AgentDef) MissingAgents(defs []AgentDef) []string {
	names, _, _ := d.spawns()
	var missing []string
	for _, n := range names {
		if FindAgent(defs, n) == nil {
			missing = append(missing, n)
		}
	}
	return missing
}

// FindAgent is the definition named name among defs, nil if there is none.
func FindAgent(defs []AgentDef, name string) *AgentDef {
	for i := range defs {
		if defs[i].Name == name {
			return &defs[i]
		}
	}
	return nil
}
