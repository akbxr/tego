package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/akbxr/tego/internal/acp"
	"github.com/akbxr/tego/internal/agent"
	"github.com/akbxr/tego/internal/llm"
	"github.com/akbxr/tego/internal/mcp"
	"github.com/akbxr/tego/internal/stats"
)

// Slash commands in an editor: those of the terminal that make sense
// there, and the extensions'. Session handling (new, resume, fork, rewind)
// is the editor's, and login needs a terminal.

type acpCommand struct {
	name, help, hint string
	run              func(sess *acpSession, ctx context.Context, args string) slashResult
}

// slashResult is what a command does: text to show, a prompt to run in its
// place, or a job to run as the turn.
type slashResult struct {
	reply  string
	prompt string
	job    func(context.Context) error
	// newCommands: the commands on offer changed; the editor is told.
	newCommands bool
}

var acpCommands = []acpCommand{
	{"help", "Show the commands", "", nil}, // in slash: it lists this table
	{"compact", "Summarise the conversation to free context", "what to keep (optional)",
		func(sess *acpSession, _ context.Context, args string) slashResult {
			return slashResult{job: func(ctx context.Context) error { return sess.ag.Compact(ctx, args) }}
		}},
	{"retry", "Run the model again on the conversation (after an error)", "",
		func(sess *acpSession, _ context.Context, _ string) slashResult {
			return slashResult{job: sess.ag.Continue}
		}},
	{"goal", "Work toward a condition until a check after each turn finds it holds; /goal shows how it goes, /goal clear ends it", "condition",
		func(sess *acpSession, _ context.Context, args string) slashResult {
			reply, prompt := sess.app.goalCommand(args)
			if prompt == "" {
				return slashResult{reply: reply}
			}
			sess.app.dim("%s", reply)
			return slashResult{prompt: prompt}
		}},
	{"plan", "Plan mode on or off; with a prompt, plan it now", "prompt (optional)",
		func(sess *acpSession, _ context.Context, args string) slashResult {
			if args == "" {
				on := !sess.plan.Load()
				sess.plan.Store(on)
				sess.notifyMode()
				if on {
					return slashResult{reply: "Plan mode on: the agent investigates and proposes, and changes nothing."}
				}
				return slashResult{reply: "Plan mode off."}
			}
			sess.plan.Store(true)
			sess.notifyMode()
			return slashResult{prompt: args}
		}},
	{"permissions", "Which tool calls ask first: yolo, edits or ask", "yolo | edits | ask",
		func(sess *acpSession, _ context.Context, args string) slashResult {
			if args == "" {
				return slashResult{reply: "Permission mode: `" + sess.ag.Perms.Mode() + "` (yolo, edits or ask)."}
			}
			if !agent.ValidPermission(args) {
				return slashResult{reply: "Unknown mode `" + args + "`: use yolo, edits or ask."}
			}
			sess.plan.Store(false)
			sess.ag.Perms.SetMode(args)
			sess.notifyMode()
			return slashResult{reply: "Permission mode: `" + args + "`."}
		}},
	{"model", "Show or switch the model", "provider/model",
		func(sess *acpSession, _ context.Context, args string) slashResult {
			if args != "" {
				if err := sess.app.setModel(args); err != nil {
					return slashResult{reply: "Could not switch: " + err.Error()}
				}
				sess.notify(acp.ConfigOptionUpdate{SessionUpdate: "config_option_update", ConfigOptions: sess.configOptions()})
			}
			return slashResult{reply: "Model: `" + sess.ag.ProviderName + "/" + sess.ag.Model + "`."}
		}},
	{"thinking", "Show or set the thinking level", strings.Join(llm.ThinkingLevels, " | "),
		func(sess *acpSession, _ context.Context, args string) slashResult {
			if args != "" {
				if !slices.Contains(llm.ThinkingLevels, args) {
					return slashResult{reply: "Unknown level `" + args + "`: use " + strings.Join(llm.ThinkingLevels, ", ") + "."}
				}
				sess.ag.Thinking = args
				sess.notify(acp.ConfigOptionUpdate{SessionUpdate: "config_option_update", ConfigOptions: sess.configOptions()})
			}
			return slashResult{reply: "Thinking: `" + firstNonEmpty(sess.ag.Thinking, llm.ThinkingOff) + "`."}
		}},
	{"fast", "Fast mode on or off for this session (Claude Opus 4.8+, twice the price)", "on | off",
		func(sess *acpSession, _ context.Context, args string) slashResult {
			switch args {
			case "":
				sess.ag.Fast = !sess.ag.Fast
			case "on", "off":
				sess.ag.Fast = args == "on"
			default:
				return slashResult{reply: "Use `/fast`, `/fast on` or `/fast off`."}
			}
			state := "off"
			if sess.ag.Fast {
				state = "on: faster output at twice the price per token"
				if !llm.SupportsFast(sess.ag.Provider, sess.ag.Model) {
					state = "on, but " + sess.ag.Model + " has no fast mode; it applies on Claude Opus 4.8 and newer"
				}
			}
			return slashResult{reply: "Fast mode " + state + "."}
		}},
	{"session", "Session info and token usage", "", func(sess *acpSession, _ context.Context, _ string) slashResult {
		t := sess.ag.Usage()
		var b strings.Builder
		fmt.Fprintf(&b, "session:  %s\nfile:     %s\n", sess.id, sess.ag.Session.Path)
		fmt.Fprintf(&b, "model:    %s/%s · thinking %s\n", sess.ag.ProviderName, sess.ag.Model, sess.ag.Thinking)
		fmt.Fprintf(&b, "messages: %d · context ~%s / %s\n", len(sess.ag.Messages), fmtTokens(sess.ag.LastCtx), fmtTokens(sess.ag.ContextWindow))
		fmt.Fprintf(&b, "tokens:   %s in · %s cache read · %s cache write · %s out\n",
			fmtTokens(t.Input), fmtTokens(t.CacheRead), fmtTokens(t.CacheWrite), fmtTokens(t.Output))
		return slashResult{reply: fence(b.String())}
	}},
	{"usage", "Subscription usage and resets of every logged-in account", "",
		func(sess *acpSession, ctx context.Context, _ string) slashResult {
			start := time.Now()
			all := fetchUsage(ctx, sess.srv.cfg, sess.srv.store)
			var b bytes.Buffer
			renderUsage(&b, palette{}, all, time.Since(start), nil)
			return slashResult{reply: fence(b.String())}
		}},
	{"stats", "Requests, tokens and estimated cost; cache: prompt-cache writes that could have been reads", "[cache] 24h | 7d | 30d | 90d | all",
		func(sess *acpSession, _ context.Context, args string) slashResult {
			recs, err := stats.Load(sess.srv.cfg.Dir)
			if err != nil {
				return slashResult{reply: "stats: " + err.Error()}
			}
			cache, rng := statsArgs(args)
			if cache {
				rep, err := stats.BuildCache(recs, rng, time.Now(), statsPrices(sess.srv.cfg))
				if err != nil {
					return slashResult{reply: err.Error()}
				}
				var b bytes.Buffer
				stats.CacheSummary(&b, rep, false)
				return slashResult{reply: fence(b.String())}
			}
			rep, err := stats.Build(recs, rng, time.Now(), statsPrices(sess.srv.cfg))
			if err != nil {
				return slashResult{reply: err.Error()}
			}
			var b bytes.Buffer
			stats.Summary(&b, rep, false)
			return slashResult{reply: fence(b.String()) + "\n`tego stats serve` opens the dashboard."}
		}},
	{"agent", "Run this session as a defined agent (agents/<name>.md), such as an orchestrator: its instructions, tools and model apply; none ends it", "name or none",
		func(sess *acpSession, _ context.Context, args string) slashResult {
			reply, changed := sess.app.agentReply(strings.TrimSpace(args))
			if changed { // its model and effort may be the session's now
				sess.notify(acp.ConfigOptionUpdate{SessionUpdate: "config_option_update", ConfigOptions: sess.configOptions()})
			}
			return slashResult{reply: reply}
		}},
	{"remember", "Add a rule to this project's AGENTS.md (-g: for every project); alone, lists the instruction files in force", "rule",
		func(sess *acpSession, _ context.Context, args string) slashResult {
			return slashResult{reply: remember(sess.srv.cfg.Dir, sess.cwd, sess.ag, args)}
		}},
	{"mcp", "MCP server status and tool counts; trust runs the project's untrusted ones", "trust", func(sess *acpSession, _ context.Context, args string) slashResult {
		var prefix string
		if args == "trust" {
			if names := sess.mcp.Trust(); len(names) == 0 {
				prefix = "No untrusted MCP servers.\n\n"
			} else {
				sess.mcp.Wait(5 * time.Second) // the list shows any still connecting
				prefix = fmt.Sprintf("Trusted and started %s (until their config changes).\n\n", strings.Join(names, ", "))
			}
		}
		st := sess.mcp.Status()
		if len(st) == 0 {
			return slashResult{reply: "No MCP servers: the editor sent none, and tego has none configured (~/.tego/mcp.json, ./.mcp.json)."}
		}
		var b strings.Builder
		for _, s := range st {
			fmt.Fprintf(&b, "%-20s %-10s %-6s", s.Name, s.State, s.Transport)
			if s.State == mcp.StateConnected || s.State == mcp.StateIdle {
				fmt.Fprintf(&b, " %d tools", s.Tools)
				if d := mcpDetail(s); d != "" {
					b.WriteString(" · " + d)
				}
			}
			if s.State == mcp.StateIdle && s.Err == "" {
				b.WriteString("  not running; starts at its next call")
			}
			if s.Err != "" {
				msg := strings.ReplaceAll(s.Err, "\n", " ")
				if s.State == mcp.StateUntrusted {
					msg += "; /mcp trust to run"
				}
				b.WriteString("  " + msg)
			}
			b.WriteByte('\n')
		}
		return slashResult{reply: prefix + fence(b.String())}
	}},
	{"undo", "Put the files back as they were before the latest prompt; N: before the Nth latest", "N | list", acpUndo},
	{"tasks", "Background tasks and shells; stop one by its id", "stop <id>", acpTasks},
	{"extensions", "The extensions and what they add; trust runs the project's untrusted ones", "trust",
		func(sess *acpSession, _ context.Context, args string) slashResult {
			a := sess.app
			var r slashResult
			if args == "trust" {
				if names := a.ext.Trust(); len(names) == 0 {
					r.reply = "No untrusted extensions.\n\n"
				} else {
					a.ext.Wait(10 * time.Second)
					r.reply = fmt.Sprintf("Trusted and started %s (until their files change).\n\n", strings.Join(names, ", "))
					r.newCommands = true // theirs
				}
			}
			st := a.ext.Status()
			if len(st) == 0 {
				return slashResult{reply: strings.ToUpper(noExtensions[:1]) + noExtensions[1:] + "."}
			}
			r.reply += fence(extensionRows(palette{}, st))
			return r
		}},
	{"skills", "List the skills", "", func(sess *acpSession, _ context.Context, _ string) slashResult {
		if len(sess.skills) == 0 {
			return slashResult{reply: "No skills found (.agents/skills, .claude/skills, .tego/skills)."}
		}
		var b strings.Builder
		for _, s := range sess.skills {
			fmt.Fprintf(&b, "- `/skill:%s` %s\n", s.Name, s.Description)
		}
		return slashResult{reply: b.String()}
	}},
}

