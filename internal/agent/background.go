package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/akbxr/tego/internal/llm"
	"github.com/akbxr/tego/internal/tools"
)

// Background runs the tasks of task calls with "background": true. The
// call returns at once; the subagents go on while the session does, and
// each report comes back once: in a notice before the session's next
// request (Notice), from task_status, or, when the session is idle, in a
// turn of its own the UI starts on OnDone (Take).
type Background struct {
	// OnDone is called on a task's goroutine when it ends (not when Reset or
	// Close stopped it).
	OnDone func(id string)
	// Wakes says that the report of a task that ends while the session is
	// idle starts a turn (the terminal, tego -p), so the model is told to
	// end its turn rather than hold it open in a task_status wait. False
	// where a report waits for the user's next prompt (tego acp).
	Wakes bool

	mu     sync.Mutex
	ctx    context.Context
	cancel context.CancelFunc
	slots  chan struct{} // the tasks running at once, across calls
	tasks  []*bgTask     // oldest first
	next   int           // the last id's number
	wg     sync.WaitGroup
	change chan struct{} // closed and replaced when a task ends
}

type bgTask struct {
	id     string
	prompt string
	st     *SubagentStatus
	status string // set when it ends: "done", "failed: …"
	report string
	parent *Agent
	cancel context.CancelFunc
	unlink func() bool // ends Close's hold on one a task call ran first (adopt)
	job    bool        // a tool's work (StartJob), not a subagent: it takes no messages

	ended     bool
	delivered bool // its report was handed to the session
	dropped   bool // stopped by Reset or Close: nobody wants its report
}

// bgKeep caps the ended tasks kept for task_status and /tasks.
const bgKeep = 30

// start runs the tasks of one call in the background and says so.
func (b *Background) start(t *TaskTool, specs []taskSpec, defs []*AgentDef, models []taskModel, states []*SubagentStatus) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.initLocked()
	if b.slots == nil {
		b.slots = make(chan struct{}, t.concurrency())
	}
	started := make([]string, len(specs))
	for i, spec := range specs {
		id := b.newIDLocked(t.Parent)
		states[i].ID = id
		ctx, cancel := context.WithCancel(b.ctx)
		bt := &bgTask{id: id, prompt: spec.Prompt, st: states[i], parent: t.Parent, cancel: cancel}
		b.tasks = append(b.tasks, bt)
		started[i] = id + " " + spec.Name
		if spec.was != "" { // which one this is, under its new name and id
			started[i] += " (the resumed " + spec.was + ")"
		}
		b.wg.Add(1)
		go func() {
			defer b.wg.Done()
			defer cancel()
			status, report := t.runOne(ctx, spec, defs[i], models[i], states[i], b.slots, true)
			b.finish(bt, status, report)
		}()
	}
	b.pruneLocked()
	msg := fmt.Sprintf("Started in the background: %s. You and the user can go on; each report comes in a message when its task ends "+
		"(task_status checks, waits for, messages or cancels them). Don't do their work yourself meanwhile.", strings.Join(started, ", "))
	if b.Wakes {
		msg += " With nothing else to do until then, end your turn: a report starts your next one."
	}
	return msg
}

func (b *Background) initLocked() {
	if b.ctx == nil {
		b.ctx, b.cancel = context.WithCancel(context.Background())
	}
	if b.change == nil {
		b.change = make(chan struct{})
	}
}

// newIDLocked numbers a new task.
func (b *Background) newIDLocked(parent *Agent) string {
	b.next++
	id := fmt.Sprintf("t%d", b.next)
	for parent.endedID(id) { // one restored from the session file has it
		b.next++
		id = fmt.Sprintf("t%d", b.next)
	}
	return id
}

// Jobs lets parent's tools run work as background tasks (StartJob).
func (b *Background) Jobs(parent *Agent) tools.Jobs { return bgJobs{b, parent} }

type bgJobs struct {
	b      *Background
	parent *Agent
}

