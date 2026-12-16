package llm

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"
)

// The expiring strategy. Subscription quotas reset on fixed weekly
// windows, so quota an account has left at its reset is lost. A new prompt
// goes to the account that loses the most per hour if unused: the share of
// its week left divided by the hours until it resets. A prompt whose
// session's cache is still warm stays on its account, since moving writes
// the whole prompt cache again on the other one.

const (
	// Limits read longer ago are read again: from the store all processes
	// share (LimitStore), which asks a usage endpoint only now and then.
	usageFresh   = time.Minute
	usageTimeout = 4 * time.Second // the longest a prompt waits for them
	burstFull    = 0.9             // a short window (5 hours) this used is skipped
	weekEmpty    = 0.02            // a week with this little left is skipped
)

// quota is an account's weekly limit that binds: the one with the least
// left of those that apply to the model.
type quota struct {
	left   float64 // 0..1
	resets time.Time
}

// rate is how much of the week is lost per hour if the account sits idle.
func (q quota) rate(now time.Time) float64 {
	h := 7 * 24.0 // a reset not reported: as if a whole week were left
	if !q.resets.IsZero() {
		h = q.resets.Sub(now).Hours()
	}
	return q.left / max(h, 1)
}

func (q quota) String(now time.Time) string {
	s := fmt.Sprintf("%.0f%% of the week left", q.left*100)
	if !q.resets.IsZero() {
		s += ", resets in " + shortDuration(q.resets.Sub(now))
	}
	return s
}

// tierApplies reports whether a limit of tier counts for model. A limit
// without a tier is every model's. A tier names the family it is for as
// the model's id has it, or several ("Claude, GPT"); model "" has none.
func tierApplies(tier, model string) bool {
	if tier == "" {
		return true
	}
	if model == "" {
		return false
	}
	m := strings.ToLower(model)
	for _, t := range strings.Split(strings.ToLower(tier), ",") {
		if t = strings.TrimSpace(t); t != "" && strings.Contains(m, t) {
			return true
		}
	}
	return false
}

// weeklyQuota reads r's weekly limits that apply to model: shared ones and
// those of model's tier ("Fable", "Opus"; on Antigravity "Gemini" or
// "Claude, GPT"). model "" takes shared ones only.
func weeklyQuota(r *UsageReport, model string, now time.Time) (quota, bool) {
	q, found := quota{left: 1}, false
	for _, l := range r.Limits {
		if l.Window != "7d" || l.Used < 0 || (!l.ResetsAt.IsZero() && l.ResetsAt.Before(now)) {
			continue
		}
		if !tierApplies(l.Tier, model) {
			continue
		}
		if left := max(0, 1-l.Used); !found || left < q.left {
			q, found = quota{left: left, resets: l.ResetsAt}, true
		}
	}
	return q, found
}

// burstFullUp reports a short window (5 hours) that applies to model
// nearly used up.
func burstFullUp(r *UsageReport, model string, now time.Time) bool {
	for _, l := range r.Limits {
		if strings.HasSuffix(l.Window, "h") && l.Used >= burstFull && (l.ResetsAt.IsZero() || l.ResetsAt.After(now)) && tierApplies(l.Tier, model) {
			return true
		}
	}
	return false
}

// ranked is an account the expiring strategy may use, with the weekly
// quota that binds for the model.
type ranked struct {
	i int
	q quota
}

// expiringRank lists the accounts a prompt for model may go to, the one
// that loses the most unused first: those whose limits are known, that
// don't rest, offer the model, and have quota left in the week and in the
// 5 hours. Equal ones keep their order. p.mu is held.
func (p *Pool) expiringRank(model string, now time.Time) []ranked {
	var out []ranked
	for i, m := range p.members {
		if m.usage == nil || now.Before(m.coolUntil) || p.lacking(i, model) || burstFullUp(m.usage, model, now) {
			continue
		}
		q, ok := weeklyQuota(m.usage, model, now)
		if !ok {
			q = quota{left: 1} // no weekly limit reported: nothing to lose soon
		}
		if q.left <= weekEmpty {
			continue
		}
		out = append(out, ranked{i, q})
	}
	sort.SliceStable(out, func(a, b int) bool { return out[a].q.rate(now) > out[b].q.rate(now) })
	return out
}

