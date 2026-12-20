package llm

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Account strategies for a Pool.
const (
	StrategyFallback   = "fallback"    // stay on one account; switch only when it hits a limit
	StrategyRoundRobin = "round-robin" // next account for every new user prompt; also switches on limits
	// A new prompt whose cache has gone cold goes to the account whose
	// weekly quota is lost fastest if unused (most left per hour until its
	// reset); also switches on limits.
	StrategyExpiring = "expiring"
)

// PoolMember is one account of a provider.
type PoolMember struct {
	Label    string // e.g. the account email
	Provider Provider
	// Usage reads the account's subscription limits (expiring strategy);
	// nil when it has none to read (an API key).
	Usage func(context.Context) (*UsageReport, error)
}

// Pool spreads requests for one provider over several accounts. When the
// account in use reports a rate/usage limit (or rejects its credentials)
// before streaming anything, the pool puts it on cooldown and retries the
// same request on the next account. A whole turn (prompt plus its tool
// rounds) stays on one account so the provider's prompt cache stays warm.
type Pool struct {
	name     string
	strategy string
	members  []*poolMember
	OnSwitch func(msg string) // optional: reports account switches

	mu       sync.Mutex
	current  int                  // fallback: account in use; also the last account used
	rr       int                  // round-robin cursor
	sessions map[string]int       // session -> account for the turn in progress
	asking   map[string]int       // session -> account its request in flight was sent to
	cut      map[string]int       // session -> account whose response was cut off mid-stream: its retry goes there
	lastUse  map[string]time.Time // session -> its last answered request
	told     string               // expiring: the account last picked or said, so concurrent requests say it once
	fetching chan struct{}        // closed when the usage refresh in flight ends
	listing  chan struct{}        // closed when the read of the model lists in flight ends
	now      func() time.Time
}

type poolMember struct {
	PoolMember
	coolUntil time.Time // on the wall clock (Pool.now)
	reason    string
	// rateLimited: the rest is for a rate limit (a 429 that is not a used
	// up quota), which passes within its Retry-After.
	rateLimited bool
	usage       *UsageReport // last read (expiring strategy)
	usageAt     time.Time    // when it was read, or last failed to be
	// lacks: models the account answered 404 for, until when that is
	// believed (Antigravity gives gemini-4-neon to some accounts only).
	lacks map[string]time.Time
	// models: what the account lists, read where a provider's accounts
	// differ (refreshModels); nil when not read. modelsNext is when it is
	// read again.
	models     map[string]bool
	modelsNext time.Time
}

// lacksFor is how long an account that answered 404 for a model is not
// asked for it again: access to a model can come later.
const lacksFor = time.Hour

const (
	modelsFresh   = time.Hour       // an account's model list is read again after this
	modelsRetry   = 5 * time.Minute // ... and this after a read that failed
	modelsTimeout = 4 * time.Second // the longest a request waits for the lists
)

// modelsVary is a provider whose accounts offer different models. A pool
// of them asks each account for its list before it chooses one, so a
// request starts on an account that has the model instead of finding out
// by a 404 which do not.
type modelsVary interface{ ModelsVaryByAccount() bool }

// isModelMissing reports a 404: the account doesn't offer the model.
func isModelMissing(err error) bool {
	var ae *APIError
	return errors.As(err, &ae) && ae.Status == http.StatusNotFound
}

// lacking reports whether account i is believed not to offer model: it
// answered 404 for it lately, or its list is without it while another
// account's has it. A name no list has (a raw id) says nothing of anyone.
// Callers hold p.mu.
func (p *Pool) lacking(i int, model string) bool {
	m := p.members[i]
	if p.now().Before(m.lacks[model]) {
		return true
	}
	if m.models == nil || m.models[model] {
		return false
	}
	for _, o := range p.members {
		if o.models[model] {
			return true
		}
	}
	return false
}

