package embedded

import (
	"context"
	"slices"
	"sync"
	"time"
)

// DefaultSlotYieldAfter is how long a session keeps a sticky soft lease on a
// thinking slot after finishing a model call before handing it to a waiting
// peer or lower-priority session. Fast tool loops stay pinned to the slot
// without server-side KV park/restore churn; slower external waits (>1s) hand
// the slot to a waiting subagent.
const DefaultSlotYieldAfter = time.Second

// slotPriority orders callers when a thinking slot opens.
type slotPriority int

const (
	slotPrioSubagent   slotPriority = 1
	slotPrioForeground slotPriority = 2
	slotPrioAux        slotPriority = 3 // auto-review and compaction unblockers
)

// SlotStats summarizes thinking-slot scheduling activity for an Engine.
type SlotStats struct {
	Limit          int           `json:"limit"`
	YieldAfter     time.Duration `json:"yield_after"`
	Acquires       int64         `json:"acquires"`
	Immediate      int64         `json:"immediate"`
	LeaseHits      int64         `json:"lease_hits"`
	Queued         int64         `json:"queued"`
	LeasePreempts  int64         `json:"lease_preempts"`
	LeaseExpiries  int64         `json:"lease_expiries"`
	ExplicitYields int64         `json:"explicit_yields"`
	TotalWait      time.Duration `json:"total_wait"`
}

type slotHolder struct {
	sessionID  string
	prio       slotPriority
	leasePrio  slotPriority
	allowLease bool
}

type slotLease struct {
	sessionID string
	prio      slotPriority
	seq       uint64
	timer     *time.Timer
}

type slotWaiter struct {
	sessionID  string
	prio       slotPriority
	leasePrio  slotPriority
	allowLease bool
	seq        uint64
	ready      chan uint64
	granted    bool
}

// slotPool bounds concurrent in-flight model calls across an Engine (root
// session, subagents, compaction, auto-review, and advisor). When a session
// finishes a turn call it keeps a revocable sticky lease for yieldAfter so
// quick tool calls reuse its slot without bouncing KV state; higher-priority
// callers (foreground over subagents, aux unblockers over turns) preempt
// lower-priority leases immediately, and known-long waits release leases at
// once via yield.
type slotPool struct {
	limit      int
	yieldAfter time.Duration

	mu      sync.Mutex
	nextSeq uint64
	active  map[uint64]slotHolder
	leases  map[string]*slotLease
	waiters []*slotWaiter
	closed  bool
	stats   SlotStats
}

func newSlotPool(limit int, yieldAfter time.Duration) *slotPool {
	if limit <= 0 {
		return nil
	}
	if yieldAfter == 0 {
		yieldAfter = DefaultSlotYieldAfter
	} else if yieldAfter < 0 {
		yieldAfter = 0
	}

	return &slotPool{
		limit:      limit,
		yieldAfter: yieldAfter,
		active:     map[uint64]slotHolder{},
		leases:     map[string]*slotLease{},
		stats:      SlotStats{Limit: limit, YieldAfter: yieldAfter},
	}
}

func (p *slotPool) nextTokenLocked() uint64 {
	p.nextSeq++

	return p.nextSeq
}

// acquire obtains one thinking slot. onWait, when set, runs right before
// blocking when no slot is immediately available. The returned release func is
// idempotent.
func (p *slotPool) acquire(ctx context.Context, sessionID string, prio, leasePrio slotPriority, allowLease bool, onWait func()) (func(), time.Duration, error) {
	if p == nil {
		return func() {}, 0, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}

	p.mu.Lock()
	p.stats.Acquires++
	holder := slotHolder{sessionID: sessionID, prio: prio, leasePrio: leasePrio, allowLease: allowLease}

	// 1. Reuse this session's own sticky lease immediately.
	if lease, ok := p.leases[sessionID]; ok {
		lease.timer.Stop()
		delete(p.leases, sessionID)
		tok := p.nextTokenLocked()
		p.active[tok] = holder
		p.stats.LeaseHits++
		p.mu.Unlock()

		return p.releaser(tok), 0, nil
	}

	// 2. Claim a free slot if capacity remains.
	if len(p.active)+len(p.leases) < p.limit {
		tok := p.nextTokenLocked()
		p.active[tok] = holder
		p.stats.Immediate++
		p.mu.Unlock()

		return p.releaser(tok), 0, nil
	}

	// 3. Higher-priority callers preempt the lowest-priority (oldest) lease.
	if victim := p.preemptableLeaseLocked(prio); victim != nil {
		victim.timer.Stop()
		delete(p.leases, victim.sessionID)
		tok := p.nextTokenLocked()
		p.active[tok] = holder
		p.stats.LeasePreempts++
		p.mu.Unlock()

		return p.releaser(tok), 0, nil
	}

	// 4. Queue until a slot opens or ctx is canceled.
	w := &slotWaiter{
		sessionID:  sessionID,
		prio:       prio,
		leasePrio:  leasePrio,
		allowLease: allowLease,
		seq:        p.nextTokenLocked(),
		ready:      make(chan uint64, 1),
	}
	p.waiters = append(p.waiters, w)
	p.stats.Queued++
	p.mu.Unlock()

	if onWait != nil {
		onWait()
	}

	start := time.Now()
	select {
	case tok := <-w.ready:
		waited := time.Since(start)
		p.mu.Lock()
		p.stats.TotalWait += waited
		p.mu.Unlock()

		return p.releaser(tok), waited, nil
	case <-ctx.Done():
		waited := time.Since(start)
		p.mu.Lock()
		if !w.granted {
			p.waiters = slices.DeleteFunc(p.waiters, func(cand *slotWaiter) bool { return cand == w })
			p.mu.Unlock()

			return nil, waited, ctx.Err()
		}
		tok := <-w.ready
		p.mu.Unlock()
		// Granted concurrently with cancellation: release without a lease.
		p.releaseToken(tok, false)

		return nil, waited, ctx.Err()
	}
}

