package workquota

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"
)

type fakeClaims struct {
	mu sync.Mutex
	Snapshot
	nextLease    int
	observations map[string]bool
}

func (f *fakeClaims) Claim(ctx context.Context, choose func(Snapshot) Decision) (ClaimResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return ClaimResult{}, err
	}
	d := choose(f.Snapshot)
	result := ClaimResult{Decision: d}
	if next := d.Next; next != nil {
		machine := next.Priority != BackgroundSummary
		f.Leases = append(f.Leases, Lease{TaskID: next.TaskID, PoolID: next.PoolID, BotID: next.BotID, Machine: machine})
		if machine {
			f.LastBot[next.Priority] = next.BotID
		}
		f.nextLease++
		result.LeaseID = fmt.Sprint(f.nextLease)
	}
	return result, nil
}

func (f *fakeClaims) observe(poolID, unit string, now time.Time, obs Observation) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.observations == nil {
		f.observations = make(map[string]bool)
	}
	if f.observations[unit] {
		return
	}
	f.observations[unit] = true
	p := f.Pools[poolID]
	p.Observe(now, obs)
	f.Pools[poolID] = p
}

func claim(t *testing.T, s *Scheduler) ClaimResult {
	t.Helper()
	r, err := s.Claim(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if (r.Next == nil) != (r.LeaseID == "") {
		t.Fatalf("claim and lease disagree: %+v", r)
	}
	return r
}

func TestPriorityRoundRobinAndFIFO(t *testing.T) {
	f := &fakeClaims{Snapshot: Snapshot{
		Candidates: []Candidate{
			{TaskID: "a-later", BotID: "a", PoolID: "p", EnqueueSeq: 9},
			{TaskID: "b-first", BotID: "b", PoolID: "p", EnqueueSeq: 1},
			{TaskID: "a-first", BotID: "a", PoolID: "p", EnqueueSeq: 7},
			{TaskID: "urgent", BotID: "a", PoolID: "p", EnqueueSeq: 12, Priority: ApprovedUrgent},
			{TaskID: "user", BotID: "b", PoolID: "p", EnqueueSeq: 13, Priority: UserInitiated},
			{TaskID: "b-later", BotID: "b", PoolID: "p", EnqueueSeq: 2},
			{TaskID: "a-tied", BotID: "a", PoolID: "p", EnqueueSeq: 7},
		},
		MachineSlots: 7, Pools: map[string]Pool{"p": NewPool(7)}, BotLimits: map[string]int{"a": 7, "b": 7},
	}}
	for _, want := range []string{"user", "urgent", "a-first", "b-first", "a-tied", "b-later", "a-later"} {
		// A new process still uses the transaction's per-priority cursor.
		r := claim(t, NewScheduler(f, func() time.Time { return start }))
		if r.Next == nil || r.Next.TaskID != want {
			t.Fatalf("next = %+v, want %s", r.Next, want)
		}
	}
}

func TestBackgroundSummaryIsLowestAndPoolOnly(t *testing.T) {
	p := NewPool(2)
	f := &fakeClaims{Snapshot: Snapshot{
		Candidates: []Candidate{
			{TaskID: "summary", BotID: "b", PoolID: "p", EnqueueSeq: 1, Priority: BackgroundSummary},
			{TaskID: "foreground", BotID: "b", PoolID: "p", EnqueueSeq: 2, Priority: Normal},
		},
		MachineSlots: 1, BotLimits: map[string]int{"b": 1}, Pools: map[string]Pool{"p": p},
	}}
	s := NewScheduler(f, func() time.Time { return start })
	f.Leases = []Lease{{TaskID: "legacy", Machine: true}}
	if d := claim(t, s); d.Next != nil || !d.WakeAt.IsZero() {
		t.Fatalf("summary took an idle pool from foreground work waiting on the machine: %+v", d)
	}
	f.MachineSlots++
	f.Leases[0].BotID = "b"
	if d := claim(t, s); d.Next != nil || !d.WakeAt.IsZero() {
		t.Fatalf("summary took an idle pool from foreground work waiting on the bot cap: %+v", d)
	}
	f.Leases = nil
	f.MachineSlots--
	if d := claim(t, s); d.Next == nil || d.Next.TaskID != "foreground" {
		t.Fatalf("summary took the foreground slot: %+v", d)
	}
	cursor := f.LastBot
	if d := claim(t, s); d.Next == nil || d.Next.TaskID != "summary" || f.Leases[1].Machine || f.LastBot != cursor {
		t.Fatalf("summary required a machine/bot slot or advanced a cursor: %+v %+v", d, f.Leases)
	}
	f.Candidates = []Candidate{{TaskID: "second-summary", PoolID: "p", Priority: BackgroundSummary}}
	if d := claim(t, s); d.Next != nil || !d.WakeAt.IsZero() {
		t.Fatalf("summary waited on or exceeded the pool limit: %+v", d)
	}
	f.Leases = nil
	p.CooldownUntil = start.Add(time.Minute)
	f.Pools["p"] = p
	if d := claim(t, s); d.Next != nil || !d.WakeAt.IsZero() {
		t.Fatalf("summary woke a retry timer or bypassed cooldown: %+v", d)
	}
}

func TestConcurrentClaimsRespectAllLimits(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		machine, bot, pool, n int
	}{
		{"machine", 3, 10, 8, 3},
		{"pool", 20, 10, 4, 4},
		{"configured bot", 20, 2, 6, 2},
		{"hard bot cap", 20, 35, 20, 10},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeClaims{Snapshot: Snapshot{
				MachineSlots: tc.machine, Pools: map[string]Pool{"p": NewPool(tc.pool)}, BotLimits: map[string]int{"b": tc.bot},
			}}
			for i := range 20 {
				f.Candidates = append(f.Candidates, Candidate{TaskID: fmt.Sprint(i), BotID: "b", PoolID: "p", EnqueueSeq: int64(i), Priority: UserInitiated})
			}
			var wg sync.WaitGroup
			for range 64 {
				wg.Go(func() {
					_, err := NewScheduler(f, func() time.Time { return start }).Claim(t.Context())
					if err != nil {
						t.Error(err)
					}
				})
			}
			wg.Wait()
			if len(f.Leases) != tc.n {
				t.Fatalf("%d complete leases, want %d: %+v", len(f.Leases), tc.n, f.Leases)
			}
			seen := make(map[string]bool)
			for _, lease := range f.Leases {
				if !lease.Machine || lease.PoolID != "p" || lease.BotID != "b" || seen[lease.TaskID] {
					t.Fatalf("partial or duplicate lease: %+v", lease)
				}
				seen[lease.TaskID] = true
			}
		})
	}
}

