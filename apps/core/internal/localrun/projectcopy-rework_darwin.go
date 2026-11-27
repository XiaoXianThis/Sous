package localrun

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

const reworkCopyReceiptFile = "prepared.json"

func reworkCopyPaths(spec AgentCopySpec, pin AgentReworkCopyPin) (AgentCopy, string, error) {
	a, err := agentCopyLayout(spec)
	if err != nil {
		return a, "", err
	}
	if pin.IntentSeq <= 0 || pin.RuntimeEpoch <= 1 || pin.LeaseID == "" || spec.Mode != AgentCopyGitWrite ||
		spec.PhysicalKey != pin.OldBaseline.PhysicalKey || spec.TargetRef != pin.OldBaseline.TargetRef ||
		spec.BaseOID != pin.OldBaseline.BaseOID || spec.ConflictInputOID != "" || spec.ReviewTargetOID != "" ||
		len(pin.OldCheckpointDigest) != 64 || !gitOIDPattern.MatchString(pin.OldCheckpointDigest) ||
		!gitOIDPattern.MatchString(pin.TargetOID) || !gitOIDPattern.MatchString(pin.SourceCandidateOID) ||
		((pin.InputOID != "" || pin.InputTreeOID != "") && (!gitOIDPattern.MatchString(pin.InputOID) || !gitOIDPattern.MatchString(pin.InputTreeOID))) {
		return a, "", ErrAgentCopyPinDrift
	}
	return a, filepath.Join(filepath.Dir(a.receipt), fmt.Sprintf("%s-rework-%d-%d", a.agentPath, pin.IntentSeq, pin.RuntimeEpoch)), nil
}

func checkReworkCopyTarget(ctx context.Context, spec AgentCopySpec, pin AgentReworkCopyPin) (AgentCopyBaseline, error) {
	target := spec
	target.BaseOID = pin.TargetOID
	ref, err := checkedOutCopyRef(ctx, target.Source)
	if err != nil || ref != target.TargetRef {
		return AgentCopyBaseline{}, errors.Join(ErrAgentCopyPinDrift, err)
	}
	return ResolveAgentCopyPin(ctx, target)
}

// StageAgentReworkCopy writes a new generation outside the Guest-facing
// export. It must run under the physical lock after the host proved the old
// UID drained, validated the old artifacts, and preserved its Git ref. A
// directory left without a valid receipt is never recognized or overwritten.
func StageAgentReworkCopy(ctx context.Context, spec AgentCopySpec, pin AgentReworkCopyPin) (out AgentReworkCopyReceipt, err error) {
	_, where, err := reworkCopyPaths(spec, pin)
	if err != nil {
		return out, err
	}
	if _, err := os.Lstat(where); !errors.Is(err, os.ErrNotExist) {
		return out, errors.New("rework staging already exists or requires observation")
	}
	old, err := OpenAgentCopy(spec, pin.OldBaseline)
	if err != nil {
		return out, err
	}
	point, err := old.Checkpoint(ctx)
	if err != nil || point.ManifestDigest != pin.OldCheckpointDigest {
		return out, errors.Join(ErrAgentCopyPinDrift, err)
	}
	base, err := checkReworkCopyTarget(ctx, spec, pin)
	if err != nil {
		return out, err
	}
	if err := verifyReworkCopyInput(ctx, spec.Source, pin); err != nil {
		return out, err
	}
	parent := filepath.Dir(where)
	stage, err := os.MkdirTemp(parent, "rework-stage-")
	if err != nil {
		return out, err
	}
	defer os.RemoveAll(stage)
	baseFiles, work := filepath.Join(stage, "base"), filepath.Join(stage, "work")
	for _, p := range []string{baseFiles, work} {
		if err := os.Mkdir(p, 0o700); err != nil {
			return out, err
		}
	}
	skipped, err := materializeGitBase(ctx, spec.Source, pin.TargetOID, baseFiles)
	if err != nil {
		return out, err
	}
	files, _, err := hashAgentTree(ctx, baseFiles, false)
	if err != nil {
		return out, err
	}
	base.ManifestDigest = agentManifestDigest(files)
	if _, err := materializeGitBase(ctx, spec.Source, pin.InputOID, work); err != nil {
		return out, err
	}
	working, _, err := hashAgentTree(ctx, work, false)
	if err != nil {
		return out, err
	}
	if files[".sous/toolchains"] != working[".sous/toolchains"] {
		return out, errors.New("rework input changes the host toolchain declaration")
	}
	id, err := IdentifySource(work)
	if err != nil {
		return out, err
	}
	out = AgentReworkCopyReceipt{Pin: pin, Baseline: base, InputManifestDigest: agentManifestDigest(working), WorkIdentity: id}
	manifest := agentCopyManifest{Baseline: base, Mode: spec.Mode, SourceIdentity: spec.SourceIdentity, WorkIdentity: id, Files: files, Skipped: skipped}
	if err := writeCloneReceipt(filepath.Join(stage, "manifest.json"), manifest); err != nil {
		return out, err
	}
	if err := writeReworkCopyReceipt(filepath.Join(stage, reworkCopyReceiptFile), out); err != nil {
		return out, err
	}
	if err := syncReworkCopyStage(ctx, stage); err != nil {
		return out, err
	}
	if _, err := checkReworkCopyTarget(ctx, spec, pin); err != nil {
		return out, err
	}
	if err := old.checkWorkIdentity(); err != nil {
		return out, err
	}
	if err := unix.RenameatxNp(unix.AT_FDCWD, stage, unix.AT_FDCWD, where, unix.RENAME_EXCL); err != nil {
		return out, err
	}
	return out, syncRuntimeDir(parent)
}

