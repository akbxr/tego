package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/akbxr/tego/internal/llm"
	"github.com/akbxr/tego/internal/tools"
)

// named is a tool of the given name that does nothing.
type named string

func (n named) Def() llm.Tool                                      { return llm.Tool{Name: string(n)} }
func (named) Run(context.Context, json.RawMessage) (string, error) { return "ok", nil }
func writeTree(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for name, body := range files {
		p := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// allText is every text and tool result of msgs.
func allText(msgs []llm.Message) string {
	var b strings.Builder
	for _, m := range msgs {
		for _, bl := range m.Blocks {
			b.WriteString(bl.Text + bl.Content + "\n")
		}
	}
	return b.String()
}

func answerWith(blocks ...llm.Block) llm.Message {
	stop := "end_turn"
	for _, b := range blocks {
		if b.Type == llm.BlockToolUse {
			stop = "tool_use"
		}
	}
	return llm.Message{Role: llm.RoleAssistant, StopReason: stop, Blocks: blocks}
}

// A subfolder's AGENTS.md reaches the model with the results of the first
// tool call that works there, once, as a message beside them; the session
// folder's own is the system prompt's and is not sent again.
func TestFolderInstructionsOnFirstUse(t *testing.T) {
	root := t.TempDir()
	writeTree(t, root, map[string]string{
		"AGENTS.md":                   "root rules",
		"duel/AGENTS.md":              "Sounds are always checked by the listener.",
		"duel/src/fx/.tego/AGENTS.md": "Effects use the pool.",
		"duel/src/fx/hit.lua":         "x",
		"duel/src/main.lua":           "x",
		"other/readme.md":             "x",
	})
	prov := &recorder{replies: []llm.Message{
		answerWith(call("r0", "read", `{"path":"other/readme.md"}`)),
		answerWith(call("r1", "read", `{"path":"duel/src/main.lua"}`)),
		answerWith(call("r2", "read", `{"path":"`+filepath.Join(root, "duel/src/fx/hit.lua")+`"}`), call("r3", "read", `{"path":"duel/src/main.lua"}`)),
		answerWith(text("done")),
	}}
	a := &Agent{Provider: prov, UI: nopUI{}, Tools: []tools.Tool{named("read")}, Folder: root}
	if err := a.Run(context.Background(), "look"); err != nil {
		t.Fatal(err)
	}
	if len(prov.seen) != 4 {
		t.Fatalf("%d requests", len(prov.seen))
	}
	if got := allText(prov.seen[1]); strings.Contains(got, "folder-instructions") {
		t.Fatalf("a folder without instructions gave some: %s", got)
	}
	second := prov.seen[2]
	last := second[len(second)-1]
	want := `<system-reminder><folder-instructions path="` + filepath.Join(root, "duel/AGENTS.md") + `">`
	if last.Role != llm.RoleUser || !strings.HasPrefix(last.Blocks[0].Text, want) || !strings.Contains(last.Blocks[0].Text, "Sounds are always checked by the listener.") ||
		!strings.Contains(last.Blocks[0].Text, "the folder duel/,") {
		t.Fatalf("after the first read in duel/: %+v", last)
	}
	if prev := second[len(second)-2]; prev.Blocks[0].Type != llm.BlockToolResult || strings.Contains(prev.Blocks[0].Content, "folder-instructions") {
		t.Fatalf("the note is not beside the result: %+v", prev)
	}
	all := allText(prov.seen[3])
	if n := strings.Count(all, "Sounds are always checked"); n != 1 {
		t.Fatalf("duel's instructions given %d times", n)
	}
	if !strings.Contains(all, "Effects use the pool.") || !strings.Contains(all, "the folder duel/src/fx/,") {
		t.Fatalf("the deeper folder's instructions are missing: %s", all)
	}
	if strings.Contains(all, "root rules") {
		t.Fatalf("the session folder's own file was sent: %s", all)
	}
	if got := a.FolderInstructions(); len(got) != 2 {
		t.Fatalf("FolderInstructions %v", got)
	}
}

// A shell command that names a file of the subfolder counts, as does a
// search there; dependency and hidden folders, files outside the session's
// folder and an agent without a folder get nothing.
func TestFolderInstructionsWhere(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	writeTree(t, root, map[string]string{
		"duel/AGENTS.md":                "duel rules",
		"duel/art/render.py":            "x",
		"site/CLAUDE.md":                "site rules",
		"site/index.html":               "x",
		"node_modules/pkg/AGENTS.md":    "not ours",
		"node_modules/pkg/index.js":     "x",
		".cache/thing/AGENTS.md":        "not ours either",
		"duel/node_modules/p/AGENTS.md": "nor this",
		"duel/node_modules/p/index.js":  "x",
		"empty/AGENTS.md":               "  \n",
		"empty/CLAUDE.md":               "claude's stands in",
	})
	writeTree(t, outside, map[string]string{"AGENTS.md": "another project", "a.go": "x"})
	for name, tc := range map[string]struct {
		call llm.Block
		want string
	}{
		"bash cd":         {call("b", "bash", `{"command":"cd duel && python3 art/render.py --out=/tmp/x.png"}`), "duel rules"},
		"bash file":       {call("b", "bash", `{"command":"wc -l 'duel/art/render.py' | tail -1"}`), "duel rules"},
		"bash elsewhere":  {call("b", "bash", `{"command":"git status && ls /tmp"}`), ""},
		"grep":            {call("g", "grep", `{"pattern":"x","path":"site"}`), "site rules"},
		"glob no path":    {call("g", "glob", `{"pattern":"**/*.py"}`), ""},
		"write new file":  {call("w", "write", `{"path":"duel/new/thing.lua","content":"x"}`), "duel rules"},
		"dependency":      {call("r", "read", `{"path":"node_modules/pkg/index.js"}`), ""},
		"nested dep":      {call("r", "read", `{"path":"duel/node_modules/p/index.js"}`), ""},
		"hidden":          {call("r", "read", `{"path":".cache/thing/x"}`), ""},
		"outside":         {call("r", "read", `{"path":"`+filepath.Join(outside, "a.go")+`"}`), ""},
		"url":             {call("r", "read", `{"path":"https://example.com/duel/x"}`), ""},
		"empty AGENTS.md": {call("r", "read", `{"path":"empty/x"}`), "claude's stands in"},
		"mcp tool":        {call("m", "mcp__x__y", `{"path":"duel/art/render.py"}`), ""},
	} {
		a := &Agent{UI: nopUI{}, Folder: root}
		got := a.folderNotes(tc.call)
		if tc.want == "" && got != "" || tc.want != "" && !strings.Contains(got, tc.want) {
			t.Errorf("%s: got %q, want %q", name, got, tc.want)
		}
		for _, bad := range []string{"not ours", "nor this", "another project"} {
			if strings.Contains(got, bad) {
				t.Errorf("%s: passed on %q", name, bad)
			}
		}
	}
	a := &Agent{UI: nopUI{}}
	if got := a.folderNotes(call("r", "read", `{"path":"duel/art/render.py"}`)); got != "" {
		t.Fatalf("an agent without a folder: %q", got)
	}
}

// A compaction carries the instructions over, as the file reads then; a
// resumed conversation that has them doesn't get them again, and a rewind
// that drops them gives them again at the next use.
func TestFolderInstructionsSurvive(t *testing.T) {
	root := t.TempDir()
	rules := filepath.Join(root, "duel/AGENTS.md")
	writeTree(t, root, map[string]string{"duel/AGENTS.md": "old rule", "duel/a.lua": "x"})
	a := &Agent{Provider: &summaryProvider{}, UI: nopUI{}, ContextWindow: 200_000, KeepRecent: 5000, Folder: root}
	a.Messages = toolHistory(20, 1000)
	if note := a.folderNotes(call("r", "read", `{"path":"duel/a.lua"}`)); !strings.Contains(note, "old rule") {
		t.Fatalf("note %q", note)
	}
	a.todos = []Todo{{Content: "one", Status: "in_progress"}}
	writeTree(t, root, map[string]string{"duel/AGENTS.md": "new rule"})
	a.Remember(filepath.Join(root, "AGENTS.md"), "- commits are small")
	if err := a.Compact(context.Background(), ""); err != nil {
		t.Fatal(err)
	}
	sum := a.Messages[0].Blocks[0].Text
	if !strings.Contains(sum, `<folder-instructions path="`+rules+`">`) || !strings.Contains(sum, "new rule") || strings.Contains(sum, "old rule") {
		t.Fatalf("the summary lacks the instructions as they are now: %s", sum)
	}
	if !strings.Contains(sum, "- commits are small") {
		t.Fatalf("the summary lacks the remembered rule: %s", sum)
	}
	if todos := latestTodos(a.Messages); len(todos) != 1 || todos[0].Content != "one" {
		t.Fatalf("the todo list is not read back: %+v", todos)
	}
	if got := a.folderNotes(call("r", "read", `{"path":"duel/a.lua"}`)); got != "" {
		t.Fatalf("given again after the compaction: %q", got)
	}

	// Resumed: the history says what it has.
	b := &Agent{UI: nopUI{}, Folder: root}
	b.SetHistory(a.Messages)
	if got := b.folderNotes(call("r", "read", `{"path":"duel/a.lua"}`)); got != "" {
		t.Fatalf("given again after a resume: %q", got)
	}
	// A history without them (a rewind to before): given again, and the
	// rule remembered in this session is held for the next request.
	a.takeNotes()
	a.SetHistory(toolHistory(2, 10))
	if got := a.folderNotes(call("r", "read", `{"path":"duel/a.lua"}`)); !strings.Contains(got, "new rule") {
		t.Fatalf("not given again after a rewind: %q", got)
	}
	if held := a.takeNotes(); strings.Count(held, "- commits are small") != 1 {
		t.Fatalf("the remembered rule is not held once: %q", held)
	}
	// The file is gone: nothing to carry.
	os.Remove(rules)
	if got := a.carriedNotes(nil); strings.Contains(got, "folder-instructions") {
		t.Fatalf("a deleted file was carried: %q", got)
	}
}

func TestRememberFile(t *testing.T) {
	dir := t.TempDir()
	if got := RememberFile(dir); got != filepath.Join(dir, "AGENTS.md") {
		t.Fatalf("an empty folder: %s", got)
	}
	writeTree(t, dir, map[string]string{"CLAUDE.md": "claude rules"})
	if got := RememberFile(dir); got != filepath.Join(dir, "CLAUDE.md") {
		t.Fatalf("with a CLAUDE.md only: %s", got)
	}
	writeTree(t, dir, map[string]string{"AGENTS.md": "agents rules"})
	if got := RememberFile(dir); got != filepath.Join(dir, "AGENTS.md") {
		t.Fatalf("with both: %s", got)
	}
}

func TestShellWords(t *testing.T) {
	got := strings.Join(shellWords(`cd "duel/art" && FOO=bar python3 render.py --out=renders/a.png $HOME/x *.lua; cat <in.txt | tee -a log`), " ")
	if want := "cd duel/art FOO bar python3 render.py renders/a.png cat in.txt tee log"; got != want {
		t.Fatalf("got  %q\nwant %q", got, want)
	}
}
