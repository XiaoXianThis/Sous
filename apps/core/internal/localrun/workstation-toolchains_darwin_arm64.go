//go:build cgo

package localrun

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/guestwork"
	msb "github.com/superradcompany/microsandbox/sdk/go"
	"golang.org/x/sys/unix"
)

const scopedGuestPrefix = wsName + "-tools-"

type scopedGuestBinding struct {
	Name   string `json:"name"`
	ID     string `json:"id"`
	Config string `json:"config_sha256"`
	Tools  string `json:"tools"`
}

func (b scopedGuestBinding) valid() bool {
	if b == (scopedGuestBinding{}) {
		return true
	}
	suffix, ok := strings.CutPrefix(b.Name, scopedGuestPrefix)
	if !ok || len(suffix) != 24 {
		return false
	}
	if _, err := hex.DecodeString(suffix); err != nil {
		return false
	}
	return b.ID != "" && len(b.ID) <= 128 && len(b.Config) == 64 && gitOIDPattern.MatchString(b.Config) && b.binPath() != ""
}

func (b scopedGuestBinding) binPath() string {
	if b.Tools == "" {
		return ""
	}
	var paths []string
	seen := map[string]bool{}
	for key := range strings.SplitSeq(b.Tools, ":") {
		found := false
		for _, p := range toolchainPins {
			if key == p.key() && !seen[key] {
				paths = append(paths, "/sous/toolchains/"+key+"/bin")
				seen[key], found = true, true
				break
			}
		}
		if !found {
			return ""
		}
	}
	return strings.Join(paths, ":")
}