// refreshModels reads the model lists that are due, at most modelsTimeout
// long, where the provider's accounts differ in what they offer. One read
// runs at a time; others wait for it.
func (p *Pool) refreshModels(ctx context.Context) {
	if len(p.members) < 2 {
		return
	}
	if v, ok := p.members[0].Provider.(modelsVary); !ok || !v.ModelsVaryByAccount() {
		return
	}
	p.mu.Lock()
	if wait := p.listing; wait != nil {
		p.mu.Unlock()
		select {
		case <-wait:
		case <-ctx.Done():
		}
		return
	}
	now := p.now()
	var due []*poolMember
	for _, m := range p.members {
		if _, ok := m.Provider.(ModelLister); ok && !now.Before(m.modelsNext) {
			due = append(due, m)
		}
	}
	if len(due) == 0 {
		p.mu.Unlock()
		return
	}
	done := make(chan struct{})
	p.listing = done
	p.mu.Unlock()

	ctx, cancel := context.WithTimeout(ctx, modelsTimeout)
	defer cancel()
	type result struct {
		m   *poolMember
		ids []string
	}
	results := make(chan result, len(due))
	for _, m := range due {
		go func() {
			ids, err := m.Provider.(ModelLister).ListModels(ctx)
			if err != nil {
				ids = nil
			}
			results <- result{m, ids}
		}()
	}
	got := map[*poolMember][]string{}
	for range due {
		select {
		case res := <-results:
			got[res.m] = res.ids
		case <-ctx.Done():
		}
		if ctx.Err() != nil {
			break
		}
	}
	p.mu.Lock()
	now = p.now()
	for _, m := range due {
		ids := got[m]
		if len(ids) == 0 { // failed, or late: what was known stands
			m.modelsNext = now.Add(modelsRetry)
			continue
		}
		m.models = make(map[string]bool, len(ids))
		for _, id := range ids {
			m.models[id] = true
		}
		m.modelsNext = now.Add(modelsFresh)
	}
	p.listing = nil
	p.mu.Unlock()
	close(done)
}

// order is the accounts a request tries, start first. In expiring mode
// the others follow as that strategy ranks them, so an account that is
// limited hands over to the one the pick would have chosen without it;
// the rest, and in the other modes all of them, follow in rotation order.
func (p *Pool) order(req *Request, start int) []int {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := len(p.members)
	out, seen := make([]int, 0, n), make([]bool, n)
	add := func(i int) {
		if !seen[i] {
			seen[i], out = true, append(out, i)
		}
	}
	add(start)
	if p.strategy == StrategyExpiring {
		for _, r := range p.expiringRank(req.Model, p.now()) {
			add(r.i)
		}
	}
	for k := 1; k < n; k++ {
		add((start + k) % n)
	}
	return out
}

// limitReason is err's first line for a note, cut short unless it carries
// a link: the page an account has to be verified on is no use in part.
// The cut leaves room for when a quota resets ("Individual quota reached.
// Please upgrade your subscription to increase your limits. Resets in
// 51h8m57s.").
func limitReason(err error) string {
	s := firstLine(err.Error())
	if strings.Contains(s, "https://") {
		return truncate(s, 600)
	}
	return truncate(s, 160)
}

func NewPool(name, strategy string, members []PoolMember) *Pool {
	if strategy != StrategyRoundRobin && strategy != StrategyExpiring {
		strategy = StrategyFallback
	}
	p := &Pool{name: name, strategy: strategy, sessions: map[string]int{}, asking: map[string]int{}, cut: map[string]int{}, lastUse: map[string]time.Time{}, now: wallNow}
	for _, m := range members {
		p.members = append(p.members, &poolMember{PoolMember: m})
	}
	return p
}

func (p *Pool) Name() string { return p.name }

// ClearsToolResults and DefersTools: the accounts of a pool are one kind
// of provider, so the first member answers for all.
func (p *Pool) ClearsToolResults(model string) bool {
	return len(p.members) > 0 && ClearsToolResults(p.members[0].Provider, model)
}