func (j bgJobs) Start(name, desc string, run func(ctx context.Context, progress func(string)) (string, error)) string {
	return j.b.StartJob(j.parent, name, desc, run)
}

// jobLogMax caps the progress lines kept of a job.
const jobLogMax = 50

// StartJob runs a tool's work (an MCP server's task) as a background task
// of parent's session and returns its id: task_status and /tasks show it,
// and its report comes as a background subagent's does. progress sets
// what it is doing (its last line).
func (b *Background) StartJob(parent *Agent, name, desc string, run func(ctx context.Context, progress func(string)) (string, error)) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.initLocked()
	id := b.newIDLocked(parent)
	st := &SubagentStatus{Name: name, Prompt: desc, ID: id, State: SubRunning, Started: time.Now()}
	ctx, cancel := context.WithCancel(b.ctx)
	bt := &bgTask{id: id, prompt: desc, st: st, parent: parent, cancel: cancel, job: true}
	b.tasks = append(b.tasks, bt)
	b.wg.Add(1)
	go func() {
		defer b.wg.Done()
		defer cancel()
		progress := func(s string) {
			s = strings.TrimSpace(s)
			if s == "" {
				return
			}
			parent.setSub(st, func(st *SubagentStatus) {
				st.Last = s
				if st.Log = append(st.Log, s); len(st.Log) > jobLogMax {
					st.Log = st.Log[len(st.Log)-jobLogMax:]
				}
			})
		}
		report, err := run(ctx, progress)
		status, state := "done", SubDone
		switch {
		case err != nil && ctx.Err() != nil:
			status, state = "cancelled", SubFailed
		case err != nil:
			status, state = "failed: "+firstSentence(err.Error(), 200), SubFailed
		}
		if err != nil {
			report = strings.TrimSpace(report + "\n" + err.Error())
		}
		parent.setSub(st, func(st *SubagentStatus) {
			st.State, st.Ended, st.Text = state, time.Now(), firstSentence(report, 2000)
			if err != nil {
				st.Err = err.Error()
			}
		})
		b.finish(bt, status, report)
	}()
	b.pruneLocked()
	return id
}

// isJob reports whether id is a tool's work (StartJob).
func (b *Background) isJob(id string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	bt := b.findLocked(id)
	return bt != nil && bt.job
}

// adopt makes a subagent a task call runs a background task, once a
// message ended the call's wait (handover.go): cancel stops it. Close and
// Reset stop it too, and its end must be told with adoptedDone.
func (b *Background) adopt(parent *Agent, prompt string, st *SubagentStatus, cancel context.CancelFunc) *bgTask {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.initLocked()
	id := b.newIDLocked(parent)
	parent.setSub(st, func(s *SubagentStatus) { s.ID = id })
	bt := &bgTask{id: id, prompt: prompt, st: st, parent: parent, cancel: cancel, unlink: context.AfterFunc(b.ctx, cancel)}
	b.tasks = append(b.tasks, bt)
	b.wg.Add(1)
	b.pruneLocked()
	return bt
}

// adoptedDone ends an adopted task with its status and report.
func (b *Background) adoptedDone(bt *bgTask, status, report string) {
	bt.unlink()
	b.finish(bt, status, report)
	b.wg.Done()
}

func (b *Background) finish(bt *bgTask, status, report string) {
	b.mu.Lock()
	bt.ended, bt.status, bt.report = true, status, report
	close(b.change)
	b.change = make(chan struct{})
	notify := !bt.dropped && b.OnDone != nil
	b.mu.Unlock()
	if notify {
		b.OnDone(bt.id)
	}
}

// pruneLocked forgets the oldest ended tasks past bgKeep.
func (b *Background) pruneLocked() {
	extra := len(b.tasks) - bgKeep
	if extra <= 0 {
		return
	}
	kept := b.tasks[:0]
	for _, bt := range b.tasks {
		if extra > 0 && bt.ended && (bt.delivered || bt.dropped) {
			extra--
			continue
		}
		kept = append(kept, bt)
	}
	b.tasks = kept
}

