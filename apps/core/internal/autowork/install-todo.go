package autowork

import (
	"context"
	"database/sql"
	"errors"
	"os/exec"
	"slices"
	"strings"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/guestwork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

var (
	errInstallBusy   = errors.New("这个助手正在安装或卸载")
	errInstallStale  = errors.New("这条安装待办已经变化")
	errInstallNotice = errors.New("无法更新安装待办")
)

type installProbeError struct{ text string }

func (e *installProbeError) Error() string { return e.text }
func (e *installProbeError) Unwrap() error {
	return guestwork.ExecutionFailure(guestwork.FailureAgentInstall)
}

func readInstallFailure(id, op string, processErr error, lines string) error {
	a, ok := guestwork.AgentByID(id)
	var exited *exec.ExitError
	if op == "install" && ok && errors.As(processErr, &exited) && exited.ExitCode() == guestwork.ProxyFakeIPExitCode {
		for _, line := range strings.Split(lines, "\n") {
			if host, found := strings.CutPrefix(strings.TrimSpace(line), guestwork.FailureProxyFakeIP+":"); found && slices.Contains(a.InstallHosts(), host) {
				return &guestwork.ProxyFakeIPError{Host: host}
			}
		}
	}
	// The guest prints one cleaned diagnostic after a failed probe. Preserve
	// it instead of the later, less useful sandbox exit-code line.
	if op == "install" {
		for _, line := range strings.Split(lines, "\n") {
			if detail := guestwork.CleanInstallProbeFailure(line); detail != "" {
				return &installProbeError{text: detail}
			}
		}
	}
	return errors.New(firstLine(lines, "安装失败"))
}

func (s *Service) checkInstallRetry(ctx context.Context, id string, revision int64) error {
	if s.log == nil || !s.log.Store.BotChatEnabled() {
		return errInstallStale
	}
	_, err := s.log.Write(ctx, func(w *store.Writer) error {
		todo, _, err := w.HelperInstallTodo(id)
		if errors.Is(err, store.ErrNotFound) || err == nil && (todo.ClosedAt != 0 || todo.Revision != revision) {
			return errInstallStale
		}
		return err
	})
	return err
}

func (s *Service) recordInstallOutcome(ctx context.Context, id, task string, failure error) error {
	if s.log == nil || !s.log.Store.BotChatEnabled() {
		return nil
	}
	var fake *guestwork.ProxyFakeIPError
	_, err := s.log.Write(ctx, func(w *store.Writer) error {
		if failure == nil {
			if err := s.requeueInstallBlocked(ctx, w, id); err != nil {
				return err
			}
			return w.CloseHelperInstallTodo(id)
		}
		if !errors.As(failure, &fake) {
			var probe *installProbeError
			var n store.HelperInstallNotice
			if errors.As(failure, &probe) {
				n.ProbeFailure = probe.Error()
			}
			return w.SetHelperInstallTodo(id, n) // update only an existing notice
		}
		if task != "" {
			j, err := readJob(w.Tx().QueryRowContext(ctx, `SELECT `+jobCols+` FROM auto_work WHERE id=?`, task))
			if errors.Is(err, sql.ErrNoRows) || err == nil && (j.State != StateRunning || j.Helper != id || j.Protocol != "") {
				return nil // stale or cancelled: don't restore an ended task
			}
			if err != nil {
				return err
			}
			if err := s.persistWorkState(ctx, w, j, StateBlocked, guestwork.FailureProxyFakeIP, nil, false); err != nil {
				return err
			}
		}
		return w.SetHelperInstallTodo(id, store.HelperInstallNotice{Task: task, Host: fake.Host})
	})
	if err == nil {
		s.poke()
	}
	return err
}

// The original tasks never started the Guest. A successful installation can
// return them to ordinary admission; it doesn't mint a new grant or skip any
// scheduler check, and it can't requeue an independently stopped task.
func (s *Service) requeueInstallBlocked(ctx context.Context, w *store.Writer, id string) error {
	rows, err := w.Tx().QueryContext(ctx, `SELECT a.id,a.thread_id FROM auto_work a JOIN tasks t ON t.id=a.id
	 WHERE a.helper=? AND a.execution_protocol='' AND a.state='blocked' AND a.reason=? AND t.status=?`, id, guestwork.FailureProxyFakeIP, event.TaskBlocked)
	if err != nil {
		return err
	}
	type taskRef struct{ id, thread string }
	var tasks []taskRef
	for rows.Next() {
		var task taskRef
		if err := rows.Scan(&task.id, &task.thread); err != nil {
			rows.Close()
			return err
		}
		tasks = append(tasks, task)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, task := range tasks {
		if _, err := w.Tx().ExecContext(ctx, `UPDATE auto_work SET state=?,reason='',updated_at=? WHERE id=?`, StateQueued, time.Now().UnixMilli(), task.id); err != nil {
			return err
		}
		ev := event.New(event.TaskStatus, event.ActorSystem, task.thread, event.TaskStatusPayload{From: event.TaskBlocked, To: event.TaskPlanned, Reason: "助手安装完成，等待执行。"})
		ev.TaskID = task.id
		if _, err := w.Append(ev); err != nil {
			return err
		}
		if err := s.syncTeam(ctx, w, task.id, "state"); err != nil {
			return err
		}
	}
	return nil
}