func verifyReworkCopyInput(ctx context.Context, dir string, pin AgentReworkCopyPin) error {
	if !gitOIDPattern.MatchString(pin.InputOID) || !gitOIDPattern.MatchString(pin.InputTreeOID) {
		return ErrAgentCopyPinDrift
	}
	input, err := copyGitValue(ctx, dir, "cat-file", "commit", pin.InputOID)
	wantHeader := "tree " + pin.InputTreeOID + "\nparent " + pin.TargetOID + "\nparent " + pin.SourceCandidateOID + "\n"
	rest, ok := strings.CutPrefix(input, wantHeader)
	if err != nil || !ok || strings.HasPrefix(rest, "parent ") {
		return errors.Join(ErrAgentCopyPinDrift, err)
	}
	return nil
}

func writeReworkCopyReceipt(path string, receipt AgentReworkCopyReceipt) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	return errors.Join(json.NewEncoder(f).Encode(receipt), f.Sync(), f.Close())
}

func syncReworkCopyStage(ctx context.Context, stage string) error {
	var dirs []string
	if err := filepath.WalkDir(stage, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if entry.IsDir() {
			dirs = append(dirs, path)
			return nil
		}
		if !entry.Type().IsRegular() {
			return errors.New("invalid staged copy entry")
		}
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		return errors.Join(f.Sync(), f.Close())
	}); err != nil {
		return err
	}
	for i := len(dirs) - 1; i >= 0; i-- {
		if err := syncRuntimeDir(dirs[i]); err != nil {
			return err
		}
	}
	return nil
}

// ObserveAgentReworkCopy only verifies an already published preparation. It
// never creates a checkout, changes the retained copy, or admits a mount.
// If the input OID and tree were not journaled, both may be empty; only the
// canonical host receipt at this exact generation can supply them.
func ObserveAgentReworkCopy(ctx context.Context, spec AgentCopySpec, pin AgentReworkCopyPin) (out AgentReworkCopyReceipt, err error) {
	_, where, err := reworkCopyPaths(spec, pin)
	if err != nil {
		return out, err
	}
	if st, err := os.Lstat(where); err != nil || !st.IsDir() || st.Mode().Perm()&0o077 != 0 {
		return out, errors.Join(ErrAgentCopyPinDrift, err)
	}
	root, err := os.OpenRoot(where)
	if err != nil {
		return out, err
	}
	defer root.Close()
	st, err := root.Lstat(reworkCopyReceiptFile)
	if err != nil || !st.Mode().IsRegular() || st.Size() > 8192 {
		return out, errors.Join(ErrAgentCopyPinDrift, err)
	}
	f, err := root.Open(reworkCopyReceiptFile)
	if err != nil {
		return out, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, 8193))
	if err != nil || len(data) > 8192 {
		return out, errors.Join(ErrAgentCopyPinDrift, err)
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return out, errors.Join(ErrAgentCopyPinDrift, err)
	}
	if pin.InputOID == "" && pin.InputTreeOID == "" {
		pin.InputOID, pin.InputTreeOID = out.Pin.InputOID, out.Pin.InputTreeOID
	}
	if err := verifyReworkCopyInput(ctx, spec.Source, pin); err != nil {
		return out, err
	}
	canonical, err := json.Marshal(out)
	if err != nil || !bytes.Equal(data, append(canonical, '\n')) || out.Pin != pin || out.Baseline.BaseOID != pin.TargetOID ||
		out.Baseline.PhysicalKey != pin.OldBaseline.PhysicalKey || out.Baseline.TargetRef != spec.TargetRef {
		return out, errors.Join(ErrAgentCopyPinDrift, err)
	}
	if _, err := checkReworkCopyTarget(ctx, spec, pin); err != nil {
		return out, err
	}
	manifest, err := loadAgentManifest(filepath.Join(where, "manifest.json"))
	if err != nil || manifest.Baseline != out.Baseline || manifest.WorkIdentity != out.WorkIdentity ||
		manifest.SourceIdentity != spec.SourceIdentity || manifest.Mode != spec.Mode {
		return out, errors.Join(ErrAgentCopyPinDrift, err)
	}
	work := filepath.Join(where, "work")
	id, err := IdentifySource(work)
	if err != nil || id != out.WorkIdentity {
		return out, errors.Join(ErrAgentCopyPinDrift, err)
	}
	for _, check := range []struct{ path, digest string }{{filepath.Join(where, "base"), out.Baseline.ManifestDigest}, {work, out.InputManifestDigest}} {
		files, _, err := hashAgentTree(ctx, check.path, false)
		if err != nil || agentManifestDigest(files) != check.digest {
			return out, errors.Join(ErrAgentCopyPinDrift, err)
		}
	}
	return out, nil
}
