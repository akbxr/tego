package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/akbxr/tego/internal/llm"
)

// A subagent's time limit (Agent.MaxTime) is how long one run of it may
// take on the clock: a task's "minutes", its agent's maxMinutes, or the
// config's subagent_max_minutes; less under a lead whose own time ends
// sooner (lead.go). The request limit (MaxTurns) doesn't say
// when a subagent ends: one request with a render or a build in it can
// take a second or ten minutes, and an orchestrator's plan is in minutes
// ("cap 20 min"). Like the request limit it ends in a report, not a cut:
// near it the subagent is told to wrap up, and at it the calls still
// running are stopped and its next response is its last.

// errTimeUp is the cause a tool call's context ends with at the limit.
var errTimeUp = errors.New("the subagent's time limit was reached")

// timeLimit is one run's limit; the zero deadline is no limit.
type timeLimit struct {
	max      time.Duration
	deadline time.Time
	warned   bool // told to wrap up
	cut      bool // the limit came while calls ran
}

func (a *Agent) startTimeLimit() *timeLimit {
	l := &timeLimit{}
	if d, ok := a.timeAllowed(); a.Subagent && ok {
		l.max, l.deadline = d, a.now().Add(d)
	}
	a.timeEnd = l.deadline
	return l
}

// wrapUpTime is how long before its limit a subagent is told to wrap up: a
// tenth of the limit, at least a minute (a quarter of a limit under four).
func wrapUpTime(limit time.Duration) time.Duration {
	return max(limit/10, min(time.Minute, limit/4))
}

const timeWrapUpNote = "You have %s left of your time limit of %s. Start wrapping up: finish or undo the change in progress, " +
	"leave nothing half-done, and end with your report; say what is left instead of starting something new. " +
	"Calls still running when the time is up are stopped."

// wrapUp is the warning before the limit, once ("" when it isn't due).
func (l *timeLimit) wrapUp(now time.Time) string {
	if l.deadline.IsZero() || l.warned {
		return ""
	}
	left := l.deadline.Sub(now)
	if left > wrapUpTime(l.max) {
		return ""
	}
	l.warned = true
	return fmt.Sprintf(timeWrapUpNote, fmtLimit(left), fmtLimit(l.max))
}

// last is the note before the last request, once the limit is reached (""
// before that).
func (l *timeLimit) last(now time.Time) string {
	if l.deadline.IsZero() || now.Before(l.deadline) {
		return ""
	}
	note := "You have reached your time limit of " + fmtLimit(l.max) + "."
	if l.cut {
		note += " Calls still running then were stopped."
	}
	return note + " " + lastResponseNote
}

// run runs the tool calls of one response. Under a limit their context
// ends at it, so a command still running then is stopped rather than
// taking the subagent minutes past its limit.
func (l *timeLimit) run(ctx context.Context, calls func(context.Context) []llm.Block) []llm.Block {
	if l.deadline.IsZero() {
		return calls(ctx)
	}
	cctx, cancel := context.WithDeadlineCause(ctx, l.deadline, errTimeUp)
	defer cancel()
	results := calls(cctx)
	if cctx.Err() != nil && ctx.Err() == nil {
		l.cut = true
	}
	return results
}

// timeUp reports a context the time limit ended, not the user.
func timeUp(ctx context.Context) bool {
	return ctx.Err() != nil && errors.Is(context.Cause(ctx), errTimeUp)
}

// fmtLimit is a duration as a limit reads: 20m, 1h30m, 45s.
func fmtLimit(d time.Duration) string {
	if d < time.Second {
		return d.String()
	}
	s := d.Round(time.Second).String()
	if strings.HasSuffix(s, "m0s") {
		s = strings.TrimSuffix(s, "0s")
	}
	if strings.HasSuffix(s, "h0m") {
		s = strings.TrimSuffix(s, "0m")
	}
	return s
}