// fence shows text as is, in a code block.
func fence(s string) string { return "```\n" + strings.TrimRight(s, "\n") + "\n```\n" }

// commandList is what the editor offers after "/": tego's commands, the
// extensions', the project's custom commands, and one per skill.
func (sess *acpSession) commandList() []acp.Command {
	var cmds []acp.Command
	for _, c := range acpCommands {
		cmd := acp.Command{Name: c.name, Description: c.help}
		if c.hint != "" {
			cmd.Input = &acp.CommandInput{Hint: c.hint}
		}
		cmds = append(cmds, cmd)
	}
	for _, c := range sess.app.ext.Commands() {
		cmds = append(cmds, acp.Command{Name: c.Name, Description: firstNonEmpty(c.Description, "From extension "+c.Ext),
			Input: &acp.CommandInput{Hint: "arguments"}})
	}
	names := make([]string, 0, len(sess.commands))
	for n := range sess.commands {
		names = append(names, n)
	}
	slices.Sort(names)
	for _, n := range names {
		c := sess.commands[n]
		cmds = append(cmds, acp.Command{Name: n, Description: firstNonEmpty(c.Description, "Custom command"),
			Input: &acp.CommandInput{Hint: "arguments"}})
	}
	for _, s := range sess.skills {
		cmds = append(cmds, acp.Command{Name: "skill:" + s.Name, Description: firstNonEmpty(s.Description, "Skill"),
			Input: &acp.CommandInput{Hint: "what to apply it to (optional)"}})
	}
	return cmds
}