func (p *Pool) KnownCacheTTL(model string) bool {
	return len(p.members) > 0 && KnownCacheTTL(p.members[0].Provider, model)
}

func (p *Pool) ImplicitPrefixCache(model string) bool {
	return len(p.members) > 0 && HasImplicitCache(p.members[0].Provider, model)
}

func (p *Pool) DefersTools(model string) bool {
	return len(p.members) > 0 && DefersTools(p.members[0].Provider, model)
}

func (p *Pool) TakesVideo(model string) bool {
	return len(p.members) > 0 && TakesVideo(p.members[0].Provider, model)
}

func (p *Pool) MaxMedia(model string) (images, bytes int) {
	if len(p.members) == 0 {
		return 0, 0
	}
	return MaxMedia(p.members[0].Provider, model)
}

func (p *Pool) TakesAudio(model string) bool {
	return len(p.members) > 0 && TakesAudio(p.members[0].Provider, model)
}

func (p *Pool) AudioForm(model string) AudioForm {
	if len(p.members) == 0 {
		return AudioForm{}
	}
	return AudioFormOf(p.members[0].Provider, model)
}

// ContextWindow is the smallest window an account reports for model: a
// request may go to any of them. 0 when none reports one.
func (p *Pool) ContextWindow(ctx context.Context, model string) int {
	windows := make([]int, len(p.members))
	var wg sync.WaitGroup
	for i, m := range p.members {
		wg.Add(1)
		go func() {
			defer wg.Done()
			windows[i] = ContextWindow(ctx, m.Provider, model)
		}()
	}
	wg.Wait()
	least := 0
	for _, w := range windows {
		if w > 0 && (least == 0 || w < least) {
			least = w
		}
	}
	return least
}

type failFastKey struct{}

// failFastLimits reports whether rate-limit errors should be returned
// immediately (the pool fails over) instead of retried with backoff.
func failFastLimits(ctx context.Context) bool { return ctx.Value(failFastKey{}) != nil }

// IsAccountLimit reports errors tied to the account rather than the
// service: rate/usage/quota limits and rejected credentials.
func IsAccountLimit(err error) bool {
	var ae *APIError
	if errors.As(err, &ae) {
		switch ae.Status {
		case http.StatusTooManyRequests, http.StatusUnauthorized, http.StatusForbidden, http.StatusPaymentRequired:
			return true
		}
	}
	s := strings.ToLower(err.Error())
	for _, k := range []string{"rate_limit", "rate limit", "usage_limit", "usage limit", "quota", "resource_exhausted", "extra usage", "not logged in", "token expired", "auth: refresh"} {
		if strings.Contains(s, k) {
			return true
		}
	}
	return false
}

// poolMaxWait: when every account rests from a rate limit and one is back
// within this, a request waits for it instead of failing.
const poolMaxWait = time.Minute

// isRateLimit reports a 429 that passes with time, not a used up quota.
func isRateLimit(err error) bool {
	var ae *APIError
	return errors.As(err, &ae) && ae.Status == http.StatusTooManyRequests && ae.retryable()
}

// cooldown is how long an account sits out after err.
func cooldown(err error) time.Duration {
	var ae *APIError
	if errors.As(err, &ae) {
		if ae.RetryAfter > 0 {
			return min(ae.RetryAfter, 6*time.Hour)
		}
		if ae.Status == http.StatusUnauthorized || ae.Status == http.StatusForbidden {
			return 10 * time.Minute
		}
	}
	return time.Minute
}

// pick chooses the starting account for req: a new prompt in round-robin
// mode takes the next account, in expiring mode the account chosen by
// expiringPick; otherwise the turn's account is reused. note says why an
// expiring pick moved to another account.
func (p *Pool) pick(req *Request) (i int, note string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if i, ok := p.cut[req.SessionID]; ok {
		// Asked again after a response was cut off: the same account, whose
		// cache holds the prompt, even when it is a turn's first request.
		delete(p.cut, req.SessionID)
		return i, ""
	}
	newTurn := isNewTurn(req)
	if p.strategy == StrategyExpiring {
		return p.expiringPick(req, newTurn)
	}
	if p.strategy == StrategyRoundRobin {
		if i, ok := p.sessions[req.SessionID]; ok && !newTurn {
			return i, ""
		}
		i := p.rr % len(p.members)
		p.rr++
		return i, ""
	}
	if i, ok := p.sessions[req.SessionID]; ok && !newTurn {
		return i, ""
	}
	return p.current, ""
}