// expiringPick is pick for the expiring strategy; p.mu is held.
func (p *Pool) expiringPick(req *Request, newTurn bool) (int, string) {
	prev, had := p.sessions[req.SessionID]
	if had && (!newTurn || p.cacheWarm(req)) {
		return prev, ""
	}
	now := p.now()
	from := p.current
	if had {
		from = prev
	}
	rank := p.expiringRank(req.Model, now)
	if len(rank) == 0 { // no limits read: as fallback does
		return from, ""
	}
	best, bestQuota := rank[0].i, rank[0].q
	label := p.members[best].Label
	// A title or a check goes by its own model's limits, so often to
	// another account than the prompt it goes out with (Haiku by the week
	// every model shares, a Fable prompt by Fable's): said, it read as the
	// session being on two accounts. The line is for the prompt.
	if req.Class == ClassAuxiliary || req.Class == ClassKeepAlive {
		return best, ""
	}
	// No news: the session's own account again, or the one last said. (Not
	// "the account last used": a title may have been the last to use one.)
	if had && best == prev || label == p.told || p.told == "" && best == from {
		p.told = label
		return best, ""
	}
	p.told = label
	what := ""
	if req.Class == ClassSubagent {
		// Its model's limits, which may not be the session's.
		what = " for a subagent on " + req.Model
	}
	return best, fmt.Sprintf("%s: using %s%s, %s", p.name, label, what, bestQuota.String(now))
}

// cacheWarm reports whether req's session made a request within the
// cache's lifetime (5 minutes, or an hour with the long cache).
func (p *Pool) cacheWarm(req *Request) bool {
	last, ok := p.lastUse[req.SessionID]
	if !ok {
		return false
	}
	ttl := 5 * time.Minute
	if req.LongCache {
		ttl = time.Hour
	}
	return p.now().Sub(last) < ttl
}

// refreshUsage reads the limits of the accounts last read more than
// usageFresh ago, at most usageTimeout long. One refresh runs at a time;
// others wait for it.
func (p *Pool) refreshUsage(ctx context.Context) {
	p.mu.Lock()
	if wait := p.fetching; wait != nil {
		p.mu.Unlock()
		select {
		case <-wait:
		case <-ctx.Done():
		}
		return
	}
	now := p.now()
	var stale []*poolMember
	for _, m := range p.members {
		if m.Usage != nil && now.Sub(m.usageAt) >= usageFresh {
			stale = append(stale, m)
		}
	}
	if len(stale) == 0 {
		p.mu.Unlock()
		return
	}
	done := make(chan struct{})
	p.fetching = done
	p.mu.Unlock()

	ctx, cancel := context.WithTimeout(ctx, usageTimeout)
	defer cancel()
	type result struct {
		m *poolMember
		r *UsageReport
	}
	results := make(chan result, len(stale))
	for _, m := range stale {
		go func() {
			r, err := m.Usage(ctx)
			if err != nil {
				r = nil
			}
			results <- result{m, r}
		}()
	}
	got := map[*poolMember]*UsageReport{}
	for range stale {
		select {
		case res := <-results:
			got[res.m] = res.r
		case <-ctx.Done():
		}
		if ctx.Err() != nil {
			break
		}
	}
	p.mu.Lock()
	now = p.now()
	for _, m := range stale {
		m.usageAt = now // a failure waits as long before the next try
		if r := got[m]; r != nil {
			m.usage = r
		}
	}
	p.fetching = nil
	p.mu.Unlock()
	close(done)
}

// shortDuration formats d as "45m", "11h39m" or "3d14h".
func shortDuration(d time.Duration) string {
	d = max(d, 0).Round(time.Minute)
	switch h := int(d.Hours()); {
	case h >= 24:
		return fmt.Sprintf("%dd%dh", h/24, h%24)
	case h > 0:
		return fmt.Sprintf("%dh%dm", h, int(d.Minutes())%60)
	}
	return fmt.Sprintf("%dm", int(d.Minutes()))
}