// slash runs a prompt that starts with "/" as a command; ok is false when
// it names none (then it is an ordinary prompt, a path for instance).
func (sess *acpSession) slash(ctx context.Context, text string) (slashResult, bool) {
	name, args, _ := strings.Cut(strings.TrimPrefix(text, "/"), " ")
	name, args = strings.TrimSpace(name), strings.TrimSpace(args)
	if name == "help" {
		var b strings.Builder
		for _, c := range sess.commandList() {
			fmt.Fprintf(&b, "- `/%s` %s\n", c.Name, c.Description)
		}
		return slashResult{reply: b.String()}, true
	}
	for _, c := range acpCommands {
		if c.name == name {
			return c.run(sess, ctx, args), true
		}
	}
	if sess.app.ext.HasCommand(name) {
		return slashResult{job: func(ctx context.Context) error {
			if err := sess.app.ext.RunCommand(ctx, name, args); err != nil && ctx.Err() == nil {
				sess.OnText(fmt.Sprintf("/%s failed: %v", name, err))
			}
			return nil
		}}, true
	}
	if c, ok := sess.commands[name]; ok {
		return slashResult{prompt: c.Expand(args)}, true
	}
	if sk, ok := strings.CutPrefix(name, "skill:"); ok {
		for _, s := range sess.skills {
			if s.Name != sk {
				continue
			}
			body, err := os.ReadFile(s.Path)
			if err != nil {
				return slashResult{reply: "skill " + sk + ": " + err.Error()}, true
			}
			req := firstNonEmpty(args, "Apply this skill to the current task.")
			return slashResult{prompt: fmt.Sprintf("<skill name=%q path=%q>\n%s\n</skill>\n\n%s", s.Name, s.Path, strings.TrimSpace(string(body)), req)}, true
		}
		return slashResult{reply: "Unknown skill `" + sk + "` (see /skills)."}, true
	}
	return slashResult{}, false
}