// section is an ended task's report as the session gets it.
func (bt *bgTask) section() string {
	prompt := strings.Join(strings.Fields(bt.prompt), " ")
	if r := []rune(prompt); len(r) > 200 {
		prompt = string(r[:200]) + "…"
	}
	label := "Task"
	if bt.job {
		label = "Call"
	}
	s := fmt.Sprintf("## %s %s (%s)\n%s: %s", bt.id, bt.st.Name, bt.status, label, prompt)
	if bt.report != "" {
		s += "\n\n" + bt.report
	}
	// How long it ran: the session was not there to see, and plans the next
	// tasks' time by it.
	if st := bt.st; !st.Started.IsZero() && !st.Ended.IsZero() {
		took := fmtLimit(st.Ended.Sub(st.Started))
		if st.Limit > 0 {
			took += " of its " + fmtLimit(st.Limit)
		}
		s += "\n\n[took " + took + "]"
	}
	return s
}

// takeLocked hands over the reports not delivered yet.
func (b *Background) takeLocked() []string {
	var out []string
	for _, bt := range b.tasks {
		if bt.ended && !bt.delivered && !bt.dropped {
			bt.delivered = true
			out = append(out, bt.section())
		}
	}
	return out
}

// Take returns the reports of the tasks that ended and were not delivered
// yet, as a message for the session ("" if none), and marks them delivered.
func (b *Background) Take() string {
	if b == nil {
		return ""
	}
	b.mu.Lock()
	jobs := false
	for _, bt := range b.tasks {
		jobs = jobs || bt.job && bt.ended && !bt.delivered && !bt.dropped
	}
	reports := b.takeLocked()
	b.mu.Unlock()
	if len(reports) == 0 {
		return ""
	}
	from := "from subagents, not the user"
	if jobs {
		from = "from subagents and MCP servers, not the user"
	}
	return "Background tasks you started ended. Their reports (" + from + "):\n\n" + strings.Join(reports, "\n\n")
}

// Notice is Take for Agent.Notices.
func (b *Background) Notice() string { return b.Take() }

// Pending reports whether a report waits for delivery.
func (b *Background) Pending() bool {
	if b == nil {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, bt := range b.tasks {
		if bt.ended && !bt.delivered && !bt.dropped {
			return true
		}
	}
	return false
}

// Running counts the tasks queued or running.
func (b *Background) Running() int {
	if b == nil {
		return 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	n := 0
	for _, bt := range b.tasks {
		if !bt.ended {
			n++
		}
	}
	return n
}

// Statuses returns a copy of the tasks' states, oldest first.
func (b *Background) Statuses() []SubagentStatus {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]SubagentStatus, 0, len(b.tasks))
	for _, bt := range b.tasks {
		bt.parent.subMu.Lock()
		s := bt.st.snapshot()
		bt.parent.subMu.Unlock()
		out = append(out, s)
	}
	return out
}

// Wait waits until the tasks in ids (none: all that run now) ended, d
// passed (<= 0: no limit) or ctx is done.
func (b *Background) Wait(ctx context.Context, ids []string, d time.Duration) error {
	if b == nil {
		return nil
	}
	var timeout <-chan time.Time
	if d > 0 {
		tm := time.NewTimer(d)
		defer tm.Stop()
		timeout = tm.C
	}
	for {
		b.mu.Lock()
		waiting := false
		for _, bt := range b.tasks {
			if !bt.ended && (len(ids) == 0 || contains(ids, bt.id)) {
				waiting = true
			}
		}
		change := b.change
		b.mu.Unlock()
		if !waiting {
			return nil
		}
		select {
		case <-change:
		case <-timeout:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		case <-tools.Wake(ctx):
			return nil
		}
	}
}

