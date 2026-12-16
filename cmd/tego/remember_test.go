package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/akbxr/tego/internal/agent"
)

// /remember adds a rule as a line of the project's instruction file (made
// when there is none; the CLAUDE.md read in its place when there is that),
// -g of the one in the tego home, and lists the files without a rule.
func TestRemember(t *testing.T) {
	home, cwd := t.TempDir(), t.TempDir()
	ag := &agent.Agent{Folder: cwd}
	read := func(p string) string {
		data, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	if got := remember(home, cwd, ag, ""); !strings.Contains(got, "No instruction files") || !strings.Contains(got, rememberUsage) {
		t.Fatalf("nothing yet: %q", got)
	}
	project := filepath.Join(cwd, "AGENTS.md")
	if got := remember(home, cwd, ag, "  sounds are checked by the listener "); !strings.Contains(got, "added to ") || !strings.Contains(got, "AGENTS.md") {
		t.Fatalf("reply %q", got)
	}
	if got := read(project); got != "- sounds are checked by the listener\n" {
		t.Fatalf("a new file: %q", got)
	}
	os.WriteFile(project, []byte("# Rules\n\n- one"), 0o644) // no newline at its end
	remember(home, cwd, ag, "two\nwith a second line")
	if got := read(project); got != "# Rules\n\n- one\n- two\n  with a second line\n" {
		t.Fatalf("appended: %q", got)
	}
	remember(home, cwd, ag, "-g everywhere")
	if got := read(filepath.Join(home, "AGENTS.md")); got != "- everywhere\n" {
		t.Fatalf("the global file: %q", got)
	}
	if got := read(project); strings.Contains(got, "everywhere") {
		t.Fatalf("a global rule went to the project: %q", got)
	}
	// A rule that starts with -g's letters is a rule.
	remember(home, cwd, ag, "-global flags are spelled out")
	if got := read(project); !strings.HasSuffix(got, "- -global flags are spelled out\n") {
		t.Fatalf("%q", got)
	}
	list := remember(home, cwd, ag, "")
	if !strings.Contains(list, "Instruction files:") || strings.Count(list, "AGENTS.md (") != 2 {
		t.Fatalf("the list: %q", list)
	}

	// A project that has only a CLAUDE.md keeps being read from it.
	other := t.TempDir()
	os.WriteFile(filepath.Join(other, "CLAUDE.md"), []byte("claude rules\n"), 0o644)
	remember(home, other, &agent.Agent{Folder: other}, "three")
	if got := read(filepath.Join(other, "CLAUDE.md")); got != "claude rules\n- three\n" {
		t.Fatalf("CLAUDE.md: %q", got)
	}
	if _, err := os.Stat(filepath.Join(other, "AGENTS.md")); err == nil {
		t.Fatal("an AGENTS.md was made beside the CLAUDE.md, which hides it")
	}
}
