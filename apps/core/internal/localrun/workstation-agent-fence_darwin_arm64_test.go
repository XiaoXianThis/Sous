//go:build cgo

package localrun

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"testing"
)

const fenceFixtureBoot = "00000000-0000-4000-8000-000000000001"

type agentFenceGuestFixture struct {
	boot    string
	live    bool
	unmount error
	drain   error
	calls   []string
}

func (f *agentFenceGuestFixture) privateAgentBootID(context.Context) (string, error) {
	f.calls = append(f.calls, "boot")
	return f.boot, nil
}

func (f *agentFenceGuestFixture) stopProjectProcesses(_ context.Context, user string) error {
	f.calls = append(f.calls, "drain:"+user)
	if f.drain == nil {
		f.live = false
	}
	return f.drain
}

func (f *agentFenceGuestFixture) fenceAgentQuota(context.Context, string, AgentCopySpec, agentFenceRecord, string) error {
	return errors.New("unexpected quota fence")
}

func (f *agentFenceGuestFixture) unmountPrivateAgent(_ context.Context, user string) error {
	f.calls = append(f.calls, "unmount:"+user)
	if f.live {
		return errors.New("UID is still live")
	}
	return f.unmount
}

func TestAgentFenceSealsOnlyAfterDrainOnTheSavedGuest(t *testing.T) {
	ctx := t.Context()
	s := agentCopyTestRepo(t)
	s.Mode = AgentCopyReadOnly
	a, err := PrepareAgentCopy(ctx, s)
	if err != nil {
		t.Fatal(err)
	}
	r := a.fenceRecord(fenceFixtureBoot, "active")
	for _, tc := range []struct {
		name  string
		guest agentFenceGuestFixture
		want  []string
	}{
		{"normal-exit", agentFenceGuestFixture{boot: r.BootID}, []string{"boot", "drain", "unmount"}},
		{"orphan-live-descendant", agentFenceGuestFixture{boot: r.BootID, live: true}, []string{"boot", "drain", "unmount"}},
		{"new-boot", agentFenceGuestFixture{boot: "00000000-0000-4000-8000-000000000002", live: true}, []string{"boot"}},
		{"failed-drain", agentFenceGuestFixture{boot: r.BootID, live: true, drain: errors.New("scan failed")}, []string{"boot", "drain"}},
		{"failed-unmount", agentFenceGuestFixture{boot: r.BootID, unmount: errors.New("mount busy")}, []string{"boot", "drain", "unmount"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			user := agentGuestUser(s.Project, s.Agent)
			w := Workstation{Home: realTemp(t), Projects: filepath.Join(s.Home, "projects")}
			marker := filepath.Join(w.Home, ".ws-session-"+user)
			if err := writeAgentFence(marker, r); err != nil {
				t.Fatal(err)
			}
			wantCalls := slices.Clone(tc.want)
			for i := 1; i < len(wantCalls); i++ {
				wantCalls[i] += ":" + user
			}
			wantSuccess := tc.guest.boot == r.BootID && tc.guest.drain == nil && tc.guest.unmount == nil
			err := completeAgentFence(ctx, &tc.guest, marker, user, a, r)
			if wantSuccess && err != nil || !wantSuccess && !errors.Is(err, ErrAgentFenceUnproven) || !slices.Equal(tc.guest.calls, wantCalls) {
				t.Fatalf("wrong cleanup or evidence: calls=%v err=%v", tc.guest.calls, err)
			}
			want := r
			if wantSuccess {
				want.Phase = "drained"
			}
			if got, err := readAgentFence(marker); err != nil || got != want {
				t.Fatalf("wrong persisted fence: got=%+v want=%+v err=%v", got, want, err)
			}
			if wantSuccess {
				retained := s
				retained.PhysicalKey = a.Baseline().PhysicalKey
				retained.Source, retained.SourceIdentity = "", ""
				if err := w.FenceAgentWorkspace(ctx, retained, a.Baseline()); err != nil {
					t.Fatalf("could not verify after runner exits and grant disappears: %v", err)
				}
			}
		})
	}
}