func (p *slotPool) releaser(tok uint64) func() {
	var once sync.Once

	return func() {
		once.Do(func() { p.releaseToken(tok, true) })
	}
}

func (p *slotPool) releaseToken(tok uint64, keepLease bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	h, ok := p.active[tok]
	if !ok {
		return
	}
	delete(p.active, tok)

	grantLease := keepLease && h.allowLease && p.yieldAfter > 0 && !p.closed &&
		h.sessionID != "" && p.leases[h.sessionID] == nil && !p.hasHigherWaiterLocked(h.leasePrio)
	if grantLease {
		seq := p.nextTokenLocked()
		lease := &slotLease{sessionID: h.sessionID, prio: h.leasePrio, seq: seq}
		lease.timer = time.AfterFunc(p.yieldAfter, func() { p.expireLease(h.sessionID, seq) })
		p.leases[h.sessionID] = lease

		return
	}

	p.dispatchLocked()
}

func (p *slotPool) expireLease(sessionID string, seq uint64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	lease, ok := p.leases[sessionID]
	if !ok || lease.seq != seq {
		return
	}
	delete(p.leases, sessionID)
	p.stats.LeaseExpiries++
	p.dispatchLocked()
}

// yield immediately revokes sessionID's sticky lease (if any), waking a
// waiting caller without waiting for yieldAfter to elapse.
func (p *slotPool) yield(sessionID string) {
	if p == nil || sessionID == "" {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	lease, ok := p.leases[sessionID]
	if !ok {
		return
	}
	lease.timer.Stop()
	delete(p.leases, sessionID)
	p.stats.ExplicitYields++
	p.dispatchLocked()
}

// close cancels every sticky lease timer and wakes any remaining waiters.
func (p *slotPool) close() {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.closed = true
	for id, lease := range p.leases {
		lease.timer.Stop()
		delete(p.leases, id)
	}
	p.dispatchLocked()
}

// snapshot returns a copy of the pool's counters.
func (p *slotPool) snapshot() SlotStats {
	if p == nil {
		return SlotStats{}
	}
	p.mu.Lock()
	defer p.mu.Unlock()

	return p.stats
}

func (p *slotPool) preemptableLeaseLocked(prio slotPriority) *slotLease {
	var best *slotLease
	for _, lease := range p.leases {
		if lease.prio >= prio {
			continue
		}
		if best == nil || lease.prio < best.prio || (lease.prio == best.prio && lease.seq < best.seq) {
			best = lease
		}
	}

	return best
}

func (p *slotPool) hasHigherWaiterLocked(prio slotPriority) bool {
	for _, w := range p.waiters {
		if w.prio > prio {
			return true
		}
	}

	return false
}

// dispatchLocked grants free capacity to the highest-priority (then oldest)
// waiting callers.
func (p *slotPool) dispatchLocked() {
	for len(p.waiters) > 0 && len(p.active)+len(p.leases) < p.limit {
		best := 0
		for i := 1; i < len(p.waiters); i++ {
			a, b := p.waiters[i], p.waiters[best]
			if a.prio > b.prio || (a.prio == b.prio && a.seq < b.seq) {
				best = i
			}
		}
		w := p.waiters[best]
		p.waiters = slices.Delete(p.waiters, best, best+1)
		w.granted = true
		tok := p.nextTokenLocked()
		p.active[tok] = slotHolder{
			sessionID:  w.sessionID,
			prio:       w.prio,
			leasePrio:  w.leasePrio,
			allowLease: w.allowLease,
		}
		w.ready <- tok
	}
}