func isNewTurn(req *Request) bool {
	return len(req.Messages) == 0 || isPromptMessage(req.Messages[len(req.Messages)-1])
}

func (p *Pool) CanPrewarm(model string) bool {
	return len(p.members) > 0 && CanPrewarm(p.members[0].Provider, model)
}

// Prewarm goes to the account the session's request in flight was sent
// to, or its last turn used, as the cache it keeps is that account's;
// there is no switching on a limit.
func (p *Pool) Prewarm(ctx context.Context, req *Request) (Usage, error) {
	p.mu.Lock()
	i, ok := p.asking[req.SessionID]
	if !ok {
		i, ok = p.sessions[req.SessionID]
	}
	if !ok {
		i = p.current
	}
	p.mu.Unlock()
	return Prewarm(ctx, p.members[i].Provider, req)
}

func isPromptMessage(m Message) bool {
	if m.Role != RoleUser {
		return false
	}
	for _, b := range m.Blocks {
		if b.Type == BlockToolResult {
			return false
		}
	}
	return true
}

func (p *Pool) Stream(ctx context.Context, req *Request, onEvent func(Event)) (*Message, error) {
	// What the choice goes by: the accounts' model lists, and for a new
	// prompt in expiring mode their limits, read side by side. Both are
	// kept, so most requests read neither.
	if p.strategy == StrategyExpiring && isNewTurn(req) {
		listed := make(chan struct{})
		go func() { defer close(listed); p.refreshModels(ctx) }()
		p.refreshUsage(ctx)
		<-listed
	} else {
		p.refreshModels(ctx)
	}
	start, note := p.pick(req)
	if note != "" && p.OnSwitch != nil {
		p.OnSwitch(note)
	}
	defer func() { // answered, sessions has the account
		p.mu.Lock()
		delete(p.asking, req.SessionID)
		p.mu.Unlock()
	}()
	n := len(p.members)
	if n > 1 {
		// Limits switch accounts; a single account waits them out itself.
		ctx = context.WithValue(ctx, failFastKey{}, true)
	}
	var lastErr error
	var lastMsg *Message
	tried := 0
	announce := true     // say when another account than the first tried takes over
	first := -1          // the first account tried: start, unless it lacks the model
	var missing []string // accounts that answered 404 for the model
	// attempt streams req on account i; done is false when it hit a limit
	// before streaming anything and now rests, or doesn't offer the model,
	// so another may take over.
	attempt := func(i int) (msg *Message, err error, done bool) {
		tried++
		m := p.members[i]
		if first < 0 {
			first = i
		}
		if i != first && announce && p.OnSwitch != nil {
			p.OnSwitch(fmt.Sprintf("%s: switching to %s", p.name, m.Label))
		}
		emitted := false
		// After 404s from others, the account that answers is named before
		// its answer.
		noted := len(missing) == 0 || p.OnSwitch == nil
		note := func() {
			if !noted {
				noted = true
				p.OnSwitch(fmt.Sprintf("%s: %s isn't offered on %s; using %s", p.name, req.Model, strings.Join(missing, ", "), m.Label))
			}
		}
		p.mu.Lock()
		p.asking[req.SessionID] = i
		p.mu.Unlock()
		msg, err = m.Provider.Stream(ctx, req, func(e Event) {
			emitted = true
			note()
			if onEvent != nil {
				onEvent(e)
			}
		})
		if err == nil {
			p.mu.Lock()
			p.current, p.sessions[req.SessionID] = i, i
			p.lastUse[req.SessionID] = p.now()
			m.coolUntil, m.reason, m.rateLimited = time.Time{}, "", false
			delete(m.lacks, req.Model)
			if p.strategy == StrategyRoundRobin && i != start {
				p.rr = i + 1 // continue the rotation after the account that answered
			}
			p.mu.Unlock()
			note()
			return msg, nil, true
		}
		if emitted && ctx.Err() == nil {
			p.mu.Lock()
			p.cut[req.SessionID] = i
			p.mu.Unlock()
		}
		if ctx.Err() != nil || emitted || n == 1 {
			return msg, err, true
		}
		if isModelMissing(err) {
			// Another account may have the model: no rest, as this one
			// still serves others; the line on success names them all.
			p.mu.Lock()
			if m.lacks == nil {
				m.lacks = map[string]time.Time{}
			}
			m.lacks[req.Model] = p.now().Add(lacksFor)
			p.mu.Unlock()
			missing = append(missing, m.Label)
			announce = false
			lastErr, lastMsg = err, msg
			return msg, err, false
		}
		if !IsAccountLimit(err) {
			return msg, err, true
		}
		d, reason := cooldown(err), limitReason(err)
		p.mu.Lock()
		m.coolUntil, m.reason, m.rateLimited = p.now().Add(d), reason, isRateLimit(err)
		p.mu.Unlock()
		if p.OnSwitch != nil {
			p.OnSwitch(fmt.Sprintf("%s: %s hit a limit (%s); resting it for %s", p.name, m.Label, reason, d.Round(time.Second)))
		}
		lastErr, lastMsg = err, msg
		return msg, err, false
	}
	// Accounts not resting first, in the strategy's order. Those known not
	// to offer the model come only when no other is left: that may have
	// changed.
	order := p.order(req, start)
	for _, lackers := range []bool{false, true} {
		if lackers && tried > 0 {
			break
		}
		for _, i := range order {
			p.mu.Lock()
			lacks := p.lacking(i, req.Model)
			p.mu.Unlock()
			if p.resting(i) || lacks != lackers {
				continue
			}
			if msg, err, done := attempt(i); done {
				return msg, err
			}
		}
	}
	if tried > 0 && len(missing) == tried {
		if tried == n {
			return lastMsg, fmt.Errorf("%s: none of the %d accounts offers %s: %w", p.name, n, req.Model, lastErr)
		}
		return lastMsg, fmt.Errorf("%s: %s isn't offered on %d accounts, and the other %d are limited: %w", p.name, req.Model, tried, n-tried, lastErr)
	}
	if tried == 0 {
		// All rest: a rest is a guess, so the account back soonest is
		// tried anyway.
		if msg, err, done := attempt(p.soonest(start)); done {
			return msg, err
		}
	}
	// Every account rests now. When all of them hit a rate limit and one is
	// back within poolMaxWait, wait for it and try it once more.
	if i, wait, ok := p.shortWait(start); ok {
		if p.OnSwitch != nil {
			p.OnSwitch(fmt.Sprintf("%s: every account is rate limited; waiting %s for %s", p.name,
				max(wait, time.Second).Round(time.Second), p.members[i].Label))
		}
		if err := sleepCtx(ctx, wait); err != nil {
			msg := &Message{Role: RoleAssistant}
			if lastMsg != nil {
				c := *lastMsg
				msg = &c
			}
			msg.StopReason = "aborted"
			return msg, err
		}
		announce = false // the wait named it
		if msg, err, done := attempt(i); done {
			return msg, err
		}
	}
	if lastErr == nil {
		lastErr = errors.New("no usable account")
	}
	return lastMsg, fmt.Errorf("%s: all %d accounts are limited (tried %d): %w", p.name, n, tried, lastErr)
}

