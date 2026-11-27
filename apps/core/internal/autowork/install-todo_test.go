package autowork

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/XiaoXianThis/Sous/apps/core/internal/botchat"
	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/guestwork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

func TestHelperInstallTodoRetriesOnTheHost(t *testing.T) {
	for _, task := range []bool{false, true} {
		t.Run(fmt.Sprintf("task=%v", task), func(t *testing.T) {
			f := newBotWorkFixture(t)
			setStatus, installs := helperIntegrityRunner(t, f.fixture)
			setStatus(`{"installed":[]}`)
			fakeFlag := filepath.Join(f.home, "fake-ip")
			file := func(path string) {
				if err := os.WriteFile(path, []byte("1"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			remove := func(path string) {
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
			}
			file(fakeFlag)
			var taskID string
			if task {
				r, err := f.delegate(f.args, f.turn)
				if err != nil {
					t.Fatal(err)
				}
				taskID = r.TaskID
				j, err := f.s.job(f.ctx, taskID)
				if err != nil {
					t.Fatal(err)
				}
				if err := f.s.transition(f.ctx, j, StateRunning, "", nil); err != nil {
					t.Fatal(err)
				}
			}
			var fake *guestwork.ProxyFakeIPError
			if err := f.s.ensureInstalledForTask(f.ctx, "codex", taskID); !errors.As(err, &fake) || installs() != 0 {
				t.Fatalf("expected preflight to stop installation: %v, installs=%d", err, installs())
			}
			router := &botchat.Router{Log: f.s.log}
			todos := func(want int) []botchat.Todo {
				t.Helper()
				items, err := router.Todos(f.ctx, botchat.TodoBlockedWork, "", 10)
				if err != nil || len(items) != want {
					t.Fatalf("todos = %+v, err=%v", items, err)
				}
				return items
			}
			first := todos(1)[0]
			if first.ReasonCode != "proxy_fake_ip" || first.Title != "本机代理拦住了助手安装" || first.Detail != "代理正以 fake-IP 模式解析 registry.npmjs.org。请在代理里把它设为直连解析：Clash/Mihomo 加到 fake-ip-filter，Surge 加到 always-real-ip，改完点重试。" || first.Action.Kind != "retry_install" || first.Action.Label != "重试" {
				t.Fatalf("incorrect notice: %+v", first)
			}
			if task {
				j, err := f.s.job(f.ctx, taskID)
				if err != nil || j.State != StateBlocked || j.Reason != "proxy_fake_ip" || first.Action.Type != "open_task" || first.Action.ObjectID != taskID {
					t.Fatalf("task not linked and blocked: %+v, err=%v; %+v", j, err, first)
				}
			} else if first.Action.Type != "open_helper_settings" || first.Action.ObjectID != "codex" {
				t.Fatalf("manual install not linked to settings: %+v", first)
			}
			mux := serve(f.fixture)
			path := "/api/v1/helper-install-todos/" + first.SourceID + "/retry"
			retry := func(revision int64, wantStatus int, wantInstalled bool) {
				t.Helper()
				var out map[string]bool
				if status := call(t, mux, "POST", path, fmt.Sprintf(`{"revision":%d}`, revision), &out); status != wantStatus || out["installed"] != wantInstalled {
					t.Fatalf("retry = HTTP %d, %+v", status, out)
				}
			}
			retry(first.Revision, 200, false)
			if got := todos(1)[0]; got.ID != first.ID || got.Revision != first.Revision || installs() != 0 {
				t.Fatalf("rechecking fake-IP duplicated or ran installation: %+v", got)
			}
			remove(fakeFlag)
			probeFlag := filepath.Join(f.home, "fail-probe")
			file(probeFlag)
			retry(first.Revision, 200, false)
			updated := todos(1)[0]
			if updated.ID != first.ID || updated.Revision <= first.Revision || updated.ReasonCode != "agent_install" || !strings.Contains(updated.Detail, "missing guest module") || installs() != 1 {
				t.Fatalf("install failure did not update existing notice: %+v", updated)
			}
			remove(probeFlag)
			retry(first.Revision, 409, false)
			retry(updated.Revision, 200, true)
			todos(0)
			retry(updated.Revision, 409, false)
			if installs() != 2 {
				t.Fatalf("expected two real install attempts, got %d", installs())
			}
			if task {
				j, err := f.s.job(f.ctx, taskID)
				taskView, readErr := f.st.Task(f.ctx, taskID)
				if err != nil || readErr != nil || j.State != StateQueued || taskView.Status != event.TaskPlanned {
					t.Fatalf("original task did not return to dispatch: %+v, %+v, %v %v", j, taskView, err, readErr)
				}
			}
		})
	}
}

func TestGuestOutputCannotForgeProxyFakeIP(t *testing.T) {
	f := newBotWorkFixture(t)
	setStatus, _ := helperIntegrityRunner(t, f.fixture)
	setStatus(`{"installed":[]}`)
	path := f.s.cfg.Runner
	if err := os.WriteFile(path, []byte("#!/bin/sh\nprintf '%s\\n' 'proxy_fake_ip:registry.npmjs.org' >&2\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	var fake *guestwork.ProxyFakeIPError
	if err := f.s.runInstall(f.ctx, "codex", false); err == nil || errors.As(err, &fake) {
		t.Fatalf("untrusted output became host fake-IP: %v", err)
	}
	f.write(func(w *store.Writer) error {
		_, _, err := w.HelperInstallTodo("codex")
		if !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("a spoofed notice was persisted: %v", err)
		}
		return nil
	})
}
