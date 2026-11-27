//go:build cgo

package localrun

// The workstation (decision 0037): one long-lived Microsandbox VM that runs
// every project's helper tasks. Each project is a Linux user with a 0700
// directory under /sous/projects (a writable mount of SOUS_HOME/projects);
// agents are installed once under /opt/sous/agents. Every task is still its
// own sous-sandbox process: it connects to the VM, runs one driver process
// as the project's user and leaves.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/guestwork"
	msb "github.com/superradcompany/microsandbox/sdk/go"
	"golang.org/x/sys/unix"
)

const (
	wsName      = namePrefix + "workstation"
	wsDriver    = "/opt/sous/driver/sous-execution-agent"
	wsIdle      = 30 * time.Minute
	wsVersion   = "1"
	NetworkOpen = "open"
	// NetworkLimited allows only package registries, code hosting and the
	// supported agents' services.
	NetworkLimited = "limited"
)

// Workstation locates the VM's runtime and the host directories it mounts.
type Workstation struct {
	Home         string // Microsandbox runtime directory (short, private)
	RuntimePath  string
	FirmwarePath string
	ImageArchive string
	Projects     string // SOUS_HOME/projects, mounted at /sous/projects
	Network      string // NetworkOpen (default) or NetworkLimited
	Driver       string // the Guest driver binary on the host
}

var projectKey = regexp.MustCompile(`^[a-z0-9]{1,40}$`)

// ProjectUser is the Linux account for a project key.
func ProjectUser(key string) string { return "p" + key }

func lockFile(home, name string) (*os.File, error) {
	fd, err := unix.Open(filepath.Join(home, name), unix.O_RDWR|unix.O_CREAT|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), name), nil
}