// Reads the host-only baseline, or the prospective copy before any Guest
// receives it. Agent changes to a live worktree cannot change its tools.
func declaredToolchains(a AgentCopy, verification bool) ([]toolchainPin, error) {
	dir := filepath.Join(a.base, "files")
	if verification {
		dir = a.work
	}
	root, _, err := openDir(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	fd, err := unix.Openat(int(root.Fd()), ".sous", safeOpen|unix.O_DIRECTORY, 0)
	if errors.Is(err, unix.ENOENT) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer unix.Close(fd)
	f, st, ok, err := entryAt(fd, "toolchains")
	if errors.Is(err, unix.ENOENT) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if f != nil {
		defer f.Close()
	}
	if !ok || st.Mode&unix.S_IFMT != unix.S_IFREG {
		return nil, errors.New(".sous/toolchains 必须是普通文件")
	}
	return parseToolchains(f)
}

func (w Workstation) openScopedGuest(ctx context.Context, a AgentCopy, pins []toolchainPin) (*Session, error) {
	mounts := make(map[string]msb.MountConfig, len(pins)+1)
	var keys, sums []string
	for _, p := range pins {
		im, err := cacheToolchainImage(ctx, a.spec.Home, p, downloadToolchain, w.buildToolchainImage)
		if err != nil {
			return nil, err
		}
		dst, mount, err := im.mount(ctx)
		if err != nil {
			return nil, err
		}
		mounts[dst] = mount
		keys, sums = append(keys, p.key()), append(sums, im.sum)
	}
	if a.spec.Mode == AgentCopyReadOnly {
		mounts[scopedReadOnlySource(a)] = msb.Mount.Bind(a.readOnly, msb.MountOptions{Readonly: true, Nosuid: true, Nodev: true, Owner: &msb.MountOwner{UID: 0, GID: 0}})
	} else {
		mounts[a.writableGuestPath()] = msb.Mount.Bind(a.work, msb.MountOptions{Nosuid: true, Nodev: true, Owner: &msb.MountOwner{UID: 0, GID: 0}})
	}
	use, life, err := w.scopedGuestLocks(ctx)
	if err != nil {
		return nil, err
	}
	defer life.Close()
	created := false
	defer func() {
		if !created {
			use.Close()
		}
	}()
	if err := importHelperImage(ctx, w.Home, w.ImageArchive); err != nil {
		return nil, err
	}
	tools := strings.Join(keys, ":")
	identity := digest([]byte(strings.Join(append([]string{a.spec.Home, a.spec.Project, a.spec.Agent, a.Baseline().PhysicalKey, a.manifest.WorkIdentity, tools}, sums...), "\x00")))
	name := scopedGuestPrefix + identity[:24]
	box, err := msb.CreateSandbox(ctx, name, msb.WithImage(helperImage), msb.WithPullPolicy(msb.PullPolicyNever), msb.WithRegistryAnonymous(),
		msb.WithCPUs(2), msb.WithMemory(2048), msb.WithDetached(), msb.WithIdleTimeout(wsIdle),
		msb.WithLabels(map[string]string{"sous.scoped-copy": identity}), msb.WithMounts(mounts),
		msb.WithNetwork(&msb.NetworkConfig{DefaultEgress: msb.PolicyActionDeny}))
	if err != nil {
		return nil, fmt.Errorf("cannot create dedicated toolchain Guest: %w", err)
	}
	s := &Session{Box: box, privateCopies: true}
	defer func() {
		if !created {
			clean, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			_ = box.Destroy(clean, msb.WithDestroyForce())
			s.Close()
		}
	}()
	h, err := msb.GetSandbox(ctx, name)
	if err != nil || h.ID() != box.ID() || h.Status() != msb.SandboxStatusRunning || h.ConfigJSON() == "" {
		return nil, errors.New("cannot bind dedicated Guest to its actual runtime identity")
	}
	s.scoped = scopedGuestBinding{Name: name, ID: h.ID(), Config: digest([]byte(h.ConfigJSON())), Tools: tools}
	if !s.scoped.valid() {
		return nil, errors.New("invalid dedicated Guest binding")
	}
	if code, out, err := s.Run(ctx, "root", "/", nil, "mkdir -p "+guestwork.ProjectRoot, nil); err != nil || code != 0 {
		return nil, fmt.Errorf("cannot initialize private root: %v %s", err, clip(out))
	}
	if err := s.setup(ctx, w.Driver); err != nil {
		return nil, err
	}
	s.use, s.detachOnClose, created = use, true, true
	return s, nil
}

func (w Workstation) scopedGuestLocks(ctx context.Context) (use, life *os.File, err error) {
	if err = w.runtimeEnv(); err != nil {
		return nil, nil, err
	}
	life, err = lockFile(w.Home, ".ws-life.lock")
	if err != nil {
		return nil, nil, err
	}
	if err = flockWait(ctx, life, unix.LOCK_EX); err == nil {
		use, err = lockFile(w.Home, ".ws-use.lock")
		if err == nil {
			err = flockWait(ctx, use, unix.LOCK_SH)
		}
	}
	if err != nil {
		if use != nil {
			use.Close()
		}
		life.Close()
		return nil, nil, err
	}
	return use, life, nil
}

func (w Workstation) connectScopedGuest(ctx context.Context, b scopedGuestBinding) (*Session, error) {
	if b == (scopedGuestBinding{}) || !b.valid() {
		return nil, errors.New("invalid retained toolchain Guest binding")
	}
	use, life, err := w.scopedGuestLocks(ctx)
	if err != nil {
		return nil, err
	}
	defer life.Close()
	h, err := msb.GetSandbox(ctx, b.Name)
	if err != nil || h.Status() != msb.SandboxStatusRunning || h.ID() != b.ID || digest([]byte(h.ConfigJSON())) != b.Config {
		use.Close()
		return nil, errors.New("original toolchain Guest is lost or its configuration changed")
	}
	box, err := h.Connect(ctx)
	if err != nil {
		use.Close()
		return nil, err
	}
	if box.ID() != b.ID {
		_ = box.Close()
		use.Close()
		return nil, errors.New("toolchain Guest identity changed during connection")
	}
	return &Session{Box: box, use: use, privateCopies: true, scoped: b}, nil
}

// This command runs only after the verifier drops root privileges.
func (s *Session) verificationToolchainPath(command string) string {
	if bins := s.scoped.binPath(); bins != "" {
		return "export PATH='" + bins + "':\"$PATH\"\n" + command
	}
	return command
}

func scopedReadOnlySource(a AgentCopy) string {
	return guestReadOnlyRoot + "/" + a.projectPath + "/" + filepath.Base(a.readOnly)
}