// resting reports whether account i is on cooldown. Rests run on the wall
// clock (p.now), as the limits they wait out reset by it: a laptop's sleep
// must not stretch them.
func (p *Pool) resting(i int) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.now().Before(p.members[i].coolUntil)
}

// soonest is the account whose rest ends first; ties go to the one first
// in rotation order from start.
func (p *Pool) soonest(start int) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := len(p.members)
	best := start % n
	for k := 1; k < n; k++ {
		if i := (start + k) % n; p.members[i].coolUntil.Before(p.members[best].coolUntil) {
			best = i
		}
	}
	return best
}

// shortWait reports, when every account rests from a rate limit, the one
// back soonest and how long until then, if that is within poolMaxWait.
func (p *Pool) shortWait(start int) (i int, wait time.Duration, ok bool) {
	i = p.soonest(start)
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, m := range p.members {
		if !m.rateLimited {
			return 0, 0, false // a used up quota or a login: waiting does not help
		}
	}
	wait = max(p.members[i].coolUntil.Sub(p.now()), 0)
	return i, wait, wait <= poolMaxWait
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(s, "\n")
	return line
}

// AccountStatus is one line of /accounts output.
type AccountStatus struct {
	Label     string
	Active    bool
	CoolUntil time.Time
	Reason    string
	Quota     string // expiring strategy: its weekly quota, e.g. "80% of the week left, resets in 11h"
	Lacks     bool   // it is believed not to offer the model asked about
}