// notifyMode tells the editor the mode changed (by a command, not its picker).
func (sess *acpSession) notifyMode() {
	sess.notify(acp.ModeUpdate{SessionUpdate: "current_mode_update", CurrentModeID: sess.mode()})
}

// acpUndo is /undo in an editor: the terminal's (undo.go) without its
// picker. /undo goes back to before the latest prompt that changed files,
// /undo N to before the Nth latest, and /undo list shows them.
func acpUndo(sess *acpSession, ctx context.Context, args string) slashResult {
	a := sess.app
	if why := a.undo.Off(); why != "" {
		return slashResult{reply: "/undo is off: " + why + "."}
	}
	cur, choices, msg, err := a.undoChoices(ctx)
	switch {
	case err != nil:
		return slashResult{reply: "undo: " + err.Error()}
	case msg != "":
		return slashResult{reply: strings.ToUpper(msg[:1]) + msg[1:] + "."}
	}
	if args == "list" {
		var b strings.Builder
		for i, c := range choices {
			fmt.Fprintf(&b, "%d. %s · %s · %s\n", i+1, c.label(), ago(c.e.Time), fileCounts(c.restore, c.remove))
		}
		return slashResult{reply: fence(b.String()) + "`/undo N` puts the files back as they were at N."}
	}
	n := 1
	if args != "" {
		if n, err = strconv.Atoi(args); err != nil || n < 1 || n > len(choices) {
			return slashResult{reply: fmt.Sprintf("Use `/undo`, `/undo N` (1 to %d) or `/undo list`.", len(choices))}
		}
	}
	c := choices[n-1]
	done, err := a.restoreUndo(ctx, cur, c)
	if err != nil {
		return slashResult{reply: "undo: " + err.Error()}
	}
	files := append(append([]string{}, c.restore...), c.remove...)
	return slashResult{reply: fmt.Sprintf("The files are back to how they were before %s: %s (%s). `/undo` again puts them back.",
		c.when(), done, quoteFiles(files, 8))}
}

// acpTasks is /tasks: the background tasks and shells, or /tasks stop <id>.
func acpTasks(sess *acpSession, _ context.Context, args string) slashResult {
	a := sess.app
	if id, ok := strings.CutPrefix(args, "stop "); ok {
		id = strings.TrimSpace(id)
		for _, s := range a.bg.Statuses() {
			if s.ID == id && a.bg.Stop(id) {
				a.ag.Notice(fmt.Sprintf("The user stopped background task %s %s; it won't report.", s.ID, s.Name))
				return slashResult{reply: "Stopped " + id + " " + s.Name + "."}
			}
		}
		for _, s := range a.env.Shells() {
			if s.ID == id && a.env.StopShell(id) {
				a.ag.Notice(fmt.Sprintf("The user stopped background shell %s (%s).", s.ID, oneLineCut(s.Command, 60)))
				return slashResult{reply: "Stopped " + id + "."}
			}
		}
		return slashResult{reply: "Nothing running is called `" + id + "` (see /tasks)."}
	}
	subs, shells := a.bg.Statuses(), a.env.Shells()
	if len(subs) == 0 && len(shells) == 0 {
		return slashResult{reply: "Nothing runs in the background (subagents started with background: true, and shells such as a dev server, show here)."}
	}
	var b strings.Builder
	for _, s := range subs {
		fmt.Fprintf(&b, "%s\n    %s\n", subRow(palette{}, s, false), oneLineCut(s.Prompt, 100))
	}
	for _, s := range shells {
		b.WriteString(shellRow(s) + "\n")
	}
	return slashResult{reply: fence(b.String()) + "`/tasks stop <id>` stops one."}
}