func TestReducedPoolLimitCountsBackgroundUsageWithoutTakingMachine(t *testing.T) {
	pool := NewPool(4)
	pool.Observe(start, Observation{Outcome: RateLimited, RetryAfter: "0"})
	f := &fakeClaims{Snapshot: Snapshot{
		Candidates: []Candidate{
			{TaskID: "first", BotID: "b", PoolID: "key", EnqueueSeq: 1},
			{TaskID: "second", BotID: "b", PoolID: "key", EnqueueSeq: 2},
		},
		MachineSlots: 1, Pools: map[string]Pool{"key": pool}, BotLimits: map[string]int{"b": 10},
		Leases: []Lease{{PoolID: "key"}},
	}}
	s := NewScheduler(f, func() time.Time { return start })
	if first := claim(t, s).Next; first == nil || first.TaskID != "first" {
		t.Fatalf("pool-only usage took the machine: %+v", first)
	}
	f.MachineSlots++
	if blocked := claim(t, s); blocked.Next != nil || !blocked.WakeAt.IsZero() {
		t.Fatalf("claim bypassed the effective pool limit: %+v", blocked)
	}
	f.Leases = f.Leases[1:]
	if second := claim(t, s).Next; second == nil || second.TaskID != "second" {
		t.Fatalf("pool release did not free capacity: %+v", second)
	}
}