// flockWait takes a lock, waiting until ctx ends.
func flockWait(ctx context.Context, f *os.File, how int) error {
	for {
		err := unix.Flock(int(f.Fd()), how|unix.LOCK_NB)
		if err == nil {
			return nil
		}
		if !errors.Is(err, unix.EWOULDBLOCK) {
			return err
		}
		select {
		case <-ctx.Done():
			return errors.New("工作机正忙，请稍后再试")
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// runtimeEnv validates the pinned runtime and points the SDK at home.
func (w Workstation) runtimeEnv() error {
	if !filepath.IsAbs(w.Home) || filepath.Clean(w.Home) != w.Home || len(w.Home) > 48 {
		return errors.New("需要独立且较短的绝对运行时目录（最多 48 字节）")
	}
	if err := checkHypervisor(); err != nil {
		return err
	}
	if err := verifyBinary(w.RuntimePath, runtimeSHA256); err != nil {
		return fmt.Errorf("msb: %w", err)
	}
	if err := verifyBinary(w.FirmwarePath, firmwareSHA256); err != nil {
		return fmt.Errorf("libkrunfw: %w", err)
	}
	if err := os.MkdirAll(w.Home, 0o700); err != nil {
		return err
	}
	home, err := filepath.EvalSymlinks(w.Home)
	if err != nil || home != w.Home {
		return errors.New("运行时目录不能经过链接")
	}
	var st unix.Stat_t
	if err := unix.Lstat(home, &st); err != nil || int(st.Uid) != os.Getuid() || st.Mode&0o077 != 0 || st.Mode&unix.S_IFMT != unix.S_IFDIR {
		return errors.New("运行时目录须由当前用户独占（0700）")
	}
	marker := filepath.Join(home, ".sous-runtime-v1")
	expected := []byte("sous-workstation:1\n")
	if buf, err := os.ReadFile(marker); err != nil || !bytes.Equal(buf, expected) {
		es, _ := os.ReadDir(home)
		if len(es) != 0 {
			return errors.New("请选择空目录或专用于 Sous 工作机的运行时目录")
		}
		if err := os.WriteFile(marker, expected, 0o600); err != nil {
			return err
		}
	}
	for k, v := range map[string]string{"MSB_HOME": home, "MSB_PATH": w.RuntimePath, "MSB_LIBKRUNFW_PATH": w.FirmwarePath} {
		if err := os.Setenv(k, v); err != nil {
			return err
		}
	}
	backend, err := msb.DefaultBackendInfo()
	if err != nil || backend.Kind != msb.BackendLocal {
		return errors.New("只有本机 Microsandbox 后端可以运行")
	}
	rt, err := msb.ResolveRuntime(msb.RuntimeConfig{})
	if err != nil || rt.MSBPath != w.RuntimePath || rt.LibkrunfwPath != w.FirmwarePath {
		return errors.New("无法确认运行时使用已经校验的二进制")
	}
	return nil
}

func (w Workstation) network() *msb.NetworkConfig {
	if w.Network != NetworkLimited {
		return msb.NetworkPolicy.FromProfiles(msb.NetworkProfilePublic)
	}
	rules := []msb.PolicyRule{msb.Rule.AllowDNS()}
	for _, d := range limitedDomains {
		rules = append(rules, msb.PolicyRule{Action: msb.PolicyActionAllow, Direction: msb.PolicyDirectionEgress, Destination: d, Protocols: []msb.PolicyProtocol{msb.PolicyProtocolTCP}, Ports: []string{"443", "80"}})
	}
	return &msb.NetworkConfig{Rules: rules, DefaultEgress: msb.PolicyActionDeny}
}

// limitedDomains are reachable when the network is limited: package
// registries, code hosting and the supported agents' own services.
var limitedDomains = []string{
	"registry.npmjs.org", ".npmjs.org", ".yarnpkg.com", "pypi.org", ".pythonhosted.org", "proxy.golang.org", "sum.golang.org",
	"crates.io", ".crates.io", "rubygems.org", "repo.maven.apache.org", ".gradle.org", "deb.debian.org", "nodejs.org",
	"github.com", ".github.com", ".githubusercontent.com", "gitlab.com", "bitbucket.org",
	".openai.com", "chatgpt.com", ".chatgpt.com", ".anthropic.com", "claude.ai", ".claude.ai", "opencode.ai", ".opencode.ai", "models.dev",
	".kiro.dev", ".amazonaws.com", ".cursor.com", ".cursor.sh", ".qoder.com", ".qoder.sh", ".aliyuncs.com", ".codebuddy.ai", ".codebuddy.cn", ".tencent.com",
}

func (w Workstation) labels() map[string]string {
	n := w.Network
	if n != NetworkLimited {
		n = NetworkOpen
	}
	return map[string]string{"sous.workstation": wsVersion, "sous.image": strings.TrimPrefix(helperDigest, "sha256:")[:16], "sous.network": n, "sous.projects": digest([]byte(w.Projects))[:16], "sous.private-copies": "1"}
}

func wsResources() (cpus uint8, memMiB uint32) {
	c := max(2, min(8, runtime.NumCPU()/2))
	mem := uint32(4096)
	if b, err := unix.SysctlUint64("hw.memsize"); err == nil {
		mem = uint32(min(max(b>>20/4, 4096), 12288))
	}
	return uint8(c), mem
}

// Session is one task's (or one command's) hold on the running workstation.
type Session struct {
	Box           *msb.Sandbox
	use           *os.File
	privateCopies bool
	scoped        scopedGuestBinding
	detachOnClose bool
}

func (s *Session) Close() {
	if s.Box != nil {
		if s.detachOnClose {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			_ = s.Box.Detach(ctx)
			cancel()
		} else {
			_ = s.Box.Close()
		}
	}
	if s.use != nil {
		_ = s.use.Close()
	}
}

// Open starts the workstation when needed and holds it for the caller.
func (w Workstation) Open(ctx context.Context) (*Session, error) {
	if err := w.runtimeEnv(); err != nil {
		return nil, err
	}
	if w.Projects == "" || !filepath.IsAbs(w.Projects) {
		return nil, errors.New("缺少项目副本目录")
	}
	readonly := filepath.Join(filepath.Dir(w.Projects), "project-readonly")
	for _, dir := range []string{w.Projects, readonly} {
		if err := privateDir(dir); err != nil {
			return nil, err
		}
	}
	life, err := lockFile(w.Home, ".ws-life.lock")
	if err != nil {
		return nil, err
	}
	defer life.Close()
	use, err := lockFile(w.Home, ".ws-use.lock")
	if err != nil {
		return nil, err
	}
	ok := false
	defer func() {
		if !ok {
			use.Close()
		}
	}()
	wait, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	if err := flockWait(wait, life, unix.LOCK_EX); err != nil {
		return nil, err
	}
	want := w.labels()
	h, err := msb.GetSandbox(ctx, wsName)
	found := err == nil
	privateCopies := !found
	if err != nil && !msb.IsKind(err, msb.ErrSandboxNotFound) {
		return nil, fmt.Errorf("无法读取工作机状态：%w", err)
	}
	if found {
		cfg, cerr := h.Config()
		stale := cerr != nil || cfg == nil
		for k, v := range want {
			stale = stale || cfg.Labels[k] != v
		}
		privateCopies = !stale
		// Rebuild only when no task holds the old one; otherwise keep
		// using it until it goes idle.
		if stale && unix.Flock(int(use.Fd()), unix.LOCK_EX|unix.LOCK_NB) == nil {
			_ = h.Destroy(ctx, msb.WithDestroyForce())
			_ = unix.Flock(int(use.Fd()), unix.LOCK_UN)
			found = false
		}
	}
	if !found {
		privateCopies = true
		if err := importHelperImage(ctx, w.Home, w.ImageArchive); err != nil {
			return nil, guestwork.ExecutionFailure(guestwork.FailureImage)
		}
		cpus, mem := wsResources()
		box, err := msb.CreateSandbox(ctx, wsName, msb.WithImage(helperImage), msb.WithPullPolicy(msb.PullPolicyNever), msb.WithRegistryAnonymous(),
			msb.WithNetwork(w.network()), msb.WithCPUs(cpus), msb.WithMemory(mem), msb.WithRootDisk(msb.RootDisk.Managed(40960)),
			msb.WithDetached(), msb.WithIdleTimeout(wsIdle), msb.WithLabels(want), msb.WithHostname("sous"),
			msb.WithMounts(map[string]msb.MountConfig{
				guestwork.ProjectRoot: msb.Mount.Bind(w.Projects, msb.MountOptions{Nosuid: true, Nodev: true, Owner: &msb.MountOwner{UID: 0, GID: 0}}),
				guestReadOnlyRoot:     msb.Mount.Bind(readonly, msb.MountOptions{Readonly: true, Nosuid: true, Nodev: true, Owner: &msb.MountOwner{UID: 0, GID: 0}}),
			}))
		if err != nil {
			return nil, guestwork.ExecutionFailure(guestwork.FailureVMStart)
		}
		_ = box.Detach(ctx)
		if h, err = msb.GetSandbox(ctx, wsName); err != nil {
			return nil, err
		}
	}
	box, err := h.ConnectOrStart(ctx, msb.WithConnectOrStartDetached())
	if err != nil {
		return nil, guestwork.ExecutionFailure(guestwork.FailureVMStart)
	}
	s := &Session{Box: box, use: use, privateCopies: privateCopies}
	if err := s.setup(ctx, w.Driver); err != nil {
		_ = box.Close()
		return nil, err
	}
	if err := flockWait(wait, use, unix.LOCK_SH); err != nil {
		_ = box.Close()
		return nil, err
	}
	ok = true
	return s, nil
}

// Stop shuts down the shared workstation when no task is using it. Dedicated
// Guests are retained for their boot-pinned recovery fences.
func (w Workstation) Stop(ctx context.Context) error {
	if err := w.runtimeEnv(); err != nil {
		return err
	}
	life, err := lockFile(w.Home, ".ws-life.lock")
	if err != nil {
		return err
	}
	defer life.Close()
	use, err := lockFile(w.Home, ".ws-use.lock")
	if err != nil {
		return err
	}
	defer use.Close()
	wait, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := flockWait(wait, life, unix.LOCK_EX); err != nil {
		return err
	}
	if unix.Flock(int(use.Fd()), unix.LOCK_EX|unix.LOCK_NB) != nil {
		return errors.New("还有任务在工作机里运行")
	}
	h, err := msb.GetSandbox(ctx, wsName)
	if msb.IsKind(err, msb.ErrSandboxNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if h.Status() != msb.SandboxStatusRunning {
		return nil
	}
	return h.Stop(ctx)
}

const wsSetup = `set -eu
mount -o remount,hidepid=invisible /proc 2>/dev/null || mount -o remount,hidepid=2 /proc 2>/dev/null || true
chmod 711 ` + guestwork.ProjectRoot + `
getent group ` + guestwork.AgentGroup + ` >/dev/null || groupadd -r ` + guestwork.AgentGroup + `
id ` + guestwork.LoginUser + ` >/dev/null 2>&1 || useradd -r -m -d /home/` + guestwork.LoginUser + ` -s /bin/bash -G ` + guestwork.AgentGroup + ` ` + guestwork.LoginUser + `
mkdir -p ` + guestwork.AgentRoot + ` /opt/sous/driver ` + guestwork.AccountRoot + `
chmod 755 /opt/sous ` + guestwork.AgentRoot + ` /opt/sous/driver /var/lib/sous
chown root:` + guestwork.AgentGroup + ` ` + guestwork.AccountRoot + `
chmod 750 ` + guestwork.AccountRoot + `
`

func (s *Session) setup(ctx context.Context, driver string) error {
	if code, out, err := s.Run(ctx, "root", "/", nil, wsSetup, nil); err != nil || code != 0 {
		return fmt.Errorf("无法初始化工作机：%v %s", err, clip(out))
	}
	return s.installDriver(ctx, driver)
}

func (s *Session) installDriver(ctx context.Context, driver string) error {
	if driver == "" {
		return nil
	}
	payload, err := os.ReadFile(driver)
	if err != nil || len(payload) > 32<<20 {
		return errors.New("无法读取随包的 Guest 驱动")
	}
	sum := sha256.Sum256(payload)
	want := hex.EncodeToString(sum[:])
	if code, out, _ := s.Run(ctx, "root", "/", nil, "sha256sum "+wsDriver+" 2>/dev/null | cut -d' ' -f1", nil); code == 0 && strings.TrimSpace(out) == want {
		return nil
	}
	writer, err := s.Box.FS().WriteStream(ctx, wsDriver+".new")
	if err != nil {
		return err
	}
	_, err = io.Copy(writer, bytes.NewReader(payload))
	if err = errors.Join(err, writer.Close(ctx)); err != nil {
		return err
	}
	check := "set -e; test \"$(sha256sum " + wsDriver + ".new | cut -d' ' -f1)\" = " + want + "; chown root:root " + wsDriver + ".new; chmod 0755 " + wsDriver + ".new; mv " + wsDriver + ".new " + wsDriver
	if code, out, err := s.Run(ctx, "root", "/", nil, check, nil); err != nil || code != 0 {
		return fmt.Errorf("无法安装 Guest 驱动：%s", clip(out))
	}
	return nil
}

func clip(s string) string {
	s = strings.TrimSpace(s)
	if r := []rune(s); len(r) > 400 {
		return string(r[len(r)-400:])
	}
	return s
}

// Run executes a shell script in the workstation and returns its output.
func (s *Session) Run(ctx context.Context, user, cwd string, env map[string]string, script string, stdin []byte) (int, string, error) {
	var out bytes.Buffer
	code, err := s.Stream(ctx, user, cwd, env, []string{"/bin/bash", "-c", script}, stdin, &out, 10*time.Minute)
	return code, out.String(), err
}

// Stream runs argv, writing stdout and stderr to out (bounded to 1 MiB).
func (s *Session) Stream(ctx context.Context, user, cwd string, env map[string]string, argv []string, stdin []byte, out io.Writer, timeout time.Duration) (int, error) {
	opts := []msb.ExecOption{msb.WithExecUser(user), msb.WithExecTimeout(timeout)}
	if cwd != "" {
		opts = append(opts, msb.WithExecCwd(cwd))
	}
	if env == nil {
		env = map[string]string{}
	}
	if env["PATH"] == "" {
		env["PATH"] = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
	}
	if env["HOME"] == "" {
		env["HOME"] = "/root"
		if user != "root" {
			env["HOME"] = "/home/" + user
		}
	}
	opts = append(opts, msb.WithExecEnv(env))
	if stdin != nil {
		opts = append(opts, msb.WithExecStdinPipe())
	}
	h, err := s.Box.ExecStream(ctx, argv[0], argv[1:], opts...)
	if err != nil {
		return -1, err
	}
	defer h.Close()
	if stdin != nil {
		sink := h.TakeStdin()
		if sink == nil {
			return -1, errors.New("工作机输入不可用")
		}
		if _, err := sink.WriteCtx(ctx, stdin); err != nil {
			return -1, err
		}
		_ = sink.Close()
	}
	exit, written := -1, 0
	for {
		ev, err := h.Recv(ctx)
		if err != nil {
			return -1, err
		}
		if ev == nil || ev.Kind == msb.ExecEventDone {
			break
		}
		switch ev.Kind {
		case msb.ExecEventStdout, msb.ExecEventStderr:
			if written < 1<<20 && out != nil {
				n := min(len(ev.Data), 1<<20-written)
				_, _ = out.Write(ev.Data[:n])
				written += n
			}
		case msb.ExecEventExited:
			exit = ev.ExitCode
		case msb.ExecEventFailed:
			return -1, errors.New("工作机命令无法启动")
		}
	}
	return exit, nil
}

// ProjectHome prepares the project's Linux user and directory and returns
// the user's home.
func (s *Session) ProjectHome(ctx context.Context, key string) (string, error) {
	if !projectKey.MatchString(key) {
		return "", errors.New("项目标识无效")
	}
	u := ProjectUser(key)
	d := guestwork.ProjectRoot + "/" + key
	script := `set -eu
u=` + u + `; d=` + d + `
id $u >/dev/null 2>&1 || useradd -m -s /bin/bash -K UMASK=077 $u
[ "$(id -u "$u")" -ge 1000 ]
[ "$(getent passwd "$u" | cut -d: -f6)" = "/home/$u" ]
usermod -aG` + guestwork.AgentGroup + ` $u
chmod 700 /home/$u
mkdir -p $d && chown $u:$u $d && chmod 700 $d`
	if code, out, err := s.Run(ctx, "root", "/", nil, script, nil); err != nil || code != 0 {
		return "", fmt.Errorf("无法准备项目账户：%v %s", err, clip(out))
	}
	return "/home/" + u, nil
}

// stopProjectProcesses drains the project's dedicated UID, including
// descendants left behind when a detached Guest exec loses its host process.
// Flush the mount before the host reads or replaces any files.
func (s *Session) stopProjectProcesses(ctx context.Context, user string) error {
	const script = `set -eu
uid=$(id -u "$1")
[ "$uid" -ge 1000 ]
i=0
while [ "$i" -lt 20 ]; do
    pkill -KILL -U "$uid" || [ "$?" -eq 1 ]
    states=$(ps -e -o ruid=,stat=)
    live=$(printf '%s\n' "$states" | awk -v uid="$uid" '$1 == uid && $2 !~ /^Z/ {print $2}')
    if [ -z "$live" ]; then
        sync
        exit 0
    fi
    i=$((i+1))
    sleep 0.1
done
exit 1`
	var out bytes.Buffer
	code, err := s.Stream(ctx, "root", "/", nil, []string{"/bin/sh", "-c", script, "sh", user}, nil, &out, 15*time.Second)
	if err != nil {
		return fmt.Errorf("无法清理项目的执行进程：%w", err)
	}
	if code != 0 {
		return fmt.Errorf("无法清理项目的执行进程（退出码 %d）：%s", code, clip(out.String()))
	}
	return nil
}

// Own gives the synced paths to the project's user. The host replaced
// those files under the mount, so the Guest's cached directory entries are
// dropped first.
func (s *Session) Own(ctx context.Context, key string, paths []string) error {
	if len(paths) == 0 {
		return nil
	}
	if code, out, err := s.Run(ctx, "root", "/", nil, "echo 2 > /proc/sys/vm/drop_caches", nil); err != nil || code != 0 {
		return fmt.Errorf("无法刷新工作机的文件缓存：%v %s", err, clip(out))
	}
	var list bytes.Buffer
	for _, p := range paths {
		if !relative(p) {
			return fmt.Errorf("路径无效：%q", p)
		}
		list.WriteString(p)
		list.WriteByte(0)
	}
	u := ProjectUser(key)
	code, out, err := s.Run(ctx, "root", guestwork.ProjectRoot+"/"+key, nil, "xargs -0 -r chown -h "+u+":"+u+" --", list.Bytes())
	if err != nil || code != 0 {
		return fmt.Errorf("无法设置项目文件属主：%v %s", err, clip(out))
	}
	return nil
}

// AccountHome prepares the shared sign-in directory of an agent.
func (s *Session) AccountHome(ctx context.Context, id string) (string, error) {
	if _, ok := guestwork.AgentByID(id); !ok {
		return "", errors.New("未知的助手")
	}
	d := guestwork.AccountRoot + "/" + id
	script := "set -eu; mkdir -p " + d + "/.tmp; chown -R " + guestwork.LoginUser + ":" + guestwork.AgentGroup + " " + d + "; chmod 2770 " + d + " " + d + "/.tmp"
	if code, out, err := s.Run(ctx, "root", "/", nil, script, nil); err != nil || code != 0 {
		return "", fmt.Errorf("无法准备账号目录：%s", clip(out))
	}
	return d, nil
}

// Installed reports usable installations separately from helpers that need
// explicit repair. A damaged installation is not a missing helper.
func (s *Session) Installed(ctx context.Context) (guestwork.InstallStatus, error) {
	return s.installed(ctx, guestwork.Agents)
}

func (s *Session) installed(ctx context.Context, agents []guestwork.Agent) (guestwork.InstallStatus, error) {
	var status guestwork.InstallStatus
	code, out, err := s.Run(ctx, "root", "/", nil, guestwork.InstallStatusCommand(agents), nil)
	if err != nil || code != 0 || json.Unmarshal([]byte(out), &status) != nil {
		return status, errors.New("无法读取助手安装状态")
	}
	return status, nil
}

func (s *Session) checkAgentInstall(ctx context.Context, id string) error {
	a, ok := guestwork.AgentByID(id)
	if !ok {
		return nil // The driver handles built-in and unsupported helpers.
	}
	status, err := s.installed(ctx, []guestwork.Agent{a})
	if err != nil {
		return err
	}
	if len(status.NeedsReinstall) != 0 {
		return fmt.Errorf("%s 需重装", a.Name)
	}
	return nil
}

// Install installs or removes an agent, streaming the installer's output.
func (s *Session) Install(ctx context.Context, id string, remove bool, out io.Writer) error {
	a, ok := guestwork.AgentByID(id)
	if !ok {
		return errors.New("未知的助手")
	}
	script := a.InstallCommand()
	if remove {
		script = a.UninstallCommand()
	} else if err := guestwork.CheckInstallDNS(ctx, a, nil); err != nil {
		return err
	}
	env := map[string]string{"HOME": "/root", "npm_config_update_notifier": "false", "CI": "1"}
	code, err := s.Stream(ctx, "root", "/", env, []string{"/bin/bash", "-c", script}, nil, out, 20*time.Minute)
	if err != nil {
		return err
	}
	if code != 0 {
		return fmt.Errorf("安装命令退出码 %d", code)
	}
	return nil
}

// Login runs the agent's sign-in command with a terminal. Input is read
// from in until it closes; output goes to out.
func (s *Session) Login(ctx context.Context, id string, in io.Reader, out io.Writer) (int, error) {
	a, ok := guestwork.AgentByID(id)
	if !ok || len(a.Login) == 0 {
		return -1, errors.New("这个助手不支持在这里登录")
	}
	if err := s.checkAgentInstall(ctx, id); err != nil {
		return -1, err
	}
	home, err := s.AccountHome(ctx, id)
	if err != nil {
		return -1, err
	}
	env := map[string]string{"HOME": home, "TMPDIR": home + "/.tmp", "PATH": filepath.Dir(a.ACP[0]) + ":/usr/local/bin:/usr/bin:/bin", "TERM": "xterm-256color", "LANG": "C.UTF-8", "BROWSER": "/bin/echo", "NO_OPEN_BROWSER": "1", "COLUMNS": "100", "LINES": "30"}
	for _, kv := range a.Env {
		if k, v, ok := strings.Cut(kv, "="); ok {
			env[k] = v
		}
	}
	argv := append([]string{"/bin/sh", "-c", `umask 007; exec "$@"`, "sh"}, a.Login...)
	h, err := s.Box.ExecStream(ctx, argv[0], argv[1:], msb.WithExecUser(guestwork.LoginUser), msb.WithExecCwd(home), msb.WithExecEnv(env), msb.WithExecTTY(true), msb.WithExecStdinPipe(), msb.WithExecTimeout(20*time.Minute))
	if err != nil {
		return -1, err
	}
	defer h.Close()
	_ = h.Resize(ctx, 30, 100)
	if sink := h.TakeStdin(); sink != nil {
		go func() {
			buf := make([]byte, 4096)
			for {
				n, err := in.Read(buf)
				if n > 0 {
					if _, e := sink.WriteCtx(ctx, buf[:n]); e != nil {
						return
					}
				}
				if err != nil {
					_ = sink.Close()
					return
				}
			}
		}()
	}
	exit := -1
	for {
		ev, err := h.Recv(ctx)
		if err != nil {
			return -1, err
		}
		if ev == nil || ev.Kind == msb.ExecEventDone {
			break
		}
		switch ev.Kind {
		case msb.ExecEventStdout, msb.ExecEventStderr:
			_, _ = out.Write(ev.Data)
		case msb.ExecEventExited:
			exit = ev.ExitCode
		case msb.ExecEventFailed:
			return -1, errors.New("登录命令无法启动")
		}
	}
	return exit, nil
}

// TaskOptions describe one helper task in the workstation.
type TaskOptions struct {
	Source, SourceIdentity string // the user's project and its identity
	Output                 string // private results directory
	SousHome               string // where project copies live
	Project                string // project key
	Agent                  AgentOptions
	Progress               func(string)
	Timeout                time.Duration
}

func (t TaskOptions) progress(p string) {
	if t.Progress != nil {
		t.Progress(p)
	}
}

// RunTask syncs the project copy, runs the helper as the project's user,
// and writes the changed files as a reviewable result.
func (w Workstation) RunTask(ctx context.Context, t TaskOptions) (_ *guestwork.Result, err error) {
	a := t.Agent
	if err := a.validate(Options{Offline: true, SourceIdentity: t.SourceIdentity, GuestOptions: GuestOptions{Timeout: t.Timeout}}); err != nil {
		return nil, err
	}
	if !projectKey.MatchString(t.Project) {
		return nil, errors.New("项目标识无效")
	}
	if actual, err := IdentifySource(t.Source); err != nil || actual != t.SourceIdentity {
		return nil, errors.New("选中的项目目录已经变化，请在本机重新授权")
	}
	outRoot, err := os.OpenRoot(t.Output)
	if err != nil {
		return nil, err
	}
	defer outRoot.Close()
	t.progress("prepare")
	s, err := w.Open(ctx)
	if err != nil {
		return nil, err
	}
	defer s.Close()
	if err := s.checkAgentInstall(ctx, a.Helper); err != nil {
		return nil, guestwork.ExecutionFailure(guestwork.FailureAgentInstall)
	}
	physicalKey, _, err := ProjectPhysicalKey(ctx, t.Source, t.SourceIdentity)
	if err != nil {
		return nil, err
	}
	physical, err := lockWorkspacePhysical(ctx, w.Home, physicalKey, unix.LOCK_EX)
	if err != nil {
		return nil, err
	}
	defer physical.Close()
	writerMarker := activeWriterMarker(w.Home, physicalKey)
	if previous, err := os.ReadFile(writerMarker); err == nil && string(previous) != ProjectUser(t.Project)+"\n" || err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, errors.New("真实项目位置已有未排空的写入者")
	}
	// The Hub reserves projects before dispatch. Also refuse a second local
	// caller here so it cannot reap a task that is still using the copy.
	lock, err := lockFile(w.Home, ".ws-project-"+t.Project+".lock")
	if err != nil {
		return nil, err
	}
	defer lock.Close()
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return nil, guestwork.ExecutionFailure(guestwork.FailureCopy)
	}
	home, err := s.ProjectHome(ctx, t.Project)
	if err != nil {
		return nil, err
	}
	user, cwd := ProjectUser(t.Project), guestwork.ProjectRoot+"/"+t.Project
	if err := s.stopProjectProcesses(ctx, user); err != nil {
		return nil, err
	}
	pc := CopyFor(t.SousHome, t.Project, t.Source)
	synced, err := pc.Sync(ctx)
	if err != nil {
		return nil, guestwork.ExecutionFailure(guestwork.FailureCopy)
	}
	if err := s.Own(ctx, t.Project, synced.Paths); err != nil {
		return nil, err
	}
	run := &guestwork.AgentRun{Source: guestwork.SourceSous, Model: a.ModelName, Cwd: cwd, Home: home}
	if a.Helper != guestwork.HelperLite {
		ag, _ := guestwork.AgentByID(a.Helper)
		if a.Source == guestwork.SourceAccount || ag.Wire == "" {
			run.Source = guestwork.SourceAccount
			if run.Home, err = s.AccountHome(ctx, a.Helper); err != nil {
				return nil, err
			}
			if a.Key != "" {
				run.Env = map[string]string{ag.KeyVar(a.Key): a.Key}
			}
		}
	}
	if err := os.Remove(writerMarker); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if err := newProcessMarker(writerMarker, user); err != nil {
		return nil, err
	}
	r := &guestwork.Result{BaselineExit: -1, VerifyExit: -1}
	var logs []byte
	verify := func() (int, []byte, error) {
		var out bytes.Buffer
		code, err := s.Stream(ctx, user, cwd, map[string]string{"HOME": home, "CI": "1"}, []string{"/bin/sh", "-c", a.Verify}, nil, &out, 10*time.Minute)
		return code, out.Bytes(), err
	}
	drained := false
	defer func() {
		if !drained {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
			defer cancel()
			if cleanupErr := s.stopProjectProcesses(cleanup, user); cleanupErr != nil {
				err = errors.Join(err, cleanupErr)
				return
			}
		}
		if markerErr := os.Remove(writerMarker); markerErr != nil {
			err = errors.Join(err, markerErr)
		}
	}()
	if a.Verify == "" {
		r.BaselineExit = 0
	} else {
		t.progress("baseline")
		if r.BaselineExit, logs, err = verify(); err != nil {
			return nil, err
		}
	}
	t.progress("execute")
	if r.Summary, err = s.drive(ctx, user, cwd, run, a); err != nil {
		return nil, err
	}
	if a.Verify == "" {
		r.VerifyExit = 0
	} else {
		t.progress("verify")
		exit, out, err := verify()
		if err != nil {
			return nil, err
		}
		var first []byte
		if exit != 0 && a.Retry != nil && ctx.Err() == nil {
			first = fmt.Appendf(nil, "First verification exit %d\n%s\n", exit, out)
			if err = a.Retry(); err != nil {
				return nil, err
			}
			t.progress("retry")
			again := a
			again.Goal += "\nThe host-observed verification command exited nonzero after the first attempt. Inspect the current project, correct the issue and verify again."
			if r.Summary, err = s.drive(ctx, user, cwd, run, again); err != nil {
				return nil, err
			}
			t.progress("verify")
			if exit, out, err = verify(); err != nil {
				return nil, err
			}
		}
		r.VerifyExit = exit
		logs = fmt.Appendf(nil, "Baseline exit %d\n%s\n%sVerification exit %d\n%s", r.BaselineExit, logs, first, exit, out)
	}
	if err := s.stopProjectProcesses(ctx, user); err != nil {
		return nil, err
	}
	drained = true
	before, after, err := pc.Collect(ctx)
	if err != nil {
		return nil, fmt.Errorf("收集改动失败：%w", err)
	}
	before.skipped = synced.Skipped
	where, err := writeReportUnder(outRoot, "workstation", before, after, r.VerifyExit, logs)
	if err != nil {
		return nil, err
	}
	r.Directory = filepath.Base(where)
	r.Changes = len(after.files)
	for p := range before.files {
		if _, ok := after.files[p]; !ok {
			r.Changes++
		}
	}
	return r, nil
}

// drive runs the Guest driver as the project's user and relays its frames.
func (s *Session) drive(ctx context.Context, user, cwd string, run *guestwork.AgentRun, a AgentOptions) (string, error) {
	h, err := s.Box.ExecStream(ctx, wsDriver, nil, msb.WithExecCwd(cwd), msb.WithExecStdinPipe(), msb.WithExecUser(user), msb.WithExecEnv(map[string]string{"HOME": run.Home, "PATH": "/usr/local/bin:/usr/bin:/bin"}), msb.WithExecTimeout(58*time.Minute))
	if err != nil {
		return "", err
	}
	defer h.Close()
	sink := h.TakeStdin()
	if sink == nil {
		return "", guestwork.ExecutionFailure(guestwork.FailureNetwork)
	}
	defer sink.Close()
	w := guestSink{ctx, sink}
	if err = guestwork.Encode(w, guestwork.Reply{Goal: a.Goal, Helper: a.Helper, Agent: run}); err != nil {
		return "", err
	}
	var buffer, stderr []byte
	turns, exit := 0, -1
	summary, failure := "", ""
	for {
		ev, e := h.Recv(ctx)
		if e != nil {
			return "", e
		}
		if ev == nil || ev.Kind == msb.ExecEventDone {
			break
		}
		switch ev.Kind {
		case msb.ExecEventExited:
			exit = ev.ExitCode
		case msb.ExecEventFailed:
			return "", errors.New("Guest Agent failed to start")
		case msb.ExecEventStderr:
			stderr = append(stderr, ev.Data[:min(len(ev.Data), max(0, 4096-len(stderr)))]...)
		case msb.ExecEventStdout:
			if len(ev.Data)+len(buffer) > guestwork.MaxFrame {
				return "", errors.New("Guest exceeded frame limit")
			}
			buffer = append(buffer, ev.Data...)
			for {
				i := bytes.IndexByte(buffer, '\n')
				if i < 0 {
					break
				}
				var req guestwork.Request
				if summary != "" || failure != "" || guestwork.Decode(buffer[:i], &req) != nil {
					return "", errors.New("invalid Guest Agent protocol")
				}
				buffer = buffer[i+1:]
				switch req.Kind {
				case "http":
					turns++
					if a.HTTP == nil || run.Source != guestwork.SourceSous || turns > guestwork.MaxHTTPRequests || !guestwork.HTTPPath(req.Path) || len(req.Messages) != 0 || req.Summary != "" {
						return "", errors.New("invalid Guest model relay request")
					}
					resp, e := a.HTTP(ctx, req.Path, req.Body)
					if e != nil || resp == nil {
						return "", guestwork.ExecutionFailure(guestwork.FailureNetwork)
					}
					if e = guestwork.Encode(w, guestwork.Reply{HTTP: resp}); e != nil {
						return "", e
					}
				case "model":
					if a.Helper != guestwork.HelperLite {
						return "", errors.New("unsupported Guest capability")
					}
					turns++
					if req.Summary != "" || !guestwork.ValidateHistory(req.Messages, turns) {
						return "", errors.New("Guest exceeded model budget or sent invalid history")
					}
					m, e := a.Model(ctx, req)
					if e != nil || m == nil {
						return "", errors.New("Guest model request failed")
					}
					if e = guestwork.Encode(w, guestwork.Reply{Message: m}); e != nil {
						return "", e
					}
				case "done":
					if len(req.Messages) != 0 || len(req.Summary) > 4096 || strings.TrimSpace(req.Summary) == "" {
						return "", errors.New("invalid Guest completion")
					}
					summary = req.Summary
				case "fail":
					if len(req.Messages) != 0 || len(req.Summary) > 4096 || strings.TrimSpace(req.Summary) == "" {
						return "", errors.New("invalid Guest failure")
					}
					failure = strings.ToValidUTF8(req.Summary, "")
				default:
					return "", errors.New("unsupported Guest capability")
				}
			}
		}
	}
	if failure != "" {
		return "", errors.New(failure)
	}
	if summary == "" || len(buffer) != 0 || exit != 0 {
		detail := strings.TrimSpace(strings.ToValidUTF8(string(stderr), ""))
		return "", fmt.Errorf("Guest Agent did not complete (exit %d) %s", exit, clip(detail))
	}
	return summary, nil
}
