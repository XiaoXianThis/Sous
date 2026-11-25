package autowork

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/provider"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

func TestQuotaPauseRetainsLeaseUntilSafeAndHonorsCooldown(t *testing.T) {
	f := newAgentStopFixture(t, false)
	claim := quotaFixtureClaim(f)
	now := time.Now()
	upstream := &provider.UpstreamError{Status: 429, ReceivedAt: now, ResetAt: now.Add(time.Hour)}
	var prompt store.PromptIntent
	r := testAgentRuntime()
	r.Ready = func(context.Context, *store.Writer, []LegacyOccupant, time.Time) ([]AgentReady, error) {
		l := f.lease
		l.ID, l.AgentID = "", f.ref.ID
		return []AgentReady{{Lease: l, EnqueueSeq: prompt.Version, BotLimit: 1}}, nil
	}
	r.QuotaReceipt = func(_ context.Context, _ *store.Writer, id string) (AgentQuotaQuiesceReceipt, error) {
		r := AgentQuotaQuiesceReceipt{ID: id, TaskID: f.ref.TaskID, AgentID: f.ref.ID, LeaseID: claim.Lease.ID,
			RuntimeEpoch: f.ref.RuntimeEpoch, SessionIncarnation: f.ref.SessionIncarnation, Seq: 1}
		switch id {
		case "missing-receipt":
			return r, store.ErrNotFound
		case "wrong-id":
			r.ID = "another-proof"
		case "wrong-task":
			r.TaskID = "another-task"
		case "wrong-agent":
			r.AgentID = "another-agent"
		case "wrong-lease":
			r.LeaseID = "another-lease"
		case "wrong-epoch":
			r.RuntimeEpoch++
		case "wrong-incarnation":
			r.SessionIncarnation++
		case "bad-seq":
			r.Seq = 0
		}
		return r, nil
	}
	if err := f.s.InstallAgentRuntime(r); err != nil {
		t.Fatal(err)
	}
	f.write(func(w *store.Writer) error {
		var err error
		prompt, err = w.BeginAgentPrompt(store.PromptIntent{AgentID: f.ref.ID, RuntimeEpoch: f.ref.RuntimeEpoch,
			SessionIncarnation: f.ref.SessionIncarnation, Key: "active-prompt", Kind: "start", IntentHash: "active-proof"})
		return err
	})
	if err := f.s.ObserveAgentThrottle(f.ctx, claim, "upstream-429", upstream); err != nil {
		t.Fatal(err)
	}
	if err := f.s.PauseAgentForQuota(f.ctx, f.ref, claim, "upstream-429", upstream, "premature-proof"); !errors.Is(err, store.ErrBotConflict) {
		t.Fatalf("pause with active prompt: %v", err)
	}
	if leases, err := f.st.ActiveResourceLeases(f.ctx); err != nil || len(leases) != 1 || leases[0] != claim.Lease {
		t.Fatalf("observation released the live lease: %+v %v", leases, err)
	}
	f.write(func(w *store.Writer) error {
		return w.SetAgentPromptState(f.ref.ID, prompt.TurnNo, f.ref.RuntimeEpoch, prompt.Version, "cancelled")
	})
	wrongRef := f.ref
	wrongRef.ACPSessionID = "wrong-session"
	translated := *upstream
	translated.Status = 502
	for _, tt := range []struct {
		name, proof string
		ref         store.AgentRef
		upstream    *provider.UpstreamError
	}{
		{"no evidence", "", f.ref, upstream},
		{"wrong session", "wrong-proof", wrongRef, upstream},
		{"invalid evidence rolls back", "not an evidence ID", f.ref, upstream},
		{"translated 502", "host-proof", f.ref, &translated},
		{"unknown receipt", "missing-receipt", f.ref, upstream},
		{"wrong receipt ID", "wrong-id", f.ref, upstream},
		{"wrong receipt task", "wrong-task", f.ref, upstream},
		{"wrong receipt agent", "wrong-agent", f.ref, upstream},
		{"wrong receipt lease", "wrong-lease", f.ref, upstream},
		{"wrong receipt epoch", "wrong-epoch", f.ref, upstream},
		{"wrong receipt incarnation", "wrong-incarnation", f.ref, upstream},
		{"invalid sequence", "bad-seq", f.ref, upstream},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if err := f.s.PauseAgentForQuota(f.ctx, tt.ref, claim, "upstream-429", tt.upstream, tt.proof); !errors.Is(err, store.ErrBotConflict) {
				t.Fatalf("invalid pause: %v", err)
			}
			if a, err := f.st.Agent(f.ctx, f.ref.ID); err != nil || a.State != "ready" {
				t.Fatalf("failed pause changed phase: %+v %v", a, err)
			}
		})
	}
	if err := f.s.PauseAgentForQuota(f.ctx, f.ref, claim, "upstream-429", upstream, "host-proof"); err != nil {
		t.Fatal(err)
	}
	status, err := f.s.AgentQuotaStatus(f.ctx, f.ref.ID)
	if err != nil || status.State != "waiting_quota" || status.RetryAt != upstream.ResetAt.UnixMilli() {
		t.Fatalf("quota pause did not persist the phase and retry time: %+v %v", status, err)
	}
	if a, err := f.st.Agent(f.ctx, f.ref.ID); err != nil || !sameAgentSession(a, f.ref) {
		t.Fatalf("pause changed the session binding: %+v %v", a, err)
	}
	if leases, err := f.st.ActiveResourceLeases(f.ctx); err != nil || len(leases) != 0 {
		t.Fatalf("safe pause retained execution resources: %+v %v", leases, err)
	}
	if j, err := f.s.claimWork(f.ctx, func() {}, 1); !errors.Is(err, sql.ErrNoRows) || j.agent.wakeAt.UnixMilli() != status.RetryAt {
		t.Fatalf("paused agent claimed before cooldown, or lost the wake time: %+v %v", j.agent, err)
	}
	views, err := f.s.QuotaPools(f.ctx)
	if err != nil || len(views) != 1 || views[0].State != "cooldown" || views[0].WaitingCount != 1 {
		t.Fatalf("paused agent missing from pool waiters: %+v %v", views, err)
	}
}

