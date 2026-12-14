package main

import (
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/akbxr/tego/internal/agent"
	"github.com/akbxr/tego/internal/config"
	"github.com/akbxr/tego/internal/llm"
	"github.com/akbxr/tego/internal/session"
)

// heavySession is a closed session in which n subagents ended, each with
// 150 KB of media no other saw.
func heavySession(t *testing.T, cfg *config.Config, n int) string {
	t.Helper()
	s, err := session.New(cfg.Dir, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	text := func(role llm.Role, s string) llm.Message {
		return llm.Message{Role: role, Blocks: []llm.Block{{Type: llm.BlockText, Text: s}}}
	}
	_ = s.Append(text(llm.RoleUser, "run them"))
	for i := range n {
		shot := fmt.Sprintf("shot%03d", i) + strings.Repeat("Q", 150<<10)
		h := []llm.Message{text(llm.RoleUser, "look"), {Role: llm.RoleAssistant, Blocks: []llm.Block{{Type: llm.BlockImage, MediaType: "image/jpeg", Data: shot}}}}
		if _, err := s.SaveSubagent(fmt.Sprintf("k%d", i), "", 0, nil, h); err != nil {
			t.Fatal(err)
		}
		_ = s.Append(text(llm.RoleAssistant, fmt.Sprintf("%d ran", i)))
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	return s.Path
}

func fileSize(t *testing.T, path string) int64 {
	t.Helper()
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return st.Size()
}

// tego slim leaves out what the subagents past the resumable ones left in
// a session file, says so without doing it under -n, and skips a session
// that is open.
func TestCmdSlim(t *testing.T) {
	cfg := &config.Config{Dir: t.TempDir()}
	path := heavySession(t, cfg, agent.ResumableSubagents+10)
	before := fileSize(t, path)
	if err := cmdSlim(cfg, []string{"-n"}); err != nil || fileSize(t, path) != before {
		t.Fatalf("-n: %v, the file went from %d to %d bytes", err, before, fileSize(t, path))
	}
	if err := cmdSlim(cfg, []string{"--nope"}); err == nil {
		t.Fatal("an unknown flag was taken")
	}

	held, _, err := session.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := cmdSlim(cfg, nil); err != nil || fileSize(t, path) != before {
		t.Fatalf("an open session: %v, the file went from %d to %d bytes", err, before, fileSize(t, path))
	}
	held.Close()

	if err := cmdSlim(cfg, nil); err != nil {
		t.Fatal(err)
	}
	after := fileSize(t, path)
	if after > before/2 {
		t.Fatalf("the file went from %d to %d bytes", before, after)
	}
	s, err := session.Peek(path)
	if err != nil {
		t.Fatal(err)
	}
	recs := s.Subagents()
	if len(recs) != agent.ResumableSubagents || recs[0].Key != "k10" {
		t.Fatalf("%d subagents can be resumed, the first %q", len(recs), recs[0].Key)
	}
	if h, err := s.SubagentHistory(recs[0].ID); err != nil || len(h) != 2 || !strings.HasPrefix(h[1].Blocks[0].Data, "shot010") {
		t.Fatalf("its history: %v", err)
	}
	// By id, too; nothing is left to do.
	id := strings.TrimSuffix(path[strings.LastIndexByte(path, os.PathSeparator)+1:], ".jsonl")
	if err := cmdSlim(cfg, []string{id}); err != nil || fileSize(t, path) != after {
		t.Fatalf("by id: %v", err)
	}
}

// A session is slimmed when it is opened, once it is large and much of it
// is dead weight; not otherwise, and not when the config says no.
func TestSlimOnOpen(t *testing.T) {
	oldFrom, oldDead := slimOpenFrom, slimOpenDead
	t.Cleanup(func() { slimOpenFrom, slimOpenDead = oldFrom, oldDead })
	cfg := &config.Config{Dir: t.TempDir()}
	var said []string
	say := func(format string, a ...any) { said = append(said, fmt.Sprintf(format, a...)) }

	path := heavySession(t, cfg, agent.ResumableSubagents+10)
	before := fileSize(t, path)
	slimOnOpen(cfg, path, say) // far under 64 MB
	if fileSize(t, path) != before || len(said) != 0 {
		t.Fatalf("a small file was slimmed: %q", said)
	}
	slimOpenFrom, slimOpenDead = 1<<20, 512<<10
	off := false
	slimOnOpen(&config.Config{Dir: cfg.Dir, Slim: &off}, path, say)
	if fileSize(t, path) != before || len(said) != 0 {
		t.Fatalf("slimmed with slim_sessions off: %q", said)
	}
	slimOnOpen(cfg, path, say)
	after := fileSize(t, path)
	if after > before/2 || len(said) != 2 || !strings.Contains(said[1], "the records of 10 ended subagents, 10 media files nothing refers to") {
		t.Fatalf("the file went from %d to %d bytes: %q", before, after, said)
	}
	// What is left is what can be resumed: opening again changes nothing.
	said = nil
	slimOnOpen(cfg, path, say)
	if fileSize(t, path) != after || len(said) != 0 {
		t.Fatalf("slimmed again: %q", said)
	}
	if s, _, err := session.Open(path); err != nil {
		t.Fatal(err)
	} else {
		s.Close()
	}
}