// WaitAny waits until one of the tasks in ids (none: of all) has a report
// to hand over, none of them runs any more, d passed (<= 0: no limit) or
// ctx is done. A report that already waits ends it at once.
func (b *Background) WaitAny(ctx context.Context, ids []string, d time.Duration) error {
	if b == nil {
		return nil
	}
	var timeout <-chan time.Time
	if d > 0 {
		tm := time.NewTimer(d)
		defer tm.Stop()
		timeout = tm.C
	}
	for {
		b.mu.Lock()
		ready, running := false, false
		for _, bt := range b.tasks {
			switch {
			case len(ids) > 0 && !contains(ids, bt.id):
			case !bt.ended:
				running = true
			case !bt.delivered && !bt.dropped:
				ready = true
			}
		}
		change := b.change
		b.mu.Unlock()
		if ready || !running {
			return nil
		}
		select {
		case <-change:
		case <-timeout:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		case <-tools.Wake(ctx):
			return nil
		}
	}
}

// Cancel stops the tasks in ids that still run; their reports say so.
// unknown are the ids of no task.
func (b *Background) Cancel(ids []string) (stopped int, unknown []string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, id := range ids {
		bt := b.findLocked(id)
		switch {
		case bt == nil:
			unknown = append(unknown, id)
		case !bt.ended:
			bt.cancel()
			stopped++
		}
	}
	return stopped, unknown
}

// Send gives text to the running tasks in ids.
func (b *Background) Send(ids []string, text string) (sent, ended, unknown []string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, id := range ids {
		bt := b.findLocked(id)
		if bt == nil {
			unknown = append(unknown, id)
			continue
		}
		bt.parent.subMu.Lock()
		in := bt.st.inbox
		bt.parent.subMu.Unlock()
		if !bt.ended && in != nil && in.send(text) {
			sent = append(sent, id)
		} else {
			ended = append(ended, id)
		}
	}
	return sent, ended, unknown
}

// Tell gives text from the user to the running task id; false if it isn't
// running.
func (b *Background) Tell(id, text string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	bt := b.findLocked(id)
	if bt == nil || bt.ended {
		return false
	}
	bt.parent.subMu.Lock()
	in := bt.st.inbox
	bt.parent.subMu.Unlock()
	return in != nil && in.tell(text)
}

// Stop stops the task id for the user: no report, no OnDone. False if it
// isn't running (it ended meanwhile, or there is no such task).
func (b *Background) Stop(id string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	bt := b.findLocked(id)
	if bt == nil || bt.ended {
		return false
	}
	bt.dropped = true
	bt.cancel()
	return true
}

func (b *Background) findLocked(id string) *bgTask {
	for _, bt := range b.tasks {
		if bt.id == id {
			return bt
		}
	}
	return nil
}

// Reset stops the running tasks and forgets them all, for a new session.
// It returns how many it stopped.
func (b *Background) Reset() int {
	n := b.Close(10 * time.Second)
	if b != nil {
		b.mu.Lock()
		b.tasks, b.ctx, b.cancel = nil, nil, nil
		b.mu.Unlock()
	}
	return n
}

