package agent

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/akbxr/tego/internal/llm"
)

// Cache hold: a prompt cache lives for cacheTTL from the request that last
// read it (5 minutes for a subagent or tego -p, an hour for an interactive
// session). A reply that takes longer to write (a large file at a high
// effort), or tools that run longer (a build, a wait for subagents), outlive
// it, and the next request writes the whole context again at 1.25 or 2
// times the input price instead of reading it at a tenth: over a month of
// logs that was 171 requests, 1.6% of all that Anthropic was asked for.
//
// So from the moment a request goes out until the next one does, its prompt
// is read again shortly before the cache would expire (max_tokens 0, at the
// cache read price), as keepalive.go does between prompts. It stops when
// the reads have cost what the write would, or when one finds no cache.

// cacheHoldMargin: a read goes out this much of the cache's lifetime before
// its end (37 s of 5 minutes, 7.5 of 60): the request has to be sent in
// time, and a long history with images takes seconds to upload.
const cacheHoldMargin = 8

type cacheHold struct {
	cancel context.CancelFunc
	done   chan struct{}
	// Written by its goroutine; read once done is closed.
	used []llm.Usage
	last time.Time // the start of the last read that found the cache
	lost bool      // a read found no cache, or came too late for one
	err  error
}

// cacheHoldBudget is how many reads cost what writing the context again
// would.
func (a *Agent) cacheHoldBudget() int {
	r := 0.1
	if a.CacheReadRatio != nil {
		if v := a.CacheReadRatio(a.ProviderName, a.Model); v > 0 {
			r = v
		}
	}
	write := 1.25
	if a.LongCache {
		write = 2
	}
	return max(int((write-r)/r+1e-9), 1)
}

// holdCache keeps the cache of req, which is about to go out at start,
// until releaseCache. Call both from the goroutine that runs the turn.
func (a *Agent) holdCache(ctx context.Context, req *llm.Request, start time.Time) {
	if a.warmOff || a.LastCtx < keepAliveMinCtx || a.Provider == nil ||
		!llm.CanPrewarm(a.Provider, a.Model) || !llm.KnownCacheTTL(a.Provider, a.Model) {
		return
	}
	read := *req
	read.Class, read.KeepsClass, read.CachePrefix = llm.ClassKeepAlive, req.Class, len(req.Messages)
	read.Messages = make([]llm.Message, 0, len(req.Messages)+1)
	for _, m := range req.Messages {
		// Its own copy: the turn goes on, and may change old blocks,
		// while a read is encoded.
		m.Blocks = slices.Clone(m.Blocks)
		read.Messages = append(read.Messages, m)
	}
	read.Messages = append(read.Messages, llm.Message{Role: llm.RoleUser, Blocks: []llm.Block{{Type: llm.BlockText, Text: keepAlivePrompt}}})

	ctx, cancel := context.WithCancel(ctx)
	h := &cacheHold{cancel: cancel, done: make(chan struct{})}
	a.warm = h
	ttl, budget, provider := a.cacheTTL(), a.cacheHoldBudget(), a.Provider
	after, now := a.after, a.now
	if after == nil {
		after = time.After
	}
	go func() {
		defer close(h.done)
		touched := start
		for len(h.used) < budget {
			select {
			case <-ctx.Done():
				return
			case <-after(ttl - ttl/cacheHoldMargin - now().Sub(touched)):
			}
			at := now()
			if at.Sub(touched) > ttl-ttl/(4*cacheHoldMargin) {
				// Asleep or offline past the cache's end (a timer stops
				// while a Mac sleeps): a read now would write it all.
				h.lost = true
				return
			}
			u, err := llm.Prewarm(ctx, provider, &read)
			if err != nil {
				if ctx.Err() == nil {
					h.err = err
				}
				return
			}
			h.used = append(h.used, u)
			if u.CacheRead == 0 {
				h.lost = true
				return
			}
			h.last, touched = at, at
		}
	}()
}

// releaseCache ends the hold before the next request goes out, or when the
// run ends, and takes in what it did.
func (a *Agent) releaseCache() {
	h := a.warm
	if h == nil {
		return
	}
	a.warm = nil
	h.cancel()
	<-h.done
	read := 0
	for i := range h.used {
		a.addUsage(&h.used[i])
		read += h.used[i].CacheRead
	}
	if h.err != nil || h.lost {
		// A model that takes no max_tokens 0, an account that refuses, or
		// no cache where one was expected: no more in this run.
		a.warmOff = true
	}
	if h.last.After(a.lastReply) {
		a.lastReply = h.last // the cache is warm from then: not cold to the next request
	}
	if read > 0 {
		times := "1 read"
		if n := len(h.used); n != 1 {
			times = fmt.Sprintf("%d reads", n)
		}
		a.UI.OnInfo(fmt.Sprintf("kept the prompt cache alive through a long step: %s of ~%.0fk tokens, instead of writing them again", times, float64(read)/float64(len(h.used))/1000))
	}
}
