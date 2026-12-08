package agent

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/akbxr/tego/internal/tools"
)

// A subagent can lead subagents of its own when its agent's file asks for
// the task tool ("tools: Agent, Read", or "Agent(writer, critic)" for those
// two only): a lead. It holds a loop of its own, say write, review, fix,
// and reports once, so the rounds stay out of the session's context, where
// every request reads all that came before again.
//
// What keeps that from multiplying work:
//   - only such agents lead: a subagent without a definition, or with one
//     that doesn't name the tool, has no task tool, as before;
//   - there are Depth layers of subagents at most (two: the session's, and
//     theirs), and the last layer has no task tool;
//   - a lead's subagents run in the pool the lead runs in, and it gives up
//     its place there while it waits for them: no more run at once than
//     without leads, and leads that wait leave room for those they wait for;
//   - a lead's tasks run in the foreground, since nothing would read a
//     background task's report once the lead has ended, so its time limit,
//     an interrupt and a cancel reach them;
//   - under a time limit its subagents end a little before it does, in
//     time for their reports to be part of its own.
//
// A lead's subagents are its own to resume while it runs. Once it ends,
// only those that ended with an error are kept (one its time limit cut
// short, which a resumed lead goes on with): resume.go keeps eight per
// agent with their contexts, and eight leads' worth of all of them is too
// much to hold. None is recorded in the session file, so after a restart
// of tego a resumed lead starts new ones from what the old ones reported.

// DefaultSubagentDepth is how many layers of subagents there are below the
// session unless configured: the session's, and those of its leads.
const DefaultSubagentDepth = 2

func (t *TaskTool) depth() int {
	if t.Depth > 0 {
		return t.Depth
	}
	return DefaultSubagentDepth
}

// Leads says whether an agent's file gives it the task tool as a subagent:
// its tools name it (Agent, Task). No tools list means every tool a
// subagent has, which that isn't one of.
func (d *AgentDef) Leads() bool {
	if d == nil {
		return false
	}
	for _, p := range d.Tools {
		base, _, _ := strings.Cut(p, "(")
		if spawnTools[strings.ToLower(strings.TrimSpace(base))] {
			return !toolMatches("task", d.Disallowed, true)
		}
	}
	return false
}

// lastLayerNote tells an agent that leads by its file, and whose
// instructions say so, that here it can't.
const lastLayerNote = "\n\n# No subagents here\nYou run at the last layer of subagents, so you have no task tool: do the work yourself."

// lead gives sub, which runs as def with its tools on env, a task tool of
// its own if def leads and there is a layer below sub. dynamic is the
// session's Dynamic tools, before def took its part of them.
func (t *TaskTool) lead(sub *Agent, def *AgentDef, env *tools.Env, dynamic func() []tools.Tool) {
	if !def.Leads() {
		return
	}
	if sub.depth >= t.depth() {
		sub.System += lastLayerNote
		return
	}
	n := &TaskTool{Parent: sub, System: t.System, Env: env, WebSearch: t.WebSearch, Concurrency: t.Concurrency,
		MaxTurns: t.MaxTurns, MaxTime: t.MaxTime, Watchdog: t.Watchdog, Small: t.Small, Models: t.Models, Agents: t.Agents,
		AnyModel: t.AnyModel, DefaultModel: t.DefaultModel, Depth: t.Depth, as: def, dynamic: dynamic}
	if sub.dir != "" {
		// Its subagents work in its worktree: one of their own would be made
		// from the session's last commit, without what the lead changed.
		n.System += "\n\n# Worktree\nYou work in the git worktree of the agent that started you, at " + sub.dir + ": use paths under it."
	} else {
		n.Isolate = t.Isolate
	}
	if resolve := t.ResolveModel; resolve != nil {
		up := t.Parent
		n.ResolveModel = func(spec string) (SmallModel, error) {
			m, err := resolve(spec)
			if err != nil {
				return m, err
			}
			if m.Provider == nil { // the model of the agent above, which the lead may not run on
				m = SmallModel{Provider: up.Provider, ProviderName: up.ProviderName, Model: up.Model, Window: up.ContextWindow}
			}
			if m.ProviderName == sub.ProviderName && m.Model == sub.Model {
				return SmallModel{}, nil // the lead's own
			}
			return m, nil
		}
	}
	sub.tasks = n
	sub.Tools = append(sub.Tools, n)
}

// leadSubsMax caps the subagents a lead's status keeps of one run.
const leadSubsMax = 16

// keepSubs adds a task call's subagents to those a lead's run had before.
// A run is one piece of work to look at, a draft and its review, where the
// session's own list is its latest call's. Past leadSubsMax the oldest
// that ended go.
func keepSubs(had, started []*SubagentStatus) []*SubagentStatus {
	all := append(had[:len(had):len(had)], started...)
	for i := 0; len(all) > leadSubsMax && i < len(all)-len(started); {
		if s := all[i].State; s == SubDone || s == SubFailed {
			all = append(all[:i:i], all[i+1:]...)
		} else {
			i++
		}
	}
	return all
}

// hold is a subagent's place among those that run at once: a slot of the
// pool its task call runs in. A lead gives it up while its own task calls
// run (yield, back), and its subagents take their places in the same pool.
type hold struct {
	pool  chan struct{}
	mu    sync.Mutex
	held  bool
	waits int // its own task calls in progress
}

// take waits for a slot; false: ctx ended first.
func (h *hold) take(ctx context.Context) bool {
	select {
	case h.pool <- struct{}{}:
	case <-ctx.Done():
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.held || h.waits > 0 { // another of its calls took it back, or began, meanwhile
		<-h.pool
		return true
	}
	h.held = true
	return true
}

// drop gives the slot up for good, if it is held.
func (h *hold) drop() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.held {
		<-h.pool
		h.held = false
	}
}

// yield gives the slot up while a task call of the lead's own runs.
func (h *hold) yield() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.waits++; h.held {
		<-h.pool
		h.held = false
	}
}

// back ends a yield: with no other call of its own in progress the lead
// waits for a slot again, as one that starts does. Not past ctx: a lead
// that was stopped, or whose time is up, ends without one (its report is
// one request more than the pool holds).
func (h *hold) back(ctx context.Context) {
	h.mu.Lock()
	h.waits--
	idle := h.waits == 0
	h.mu.Unlock()
	if idle {
		h.take(ctx)
	}
}

// childEnd is when a task of a lead under a time limit must end: before the
// lead does, by the time a wrap-up takes, so that its report is the lead's
// to use. Zero: the lead has no limit.
func (t *TaskTool) childEnd() time.Time {
	p := t.Parent
	if !p.Subagent || p.timeEnd.IsZero() {
		return time.Time{}
	}
	left := p.timeEnd.Sub(p.now())
	if left <= 0 {
		return p.timeEnd
	}
	return p.timeEnd.Add(-wrapUpTime(left))
}

// timeAllowed is how long this run of a subagent may take: its MaxTime, or
// less under a lead that ends sooner. False: no limit.
func (a *Agent) timeAllowed() (time.Duration, bool) {
	d, ok := a.MaxTime, a.MaxTime > 0
	if !a.endBy.IsZero() {
		if left := max(a.endBy.Sub(a.now()), 0); !ok || left < d {
			d, ok = left, true
		}
	}
	return d, ok
}
