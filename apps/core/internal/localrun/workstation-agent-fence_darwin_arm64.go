//go:build cgo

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
	"regexp"
	"strings"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/guestwork"
	msb "github.com/superradcompany/microsandbox/sdk/go"
	"golang.org/x/sys/unix"
)

// The host-only marker is both the active process fence and the durable
// drain receipt. A new launch atomically replaces drained with mounting
// before creating users or mounts, so an old receipt cannot mask a new UID.
type agentFenceRecord struct {
	Version        int                `json:"version"`
	Project        string             `json:"project"`
	Agent          string             `json:"agent"`
	Mode           AgentCopyMode      `json:"mode"`
	PhysicalKey    string             `json:"physical_key"`
	TargetRef      string             `json:"target_ref"`
	BaseOID        string             `json:"base_oid"`
	ManifestDigest string             `json:"manifest_digest"`
	WorkID         string             `json:"work_identity"`
	BootID         string             `json:"guest_boot_id"`
	Phase          string             `json:"phase"`
	QuotaNonce     string             `json:"quota_nonce,omitempty"`
	Guest          scopedGuestBinding `json:"guest,omitzero"`
}

var agentBootID = regexp.MustCompile(`^[a-f0-9]{8}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{12}$`)

func (a AgentCopy) fenceRecord(boot, phase string) agentFenceRecord {
	b := a.Baseline()
	return agentFenceRecord{Version: 1, Project: a.spec.Project, Agent: a.spec.Agent, Mode: a.spec.Mode,
		PhysicalKey: b.PhysicalKey, TargetRef: b.TargetRef, BaseOID: b.BaseOID, ManifestDigest: b.ManifestDigest,
		WorkID: a.manifest.WorkIdentity, BootID: boot, Phase: phase}
}

func (r agentFenceRecord) matches(a AgentCopy) bool {
	if r.QuotaNonce != "" && (!quotaNoncePattern.MatchString(r.QuotaNonce) || r.Phase == "mounting") {
		return false
	}
	if !r.Guest.valid() {
		return false
	}
	r.QuotaNonce, r.Guest = "", scopedGuestBinding{}
	return agentBootID.MatchString(r.BootID) && r == a.fenceRecord(r.BootID, r.Phase)
}

func agentFenceUnproven(reason string, cause error) error {
	if cause != nil {
		return fmt.Errorf("%w: %s: %v", ErrAgentFenceUnproven, reason, cause)
	}
	return fmt.Errorf("%w: %s", ErrAgentFenceUnproven, reason)
}

