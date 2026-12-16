package llm

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"
)

// usageOf builds an account's limits: weekly used and reset, 5-hour used.
func usageOf(now time.Time, week float64, resetsIn time.Duration, fiveHour float64) *UsageReport {
	return &UsageReport{Limits: []UsageLimit{
		{Label: "Claude 5 Hour", Window: "5h", Used: fiveHour, ResetsAt: now.Add(3 * time.Hour)},
		{Label: "Claude 7 Day", Window: "7d", Used: week, ResetsAt: now.Add(resetsIn)},
	}}
}

// expiringPool is a pool on a fake clock whose accounts report the limits
// in reports (changed by the test between refreshes); calls counts reads.
type expiringPool struct {
	*Pool
	mu      sync.Mutex
	now     time.Time
	reports map[string]*UsageReport
	calls   int
}

func newExpiringPool(t *testing.T, accts ...*fakeAccount) *expiringPool {
	t.Helper()
	ep := &expiringPool{now: time.Date(2030, 1, 1, 12, 0, 0, 0, time.UTC), reports: map[string]*UsageReport{}}
	var members []PoolMember
	for _, a := range accts {
		members = append(members, PoolMember{Label: a.name, Provider: a, Usage: func(context.Context) (*UsageReport, error) {
			ep.mu.Lock()
			defer ep.mu.Unlock()
			ep.calls++
			return ep.reports[a.name], nil
		}})
	}
	ep.Pool = NewPool("fake", StrategyExpiring, members)
	ep.Pool.now = func() time.Time { ep.mu.Lock(); defer ep.mu.Unlock(); return ep.now }
	return ep
}

func (ep *expiringPool) set(name string, r *UsageReport) {
	ep.mu.Lock()
	ep.reports[name] = r
	ep.mu.Unlock()
}

func (ep *expiringPool) advance(d time.Duration) {
	ep.mu.Lock()
	ep.now = ep.now.Add(d)
	ep.mu.Unlock()
}

// The account that loses the most of its week per hour gets the prompt:
// not the one used most recently, and not one whose 5 hours are used up.
func TestExpiringPicksQuotaLostSoonest(t *testing.T) {
	info, budi, kipli, full := &fakeAccount{name: "info"}, &fakeAccount{name: "budi"}, &fakeAccount{name: "kipli"}, &fakeAccount{name: "full"}
	ep := newExpiringPool(t, info, budi, kipli, full)
	now := ep.now
	ep.set("info", usageOf(now, 0.21, 86*time.Hour, 0.04))
	ep.set("budi", usageOf(now, 0, 11*time.Hour, 0))
	ep.set("kipli", usageOf(now, 0, 30*time.Hour, 0))
	ep.set("full", usageOf(now, 0, 2*time.Hour, 0.95)) // would lose the most, but its 5 hours are used up
	var notes []string
	ep.OnSwitch = func(s string) { notes = append(notes, s) }
	if got := answer(t, ep.Pool, prompt("s")); got != "budi" {
		t.Fatalf("answered by %q, want budi", got)
	}
	if len(notes) != 1 || notes[0] != "fake: using budi, 100% of the week left, resets in 11h0m" {
		t.Fatalf("notes %q", notes)
	}
	// A request that left the account last used (info) at the same time,
	// the session's title: it goes to budi too, without saying it again.
	ep.Pool.mu.Lock()
	ep.current = 0 // the first hasn't answered yet
	i, note := ep.expiringPick(prompt("title"), true)
	ep.current = 1
	ep.Pool.mu.Unlock()
	if i != 1 || note != "" {
		t.Fatalf("second pick: %d %q", i, note)
	}
	st := ep.Status("")
	if !st[1].Active || st[0].Quota != "79% of the week left, resets in 3d14h" {
		t.Fatalf("status %+v", st)
	}
}

