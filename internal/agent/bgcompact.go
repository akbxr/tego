package agent

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"time"

	"github.com/akbxr/tego/internal/llm"
)

// Background compaction: a compaction makes the turn wait for its summary,
// a minute or more on a long context. So the summary is asked for ahead of
// time, once the context is within reach of the threshold (PrepareAt), in
// a request of its own while the turn goes on. At the threshold it is
// there, and the history becomes the summary and all that came after the
// point it was asked for, with no wait.
//
// The request is the one a compaction sends (the conversation's next turn,
// read from the prompt cache, or a transcript), so it costs the same, a
// little earlier. It is wasted only when the session ends between the two
// points.
//
// The summary covers Messages[:cut] as they were when it was asked for. It
// is used only while those messages are still the conversation's (by their
// skeleton: their old output may have been elided since) and what came
// after them leaves the compacted context well under the threshold.
// Otherwise a compaction runs as before.

const (
	// The summary is asked for bgLeadShare of the window before the
	// threshold, within bgLeadMin and bgLeadMax tokens: room for what the
	// turn adds while the summary is written.
	bgLeadShare = 8
	bgLeadMin   = 8_000
	bgLeadMax   = 100_000
	// bgSummaryRoom is the size a summary is taken to have.
	bgSummaryRoom = 4_000
	// bgTimeout bounds the request.
	bgTimeout = 10 * time.Minute
)

// prepared is a summary asked for ahead of its compaction.
type prepared struct {
	cut     int      // it summarises Messages[:cut]
	skel    [32]byte // of those messages
	room    int      // the tokens that may follow it (bgRoom), as when it was asked for
	started time.Time
	cancel  context.CancelFunc
	done    chan struct{} // closed once the fields below are set
	summary string
	how     string
	err     error
}

// bgLead is how far below the threshold the summary is asked for.
func (a *Agent) bgLead() int {
	lead := min(max(a.ContextWindow/bgLeadShare, bgLeadMin), bgLeadMax)
	return min(lead, a.CompactAt()/5)
}

// bgRoom is how many tokens may follow a background summary: with them the
// compacted context is at most where elision aims (elideSoftRatio of the
// threshold), so the work has room before the next compaction.
func (a *Agent) bgRoom() int {
	return a.CompactAt()*elideSoftRatio/100 - a.overheadTokens() - bgSummaryRoom
}

// bgKeep is the keep budget of a background summary: less than a
// compaction's, as what the turn adds until the threshold is kept too,
// and no more than leaves room for that. Under a quarter of a compaction's
// it is too little (bgKeepOK).
func (a *Agent) bgKeep() int {
	keep := a.keepBudget()
	return min(max(keep-a.bgLead(), keep/2), a.bgRoom()-a.bgLead())
}

func (a *Agent) bgKeepOK(keep int) bool { return keep >= a.keepBudget()/4 }

// PrepareAt is the context size (tokens) above which the summary for the
// next compaction is asked for in the background; 0: never (turned off, or
// a window too small to keep what the turn adds meanwhile).
func (a *Agent) PrepareAt() int {
	if !a.BackgroundCompact || !a.AutoCompact || a.ContextWindow <= 0 || !a.bgKeepOK(a.bgKeep()) {
		return 0
	}
	return a.CompactAt() - a.bgLead()
}

// skeleton identifies messages by what elision leaves alone: their roles,
// the ids of their tool calls and results, and what the model said.
func skeleton(msgs []llm.Message) (sum [32]byte) {
	h := sha256.New()
	sep := []byte{0}
	for i := range msgs {
		m := &msgs[i]
		io.WriteString(h, string(m.Role))
		for j := range m.Blocks {
			b := &m.Blocks[j]
			switch {
			case b.Type == llm.BlockToolUse:
				io.WriteString(h, "\x01"+b.ID)
			case b.Type == llm.BlockToolResult:
				io.WriteString(h, "\x02"+b.ToolUseID)
			case b.Type == llm.BlockText && m.Role == llm.RoleAssistant:
				io.WriteString(h, "\x03"+b.Text)
			}
		}
		h.Write(sep)
	}
	h.Sum(sum[:0])
	return sum
}

