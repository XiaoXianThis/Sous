package hub

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/autowork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/eventlog"
	"github.com/XiaoXianThis/Sous/apps/core/internal/guestwork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

type agentFinalResult struct {
	result guestwork.Result
	point  agentCheckpointReceipt
	drain  autowork.AgentDrainEvidence
}

// The final report, its checkpoint, and the fence must all refer to the
// process that owned the given lease. Process status alone is not proof.
func readAgentFinalResult(ctx context.Context, fence agentStopRuntime, proc *agentRunnerProcess,
	target autowork.AgentStopTarget) (out agentFinalResult, err error) {
	if err := proc.wait(ctx); err != nil {
		return out, err
	}
	out.drain, err = fence.DrainAgent(ctx, target)
	if err != nil {
		return out, err
	}
	if err = proc.receipt("copy-result.json", &out.result); err != nil {
		return out, err
	}
	if err = proc.receipt("copy-checkpoint.json", &out.point); err != nil {
		return out, err
	}
	if !agentArtifactName.MatchString(out.result.Directory) || out.result.VerifyExit != 0 || out.result.Changes < 0 ||
		out.result.Changes > 0 && out.result.Changes != len(out.point.Paths) || out.point.ManifestDigest == "" {
		return out, errors.New("inconsistent final copy receipts")
	}
	return out, nil
}

func finishAgentWithoutChanges(ctx context.Context, log *eventlog.Log, svc *autowork.Service,
	claim autowork.AgentClaim, ref store.AgentRef, final agentFinalResult) error {
	_, err := log.Write(ctx, func(w *store.Writer) error {
		copy, err := w.CopyLease(ref.CopyID)
		if err != nil {
			return err
		}
		if copy.AgentID != ref.ID || copy.RuntimeEpoch != ref.RuntimeEpoch || copy.TaskID != ref.TaskID || copy.ProjectID != ref.ProjectID {
			return store.ErrBotConflict
		}
		proof := autowork.AgentNoChangesEvidence{Drain: final.drain}
		if copy.Mode != store.CopySharedRO {
			proof.CheckpointSeq, err = w.RecordCheckpointAfter(final.checkpoint(copy), claim.Lease.AcquiredSeq)
			if err != nil {
				return err
			}
		}
		if err := svc.FinishAgentWorkNoChanges(ctx, w, claim.Lease, &final.result, proof); err != nil {
			return err
		}
		copy, err = w.CopyLease(ref.CopyID)
		if err != nil {
			return err
		}
		copy.State = "retained"
		return w.PutCopyLease(copy, copy.Version)
	})
	return err
}

func (r agentFinalResult) checkpoint(copy store.CopyLease) store.Checkpoint {
	return store.Checkpoint{CopyID: copy.ID, RuntimeEpoch: copy.RuntimeEpoch, CandidateRev: copy.CandidateRev,
		ManifestDigest: r.point.ManifestDigest, Paths: r.point.Paths, ObservedAt: time.Now().UnixMilli()}
}

var agentArtifactName = regexp.MustCompile(`^sous-result-[a-z2-9]{12}$`)

type agentArtifactTransfer struct {
	Name         string `json:"name"`
	TaskID       string `json:"task_id"`
	AgentID      string `json:"agent_id"`
	LeaseID      string `json:"lease_id"`
	RuntimeEpoch int64  `json:"runtime_epoch"`
	Incarnation  int64  `json:"incarnation"`
	Digest       string `json:"checkpoint_digest"`
}

// Move only a verified drained runner's directory into B's artifact stash.
// Both the path and the exact source observation are journaled before rename.
// The B candidate builders still validate the content after the move.
func moveAgentArtifact(home string, proc *agentRunnerProcess, ref store.AgentRef, final agentFinalResult) error {
	name := final.result.Directory
	if !agentArtifactName.MatchString(name) || final.drain.ID == "" || final.drain.LeaseID == "" || final.drain.Source != "vm" ||
		final.drain.TaskID != ref.TaskID || final.drain.AgentID != ref.ID || final.drain.RuntimeEpoch != ref.RuntimeEpoch ||
		final.drain.SessionIncarnation != ref.SessionIncarnation {
		return store.ErrBotConflict
	}
	rootPath := filepath.Join(home, "auto-results")
	if err := os.Mkdir(rootPath, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	if st, err := os.Lstat(rootPath); err != nil || !st.IsDir() || st.Mode().Perm()&0o077 != 0 {
		return errors.New("unsafe agent artifact stash")
	}
	root, err := os.OpenRoot(proc.out)
	if err != nil {
		return err
	}
	defer root.Close()
	dest, err := os.OpenRoot(rootPath)
	if err != nil {
		return err
	}
	defer dest.Close()
	wanted := agentArtifactTransfer{Name: name, TaskID: ref.TaskID, AgentID: ref.ID, LeaseID: final.drain.LeaseID,
		RuntimeEpoch: ref.RuntimeEpoch, Incarnation: ref.SessionIncarnation, Digest: final.point.ManifestDigest}
	return transferAgentArtifact(proc, root, dest, wanted)
}

func transferAgentArtifact(proc *agentRunnerProcess, root, dest *os.Root, wanted agentArtifactTransfer) error {
	const intent = "artifact-transfer.json"
	var recorded agentArtifactTransfer
	intentErr := proc.receipt(intent, &recorded)
	src, srcErr := root.Lstat(wanted.Name)
	dst, dstErr := dest.Lstat(wanted.Name)
	switch {
	case intentErr == nil && recorded != wanted:
		return store.ErrBotConflict
	case intentErr == nil && errors.Is(srcErr, os.ErrNotExist) && dstErr == nil && dst.IsDir():
		return errors.Join(syncAgentDirectory(root), syncAgentDirectory(dest)) // Crash after rename; B validates content.
	case intentErr != nil && !errors.Is(intentErr, os.ErrNotExist):
		return intentErr
	case srcErr != nil || !src.IsDir() || !errors.Is(dstErr, os.ErrNotExist):
		return errors.New("original artifact not found or destination already exists")
	}
	if errors.Is(intentErr, os.ErrNotExist) {
		f, err := root.OpenFile(intent, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			return err
		}
		if err := errors.Join(json.NewEncoder(f).Encode(wanted), f.Sync(), f.Close()); err != nil {
			return err
		}
		if err := syncAgentDirectory(root); err != nil {
			return err
		}
	}
	if err := renameAgentArtifact(root, dest, wanted.Name); err != nil {
		return err
	}
	return errors.Join(syncAgentDirectory(root), syncAgentDirectory(dest))
}

func syncAgentDirectory(root *os.Root) error {
	f, err := root.Open(".")
	if err != nil {
		return err
	}
	return errors.Join(f.Sync(), f.Close())
}