// A prompt whose session's cache is warm stays on its account; once the
// cache is cold, it moves to the account now better. Tool rounds never move.
func TestExpiringKeepsAWarmCache(t *testing.T) {
	a, b := &fakeAccount{name: "a"}, &fakeAccount{name: "b"}
	ep := newExpiringPool(t, a, b)
	ep.set("a", usageOf(ep.now, 0, 10*time.Hour, 0))
	ep.set("b", usageOf(ep.now, 0, 50*time.Hour, 0))
	if got := answer(t, ep.Pool, prompt("s")); got != "a" {
		t.Fatalf("first prompt on %q", got)
	}
	ep.set("a", usageOf(ep.now, 0.97, 10*time.Hour, 0)) // a nearly done, read at the next refresh
	ep.advance(6 * time.Minute)                         // limits stale, cache cold
	if got := answer(t, ep.Pool, toolRound("s")); got != "a" {
		t.Fatalf("tool round moved to %q", got)
	}
	ep.advance(time.Minute)
	if got := answer(t, ep.Pool, prompt("s")); got != "a" {
		t.Fatalf("prompt with a warm cache moved to %q", got)
	}
	ep.advance(6 * time.Minute)
	long := prompt("s")
	long.LongCache = true // an hour's cache: still warm
	if got := answer(t, ep.Pool, long); got != "a" {
		t.Fatalf("prompt with a warm 1-hour cache moved to %q", got)
	}
	if got := answer(t, ep.Pool, prompt("s")); got != "a" {
		t.Fatal("5-minute cache taken as cold right after a request")
	}
	ep.advance(6 * time.Minute)
	if got := answer(t, ep.Pool, prompt("s")); got != "b" {
		t.Fatalf("prompt with a cold cache stayed on %q, want b", got)
	}
}

// Limits are read once per usageFresh, and only for new prompts.
func TestExpiringReadsLimitsSparingly(t *testing.T) {
	a, b := &fakeAccount{name: "a"}, &fakeAccount{name: "b"}
	ep := newExpiringPool(t, a, b)
	ep.set("a", usageOf(ep.now, 0, 10*time.Hour, 0))
	ep.set("b", usageOf(ep.now, 0, 50*time.Hour, 0))
	for range 3 {
		answer(t, ep.Pool, prompt("s"))
		answer(t, ep.Pool, toolRound("s"))
	}
	if ep.calls != 2 {
		t.Fatalf("%d reads, want one per account", ep.calls)
	}
	ep.advance(usageFresh)
	answer(t, ep.Pool, toolRound("s"))
	if ep.calls != 2 {
		t.Fatalf("a tool round read the limits (%d reads)", ep.calls)
	}
	answer(t, ep.Pool, prompt("s"))
	if ep.calls != 4 {
		t.Fatalf("%d reads after they went stale, want 4", ep.calls)
	}
}

// Prompts at once (subagents) share one refresh.
func TestExpiringRefreshesOnceForConcurrentPrompts(t *testing.T) {
	a, b := &fakeAccount{name: "a"}, &fakeAccount{name: "b"}
	ep := newExpiringPool(t, a, b)
	ep.set("a", usageOf(ep.now, 0, 10*time.Hour, 0))
	ep.set("b", usageOf(ep.now, 0, 50*time.Hour, 0))
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() { defer wg.Done(); ep.refreshUsage(context.Background()) }()
	}
	wg.Wait()
	if ep.calls != 2 {
		t.Fatalf("%d reads, want 2", ep.calls)
	}
	if i, _ := ep.pick(prompt("x")); i != 0 {
		t.Fatalf("picked %d after the refresh, want a", i)
	}
}

// A tier's weekly limit counts for that tier's models only.
func TestExpiringHonoursTierLimits(t *testing.T) {
	a, b := &fakeAccount{name: "a"}, &fakeAccount{name: "b"}
	ep := newExpiringPool(t, a, b)
	r := usageOf(ep.now, 0, 10*time.Hour, 0)
	r.Limits = append(r.Limits, UsageLimit{Window: "7d", Tier: "Fable", Used: 0.99, ResetsAt: ep.now.Add(10 * time.Hour)})
	ep.set("a", r)
	ep.set("b", usageOf(ep.now, 0.5, 50*time.Hour, 0))
	fable := prompt("f")
	fable.Model = "claude-fable-5"
	if got := answer(t, ep.Pool, fable); got != "b" {
		t.Fatalf("Fable prompt on %q, want b", got)
	}
	opus := prompt("o")
	opus.Model = "claude-opus-5-5"
	if got := answer(t, ep.Pool, opus); got != "a" {
		t.Fatalf("Opus prompt on %q, want a", got)
	}
}

