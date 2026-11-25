package autowork

import (
	"context"
	"errors"
	"testing"

	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

type recoveryLossRecorder struct {
	AgentRecoveryHooks
	record func(context.Context, AgentInterruption, store.ResumeIntent) error
}

func (r recoveryLossRecorder) MarkRecoverySessionLost(ctx context.Context, i AgentInterruption, in store.ResumeIntent) error {
	return r.record(ctx, i, in)
}

func TestScheduledRecoveryLossDoesNotRequireReplacementOrLiveLease(t *testing.T) {
	f := newAgentStopFixture(t, true)
	ref, err := f.st.Agent(f.ctx, f.ref.ID)
	if err != nil {
		t.Fatal(err)
	}
	original := AgentInterruption{Ref: ref, Seq: f.anchor}
	f.revoke(t)
	calls := 0
	guarded := checkedRecoveryHooks{
		AgentRecoveryHooks: recoveryLossRecorder{record: func(ctx context.Context, i AgentInterruption, in store.ResumeIntent) error {
			calls++
			if i != original || in.Version != f.resume.Version || in.SessionIncarnation != ref.SessionIncarnation || ctx.Err() != nil {
				t.Fatalf("receipt adapter did not get the original, fenced loss: %+v %+v %v", i, in, ctx.Err())
			}
			return nil
		}},
		check: func(context.Context, store.AgentRef) error {
			t.Fatal("historical annotation entered the live execution guard")
			return store.ErrBotConflict
		},
		checkLoss: func(ctx context.Context, i AgentInterruption, in store.ResumeIntent) error {
			return f.s.checkRecoverySessionLoss(ctx, original, i, in)
		},
	}
	ctx, cancel := context.WithCancel(f.ctx)
	cancel()
	if err := guarded.MarkRecoverySessionLost(ctx, original, f.resume); err != nil || calls != 1 {
		t.Fatalf("verified loss was not forwarded across a cancelled replacement: calls=%d err=%v", calls, err)
	}
	wrong := f.resume
	wrong.SessionIncarnation++
	if err := guarded.MarkRecoverySessionLost(ctx, original, wrong); !errors.Is(err, store.ErrBotConflict) || calls != 1 {
		t.Fatalf("wrong incarnation reached receipt writer: calls=%d err=%v", calls, err)
	}
	if live, err := f.st.Agent(f.ctx, ref.ID); err != nil || live != ref {
		t.Fatalf("annotation depended on or changed the ACP binding: %+v %v", live, err)
	}
}