func TestPinnedContinuationDoesNotBlockOtherPool(t *testing.T) {
	clock := start
	// Different models use the same verified credential slot in this fixture.
	// The scheduler only sees that slot's stable ID, never the model or key.
	registry := map[string]string{"model-v1": "key", "model-v2": "key", "account-model": "account"}
	a := Candidate{TaskID: "paused", BotID: "b", PoolID: registry["model-v1"], EnqueueSeq: 1, Priority: UserInitiated}
	b := Candidate{TaskID: "shares-key", BotID: "b", PoolID: registry["model-v2"], EnqueueSeq: 2}
	c := Candidate{TaskID: "other-pool", BotID: "b", PoolID: registry["account-model"], EnqueueSeq: 3}
	sessions := map[string]string{a.TaskID: "original-acp-id"}
	f := &fakeClaims{Snapshot: Snapshot{
		Candidates: []Candidate{c, b, a}, MachineSlots: 2,
		Pools: map[string]Pool{"key": NewPool(DefaultKeyLimit), "account": NewPool(DefaultAccountLimit)}, BotLimits: map[string]int{"b": 10},
	}}
	s := NewScheduler(f, func() time.Time { return clock })
	first := claim(t, s)
	if first.Next == nil || *first.Next != a {
		t.Fatalf("start = %+v, want %+v", first.Next, a)
	}
	f.observe(a.PoolID, "prompt-1", clock, Observation{Outcome: RateLimited, Epoch: first.PoolEpoch})
	// Keep the first lease until stop/drain is confirmed. An unrelated pool
	// can still start, and nothing on the cooling key can take the free slot.
	if next := claim(t, s).Next; next == nil || *next != c {
		t.Fatalf("cooling key blocked the other pool: %+v", next)
	}
	f.Leases = f.Leases[1:]
	f.Candidates = []Candidate{a, b}
	// Recreate the scheduler without losing the cooling deadline or pinned work.
	s = NewScheduler(f, func() time.Time { return clock })
	if wait := claim(t, s); wait.Next != nil || !wait.WakeAt.Equal(start.Add(time.Minute)) || len(f.Leases) != 1 {
		t.Fatalf("wait took a partial lease or switched pools: %+v / %+v", wait, f.Leases)
	}
	clock = start.Add(time.Minute)
	resumed := claim(t, s)
	if resumed.Next == nil || *resumed.Next != a || resumed.PoolEpoch == first.PoolEpoch || sessions[resumed.Next.TaskID] != "original-acp-id" {
		t.Fatalf("continuation = %+v, want original task, pool and session", resumed)
	}
}

func TestLegacyAndDrainingLeasesAndRevocation(t *testing.T) {
	f := &fakeClaims{Snapshot: Snapshot{
		Candidates:   []Candidate{{TaskID: "resuming", BotID: "b", PoolID: "p"}},
		MachineSlots: 2, Pools: map[string]Pool{"p": NewPool(4)}, BotLimits: map[string]int{"b": 10},
		Leases: []Lease{{TaskID: "legacy", Machine: true}, {TaskID: "resuming", BotID: "b", PoolID: "p", Machine: true}},
	}}
	s := NewScheduler(f, func() time.Time { return start })
	if r := claim(t, s); r.Next != nil || len(f.Leases) != 2 {
		t.Fatalf("claimed while legacy and draining leases occupied the machine: %+v", r)
	}
	f.MachineSlots++
	if r := claim(t, s); r.Next != nil {
		t.Fatalf("claimed a duplicate task while the old lease was draining: %+v", r)
	}
	f.Candidates = nil      // Authoritative eligibility removed on revocation.
	f.Leases = f.Leases[:1] // Old runtime confirmed stopped.
	if r := claim(t, s); r.Next != nil {
		t.Fatalf("revoked work resumed after release: %+v", r)
	}
}

func TestConcurrentReportsAndSuccessDeduplication(t *testing.T) {
	f := &fakeClaims{Snapshot: Snapshot{Pools: map[string]Pool{"p": NewPool(8)}}}
	var wg sync.WaitGroup
	for i := range 16 {
		wg.Go(func() {
			f.observe("p", fmt.Sprint(i), start, Observation{Outcome: RateLimited, ObservedAt: start})
		})
	}
	wg.Wait()
	p := f.Pools["p"]
	if p.EffectiveLimit != 4 || p.Epoch != 1 || p.BackoffStep != 1 || !p.CooldownUntil.Equal(start.Add(time.Minute)) {
		t.Fatalf("one generation reduced capacity more than once: %+v", p)
	}
	for range 5 {
		wg.Go(func() {
			f.observe("p", "same-success", p.CooldownUntil, Observation{Outcome: ModelSuccess, Epoch: p.Epoch})
		})
	}
	wg.Wait()
	if got := f.Pools["p"]; got.EffectiveLimit != 4 || got.SuccessStreak != 1 {
		t.Fatalf("duplicate completion counted more than once: %+v", got)
	}
}