// Seven Antigravity accounts as one user had them, three with
// gemini-4-neon. The prompt went to the account that loses the most of all
// seven, which has no Neon; from its 404 on down the list, past one that
// has to be verified, to the first with the model, the one with 14% of its
// week left. It goes to the account that loses the most of those with the
// model, and when that one is limited, to the next by the same measure.
func TestExpiringPicksAmongTheAccountsWithTheModel(t *testing.T) {
	acct := func(name string, neon bool) *fakeAccount {
		if neon {
			return &fakeAccount{name: name, vary: true, ids: []string{"hydrogen", "neon"}}
		}
		return &fakeAccount{name: name, vary: true, ids: []string{"hydrogen"}, lacks: "neon"}
	}
	akbar, tuan, akbar2, aziz := acct("akbar", false), acct("tuan", false), acct("akbar2", true), acct("aziz", false)
	akbar5, x3, trx := acct("akbar5", true), acct("x3", false), acct("trx", true)
	tuan.err = &APIError{Status: 403, Body: "Account verification required."}
	ep := newExpiringPool(t, akbar, tuan, akbar2, aziz, akbar5, x3, trx)
	week := func(name string, left, hours float64) {
		ep.set(name, usageOf(ep.now, 1-left, time.Duration(hours*float64(time.Hour)), 0))
	}
	week("akbar", 0.687, 87.7)
	week("tuan", 1, 158.9)
	week("akbar2", 0.14, 76.6)
	week("aziz", 1, 168)
	week("akbar5", 0.477, 69.1)
	week("x3", 1, 168)
	week("trx", 0.997, 157.1)
	var notes []string
	ep.OnSwitch = func(s string) { notes = append(notes, s) }
	of := func(model, session string) *Request { r := prompt(session); r.Model = model; return r }

	if got := answer(t, ep.Pool, of("neon", "s1")); got != "akbar5" {
		t.Fatalf("neon answered by %q, want akbar5", got)
	}
	if len(notes) != 1 || notes[0] != "fake: using akbar5, 48% of the week left, resets in 2d21h" {
		t.Fatalf("notes %q", notes)
	}
	if akbar.calls+tuan.calls+aziz.calls+x3.calls != 0 {
		t.Fatalf("accounts without the model were asked: %d %d %d %d", akbar.calls, tuan.calls, aziz.calls, x3.calls)
	}
	st := ep.Status("neon")
	if !st[0].Lacks || st[4].Lacks || st[0].Quota != "69% of the week left, resets in 3d15h" {
		t.Fatalf("status %+v", st)
	}

	// akbar5 is limited: trx is next (0.997 of a week in 157 hours), not
	// akbar2 (0.14 in 77), which comes first in the list.
	notes = nil
	akbar5.err = &APIError{Status: 429, RetryAfter: time.Hour}
	if got := answer(t, ep.Pool, of("neon", "s2")); got != "trx" {
		t.Fatalf("after akbar5's limit answered by %q, want trx", got)
	}
	if len(notes) != 2 || !strings.HasPrefix(notes[0], "fake: akbar5 hit a limit") || notes[1] != "fake: switching to trx" {
		t.Fatalf("notes %q", notes)
	}
	if akbar2.calls != 0 {
		t.Fatalf("akbar2 asked %d times", akbar2.calls)
	}

	// A model every account has goes by all seven: akbar.
	notes = nil
	if got := answer(t, ep.Pool, of("hydrogen", "s3")); got != "akbar" {
		t.Fatalf("hydrogen answered by %q, want akbar", got)
	}
	if len(notes) != 1 || notes[0] != "fake: using akbar, 69% of the week left, resets in 3d15h" {
		t.Fatalf("notes %q", notes)
	}
}

// Antigravity's groups of models have limits of their own: what Claude
// used doesn't hold a Gemini prompt back, nor the other way round.
func TestExpiringCountsTheModelsOwnGroup(t *testing.T) {
	a, b := &fakeAccount{name: "a"}, &fakeAccount{name: "b"}
	ep := newExpiringPool(t, a, b)
	groups := func(geminiWeek, geminiFive, claudeWeek float64, resetsIn time.Duration) *UsageReport {
		return &UsageReport{Limits: []UsageLimit{
			{Label: "Gemini (Weekly)", Window: "7d", Tier: "Gemini", Used: geminiWeek, ResetsAt: ep.now.Add(resetsIn)},
			{Label: "Gemini (5 Hour)", Window: "5h", Tier: "Gemini", Used: geminiFive, ResetsAt: ep.now.Add(3 * time.Hour)},
			{Label: "Claude & GPT (shared) (Weekly)", Window: "7d", Tier: "Claude, GPT", Used: claudeWeek, ResetsAt: ep.now.Add(resetsIn)},
		}}
	}
	ep.set("a", groups(0, 0, 1, 10*time.Hour))      // Claude's week used up, Gemini's untouched
	ep.set("b", groups(0.5, 0.95, 0, 50*time.Hour)) // Gemini's 5 hours nearly used up, Claude's week untouched
	for model, want := range map[string]string{"gemini-4-neon": "a", "claude-opus-5-5": "b", "gpt-oss-120b": "b"} {
		r := prompt(model)
		r.Model = model
		if got := answer(t, ep.Pool, r); got != want {
			t.Errorf("%s answered by %q, want %s", model, got, want)
		}
	}
	if st := ep.Status("gemini-4-neon"); st[0].Quota != "100% of the week left, resets in 10h0m" || st[1].Quota != "50% of the week left, resets in 2d2h" {
		t.Fatalf("status %+v", st)
	}
	if st := ep.Status("claude-opus-5-5"); st[0].Quota != "0% of the week left, resets in 10h0m" {
		t.Fatalf("status %+v", st)
	}
}

