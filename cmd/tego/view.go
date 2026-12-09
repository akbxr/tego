package main

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/akbxr/tego/internal/tools"
)

// The chat view shows the conversation and little else: the prompts, what
// the model answers, and the notices tego has for the user. Thinking is not
// shown, and a run of tool calls is one dim line, "⋯ 9 tool calls". What
// the turn does now is in the footer instead: the activity line names the
// step ("Working… 12s · bash go test ./..."), and the TODO and Subagents
// panels are there as before. A call that waits for approval still shows
// what it would do.
//
// The other view, full, is the one tego always had. /view and Ctrl+O
// switch between them, mid-turn too, and the conversation is drawn again in
// the view chosen: hiding a call loses nothing.

const (
	viewFull = "full"
	viewChat = "chat"
)

// setChat turns the chat view on or off. The calls hidden so far get no
// line: the caller draws the conversation again.
func (u *termUI) setChat(on bool) {
	u.mu.Lock()
	u.chat.Store(on)
	u.hidden = 0
	u.mu.Unlock()
}

// showHidden prints the line that stands for the tool calls the chat view
// left out since the last thing it showed. Called with mu held, before
// anything else is shown.
func (u *termUI) showHidden() {
	if u.hidden == 0 {
		return
	}
	n := u.hidden
	u.hidden = 0
	u.endStream()
	fmt.Fprintf(u.diag, "%s⋯ %s%s\n", u.dc.dim, plural(n, "tool call"), u.dc.reset)
}

// hideCall is a tool call in the chat view: nothing is printed. A stream
// of text ends, so what the model writes after the call starts a paragraph
// of its own, and the footer's state is kept as in the full view, for a
// switch to it while the call runs.
func (u *termUI) hideCall(name string, input json.RawMessage, replay bool) {
	if u.mode != modeNone {
		u.endStream()
	}
	if u.boxed(name) && !replay {
		u.boxCallLocked(name, input)
	}
}

// hideResult is a tool call's result in the chat view: counted for the
// line that stands for the run.
func (u *termUI) hideResult(name string) {
	if u.mode != modeNone {
		u.endStream()
	}
	u.hidden++
	if name == "bash" && !u.replaying && u.boxed(name) {
		u.setRunning("")
	}
}

// setStep sets what the turn does now ("" between steps). It is kept in
// the full view too, for a switch to the chat view while a call runs.
func (u *termUI) setStep(s string) {
	u.runMu.Lock()
	u.step = s
	u.runMu.Unlock()
}

// currentStep is the step for the activity line: only the chat view has
// one, the full view shows each call where it happens. Called while the TUI
// draws.
func (u *termUI) currentStep() string {
	if !u.chat.Load() {
		return ""
	}
	u.runMu.Lock()
	defer u.runMu.Unlock()
	return u.step
}

// stepLabel names a call in one short line: what the full view's "●" line
// says, and an MCP tool by its own name and server, without the arguments.
// input is nil while the model still writes the call.
func (u *termUI) stepLabel(name string, input json.RawMessage) string {
	if rest, ok := strings.CutPrefix(name, "mcp__"); ok {
		if server, tool, ok := strings.Cut(rest, "__"); ok {
			return tool + " (" + server + ")"
		}
	}
	if input == nil {
		return name
	}
	return termLine(u.shortPaths(name, tools.Summary(name, input)))
}

// viewName is the view the terminal shows.
func (a *app) viewName() string {
	if a.ui.chat.Load() {
		return viewChat
	}
	return viewFull
}

// viewCommand is /view: without an argument it switches to the other view.
func (a *app) viewCommand(args string) {
	switch args {
	case "":
		a.setView(!a.ui.chat.Load())
	case viewChat:
		a.setView(true)
	case viewFull:
		a.setView(false)
	default:
		a.ui.Errorf("usage: /view [chat|full]")
	}
}

// setView switches the view, saves the choice and draws the conversation
// again in it. Mid-turn the agent's goroutine owns the history, so it is
// drawn as after a resize: now if a tool runs, else before the next thing
// the response streams, or at the turn's end.
func (a *app) setView(chat bool) {
	if a.ui.chat.Load() == chat {
		a.ui.Dim("%s view (/view or Ctrl+O switches)", a.viewName())
		return
	}
	a.ui.setChat(chat)
	a.cfg.View = ""
	if chat {
		a.cfg.View = viewChat
	}
	if err := a.cfg.Save(); err != nil {
		a.ui.Errorf("saving the view: %v", err)
	}
	if a.cancel != nil {
		a.redrawWanted.Store(true)
		a.redrawDuringTool()
		a.tui.Redraw()
		return
	}
	a.redrawWanted.Store(false)
	a.redrawConversation()
	if chat {
		a.ui.Dim("chat view: thinking is hidden, and a run of tool calls is one line (/view or Ctrl+O shows them)")
	} else {
		a.ui.Dim("full view: thinking and tool calls are shown (/view or Ctrl+O hides them)")
	}
}