func readAgentFence(marker string) (r agentFenceRecord, err error) {
	fd, err := unix.Open(marker, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
	if err != nil {
		return r, err
	}
	f := os.NewFile(uintptr(fd), marker)
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() || st.Mode().Perm() != 0o400 || st.Size() > 4096 {
		return r, errors.New("invalid host fence file")
	}
	raw, err := io.ReadAll(io.LimitReader(f, 4097))
	if err != nil || len(raw) > 4096 {
		return r, errors.New("cannot read host fence file")
	}
	err = guestwork.StrictObject(raw, &r)
	return r, err
}

func syncAgentFenceDir(marker string) error {
	d, err := os.Open(filepath.Dir(marker))
	if err != nil {
		return err
	}
	return errors.Join(d.Sync(), d.Close())
}

// writeAgentFence is called only with the per-copy lock. Persist both the
// read-only file and its directory entry before relying on the transition.
func writeAgentFence(marker string, r agentFenceRecord) error {
	f, err := os.CreateTemp(filepath.Dir(marker), ".ws-fence-pending-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err = json.NewEncoder(f).Encode(r); err == nil {
		err = f.Chmod(0o400)
	}
	if err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	if err = os.Rename(f.Name(), marker); err != nil {
		return err
	}
	return syncAgentFenceDir(marker)
}

// Connect only to the original live workstation. Fencing must not restart,
// rebuild or configure a different VM as a side effect of looking for proof.
func (w Workstation) openFenceGuest(ctx context.Context, r agentFenceRecord) (*Session, error) {
	if r.Guest != (scopedGuestBinding{}) {
		return w.connectScopedGuest(ctx, r.Guest)
	}
	if err := w.runtimeEnv(); err != nil {
		return nil, err
	}
	life, err := lockFile(w.Home, ".ws-life.lock")
	if err != nil {
		return nil, err
	}
	defer life.Close()
	if err = flockWait(ctx, life, unix.LOCK_EX); err != nil {
		return nil, err
	}
	h, err := msb.GetSandbox(ctx, wsName)
	if err != nil || h.Status() != msb.SandboxStatusRunning {
		return nil, errors.New("original workstation is not running")
	}
	cfg, err := h.Config()
	if err != nil || cfg == nil {
		return nil, errors.New("cannot verify retained workstation configuration")
	}
	for k, v := range w.labels() {
		if cfg.Labels[k] != v {
			return nil, errors.New("retained workstation configuration changed")
		}
	}
	use, err := lockFile(w.Home, ".ws-use.lock")
	if err != nil {
		return nil, err
	}
	if err = flockWait(ctx, use, unix.LOCK_SH); err != nil {
		use.Close()
		return nil, err
	}
	box, err := h.Connect(ctx)
	if err != nil {
		use.Close()
		return nil, err
	}
	return &Session{Box: box, use: use, privateCopies: true}, nil
}

type agentFenceGuest interface {
	privateAgentBootID(context.Context) (string, error)
	stopProjectProcesses(context.Context, string) error
	fenceAgentQuota(context.Context, string, AgentCopy, agentFenceRecord, string) error
	unmountPrivateAgent(context.Context, string) error
}

func (s *Session) privateAgentBootID(ctx context.Context) (string, error) {
	if !s.privateCopies {
		return "", errors.New("private Guest mounts are unavailable")
	}
	var stdout bytes.Buffer
	code, err := s.Stream(ctx, "root", "/", nil, []string{"cat", "/proc/sys/kernel/random/boot_id"}, nil, &stdout, 15*time.Second)
	id := strings.TrimSpace(stdout.String())
	if err != nil || code != 0 || !agentBootID.MatchString(id) {
		return "", errors.New("cannot identify the private Guest boot")
	}
	return id, nil
}

func checkedPlainAgentWriter(marker, user string, a AgentCopy) (string, error) {
	if a.spec.Mode != AgentCopyPlainWrite {
		return "", nil
	}
	plain := activeWriterMarker(filepath.Dir(marker), a.Baseline().PhysicalKey)
	data, err := os.ReadFile(plain)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil || string(data) != user+"\n" {
		return "", agentFenceUnproven("cannot prove plain writer ownership", err)
	}
	return plain, nil
}

func (s *Session) unmountPrivateAgent(ctx context.Context, user string) error {
	dst := "/var/lib/sous/readonly-agents/" + user + "/project"
	code, err := s.Stream(ctx, "root", "/", nil, []string{"/bin/sh", "-c", `set -eu; if mountpoint -q "$1"; then umount -- "$1"; fi`, "sh", dst}, nil, nil, 20*time.Second)
	if err != nil || code != 0 {
		return fmt.Errorf("Guest unmount did not succeed (code %d): %v", code, err)
	}
	return nil
}

// completeAgentFence observes host-owned process and mount cleanup before
// persisting drained. Missing processes alone are not proof from a new VM.
func completeAgentFence(ctx context.Context, s agentFenceGuest, marker, user string, a AgentCopy, r agentFenceRecord) error {
	if !r.matches(a) || r.Phase != "active" && r.Phase != "drained" {
		return agentFenceUnproven("private mount was not admitted or the saved fence does not match", nil)
	}
	plain, err := checkedPlainAgentWriter(marker, user, a)
	if err != nil {
		return err
	}
	if r.Phase == "active" {
		if s == nil {
			return agentFenceUnproven("private Guest is unavailable", nil)
		}
		boot, err := s.privateAgentBootID(ctx)
		if err != nil || boot != r.BootID {
			return agentFenceUnproven("the original Guest boot is not proven", err)
		}
		if a.spec.Mode == AgentCopyPlainWrite && plain == "" {
			return agentFenceUnproven("active plain writer lost its ownership marker", nil)
		}
		if r.QuotaNonce != "" {
			if err := s.fenceAgentQuota(ctx, user, a, r, "seal"); err != nil {
				return agentFenceUnproven("cannot seal original quota workload", err)
			}
		}
		if err = s.stopProjectProcesses(ctx, user); err != nil {
			return agentFenceUnproven("cannot prove whole-UID drain", err)
		}
		if r.QuotaNonce != "" {
			if err := s.fenceAgentQuota(ctx, user, a, r, "clean"); err != nil {
				return agentFenceUnproven("cannot fence quota mount and process groups", err)
			}
		}
		if a.spec.Mode == AgentCopyReadOnly {
			if err := s.unmountPrivateAgent(ctx, user); err != nil {
				return agentFenceUnproven("cannot fence private bind mount", err)
			}
		}
		r.Phase = "drained"
		if err := writeAgentFence(marker, r); err != nil {
			return agentFenceUnproven("cannot persist the drain receipt", err)
		}
	} else if err = syncAgentFenceDir(marker); err != nil {
		return agentFenceUnproven("cannot confirm the saved drain receipt", err)
	}
	// If we lost the ACK after committing drained, a repeat only removes this
	// task's own leftover marker. It does not open the VM or signal any UID.
	if plain != "" {
		if err := os.Remove(plain); err != nil {
			return agentFenceUnproven("cannot release the drained plain writer marker", err)
		}
		if err := syncAgentFenceDir(marker); err != nil {
			return agentFenceUnproven("cannot persist the plain writer release", err)
		}
	}
	return nil
}
