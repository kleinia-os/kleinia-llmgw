package server

import (
	"sync"

	"kleinia.io/llmgw/internal/quota"
	"kleinia.io/llmgw/internal/store"
)

// inflight tracks what each metered identity currently has in flight:
// requests that passed their quota check but have not reached the usage
// ledger yet. Quota checks add it to the ledger windows, so a burst of
// concurrent requests cannot all pass a check that only counts completed
// rows. Identities without a key row or an AID are not tracked: nothing in
// the ledger attributes their traffic, so nothing can be reserved either.
type inflight struct {
	mu    sync.Mutex
	byKey map[int64]*reservation
	byAid map[string]*reservation
}

type reservation struct {
	requests int64
	tokens   int64
}

// reserve admits one request of estTokens tokens for key and returns what
// the identity had in flight before this request: ledger windows plus this
// value plus the new request's own estimate are what the quota check
// compares against the limits.
func (f *inflight) reserve(key store.Key, estTokens int64) quota.Reserved {
	f.mu.Lock()
	defer f.mu.Unlock()
	r := f.slot(key)
	if r == nil {
		return quota.Reserved{}
	}
	before := quota.Reserved{Requests: r.requests, Tokens: r.tokens}
	r.requests++
	r.tokens += estTokens
	return before
}

// release gives one request of estTokens tokens back.
func (f *inflight) release(key store.Key, estTokens int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r := f.slot(key)
	if r == nil {
		return
	}
	if r.requests > 0 {
		r.requests--
	}
	if r.tokens -= estTokens; r.tokens < 0 {
		r.tokens = 0
	}
}

// slot returns the identity's counters, creating them on first use; nil for
// identities that are not metered. The caller holds f.mu.
func (f *inflight) slot(key store.Key) *reservation {
	switch {
	case key.ID != 0:
		if f.byKey == nil {
			f.byKey = map[int64]*reservation{}
		}
		r := f.byKey[key.ID]
		if r == nil {
			r = &reservation{}
			f.byKey[key.ID] = r
		}
		return r
	case key.AID != "":
		if f.byAid == nil {
			f.byAid = map[string]*reservation{}
		}
		r := f.byAid[key.AID]
		if r == nil {
			r = &reservation{}
			f.byAid[key.AID] = r
		}
		return r
	}
	return nil
}
