//go:build cgo

package localrun

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"strings"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/guestwork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/provider"
	msb "github.com/superradcompany/microsandbox/sdk/go"
	"golang.org/x/sys/unix"
)

// helperLog returns the tail of the helper's own log for the task record.
func helperLog(ctx context.Context, box *msb.Sandbox) []byte {
	h, err := box.ExecStream(ctx, "/bin/sh", []string{"-c", "tail -c 60000 /tmp/sous-helper.log 2>/dev/null"}, msb.WithExecUser("root"), msb.WithExecTimeout(20*time.Second))
	if err != nil {
		return nil
	}
	defer h.Close()
	out := []byte("\n--- helper log ---\n")
	for {
		ev, e := h.Recv(ctx)
		if e != nil || ev == nil || ev.Kind == msb.ExecEventDone {
			return out
		}
		if ev.Kind == msb.ExecEventStdout {
			out = append(out, ev.Data...)
		}
	}
}

const guestAgent = "/sous-execution-agent"

type AgentOptions struct {
	Binary, Goal, Verify string
	// Helper is guestwork.HelperCodex (default for new tasks) or
	// guestwork.HelperLite.
	Helper string
	Retry  func() error
	Model  func(context.Context, guestwork.Request) (*provider.Message, error)
	// HTTP answers a relayed model API request from the helper.
	HTTP func(ctx context.Context, path, body string) (*guestwork.HTTPReply, error)
}

// Helper task resources (decision D2: public network, private/host blocked).
func helperResources() (cpus, memMiB int) {
	cpus, memMiB = 4, 4096
	if b, err := unix.SysctlUint64("hw.memsize"); err == nil && b < 16<<30 {
		memMiB = 2048
	}
	return
}

const helperDiskMiB = 20 << 10

func (a AgentOptions) validate(o Options) error {
	if !o.Offline && o.ImageArchive == "" {
		return errors.New("自动任务需要已验证的助手镜像")
	}
	verifyOK := guestwork.Command(a.Verify) || a.Verify == "" && a.Helper == guestwork.HelperCodex
	helperOK := a.Helper == guestwork.HelperCodex && a.HTTP != nil || a.Helper == guestwork.HelperLite && a.Model != nil
	if a.Binary == "" || len(a.Goal) == 0 || len(a.Goal) > 12000 || !verifyOK || !helperOK || o.SourceIdentity == "" || len(o.Command) != 0 || o.Timeout < time.Second || o.Timeout > 60*time.Minute {
		return errors.New("自动任务要求完整的项目授权、目标、验收与模型桥")
	}
	return nil
}

func countChanges(before, after snapshot) (n int) {
	for name, data := range before.files {
		next, ok := after.files[name]
		if !ok || !bytes.Equal(data, next) {
			n++
		}
	}
	for name := range after.files {
		if _, ok := before.files[name]; !ok {
			n++
		}
	}
	return
}

