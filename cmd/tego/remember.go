package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/akbxr/tego/internal/agent"
)

// /remember <rule> adds a rule to the project's instruction file (AGENTS.md
// in the session's folder), /remember -g <rule> to the one for every
// project (AGENTS.md in the tego home). The session it is typed in gets the
// rule with its next request; later sessions read the file. Without a rule
// it lists the instruction files in force.

const rememberUsage = "/remember <rule> adds a rule to this project's AGENTS.md; /remember -g <rule> to the one for every project"

// remember runs /remember for the agent ag working in cwd, and returns
// what to tell the user.
func remember(home, cwd string, ag *agent.Agent, args string) string {
	args = strings.TrimSpace(args)
	global := false
	if rest, ok := strings.CutPrefix(args, "-g"); ok && (rest == "" || rest[0] == ' ' || rest[0] == '\n') {
		global, args = true, strings.TrimSpace(rest)
	}
	if args == "" {
		return instructionList(home, cwd, ag) + "\n" + rememberUsage
	}
	path := agent.RememberFile(cwd)
	if global {
		path = filepath.Join(home, "AGENTS.md")
	}
	rule := "- " + strings.ReplaceAll(args, "\n", "\n  ")
	if err := appendLine(path, rule); err != nil {
		return "not remembered: " + err.Error()
	}
	ag.Remember(path, rule)
	return fmt.Sprintf("added to %s: this session has it from its next request, new sessions from their start", shortHome(path))
}

// appendLine adds line to the file at path as a line of its own, making
// the file and its folder when they are not there.
func appendLine(path, line string) error {
	old, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	text := line + "\n"
	if len(old) > 0 && old[len(old)-1] != '\n' {
		text = "\n" + text
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	if _, err := f.WriteString(text); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// instructionList says which instruction files the session follows: those
// its system prompt would have now, and the subfolders' it got since.
func instructionList(home, cwd string, ag *agent.Agent) string {
	var b strings.Builder
	files := agent.LoadContextFiles(home, cwd)
	if len(files) == 0 {
		b.WriteString("No instruction files for this folder (AGENTS.md here, in a folder above, or in " + shortHome(home) + ").\n")
	} else {
		b.WriteString("Instruction files:\n")
		for _, f := range files {
			fmt.Fprintf(&b, "  %s (%s)\n", shortHome(f.Path), sizeOf(len(f.Content)))
		}
	}
	if sub := ag.FolderInstructions(); len(sub) > 0 {
		b.WriteString("Of subfolders worked in during this conversation:\n")
		for _, p := range sub {
			b.WriteString("  " + shortHome(p) + "\n")
		}
	} else {
		b.WriteString("A subfolder's AGENTS.md is passed on when the agent first works in it.\n")
	}
	return strings.TrimRight(b.String(), "\n")
}

func sizeOf(n int) string {
	if n < 1024 {
		return fmt.Sprintf("%d B", n)
	}
	return fmt.Sprintf("%.1f KB", float64(n)/1024)
}
