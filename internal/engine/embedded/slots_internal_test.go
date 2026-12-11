package embedded

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSlotPool_StickyLeaseAndExpiry(t *testing.T) {
	t.Parallel()
	pool := newSlotPool(1, 80*time.Millisecond)
	defer pool.close()

	// Root acquires and releases; retains a sticky lease for 80ms.
	rel, waited, err := pool.acquire(context.Background(), "root", slotPrioForeground, slotPrioForeground, true, nil)
	require.NoError(t, err)
	assert.Zero(t, waited)
	rel()

	// Subagent requests a slot while root's sticky lease is active -> must queue.
	var queued atomic.Bool
	subGot := make(chan time.Duration, 1)
	go func() {
		r, w, err := pool.acquire(context.Background(), "subagent-1", slotPrioSubagent, slotPrioSubagent, true, func() {
			queued.Store(true)
		})
		require.NoError(t, err)
		subGot <- w
		r()
	}()

	// Within 20ms (< 80ms grace), root re-acquires its sticky lease with zero wait!
	time.Sleep(20 * time.Millisecond)
	rel2, waited2, err := pool.acquire(context.Background(), "root", slotPrioForeground, slotPrioForeground, true, nil)
	require.NoError(t, err)
	assert.Zero(t, waited2)
	assert.True(t, queued.Load(), "subagent should have queued behind root's lease")
	rel2()

	// Now root stays away past 80ms -> lease expires and subagent gets the slot.
	select {
	case w := <-subGot:
		assert.GreaterOrEqual(t, w, 60*time.Millisecond)
	case <-time.After(time.Second):
		t.Fatal("subagent did not acquire slot after lease expiry")
	}

	stats := pool.snapshot()
	assert.Equal(t, int64(1), stats.LeaseHits)
	assert.Equal(t, int64(1), stats.LeaseExpiries)
	assert.Equal(t, int64(1), stats.Queued)
}

func TestSlotPool_ExplicitYieldHandsOffImmediately(t *testing.T) {
	t.Parallel()
	pool := newSlotPool(1, 5*time.Second)
	defer pool.close()

	rel, _, err := pool.acquire(context.Background(), "root", slotPrioForeground, slotPrioForeground, true, nil)
	require.NoError(t, err)
	rel()

	subGot := make(chan time.Duration, 1)
	go func() {
		r, w, err := pool.acquire(context.Background(), "subagent-1", slotPrioSubagent, slotPrioSubagent, true, nil)
		require.NoError(t, err)
		subGot <- w
		r()
	}()

	time.Sleep(15 * time.Millisecond)
	start := time.Now()
	pool.yield("root")

	select {
	case <-subGot:
		assert.Less(t, time.Since(start), 200*time.Millisecond, "explicit yield must wake subagent immediately")
	case <-time.After(time.Second):
		t.Fatal("subagent did not wake after explicit yield")
	}
	assert.Equal(t, int64(1), pool.snapshot().ExplicitYields)
}

func TestSlotPool_HigherPriorityPreemptsLeaseAndSkipsSubagentLease(t *testing.T) {
	t.Parallel()
	pool := newSlotPool(1, 5*time.Second)
	defer pool.close()

	// 1. Subagent holds active slot; root queues behind it.
	subRel, _, err := pool.acquire(context.Background(), "subagent-1", slotPrioSubagent, slotPrioSubagent, true, nil)
	require.NoError(t, err)

	rootGot := make(chan func(), 1)
	go func() {
		r, _, err := pool.acquire(context.Background(), "root", slotPrioForeground, slotPrioForeground, true, nil)
		require.NoError(t, err)
		rootGot <- r
	}()
	time.Sleep(15 * time.Millisecond)

	// When subagent releases while root is waiting, subagent MUST skip its 5s lease
	// and hand straight to root.
	start := time.Now()
	subRel()
	var rootRel func()
	select {
	case rootRel = <-rootGot:
		assert.Less(t, time.Since(start), 200*time.Millisecond)
	case <-time.After(time.Second):
		t.Fatal("root did not receive slot immediately on subagent release")
	}

	// 2. Root releases (takes 5s sticky lease). Aux unblocker (e.g. prefetch auto-review
	// or compaction) must preempt root's lease immediately without deadlock.
	rootRel()
	auxRel, waited, err := pool.acquire(context.Background(), "root", slotPrioAux, slotPrioForeground, false, nil)
	require.NoError(t, err)
	assert.Zero(t, waited)
	auxRel()

	// 3. Subagent takes a sticky lease; foreground preempts it immediately.
	subRel2, _, err := pool.acquire(context.Background(), "subagent-2", slotPrioSubagent, slotPrioSubagent, true, nil)
	require.NoError(t, err)
	subRel2()

	rootRel2, waited2, err := pool.acquire(context.Background(), "root", slotPrioForeground, slotPrioForeground, true, nil)
	require.NoError(t, err)
	assert.Zero(t, waited2)
	rootRel2()

	assert.Equal(t, int64(1), pool.snapshot().LeasePreempts)
}

func TestSlotPool_CancelWhileQueuedDoesNotLeakSlot(t *testing.T) {
	t.Parallel()
	pool := newSlotPool(1, -1) // immediate release
	defer pool.close()

	rel, _, err := pool.acquire(context.Background(), "root", slotPrioForeground, slotPrioForeground, true, nil)
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		_, _, err := pool.acquire(ctx, "subagent-1", slotPrioSubagent, slotPrioSubagent, true, nil)
		errCh <- err
	}()
	time.Sleep(15 * time.Millisecond)
	cancel()

	require.ErrorIs(t, <-errCh, context.Canceled)
	rel()

	// Slot must still be cleanly acquirable afterwards.
	rel2, waited, err := pool.acquire(context.Background(), "subagent-2", slotPrioSubagent, slotPrioSubagent, true, nil)
	require.NoError(t, err)
	assert.Zero(t, waited)
	rel2()
}

func TestSlotPool_ConcurrentStressNeverExceedsLimit(t *testing.T) {
	t.Parallel()
	const limit = 2
	pool := newSlotPool(limit, 5*time.Millisecond)
	defer pool.close()

	var inFlight atomic.Int32
	var maxSeen atomic.Int32
	var wg sync.WaitGroup

	for i := range 16 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			sid := "subagent-worker"
			prio := slotPrioSubagent
			if id == 0 {
				sid = "root"
				prio = slotPrioForeground
			}
			for j := range 20 {
				ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
				rel, _, err := pool.acquire(ctx, sid, prio, prio, true, nil)
				cancel()
				if err != nil {
					continue
				}
				cur := inFlight.Add(1)
				for {
					old := maxSeen.Load()
					if cur <= old || maxSeen.CompareAndSwap(old, cur) {
						break
					}
				}
				time.Sleep(time.Millisecond)
				inFlight.Add(-1)
				rel()
				if j%3 == 0 {
					pool.yield(sid)
				}
			}
		}(i)
	}
	wg.Wait()
	assert.LessOrEqual(t, maxSeen.Load(), int32(limit))
}