// Close stops the running tasks, drops their reports and waits up to d for
// them to clean up (worktrees). It returns how many it stopped.
func (b *Background) Close(d time.Duration) int {
	if b == nil {
		return 0
	}
	b.mu.Lock()
	n := 0
	for _, bt := range b.tasks {
		if !bt.ended {
			bt.dropped = true
			n++
		}
	}
	if b.cancel != nil {
		b.cancel()
	}
	b.mu.Unlock()
	done := make(chan struct{})
	go func() { b.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(d):
	}
	return n
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// TaskStatusTool checks on, waits for and cancels background tasks.
type TaskStatusTool struct {
	BG *Background
	// Parent is the session's agent, whose prompt cache a wait must not
	// outlast; nil: waits go up to taskWaitMax.
	Parent  *Agent
	longest time.Duration // tests: waitMax
}

// taskWaitMax caps one task_status wait where the cache's life is unknown.
const taskWaitMax = 10 * time.Minute

// waitMax is the longest one wait goes: a little less than the prompt
// cache lasts (55 minutes of an hour, 4.5 of 5). The request after a wait
// reads the whole conversation again; past the cache's life it pays full
// price for it, which for a long session is more than the requests a
// shorter wait adds.
func (t *TaskStatusTool) waitMax() time.Duration {
	if t.longest > 0 {
		return t.longest
	}
	if t.Parent == nil {
		return taskWaitMax
	}
	ttl := t.Parent.cacheTTL()
	return ttl - max(ttl/12, 30*time.Second)
}

func (t *TaskStatusTool) Def() llm.Tool {
	when := "use it only when you can't go on without them. "
	if t.BG != nil && t.BG.Wakes {
		when = "a wait holds your turn open and costs a request each time it returns, so use it only when your turn has to go on right after. " +
			"With nothing else to do, end your turn instead: a report starts your next one. "
	}
	return llm.Tool{
		Name: "task_status",
		Description: "Check on the background tasks (task with background: true): their state, and the reports of those that ended and you haven't seen. " +
			fmt.Sprintf("Without ids, all of this session's. wait: seconds to wait until one of them (without ids, of the running ones) ends, up to %d; ", int(t.waitMax()/time.Second)) + when +
			"cancel: true stops the tasks in ids. " +
			"message: sends text to the running tasks in ids, which read it before their next request: to correct or narrow a task without stopping it and losing its work.",
		Schema: json.RawMessage(`{"type":"object","properties":{"ids":{"type":"array","items":{"type":"string"},"description":"task ids, like t1"},` +
			`"wait":{"type":"number","description":"seconds to wait until one of them ends"},"cancel":{"type":"boolean","description":"stop the tasks in ids"},` +
			`"message":{"type":"string","description":"text for the running tasks in ids"}}}`),
	}
}

func (t *TaskStatusTool) Run(ctx context.Context, input json.RawMessage) (string, error) {
	var in struct {
		IDs     []string `json:"ids"`
		Wait    float64  `json:"wait"`
		Cancel  bool     `json:"cancel"`
		Message string   `json:"message"`
	}
	if len(input) > 0 {
		if err := json.Unmarshal(input, &in); err != nil {
			return "", err
		}
	}
	b := t.BG
	var head []string
	woken := false
	if msg := strings.TrimSpace(in.Message); msg != "" {
		if len(in.IDs) == 0 || in.Cancel {
			return "", errors.New("message needs ids, and goes without cancel")
		}
		for _, id := range in.IDs {
			if b.isJob(id) {
				return "", fmt.Errorf("%s is a tool's work (an MCP server's task), which takes no messages", id)
			}
		}
		sent, ended, unknown := b.Send(in.IDs, msg)
		if len(unknown) > 0 {
			return "", fmt.Errorf("no background task %s", strings.Join(unknown, ", "))
		}
		if len(sent) > 0 {
			head = append(head, "Sent to "+strings.Join(sent, ", ")+": they read it before their next request.")
		}
		if len(ended) > 0 {
			head = append(head, "Not sent to "+strings.Join(ended, ", ")+": ended (resume it with task to go on).")
		}
	}
	if in.Cancel {
		if len(in.IDs) == 0 {
			return "", errors.New("cancel needs ids")
		}
		n, unknown := b.Cancel(in.IDs)
		if len(unknown) > 0 {
			return "", fmt.Errorf("no background task %s", strings.Join(unknown, ", "))
		}
		head = append(head, fmt.Sprintf("Stopped %d task(s).", n))
		_ = b.Wait(ctx, in.IDs, 10*time.Second) // let them end, so their state shows
	} else if in.Wait > 0 {
		d, longest := time.Duration(in.Wait*float64(time.Second)), t.waitMax()
		if err := b.WaitAny(ctx, in.IDs, min(d, longest)); err != nil {
			return "", err
		}
		woken = tools.Woken(ctx)
		if d > longest && !woken && !b.Pending() && b.running(in.IDs) {
			head = append(head, fmt.Sprintf("Waited %s, as long as one wait goes: a longer one would outlast the prompt cache.", fmtLimit(longest)))
		}
	}
	b.mu.Lock()
	var rows []string
	for _, bt := range b.tasks {
		if len(in.IDs) > 0 && !contains(in.IDs, bt.id) {
			continue
		}
		rows = append(rows, bt.rowLocked())
	}
	var reports []string
	for _, bt := range b.tasks {
		if (len(in.IDs) == 0 || contains(in.IDs, bt.id)) && bt.ended && !bt.delivered && !bt.dropped {
			bt.delivered = true
			reports = append(reports, bt.section())
		}
	}
	b.mu.Unlock()
	if len(in.IDs) > 0 && len(rows) < len(in.IDs) {
		var unknown []string
		for _, id := range in.IDs {
			found := false
			for _, r := range rows {
				found = found || strings.HasPrefix(r, id+" ")
			}
			if !found {
				unknown = append(unknown, id)
			}
		}
		return "", fmt.Errorf("no background task %s", strings.Join(unknown, ", "))
	}
	if len(rows) == 0 {
		return "No background tasks in this session.", nil
	}
	out := strings.Join(append(head, rows...), "\n")
	if len(reports) > 0 {
		out += "\n\n" + strings.Join(reports, "\n\n")
	}
	if woken && b.running(in.IDs) {
		out += "\n\n" + tools.WokenNote
	}
	return out, nil
}

// rowLocked is one line of task_status: "t1 Name: running · 1m12s · 14
// tools · last: grep foo". Under a lead that runs, a line for each of its
// own subagents follows.
func (bt *bgTask) rowLocked() string {
	bt.parent.subMu.Lock()
	s := *bt.st
	var kids []SubagentStatus
	if s.kids != nil {
		kids = s.kids()
	}
	bt.parent.subMu.Unlock()
	state := s.State
	if bt.ended {
		state = bt.status
	}
	parts := s.progress(state, bt.ended)
	switch {
	case bt.ended && bt.delivered:
		parts = append(parts, "report already delivered")
	case bt.ended && bt.dropped:
		parts = append(parts, "stopped")
	}
	return bt.id + " " + s.Name + ": " + strings.Join(parts, " · ") + ownRows(kids, "  ")
}

// progress is what task_status says of a subagent: its state, how long it
// has run (of its limit), its tool calls and, while it runs, the last.
func (s *SubagentStatus) progress(state string, ended bool) []string {
	parts := []string{state}
	if !s.Started.IsZero() {
		end := s.Ended
		if end.IsZero() {
			end = time.Now()
		}
		took := end.Sub(s.Started).Round(time.Second).String()
		if s.Limit > 0 && !ended {
			took += " of " + fmtLimit(s.Limit)
		}
		parts = append(parts, took)
	}
	if s.Tools > 0 {
		parts = append(parts, fmt.Sprintf("%d tool calls", s.Tools))
	}
	if !ended && s.Last != "" {
		parts = append(parts, "last: "+s.Last)
	}
	return parts
}

// ownRows are the lines of a lead's own subagents under indent: one for
// each that runs or waits to, and one for those of its run that ended.
func ownRows(kids []SubagentStatus, indent string) string {
	var b strings.Builder
	var ended []string
	for _, k := range kids {
		switch k.State {
		case SubDone:
			ended = append(ended, k.Name+" (done)")
		case SubFailed:
			ended = append(ended, k.Name+" (failed: "+firstSentence(k.Err, 80)+")")
		default:
			b.WriteString("\n" + indent + "└ " + k.Name + ": " + strings.Join(k.progress(k.State, false), " · "))
			b.WriteString(ownRows(k.Subs, indent+"  "))
		}
	}
	if len(ended) > 0 {
		b.WriteString("\n" + indent + "└ ended: " + strings.Join(ended, ", "))
	}
	return b.String()
}

// running reports whether any task in ids (all without ids) still runs.
func (b *Background) running(ids []string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, bt := range b.tasks {
		if !bt.ended && (len(ids) == 0 || contains(ids, bt.id)) {
			return true
		}
	}
	return false
}