// Status reports on every account; model is the one in use, which the
// weekly quota that binds and Lacks go by ("": limits every model shares).
func (p *Pool) Status(model string) []AccountStatus {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]AccountStatus, len(p.members))
	now := p.now()
	for i, m := range p.members {
		out[i] = AccountStatus{Label: m.Label, Active: i == p.current, CoolUntil: m.coolUntil, Reason: m.reason, Lacks: model != "" && p.lacking(i, model)}
		if p.strategy == StrategyExpiring && m.usage != nil {
			if q, ok := weeklyQuota(m.usage, model, now); ok {
				out[i].Quota = q.String(now)
			}
		}
	}
	return out
}

func (p *Pool) Strategy() string { return p.strategy }

// ListModels lists the models any account offers: accounts of one
// provider can differ (Antigravity gives gemini-4-neon to some), and a
// request goes to one that has the model. It fails only when every account
// does.
func (p *Pool) ListModels(ctx context.Context) ([]string, error) {
	lists := make([][]string, len(p.members))
	errs := make([]error, len(p.members))
	var wg sync.WaitGroup
	for i, m := range p.members {
		l, ok := m.Provider.(ModelLister)
		if !ok {
			errs[i] = errors.New("provider cannot list models")
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			lists[i], errs[i] = l.ListModels(ctx)
		}()
	}
	wg.Wait()
	seen := map[string]bool{}
	var out []string
	var firstErr error
	listed := false
	for i, ids := range lists {
		if errs[i] != nil {
			firstErr = cmp.Or(firstErr, errs[i])
			continue
		}
		listed = true
		for _, id := range ids {
			if !seen[id] {
				seen[id] = true
				out = append(out, id)
			}
		}
	}
	if !listed {
		return nil, firstErr
	}
	return out, nil // the first account's order (Anthropic's is newest first), then others' extras
}

// WebSearch starts on the account in use and moves on when it is limited.
func (p *Pool) WebSearch(ctx context.Context, model, query string) (*WebResult, error) {
	p.mu.Lock()
	start := p.current
	p.mu.Unlock()
	var err error
	for k := range p.members {
		m := p.members[(start+k)%len(p.members)]
		w, ok := m.Provider.(WebSearcher)
		if !ok {
			return nil, errors.New("provider has no native web search")
		}
		var res *WebResult
		if res, err = w.WebSearch(ctx, model, query); err == nil || ctx.Err() != nil || !IsAccountLimit(err) {
			return res, err
		}
	}
	return nil, err
}

// wallNow is time.Now without its monotonic reading, which stops while a
// Mac sleeps: cache lifetimes run on the provider's clock.
func wallNow() time.Time { return time.Now().Round(0) }