func TestQuotaPoolViewsAndSettingsCAS(t *testing.T) {
	f := newAgentStopFixture(t, false)
	claim := quotaFixtureClaim(f)
	pin := f.ref.Pool
	var unavailable, hidden store.PoolBinding
	now := time.Now()
	upstream := &provider.UpstreamError{Status: 429, ReceivedAt: now, ResetAt: now.Add(time.Hour)}
	if err := f.s.ObserveAgentThrottle(f.ctx, claim, "cool-down", upstream); err != nil {
		t.Fatal(err)
	}
	f.s.Slots = 3
	f.write(func(w *store.Writer) error {
		p, err := f.s.QuotaPoolForBinding(w, store.PoolBinding{Source: store.PoolProvider, SourceRef: "invalid-key-slot", BindingRevision: 1}, "Unavailable key")
		if err != nil {
			return err
		}
		if p.Configured != 3 || p.Effective != 3 {
			t.Fatalf("pool default did not follow P2 slots: %+v", p)
		}
		unavailable = p.Binding
		p, err = quotaPoolForBinding(w, store.PoolBinding{Source: store.PoolProvider, SourceRef: "hidden-slot", BindingRevision: 1}, "Hidden key")
		if err != nil {
			return err
		}
		hidden = p.Binding
		return w.DrainResourceLease(claim.Lease.ID, claim.Lease.RuntimeEpoch)
	})
	before, err := f.st.QuotaPool(f.ctx, pin.PoolID)
	if err != nil {
		t.Fatal(err)
	}
	badPin := pin
	badPin.BindingRevision++
	views := func() []QuotaPoolView {
		t.Helper()
		tx, err := f.st.DB().BeginTx(f.ctx, &sql.TxOptions{ReadOnly: true})
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		inspect := func(_ context.Context, got *sql.Tx, p store.PoolBinding) (bool, bool, error) {
			if got != tx || p.SourceRef == "" {
				return false, false, errors.New("inspector did not receive exact host binding and transaction")
			}
			return p != hidden, p != unavailable, nil
		}
		list, err := ReadQuotaPoolViews(f.ctx, tx, inspect, []QuotaPoolWaiter{
			{TaskID: f.ref.TaskID, Pool: pin}, // already holds a draining lease
			{TaskID: "eligible", Pool: pin}, {TaskID: "eligible", Pool: pin},
			{TaskID: "stale-pin", Pool: badPin}, {TaskID: "unavailable", Pool: unavailable},
		})
		if err != nil {
			t.Fatal(err)
		}
		return list
	}
	for _, v := range views() {
		switch v.ID {
		case pin.PoolID:
			if v.ActiveLeases != 1 || v.WaitingCount != 1 || v.RetryAt != upstream.ResetAt.UnixMilli() || v.State != "cooldown" {
				t.Fatalf("bad cooling pool projection: %+v", v)
			}
		case unavailable.PoolID:
			if v.State != "unavailable" || v.RetryAt != 0 || v.WaitingCount != 0 {
				t.Fatalf("bad unavailable pool projection: %+v", v)
			}
		default:
			t.Fatalf("invisible pool leaked: %+v", v)
		}
	}
	payload, err := json.Marshal(views())
	if err != nil || bytes.Contains(payload, []byte(pin.SourceRef)) || bytes.Contains(payload, []byte("BindingRevision")) || bytes.Contains(payload, []byte("Hidden key")) {
		t.Fatalf("pool projection leaked private fields: %s %v", payload, err)
	}
	for _, size := range []int{0, MaxQuotaPoolLimit + 1} {
		if _, err := f.s.SetQuotaPoolLimit(f.ctx, pin.PoolID, before.ConfigVersion, size); !errors.Is(err, ErrQuotaLimitRange) {
			t.Fatalf("out of range %d: %v", size, err)
		}
	}
	if _, err := f.s.SetQuotaPoolLimit(f.ctx, "unknown-pool", before.ConfigVersion, 1); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("unknown pool: %v", err)
	}
	v, err := f.s.SetQuotaPoolLimit(f.ctx, pin.PoolID, before.ConfigVersion, 1)
	if err != nil || v.ConfigVersion != before.ConfigVersion+1 || v.ConfiguredLimit != 1 || v.EffectiveLimit != 1 {
		t.Fatalf("settings update: %+v %v", v, err)
	}
	if _, err := f.s.SetQuotaPoolLimit(f.ctx, pin.PoolID, before.ConfigVersion, MaxQuotaPoolLimit); !errors.Is(err, store.ErrBotConflict) {
		t.Fatalf("stale CAS: %v", err)
	}
	want := before
	want.Configured, want.Effective, want.ConfigVersion = 1, 1, before.ConfigVersion+1
	got, err := f.st.QuotaPool(f.ctx, pin.PoolID)
	want.Version = got.Version
	if err != nil || got != want {
		t.Fatalf("CAS changed binding, cooldown, or throttle history: got %+v want %+v: %v", got, want, err)
	}
	v, err = f.s.SetQuotaPoolLimit(f.ctx, pin.PoolID, v.ConfigVersion, MaxQuotaPoolLimit)
	if err != nil || v.ConfiguredLimit != 64 || v.EffectiveLimit != 1 {
		t.Fatalf("ceiling 64 invalid or raised effective capacity without a success: %+v %v", v, err)
	}
}
