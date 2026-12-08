package agent

import (
	"os/exec"
	"regexp"
	"strings"
	"testing"

	"github.com/akbxr/tego/internal/llm"
	"github.com/akbxr/tego/internal/session"
)

func envNotes(msgs []llm.Message) []string {
	var out []string
	for _, m := range msgs {
		for _, b := range m.Blocks {
			if strings.HasPrefix(b.Text, envPrefix) {
				out = append(out, b.Text)
			}
		}
	}
	return out
}

func TestSystemPromptModes(t *testing.T) {
	dir := t.TempDir()
	for mode, want := range map[PromptMode][2]bool{ // {headless note, subagent note}
		Interactive:  {false, false},
		Headless:     {true, false},
		SubagentMode: {false, true},
	} {
		p := SystemPrompt(dir, nil, nil, mode)
		if got := [2]bool{strings.Contains(p, "# Non-interactive run"), strings.Contains(p, "# Subagent")}; got != want {
			t.Errorf("mode %d: notes %v, want %v", mode, got, want)
		}
	}
}

// A verify skill gets a line saying to follow it before a change is done.
func TestVerifySkillLine(t *testing.T) {
	skills := []Skill{{Name: "lint", Description: "d", Path: "/l"}, {Name: "verify", Description: "boot the app", Path: "/v"}}
	p := SystemPrompt(t.TempDir(), nil, skills, Interactive)
	if !strings.Contains(p, "The skill verify says how this project checks a change end to end. Before you report a change done or commit it, read and follow it.") {
		t.Fatalf("no verify line:\n%s", p)
	}
	skills = append(skills, Skill{Name: "Verify-web", Path: "/w"})
	if p := SystemPrompt(t.TempDir(), nil, skills, Interactive); !strings.Contains(p, "The skills verify, Verify-web say") {
		t.Fatal("two verify skills")
	}
	if p := SystemPrompt(t.TempDir(), nil, skills[:1], Interactive); strings.Contains(p, "checks a change end to end") || isVerifySkill("verifyx") {
		t.Fatal("a line without a verify skill")
	}
}

func TestSystemPromptIsStable(t *testing.T) {
	p := SystemPrompt(t.TempDir(), nil, nil, Interactive)
	if strings.Contains(p, "Date:") || strings.Contains(p, "branch") {
		t.Fatalf("volatile facts in the system prompt:\n%s", p)
	}
}

func TestFindTools(t *testing.T) {
	on := func(names ...string) func(string) (string, error) {
		return func(n string) (string, error) {
			for _, m := range names {
				if m == n {
					return "/bin/" + n, nil
				}
			}
			return "", exec.ErrNotFound
		}
	}
	for _, c := range []struct {
		have []string
		want string
	}{
		{[]string{"go", "python3", "uv"}, "python3, uv, go (no `python`: use python3)"},
		{[]string{"python", "python3", "node"}, "python3, python, node"},
		{[]string{"node", "bun"}, "node, bun"},
		{nil, ""},
	} {
		if got := findTools(on(c.have...)); got != c.want {
			t.Errorf("%v: %q, want %q", c.have, got, c.want)
		}
	}
	// The section lists what this machine has, once.
	p := SystemPrompt(t.TempDir(), nil, nil, Interactive)
	if tools := pathTools(); tools != "" && !strings.Contains(p, "- On PATH: "+tools+"\n") {
		t.Fatalf("tools line missing:\n%s", p)
	}
}

func TestEnvReportedWhenItChanges(t *testing.T) {
	env := "today is 2026-10-14 (Wednesday); git branch: main."
	a := &Agent{Env: func() string { return env }}
	runWith(t, a, assistant(text("one")))
	runWith(t, a, assistant(text("two"))) // unchanged: not repeated
	if n := envNotes(a.Messages); len(n) != 1 {
		t.Fatalf("notes %q", n)
	}
	if session.FirstPrompt(a.Messages, 50) != "do it" {
		t.Fatalf("first prompt %q", session.FirstPrompt(a.Messages, 50))
	}
	env = "today is 2026-10-15 (Thursday); git branch: feature."
	runWith(t, a, assistant(text("three")))
	if n := envNotes(a.Messages); len(n) != 2 || !strings.Contains(n[1], "feature") {
		t.Fatalf("notes after a change %q", n)
	}
	// A resumed session knows what it last reported.
	b := &Agent{Env: func() string { return env }}
	b.SetHistory(a.Messages)
	runWith(t, b, assistant(text("four")))
	if n := envNotes(b.Messages); len(n) != 2 {
		t.Fatalf("notes after resume %q", n)
	}
}

func TestGitBranchWithoutCommits(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	dir := t.TempDir()
	if out, err := exec.Command("git", "-C", dir, "init", "-q", "-b", "feature-x").CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	if b := gitBranch(dir); b != "feature-x" {
		t.Fatalf("branch %q", b)
	}
	// The date, the clock and the branch.
	if n := EnvNote(dir); !regexp.MustCompile(`^today is \d{4}-\d\d-\d\d \(\w+\), \d\d:\d\d \S+; git branch: feature-x\.$`).MatchString(n) {
		t.Fatalf("note %q", n)
	}
	if gitBranch(t.TempDir()) != "" {
		t.Fatal("branch outside a repository")
	}
}
