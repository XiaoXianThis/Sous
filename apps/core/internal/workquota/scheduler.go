package workquota

import (
	"context"
	"time"
)

type Priority int8

const BackgroundSummary Priority = -1 // opportunistic, no persisted execution cursor

const (
	Normal Priority = iota
	ApprovedUrgent
	UserInitiated
)

// Candidate is an eligible start or continuation. The caller derives priority
// from the authenticated origin and retains its pinned pool and enqueue order.
// Before presenting it the writer must check authorization, dependencies, copy
// eligibility, and any other non-quota gates.
type Candidate struct {
	TaskID     string
	BotID      string
	PoolID     string
	EnqueueSeq int64
	Priority   Priority
}

// Lease is live resource usage, including work that may still be draining.
// Legacy work can hold a machine slot without a pool; background inference
// can hold a pool slot without a machine or bot slot.
type Lease struct {
	TaskID  string
	BotID   string
	PoolID  string
	Machine bool
}

// Snapshot contains one consistent read of the queue and its resources.
// LastBot is the bot of the last committed execution claim in each lane.
type Snapshot struct {
	Candidates   []Candidate
	Leases       []Lease
	Pools        map[string]Pool
	BotLimits    map[string]int
	MachineSlots int
	LastBot      [UserInitiated + 1]string
}

// Decision describes the next claim, or an absolute time to wake up if no
// eligible work can start now. Releases and eligibility changes also wake it.
type Decision struct {
	Next      *Candidate
	PoolEpoch uint64
	WakeAt    time.Time
}

type ClaimResult struct {
	Decision
	LeaseID string
}

// ClaimStore must evaluate choose in a transaction (or retry on a conflicting
// snapshot). An execution lease and its LastBot update commit together, or
// neither does. BackgroundSummary claims hold only a pool slot and never update
// LastBot. A LeaseID is returned only after commit.
// No runtime I/O should run inside choose or the transaction.
type ClaimStore interface {
	Claim(ctx context.Context, choose func(Snapshot) Decision) (ClaimResult, error)
}

type Scheduler struct {
	store ClaimStore
	now   func() time.Time
}

func NewScheduler(store ClaimStore, now func() time.Time) *Scheduler {
	if now == nil {
		now = time.Now
	}
	return &Scheduler{store: store, now: now}
}

func (s *Scheduler) Claim(ctx context.Context) (ClaimResult, error) {
	return s.store.Claim(ctx, func(snapshot Snapshot) Decision {
		return Choose(s.now(), snapshot)
	})
}

// Choose selects runnable work from highest to lowest priority, rounding the
// last served bot to the next runnable bot in ID order. FIFO only compares
// runnable items, so a cooling pool cannot block a different pool for a bot.
// A pending foreground candidate reserves its pool against summaries even
// while waiting for a machine or bot slot.
func Choose(now time.Time, snapshot Snapshot) Decision {
	machines := 0
	byPool := make(map[string]int)
	byBot := make(map[string]int)
	held := make(map[string]bool)
	for _, lease := range snapshot.Leases {
		if lease.Machine {
			machines++
			if lease.BotID != "" {
				byBot[lease.BotID]++
			}
		}
		if lease.PoolID != "" {
			byPool[lease.PoolID]++
		}
		if lease.TaskID != "" {
			held[lease.TaskID] = true
		}
	}
	foregroundPools := make(map[string]bool)
	for _, next := range snapshot.Candidates {
		if next.Priority >= Normal && next.Priority <= UserInitiated && next.TaskID != "" && next.BotID != "" && next.PoolID != "" && !held[next.TaskID] {
			foregroundPools[next.PoolID] = true
		}
	}
	var decision Decision
	for _, next := range snapshot.Candidates {
		if next.TaskID == "" || next.PoolID == "" || next.Priority < BackgroundSummary || next.Priority > UserInitiated || held[next.TaskID] {
			continue
		}
		background := next.Priority == BackgroundSummary
		if background && foregroundPools[next.PoolID] {
			continue
		}
		var lastBot string
		if !background {
			botLimit := min(MaxBotLimit, snapshot.BotLimits[next.BotID])
			if next.BotID == "" || machines >= snapshot.MachineSlots || byBot[next.BotID] >= botLimit {
				continue
			}
			lastBot = snapshot.LastBot[next.Priority]
		}
		pool, ok := snapshot.Pools[next.PoolID]
		if !ok || byPool[next.PoolID] >= min(pool.ConfiguredLimit, pool.EffectiveLimit) {
			continue
		}
		if retry := pool.RetryAt(now); !retry.IsZero() {
			if !background && (decision.WakeAt.IsZero() || retry.Before(decision.WakeAt)) {
				decision.WakeAt = retry
			}
			continue
		}
		if decision.Next == nil || precedes(next, *decision.Next, lastBot) {
			decision.Next = &next
			decision.PoolEpoch = pool.Epoch
		}
	}
	if decision.Next != nil {
		decision.WakeAt = time.Time{}
	}
	return decision
}

func precedes(next, current Candidate, lastBot string) bool {
	if next.Priority != current.Priority {
		return next.Priority > current.Priority
	}
	if next.BotID != current.BotID {
		if after, currentAfter := next.BotID > lastBot, current.BotID > lastBot; after != currentAfter {
			return after
		}
		return next.BotID < current.BotID
	}
	if next.EnqueueSeq != current.EnqueueSeq {
		return next.EnqueueSeq < current.EnqueueSeq
	}
	return next.TaskID < current.TaskID
}