func guestRunAgent(ctx context.Context, id string, before snapshot, o GuestOptions, a AgentOptions, r *guestwork.Result) (after snapshot, logs []byte, err error) {
	r.BaselineExit, r.VerifyExit = -1, -1
	f, err := os.Open(a.Binary)
	if err != nil {
		return after, nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() || st.Size() > 16<<20 {
		return after, nil, errors.New("无法读取随包子 Agent")
	}
	payload, err := io.ReadAll(io.LimitReader(f, (16<<20)+1))
	if err != nil || len(payload) > 16<<20 {
		return after, nil, errors.New("随包子 Agent 大小无效")
	}
	if !helperCached(ctx) {
		return after, nil, errors.New("助手镜像未准备")
	}
	if err = recordGuest(o.Home, id); err != nil {
		return after, nil, errors.Join(ErrCleanupUnconfirmed, err)
	}
	defer func() {
		if e := reclaim(ctx, o.Home, id); e != nil {
			err = errors.Join(err, ErrCleanupUnconfirmed, e)
		}
	}()
	o.progress("prepare")
	cpus, mem := helperResources()
	network := msb.NetworkPolicy.FromProfiles(msb.NetworkProfilePublic)
	box, err := msb.CreateSandbox(ctx, id, msb.WithImage(helperImage), msb.WithPullPolicy(msb.PullPolicyNever), msb.WithRegistryAnonymous(), msb.WithNetwork(network), msb.WithCPUs(uint8(cpus)), msb.WithMemory(uint32(mem)), msb.WithMaxDuration(o.Timeout+2*time.Minute), msb.WithMounts(map[string]msb.MountConfig{guestwork.Workspace: msb.Mount.Owned(msb.OwnedVolumeOptions{Kind: msb.VolumeKindDisk, SizeMiB: helperDiskMiB, Nodev: true, Nosuid: true})}))
	if err != nil {
		return after, nil, err
	}
	defer box.Close()
	fs := box.FS()
	for _, d := range before.dirs {
		if err = fs.Mkdir(ctx, path.Join(guestwork.Workspace, d)); err != nil {
			return after, nil, err
		}
	}
	for p, data := range before.files {
		if err = fs.Write(ctx, path.Join(guestwork.Workspace, p), data); err != nil {
			return after, nil, err
		}
	}
	// Let the SDK stream the packaged executable rather than sending one huge FFI frame.
	writer, err := fs.WriteStream(ctx, guestAgent)
	if err != nil {
		return after, nil, err
	}
	_, err = io.Copy(writer, bytes.NewReader(payload))
	if err = errors.Join(err, writer.Close(ctx)); err != nil {
		return after, nil, err
	}
	const prepareWorkspace = `grep -q ' /workspace .* - ext4 ' /proc/self/mountinfo && chmod 0555 /sous-execution-agent && chown -R 1000:1000 /workspace`
	code, _, err := agentExec(ctx, box, []string{"/bin/sh", "-ec", prepareWorkspace}, true)
	if err != nil || code != 0 {
		return after, nil, errors.New("无法配置项目任务盘或 Guest 子 Agent")
	}
	if a.Verify == "" {
		r.BaselineExit = 0
	} else {
		o.progress("baseline")
		r.BaselineExit, logs, err = agentExec(ctx, box, []string{"/bin/sh", "-c", a.Verify}, false)
		if err != nil {
			return after, nil, err
		}
	}
	o.progress("execute")
	r.Summary, err = agentLoop(ctx, box, a)
	if err != nil {
		return after, nil, err
	}
	if a.Verify == "" {
		// The helper verified its own work and said so in its summary.
		r.VerifyExit = 0
		after = newSnapshot()
		err = collectAt(ctx, fs, &after, guestwork.Workspace, "", 0)
		logs = append(logs, helperLog(ctx, box)...)
		return
	}
	o.progress("verify")
	exit, verification, err := agentExec(ctx, box, []string{"/bin/sh", "-c", a.Verify}, false)
	if err != nil {
		return after, nil, err
	}
	var previousVerification []byte
	if exit != 0 && a.Retry != nil && ctx.Err() == nil {
		previousVerification = fmt.Appendf(nil, "First verification exit %d\n%s\n", exit, verification)
		if err = a.Retry(); err != nil {
			return after, nil, err
		}
		o.progress("retry")
		retry := a
		retry.Goal += "\nThe host-observed verification command exited nonzero after the first attempt. Inspect the current project copy, correct the issue and verify again."
		r.Summary, err = agentLoop(ctx, box, retry)
		if err != nil {
			return after, nil, err
		}
		o.progress("verify")
		exit, verification, err = agentExec(ctx, box, []string{"/bin/sh", "-c", a.Verify}, false)
		if err != nil {
			return after, nil, err
		}
	}
	r.VerifyExit = exit
	logs = fmt.Appendf(nil, "Baseline exit %d\n%s\n%sVerification exit %d\n%s", r.BaselineExit, logs, previousVerification, exit, verification)
	logs = append(logs, helperLog(ctx, box)...)
	after = newSnapshot()
	err = collectAt(ctx, fs, &after, guestwork.Workspace, "", 0)
	return
}

func agentExec(ctx context.Context, box *msb.Sandbox, argv []string, root bool) (int, []byte, error) {
	user, timeout := "helper", 10*time.Minute
	if root {
		user, timeout = "root", time.Minute
	}
	h, err := box.ExecStream(ctx, argv[0], argv[1:], msb.WithExecCwd(guestwork.Workspace), msb.WithExecUser(user), msb.WithExecTimeout(timeout), msb.WithExecEnv(map[string]string{"HOME": "/home/helper", "PATH": "/usr/local/bin:/usr/bin:/bin", "CI": "1"}))
	if err != nil {
		return -1, nil, err
	}
	defer h.Close()
	exit := -1
	var log []byte
	for {
		ev, e := h.Recv(ctx)
		if e != nil {
			return -1, nil, e
		}
		if ev == nil || ev.Kind == msb.ExecEventDone {
			break
		}
		switch ev.Kind {
		case msb.ExecEventStdout, msb.ExecEventStderr:
			log = append(log, ev.Data[:min(len(ev.Data), (30<<10)-len(log))]...)
		case msb.ExecEventExited:
			exit = ev.ExitCode
		case msb.ExecEventFailed:
			return -1, nil, errors.New("Guest command could not start")
		}
	}
	if exit < 0 {
		return -1, nil, errors.New("Guest command did not exit")
	}
	return exit, log, nil
}

type guestSink struct {
	ctx  context.Context
	sink *msb.ExecSink
}

func (s guestSink) Write(p []byte) (int, error) { return s.sink.WriteCtx(s.ctx, p) }

func agentLoop(ctx context.Context, box *msb.Sandbox, a AgentOptions) (string, error) {
	h, err := box.ExecStream(ctx, guestAgent, nil, msb.WithExecCwd(guestwork.Workspace), msb.WithExecStdinPipe(), msb.WithExecUser("helper"), msb.WithExecEnv(map[string]string{"HOME": "/home/helper"}))
	if err != nil {
		return "", err
	}
	defer h.Close()
	sink := h.TakeStdin()
	if sink == nil {
		return "", errors.New("Guest model channel unavailable")
	}
	defer sink.Close()
	w := guestSink{ctx, sink}
	if err = guestwork.Encode(w, guestwork.Reply{Goal: a.Goal, Helper: a.Helper}); err != nil {
		return "", err
	}
	var buffer []byte
	turns, exit := 0, -1
	summary := ""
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
				if summary != "" || guestwork.Decode(buffer[:i], &req) != nil {
					return "", errors.New("invalid Guest Agent protocol")
				}
				buffer = buffer[i+1:]
				switch req.Kind {
				case "http":
					turns++
					if a.HTTP == nil || turns > guestwork.MaxHTTPRequests || !guestwork.HTTPPath(req.Path) || len(req.Messages) != 0 || req.Summary != "" {
						return "", errors.New("invalid Guest model relay request")
					}
					resp, e := a.HTTP(ctx, req.Path, req.Body)
					if e != nil || resp == nil {
						return "", errors.New("Guest model relay failed")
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
					if turns == 0 || len(req.Messages) != 0 || len(req.Summary) > 4096 || strings.TrimSpace(req.Summary) == "" {
						return "", errors.New("invalid Guest completion")
					}
					summary = req.Summary
				default:
					return "", errors.New("unsupported Guest capability")
				}
			}
		}
	}
	if summary == "" || len(buffer) != 0 || exit != 0 {
		return "", fmt.Errorf("Guest Agent did not complete (exit %d)", exit)
	}
	return summary, nil
}

// VerifyAutoAssets is also used by the packager. It neither starts a VM nor
// downloads anything; the helper still rechecks the same pins on each run.
func VerifyAutoAssets(runtime, firmware, archive string) error {
	if err := verifyBinary(runtime, runtimeSHA256); err != nil {
		return fmt.Errorf("msb: %w", err)
	}
	if err := verifyBinary(firmware, firmwareSHA256); err != nil {
		return fmt.Errorf("firmware: %w", err)
	}
	return VerifyHelperArchive(archive)
}