// Without limits to read (API keys, the endpoint failing) it acts as
// fallback, and a limited account still hands over to the next.
// A session's title goes out with its first prompt, on another model and so
// by other limits: here Haiku by the week every model shares (budi loses
// the most of it), the Fable prompt by Fable's week (kipli). Each goes to
// its account, and one line names the prompt's. A subagent's line says
// what it is for.
func TestExpiringSaysThePromptsAccountOnly(t *testing.T) {
	info, budi, kipli := &fakeAccount{name: "info"}, &fakeAccount{name: "budi"}, &fakeAccount{name: "kipli"}
	ep := newExpiringPool(t, info, budi, kipli)
	weeks := func(name string, all, fable float64, resetsIn time.Duration) {
		r := usageOf(ep.now, all, resetsIn, 0.1)
		r.Limits = append(r.Limits, UsageLimit{Label: "Claude 7 Day (Fable)", Tier: "Fable", Window: "7d", Used: fable, ResetsAt: ep.now.Add(resetsIn)})
		ep.set(name, r)
	}
	weeks("info", 0.01, 0.01, 86*time.Hour)
	weeks("budi", 0.59, 0.83, 11*time.Hour+45*time.Minute)
	weeks("kipli", 0.28, 0.55, 30*time.Hour)
	var notes []string
	ep.OnSwitch = func(s string) { notes = append(notes, s) }
	of := func(model, session, class string) *Request {
		r := prompt(session)
		r.Model, r.Class = model, class
		return r
	}
	if got := answer(t, ep.Pool, of("claude-haiku-5-5", "", ClassAuxiliary)); got != "budi" {
		t.Fatalf("the title was answered by %q, want budi", got)
	}
	if got := answer(t, ep.Pool, of("claude-fable-5-2", "s1", ClassMain)); got != "kipli" {
		t.Fatalf("the prompt was answered by %q, want kipli", got)
	}
	if len(notes) != 1 || notes[0] != "fake: using kipli, 45% of the week left, resets in 1d6h" {
		t.Fatalf("notes %q", notes)
	}
	// The other way round: the title after the prompt says nothing either,
	// and does not make the next prompt's line go unsaid.
	notes = nil
	answer(t, ep.Pool, of("claude-haiku-5-5", "", ClassAuxiliary))
	if len(notes) != 0 {
		t.Fatalf("a title said %q", notes)
	}
	if got := answer(t, ep.Pool, of("claude-opus-5-5", "s1-sub", ClassSubagent)); got != "budi" {
		t.Fatalf("the subagent was answered by %q, want budi", got)
	}
	if len(notes) != 1 || notes[0] != "fake: using budi for a subagent on claude-opus-5-5, 41% of the week left, resets in 11h45m" {
		t.Fatalf("notes %q", notes)
	}
}

func TestExpiringWithoutLimits(t *testing.T) {
	a := &fakeAccount{name: "a", err: &APIError{Status: 429, RetryAfter: time.Hour}}
	b := &fakeAccount{name: "b"}
	p := newPool(StrategyExpiring, a, b)
	if p.Strategy() != StrategyExpiring {
		t.Fatalf("strategy %q", p.Strategy())
	}
	if got := answer(t, p, prompt("s")); got != "b" {
		t.Fatalf("answered by %q", got)
	}
	if got := answer(t, p, prompt("s")); got != "b" || a.calls != 1 {
		t.Fatalf("answered by %q, a called %d times", got, a.calls)
	}
}

func TestShortDuration(t *testing.T) {
	for d, want := range map[time.Duration]string{
		45 * time.Minute:              "45m",
		11*time.Hour + 39*time.Minute: "11h39m",
		86*time.Hour + 10*time.Minute: "3d14h",
		-time.Minute:                  "0m",
	} {
		if got := shortDuration(d); got != want {
			t.Errorf("%v: %q, want %q", d, got, want)
		}
	}
	if !strings.HasPrefix(quota{left: 0.5}.String(time.Now()), "50% of the week left") {
		t.Fatal("quota string")
	}
}
