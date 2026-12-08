package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/akbxr/tego/internal/llm"
)

// stopState tracks, within one prompt, what the model has left undone when
// it wants to finish: files changed with no command run since (nearly all
// failed runs in SWE-Marathon never validated their change locally) and an
// unfinished todo list (planning mostly changes where a run stops, Fan et
// al. 2026). Each gets at most one reminder per prompt.
type stopState struct {
	unverified     []string // code files edited since the last bash call, in edit order
	todoRev        int      // todo revision when the prompt started
	todoReminded   bool
	verifyReminded bool
	cutResumes     int // times the prompt went on after the output limit (resumeCut)
	started        time.Time
	shellsReminded bool
	emptyAsked     bool // an empty reply was answered with emptyReplyNote
}

// An empty reply has no text and no tool call: the model ended its turn
// with nothing, or with thinking alone. Taken as an answer, the turn ends
// with nothing said: tego -p prints nothing and exits 0, and a subagent's
// report becomes the last thing it wrote before, a note from the middle of
// its work. (Ten such replies in 16,306 of one user's sessions, five of
// them from Opus 5.5.) So it stays out of the history, and the model is
// asked once to go on or to answer; a second one ends the run with
// ErrEmptyReply, which a person or the agent above can see.

// emptyReplyNote asks again after an empty reply.
const emptyReplyNote = "Your last reply was empty: it had no text and no tool call. If work is left, go on with it. " +
	"If you are done, write your answer now; if your earlier answer stands, say so in one line."

// ErrEmptyReply ends a run whose model twice ended its turn with neither
// text nor a tool call.
var ErrEmptyReply = errors.New("the model ended its turn with no text and no tool call, twice; the empty replies are left out of the conversation")

// emptyReply says whether msg, which has no tool calls, says nothing either.
// A reply the output limit or a full context cut off is not one: those have
// their own way on (resumeCut, compaction).
func emptyReply(msg *llm.Message) bool {
	return msg.StopReason != "max_tokens" && msg.StopReason != llm.StopContextFull && strings.TrimSpace(textOf(msg)) == ""
}

// docExts are files whose edits need no build or test run.
var docExts = map[string]bool{
	".md": true, ".markdown": true, ".mdx": true, ".txt": true, ".rst": true, ".adoc": true, ".org": true,
}

// trackEdits updates the unverified-edit list with one tool round, in call
// order: a successful edit/write of a code file adds it, any bash call (a
// build, a test, a run) clears the list.
func (a *Agent) trackEdits(calls, results []llm.Block) {
	s := &a.stop
	for i, c := range calls {
		switch c.Name {
		case "bash":
			s.unverified = nil
		case "edit", "write":
			if results[i].IsError {
				continue
			}
			var in struct {
				Path string `json:"path"`
			}
			if json.Unmarshal(c.Input, &in) != nil || in.Path == "" || docExts[strings.ToLower(filepath.Ext(in.Path))] {
				continue
			}
			s.unverified = appendUnique(s.unverified, in.Path)
		}
	}
}

func appendUnique(list []string, s string) []string {
	for _, v := range list {
		if v == s {
			return list
		}
	}
	return append(list, s)
}

// stopNudge runs when the model answers without tool calls. It appends at
// most one reminder and reports whether it did (the loop then continues):
// first an open checkpoint, then unfinished todos, then unverified edits.
func (a *Agent) stopNudge() bool {
	if a.needsRewindNudge() {
		return true
	}
	if a.Subagent {
		// A subagent's last text is its report to the parent; a reminder
		// turn would replace it, and the parent verifies the combined work.
		return false
	}
	return a.needsTodoNudge() || a.needsVerifyNudge() || a.needsShellNudge()
}

// needsShellNudge: background shells this prompt started still run. A dev
// server the user will try may stay, but the model says so; the rest
// shouldn't outlive the task.
func (a *Agent) needsShellNudge() bool {
	if a.stop.shellsReminded || a.Shells == nil {
		return false
	}
	// One the answer names (its id or port) was left running on purpose,
	// and the user knows.
	last := a.LastText()
	var running []string
	for _, s := range a.Shells(a.stop.started) {
		if strings.Contains(last, s.ID) || s.Port != "" && strings.Contains(last, s.Port) ||
			len(s.Port) >= 5 && strings.Contains(last, s.Port[1:]) { // "port 3000"; not a bare "80"
			continue
		}
		running = append(running, s.Describe())
	}
	if len(running) == 0 {
		return false
	}
	a.stop.shellsReminded = true
	a.UI.OnInfo("background shells still running: reminding the model")
	a.remind(fmt.Sprintf("Background shells you started are still running: %s. "+
		"Stop each one that is no longer needed with bash_output (kill: true). "+
		"Keep one only if the user needs it running, such as a dev server to try the result, and then tell them it is running and where. "+
		"Reply with one short line; your earlier answer stands, do not repeat it.", strings.Join(running, ", ")))
	return true
}

// needsTodoNudge only fires for a list this prompt worked on: a stale list
// from an earlier prompt must not nag about unrelated questions.
func (a *Agent) needsTodoNudge() bool {
	list, rev := a.TodoState()
	if a.stop.todoReminded || rev == a.stop.todoRev || a.planning() { // a plan's list is meant to stay open
		return false
	}
	// Background tasks still run, and their reports start the next turn:
	// the list is open because the turn waits for them. Reminded here, the
	// model goes on by waiting for them in a task_status call, which costs
	// a request each time it returns.
	if a.Waits != nil && a.Waits() {
		return false
	}
	var open []string
	for _, td := range list {
		if td.Status != "completed" {
			open = append(open, td.Content)
		}
	}
	if len(open) == 0 {
		return false
	}
	a.stop.todoReminded = true
	a.UI.OnInfo("todo list unfinished: reminding the model")
	a.remind(fmt.Sprintf("Your todo list still has %d unfinished item(s): %s. "+
		"Continue with them; if they are done or no longer needed, update the list with the todo tool, then finish. "+
		"If the user asked you to stop here or you are waiting for their answer, reply with one short line; "+
		"your earlier answer stands, do not repeat it.", len(open), quoteList(open, 5)))
	return true
}

func (a *Agent) needsVerifyNudge() bool {
	if a.stop.verifyReminded || len(a.stop.unverified) == 0 {
		return false
	}
	a.stop.verifyReminded = true
	a.UI.OnInfo("edits not verified: asking the model to check them")
	a.remind(fmt.Sprintf("You changed %s and ran no command since. "+
		"Before finishing, verify the change works: build, run the relevant tests, or execute the changed path. "+
		"If verification does not apply, is impossible, or the user asked you not to run anything, reply with one short line saying why; "+
		"your earlier answer stands, do not repeat it.",
		quoteList(a.stop.unverified, 5)))
	return true
}

// Notice tells the model about something the user did outside the
// conversation (e.g. restored files with /undo), before its next request.
func (a *Agent) Notice(text string) { a.remind(text) }

func (a *Agent) remind(text string) {
	a.append(llm.Message{Role: llm.RoleUser, Blocks: []llm.Block{{Type: llm.BlockText,
		Text: "<system-reminder>" + text + "</system-reminder>"}}})
}

// quoteList renders up to max items as "a", "b" and N more.
func quoteList(items []string, max int) string {
	shown := items
	if len(shown) > max {
		shown = shown[:max]
	}
	q := make([]string, len(shown))
	for i, s := range shown {
		q[i] = fmt.Sprintf("%q", s)
	}
	out := strings.Join(q, ", ")
	if n := len(items) - len(shown); n > 0 {
		out += fmt.Sprintf(" and %d more", n)
	}
	return out
}