// prepareCompact asks for the next compaction's summary in the background
// once the context is above PrepareAt. Called before each request.
func (a *Agent) prepareCompact(ctx context.Context) {
	if !a.BackgroundCompact || !a.AutoCompact || a.Provider == nil || a.ContextWindow <= 0 || len(a.Messages) < 2 {
		return
	}
	if p := a.prep; p != nil {
		if p.cut <= len(a.Messages) && estimateTokens(a.Messages[p.cut:]) <= p.room {
			return // under way, or there for the threshold
		}
		a.dropPrepared() // too much came after it (elision made room meanwhile): another one
	}
	at := a.CompactAt()
	if a.LastCtx <= at-a.bgLead() || a.LastCtx > at {
		return
	}
	keep, room := a.bgKeep(), a.bgRoom()
	if !a.bgKeepOK(keep) {
		return // a small window
	}
	if llm.HasImplicitCache(a.Provider, a.Model) {
		// There old tool output is dropped at the threshold first, and no
		// summary is needed when that is enough (elideBeforeCompact).
		if _, n, saved := a.elidePlan(); n > 0 && saved >= at-at*elideSoftRatio/100 {
			return
		}
	}
	cut := a.uniqueCut(a.cutKeeping(keep))
	if cut <= 0 {
		cut = len(a.Messages)
	}
	plan := a.planSummary(ctx, cut, "", true)
	bg, cancel := context.WithTimeout(context.Background(), bgTimeout)
	p := &prepared{cut: cut, skel: skeleton(a.Messages[:cut]), room: room, started: a.now(), cancel: cancel, done: make(chan struct{})}
	a.prep = p
	a.UI.OnInfo(fmt.Sprintf("context at %d%% (compacts above %d%%): writing the summary in the background, so the compaction has no wait",
		a.LastCtx*100/a.ContextWindow, at*100/a.ContextWindow))
	go func() {
		defer close(p.done)
		var used []*llm.Usage
		p.summary, p.how, used, p.err = plan.run(bg)
		for _, u := range used {
			a.addUsage(u)
		}
	}()
}

// usePrepared compacts with the summary asked for ahead of time, waiting
// for it when it is still being written. It reports false when there is
// none to use, and an error only when ctx ended while it waited.
func (a *Agent) usePrepared(ctx context.Context) (bool, error) {
	p := a.prep
	if p == nil {
		return false, nil
	}
	if !a.preparedFits(p) {
		a.dropPrepared()
		return false, nil
	}
	select {
	case <-p.done:
	default:
		a.UI.OnInfo(fmt.Sprintf("the summary is being written in the background (for %s now): waiting for it", a.now().Sub(p.started).Round(time.Second)))
		select {
		case <-p.done:
		case <-ctx.Done():
			return false, ctx.Err() // it goes on, for the next try
		}
	}
	a.dropPrepared()
	if p.err != nil {
		a.UI.OnInfo("the background summary failed (" + p.err.Error() + "): summarising now")
		return false, nil
	}
	a.installSummary(p.summary, "written in the background, "+p.how, p.cut)
	return true, nil
}

// preparedFits reports whether p's summary can stand for the history's
// start: the messages it covers are still there, the rest starts where a
// history may be cut, and is not too much to keep.
func (a *Agent) preparedFits(p *prepared) bool {
	if p.cut > len(a.Messages) || skeleton(a.Messages[:p.cut]) != p.skel {
		return false
	}
	if p.cut < len(a.Messages) {
		if m := a.Messages[p.cut]; m.Role != llm.RoleAssistant && !isPrompt(m) {
			return false
		}
	}
	return estimateTokens(a.Messages[p.cut:]) <= a.bgRoom()
}

// checkPrepared drops a summary the history no longer starts with (after a
// rewind), so that another can be asked for in time.
func (a *Agent) checkPrepared() {
	if p := a.prep; p != nil && (p.cut > len(a.Messages) || skeleton(a.Messages[:p.cut]) != p.skel) {
		a.dropPrepared()
	}
}

// dropPrepared forgets the summary asked for ahead of time, and stops its
// request when that still runs.
func (a *Agent) dropPrepared() {
	if a.prep != nil {
		a.prep.cancel()
		a.prep = nil
	}
}
