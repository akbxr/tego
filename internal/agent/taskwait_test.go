package agent

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/akbxr/tego/internal/tools"
)

// A task_status wait ends with the first task that ends, so its report can
// change what the session does next, and at once when a report already
// waits.
func TestTaskStatusWaitsForTheFirst(t *testing.T) {
	f := newBGFixture(t, 4)
	f.start(t, "Alpha", "pa", "Beta", "pb")
	go func() { time.Sleep(50 * time.Millisecond); f.prov.open("pa") }()
	start := time.Now()
	s := f.taskStatus(t, `{"wait":30}`)
	if !strings.Contains(s, "## t1 Alpha (done)") || !strings.Contains(s, "t2 Beta: running") || time.Since(start) > 5*time.Second {
		t.Fatalf("after %v: %s", time.Since(start), s)
	}
	f.waitDone(t, "t1")

	// A report that waits already: no wait at all.
	f.start(t, "Gamma", "pc")
	f.prov.open("pb")
	f.waitDone(t, "t2")
	start = time.Now()
	s = f.taskStatus(t, `{"wait":30}`)
	if !strings.Contains(s, "## t2 Beta (done)") || strings.Contains(s, "## t3") || time.Since(start) > 5*time.Second {
		t.Fatalf("with a report waiting, after %v: %s", time.Since(start), s)
	}

	// With ids, theirs only.
	go func() { time.Sleep(50 * time.Millisecond); f.prov.open("pc") }()
	if s := f.taskStatus(t, `{"ids":["t3"],"wait":30}`); !strings.Contains(s, "## t3 Gamma (done)") {
		t.Fatalf("wait for t3: %s", s)
	}
	f.waitDone(t, "t3")

	// Nothing runs: nothing to wait for.
	start = time.Now()
	if s := f.taskStatus(t, `{"wait":30}`); time.Since(start) > 5*time.Second || !strings.Contains(s, "report already delivered") {
		t.Fatalf("with none running, after %v: %s", time.Since(start), s)
	}
}

// background belongs to the call, but a model may put it in a task: that
// task then runs in the background, and the call waits for the others.
func TestBackgroundInATask(t *testing.T) {
	f := newBGFixture(t, 4)
	run := func(in string) string {
		t.Helper()
		out, err := f.task.Run(context.Background(), json.RawMessage(in))
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	out := run(`{"tasks":[{"name":"Alpha","prompt":"pa","background":true},{"name":"Beta","prompt":"pb","background":true}]}`)
	if !strings.HasPrefix(out, "Started in the background: t1 Alpha, t2 Beta.") || f.bg.Running() != 2 {
		t.Fatalf("every task its own flag: %s", out)
	}
	f.prov.open("pc") // Gamma's answer is ready: the call waits for it only
	out = run(`{"tasks":[{"name":"Gamma","prompt":"pc"},{"name":"Delta","prompt":"pd","background":true}]}`)
	if !strings.HasPrefix(out, "Started in the background: t3 Delta.") || !strings.Contains(out, "## Gamma (done)\nreport for pc") || strings.Contains(out, "report for pd") {
		t.Fatalf("one of two: %s", out)
	}
	if n := f.bg.Running(); n != 3 {
		t.Fatalf("%d run in the background", n)
	}
	for i, p := range []string{"pa", "pb", "pd"} {
		f.prov.open(p)
		f.waitDone(t, []string{"t1", "t2", "t3"}[i])
	}
}

// One wait goes as long as the prompt cache lasts, less a margin: the
// request after it reads the whole conversation from the cache.
func TestTaskStatusWaitLimit(t *testing.T) {
	short := &TaskStatusTool{BG: &Background{}, Parent: &Agent{}}
	long := &TaskStatusTool{BG: &Background{}, Parent: &Agent{LongCache: true}}
	if short.waitMax() != 270*time.Second || long.waitMax() != 55*time.Minute || (&TaskStatusTool{}).waitMax() != 10*time.Minute {
		t.Fatalf("limits %v %v %v", short.waitMax(), long.waitMax(), (&TaskStatusTool{}).waitMax())
	}
	if d := long.Def().Description; !strings.Contains(d, "until one of them (without ids, of the running ones) ends, up to 3300;") {
		t.Fatalf("description: %s", d)
	}

	f := newBGFixture(t, 2)
	f.status.longest = 60 * time.Millisecond
	f.start(t, "Alpha", "pa")
	s := f.taskStatus(t, `{"wait":600}`)
	if !strings.Contains(s, "Waited 60ms, as long as one wait goes: a longer one would outlast the prompt cache.") || !strings.Contains(s, "t1 Alpha: running") {
		t.Fatalf("a wait past the limit: %s", s)
	}
	// A wait within the limit that runs out says nothing of the limit.
	if s := f.taskStatus(t, `{"wait":0.02}`); strings.Contains(s, "Waited") {
		t.Fatalf("a short wait: %s", s)
	}
	f.prov.open("pa")
	f.waitDone(t, "t1")
}

// Where a report starts the session's next turn, the model is told to end
// its turn rather than hold it open, and a todo list left open while tasks
// run is no reason to remind it: the reminder made it wait in task_status.
func TestWaitingEndsTheTurn(t *testing.T) {
	f := newBGFixture(t, 2)
	if out := f.start(t, "Alpha", "pa"); strings.Contains(out, "end your turn") {
		t.Fatalf("where no report starts a turn: %s", out)
	}
	if d := f.status.Def().Description; strings.Contains(d, "end your turn") || !strings.Contains(d, "use it only when you can't go on without them") {
		t.Fatalf("description: %s", d)
	}
	f.bg.Wakes = true
	if out := f.start(t, "Beta", "pb"); !strings.Contains(out, "With nothing else to do until then, end your turn: a report starts your next one.") {
		t.Fatalf("start: %s", out)
	}
	if d := f.status.Def().Description; !strings.Contains(d, "With nothing else to do, end your turn instead: a report starts your next one.") {
		t.Fatalf("description: %s", d)
	}
	f.prov.open("pa")
	f.waitDone(t, "t1")
	f.prov.open("pb")
	f.waitDone(t, "t2")

	todo := `{"todos":[{"content":"start the writers","status":"completed"},{"content":"review the drafts","status":"in_progress"}]}`
	a := &Agent{Waits: func() bool { return true }}
	a.Tools = []tools.Tool{&TodoTool{Parent: a}}
	runWith(t, a, assistant(call("t1", "todo", todo)), assistant(text("The writers run in the background; I go on when they report.")))
	if r := reminders(a.Messages); len(r) != 0 {
		t.Fatalf("reminded while tasks run: %q", r)
	}
	b := &Agent{Waits: func() bool { return false }}
	b.Tools = []tools.Tool{&TodoTool{Parent: b}}
	runWith(t, b, assistant(call("t1", "todo", todo)), assistant(text("done")), assistant(text("waiting for you")))
	if r := reminders(b.Messages); len(r) != 1 || !strings.Contains(r[0], `"review the drafts"`) {
		t.Fatalf("reminders with nothing running: %q", r)
	}
}
