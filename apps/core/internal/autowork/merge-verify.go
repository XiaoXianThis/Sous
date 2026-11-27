package autowork

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/botchat"
	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/guestwork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/localrun"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

const mergeVerificationTimeout = 10 * time.Minute

// AgentVerifyRequest identifies a claimed delivery. It supplies neither a
// command nor permission to use a source directory.
type AgentVerifyRequest struct {
	TaskID, ProjectID, PhysicalKey, TargetOID, TreeOID string
	Revision, Version                                  int64 // immutable candidate revision and committed queue attempt
}

func (r AgentVerifyRequest) CopySpec() localrun.AgentCopySpec {
	key := r.TaskID + "\x00" + strconv.FormatInt(r.Revision, 10) + "\x00" + strconv.FormatInt(r.Version, 10)
	return localrun.AgentCopySpec{Project: projectKeyOf(r.ProjectID), Agent: "verify" + digestHex([]byte(key))[:32], PhysicalKey: r.PhysicalKey}
}

type mergeVerifyStart struct {
	Revision, Version int64
	Attempt           int
	TargetOID         string
	Binding           localrun.AgentVerifyBinding
}

type mergeVerifyResult struct {
	StartSeq int64                       `json:"start_seq"`
	Receipt  localrun.AgentVerifyReceipt `json:"receipt"`
}

type mergeVerification struct {
	start     mergeVerifyStart
	startSeq  int64
	result    mergeVerifyResult
	resultSeq int64
}

var errDeliveryVerifyFailed = errors.New("verify_failed")

func validVerifyExit(r localrun.AgentVerifyReceipt) bool { return r.ExitCode >= 0 && r.ExitCode <= 255 }

func (v mergeVerification) matches(e DeliveryEntry, p PreparedDelivery, policy localrun.AgentVerifyPolicy) bool {
	return policy.Valid() && v.start.Revision == e.Revision && v.start.Version <= e.Version && v.start.Version > e.RetryReviewAfter && v.start.TargetOID == p.TargetOID &&
		v.start.Binding == policy.Binding(p.ResultTreeOID) && v.resultSeq > v.startSeq && v.result.StartSeq == v.startSeq &&
		v.result.Receipt.Binding == v.start.Binding && validVerifyExit(v.result.Receipt)
}

func needsProspectiveVerification(c store.MergeCandidate, tree string) bool {
	return c.TargetRef != "" && (tree != c.SourceTreeOID || c.ManualReviewAfter > 0)
}

func checkProspectiveVerification(e DeliveryEntry, p PreparedDelivery, policy localrun.AgentVerifyPolicy) error {
	if !needsProspectiveVerification(e.MergeCandidate, p.ResultTreeOID) {
		return nil
	}
	v := p.host.verification
	if policy.Command == "" && v.resultSeq == 0 || v.matches(e, p, policy) && v.result.Receipt.ExitCode == 0 {
		return nil
	}
	return localrun.ErrAgentVerifyUnproven
}

type mergeVerifyReader interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func latestMergeVerification(ctx context.Context, db mergeVerifyReader, task string, revision int64) (mergeVerification, error) {
	var v mergeVerification
	var raw []byte
	err := db.QueryRowContext(ctx, `SELECT seq,payload FROM events WHERE task_id=? AND type=? AND actor=?
		AND json_extract(payload,'$.Revision')=? ORDER BY seq DESC LIMIT 1`, task, event.BotAgentVerificationStarted, event.ActorSystem, revision).Scan(&v.startSeq, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return v, nil
	}
	if err != nil || json.Unmarshal(raw, &v.start) != nil || v.start.Revision != revision || v.start.Version <= 0 || v.start.Attempt < 1 || v.start.Attempt > 2 {
		return v, errors.Join(localrun.ErrAgentVerifyUnproven, err)
	}
	err = db.QueryRowContext(ctx, `SELECT seq,payload FROM events WHERE task_id=? AND type=? AND actor=? AND seq>?
		AND json_extract(payload,'$.start_seq')=? LIMIT 1`, task, event.BotAgentVerificationFinished, event.ActorSystem, v.startSeq, v.startSeq).Scan(&v.resultSeq, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return v, nil
	}
	if err != nil || json.Unmarshal(raw, &v.result) != nil || v.result.StartSeq != v.startSeq || v.result.Receipt.Binding != v.start.Binding || !validVerifyExit(v.result.Receipt) {
		return v, errors.Join(localrun.ErrAgentVerifyUnproven, err)
	}
	return v, nil
}

func verificationPolicy(command string, version int64) localrun.AgentVerifyPolicy {
	return localrun.AgentVerifyPolicy{Command: strings.TrimSpace(command), Timeout: mergeVerificationTimeout, Version: version}
}

// ReadAgentVerifyPolicy opens a read-only connection to the local workspace.
// Only the native host launcher selects the DB path; no runtime or policy
// value from a model is accepted here. Never hold a DB transaction over VM I/O.
func ReadAgentVerifyPolicy(ctx context.Context, database string, request AgentVerifyRequest) (localrun.AgentCopySpec, localrun.AgentVerifyPolicy, error) {
	var spec localrun.AgentCopySpec
	var candidate store.MergeCandidate
	var raw []byte
	var originalProject, command string
	var version int64
	st, err := os.Lstat(database)
	if !filepath.IsAbs(database) || filepath.Clean(database) != database || err != nil || !st.Mode().IsRegular() ||
		request.TaskID == "" || request.ProjectID == "" || request.Revision <= 0 || request.Version <= 0 || !validCommit.MatchString(request.TargetOID) ||
		!validCommit.MatchString(request.TreeOID) || len(request.PhysicalKey) != 64 || !validCommit.MatchString(request.PhysicalKey) {
		return spec, localrun.AgentVerifyPolicy{}, localrun.ErrAgentVerifyUnproven
	}
	uri := url.URL{Scheme: "file", Path: filepath.ToSlash(database), RawQuery: "mode=ro&_pragma=busy_timeout(2000)"}
	db, err := sql.Open("sqlite", uri.String())
	if err != nil {
		return spec, localrun.AgentVerifyPolicy{}, localrun.ErrAgentVerifyUnproven
	}
	defer db.Close()
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return spec, localrun.AgentVerifyPolicy{}, localrun.ErrAgentVerifyUnproven
	}
	defer tx.Rollback()
	err = tx.QueryRowContext(ctx, `SELECT j.project_id,g.directory,g.identity,j.verify,b.perm_version,m.record
		FROM bot_merge_entries m JOIN auto_work j ON j.id=m.task_id AND j.project_id=m.project_id
		JOIN bots b ON b.id=j.bot_id AND b.project_id=j.project_id AND b.kind='lead' AND b.archived_at=0
		JOIN projects p ON p.id=j.project_id AND p.archived_at=0
		JOIN auto_work_grants g ON g.project_id=j.project_id AND g.epoch=j.epoch
		JOIN bot_agent_copies c ON c.id=m.copy_id AND c.task_id=j.id AND c.physical_key=m.physical_key
		WHERE j.id=? AND m.candidate_rev=? AND m.physical_key=? AND m.state='reviewing'
		AND j.state='done' AND j.execution_protocol=? AND c.mode='isolated_rw' AND c.state='retained'
		AND json_extract(c.record,'$.directory_epoch')=g.epoch
		AND NOT EXISTS (SELECT 1 FROM bot_merge_entries newer WHERE newer.task_id=m.task_id AND newer.candidate_rev>m.candidate_rev)`,
		request.TaskID, request.Revision, request.PhysicalKey, store.BotAgentWorkProtocol).
		Scan(&originalProject, &spec.Source, &spec.SourceIdentity, &command, &version, &raw)
	policy := verificationPolicy(command, version)
	if err != nil || originalProject != request.ProjectID || json.Unmarshal(raw, &candidate) != nil || candidate.Version != request.Version || !needsProspectiveVerification(candidate, request.TreeOID) ||
		!allowedTarget(candidate.TargetRef) || !filepath.IsAbs(spec.Source) || !policy.Valid() {
		return localrun.AgentCopySpec{}, localrun.AgentVerifyPolicy{}, localrun.ErrAgentVerifyUnproven
	}
	v, err := latestMergeVerification(ctx, tx, request.TaskID, request.Revision)
	if err != nil || v.start.Version != request.Version || v.start.TargetOID != request.TargetOID || v.start.Binding != policy.Binding(request.TreeOID) || v.resultSeq != 0 {
		return localrun.AgentCopySpec{}, localrun.AgentVerifyPolicy{}, localrun.ErrAgentVerifyUnproven
	}
	copy := request.CopySpec()
	spec.Project, spec.Agent, spec.PhysicalKey = copy.Project, copy.Agent, copy.PhysicalKey
	spec.TargetRef, spec.BaseOID = candidate.TargetRef, request.TargetOID
	return spec, policy, nil
}

// AgentVerificationRunner is the native process boundary. EOF on the parent
// pipe cancels an orphaned runner; ordinary shutdown gives it time to drain.
func (s *Service) AgentVerificationRunner(database string) func(context.Context, AgentVerifyRequest) (localrun.AgentVerifyReceipt, error) {
	return func(ctx context.Context, r AgentVerifyRequest) (localrun.AgentVerifyReceipt, error) {
		var receipt localrun.AgentVerifyReceipt
		ws, err := s.wsArgs(ctx)
		if err != nil {
			return receipt, err
		}
		args := []string{"agent-verify", "--workspace-db", database, "--task", r.TaskID, "--project", r.ProjectID,
			"--candidate-rev", strconv.FormatInt(r.Revision, 10), "--queue-version", strconv.FormatInt(r.Version, 10),
			"--physical-key", r.PhysicalKey, "--target-oid", r.TargetOID, "--expected-tree", r.TreeOID}
		bounded, cancel := context.WithTimeout(ctx, mergeVerificationTimeout+2*time.Minute)
		defer cancel()
		cmd := s.command(bounded, append(args, ws...)...)
		cmd.Cancel = func() error { return cmd.Process.Signal(os.Interrupt) }
		cmd.WaitDelay = 45 * time.Second
		parent, err := cmd.StdinPipe()
		if err != nil {
			return receipt, err
		}
		defer parent.Close()
		stdout := &tailBuffer{max: 4097}
		cmd.Stdout, cmd.Stderr = stdout, io.Discard
		fence := func(cause error) error {
			if cmd.Process == nil {
				return errors.Join(localrun.ErrAgentVerifyUnproven, cause)
			}
			check, cancel := context.WithTimeout(context.WithoutCancel(ctx), 45*time.Second)
			defer cancel()
			copy := r.CopySpec()
			args := []string{"agent-verify-fence", "--project", copy.Project, "--copy", copy.Agent, "--physical-key", copy.PhysicalKey}
			if err := s.command(check, append(args, ws...)...).Run(); err != nil {
				return errors.Join(localrun.ErrAgentVerifyUnproven, ErrAgentVerificationDrainUnproven, cause, err)
			}
			return errors.Join(localrun.ErrAgentVerifyUnproven, cause)
		}
		if err := cmd.Run(); err != nil {
			return receipt, fence(err)
		}
		body := stdout.String()
		receipt.ExitCode = -1 // a missing field is not proof of success
		if len(body) > 4096 || guestwork.StrictObject([]byte(body), &receipt) != nil || receipt.Binding.TreeOID != r.TreeOID || !validVerifyExit(receipt) ||
			receipt.Binding.PolicyVersion <= 0 || receipt.Binding.TimeoutMillis != mergeVerificationTimeout.Milliseconds() ||
			len(receipt.Binding.CommandSHA256) != 64 || !validCommit.MatchString(receipt.Binding.CommandSHA256) {
			return localrun.AgentVerifyReceipt{}, fence(nil)
		}
		return receipt, nil
	}
}

// FenceAgentVerifications is required before exposing the machine to another
// scheduler after an interrupted host process, including legacy dispatch.
func (s *Service) FenceAgentVerifications(ctx context.Context) error {
	entries, err := os.ReadDir(s.cfg.RuntimeHome)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.Name() != localrun.AgentVerifyRuntimeLock && !strings.HasPrefix(entry.Name(), localrun.AgentVerifyFencePrefix) {
			continue
		}
		ws, err := s.wsArgs(ctx)
		if err != nil {
			return err
		}
		fence, stop := context.WithTimeout(ctx, 60*time.Second)
		defer stop()
		return s.command(fence, append([]string{"agent-verify-fence"}, ws...)...).Run()
	}
	return nil
}

func (h *storeMergeHost) loadVerification(ctx context.Context, e DeliveryEntry, p PreparedDelivery) (localrun.AgentVerifyPolicy, error) {
	var policy localrun.AgentVerifyPolicy
	_, err := h.bridge.s.log.Write(ctx, func(w *store.Writer) error {
		j, version, err := h.reviewJob(ctx, w, e, p.host.grant)
		if err != nil {
			return err
		}
		policy = verificationPolicy(j.Verify, version)
		return nil
	})
	return policy, err
}

func (h *storeMergeHost) deliveryVerificationRequired(ctx context.Context, e DeliveryEntry, p PreparedDelivery) (bool, error) {
	if !h.prepared(e, p) {
		return false, ErrDeliveryTreeMismatch
	}
	policy, err := h.loadVerification(ctx, e, p)
	return policy.Command != "", err
}

func (h *storeMergeHost) verificationJob(ctx context.Context, w *store.Writer, e DeliveryEntry, p PreparedDelivery) (job, localrun.AgentVerifyPolicy, error) {
	j, version, err := h.reviewJob(ctx, w, e, p.host.grant)
	if err != nil {
		return j, localrun.AgentVerifyPolicy{}, err
	}
	pinned, err := w.CopyLease(e.CopyID)
	if err != nil || pinned.State != "retained" || pinned.Mode != store.CopyIsolatedRW || pinned.PhysicalKey != e.PhysicalKey ||
		pinned.TaskID != e.TaskID || pinned.ProjectID != e.ProjectID || pinned.DirectoryEpoch != e.DirectoryEpoch ||
		pinned.RuntimeEpoch != e.RuntimeEpoch || pinned.CandidateRev != e.Revision || pinned.SourceBaseOID != e.SourceBaseOID || pinned.TargetRef != e.TargetRef {
		return j, localrun.AgentVerifyPolicy{}, errors.Join(botchat.ErrDenied, err)
	}
	a, err := w.AgentForTask(e.TaskID)
	if err != nil || a.CopyID != pinned.ID || a.ID != pinned.AgentID || a.RuntimeEpoch != e.RuntimeEpoch || a.State != "ended" {
		return j, localrun.AgentVerifyPolicy{}, errors.Join(botchat.ErrDenied, err)
	}
	if err := CheckAgentEffect(ctx, w, AgentWriteback, a, ""); err != nil {
		return j, localrun.AgentVerifyPolicy{}, err
	}
	policy := verificationPolicy(j.Verify, version)
	if !policy.Valid() {
		return j, policy, localrun.ErrAgentVerifyUnproven
	}
	return j, policy, nil
}

func (h *storeMergeHost) verifyDelivery(ctx context.Context, e DeliveryEntry, p PreparedDelivery) error {
	if !h.prepared(e, p) || h.opts.RunVerify == nil || !needsProspectiveVerification(e.MergeCandidate, p.ResultTreeOID) {
		return localrun.ErrAgentVerifyUnproven
	}
	s := h.bridge.s
	return s.WithAgentVerificationSlot(ctx, func() error {
		if err := s.checkHostDirectory(ctx, p.host.grant); err != nil {
			return err
		}
		if latest, err := exactTarget(ctx, p.host.grant.Directory, e.TargetRef); err != nil || latest != p.TargetOID {
			return errors.Join(ErrDeliveryMoved, err)
		}
		var v mergeVerification
		var policy localrun.AgentVerifyPolicy
		_, err := s.log.Write(ctx, func(w *store.Writer) error {
			j, live, err := h.verificationJob(ctx, w, e, p)
			if err != nil {
				return err
			}
			policy = live
			v, err = latestMergeVerification(ctx, w.Tx(), e.TaskID, e.Revision)
			if err != nil || v.matches(e, p, policy) {
				return err
			}
			attempt := 1
			if v.startSeq != 0 && v.start.Version > e.RetryReviewAfter && v.resultSeq == 0 {
				if v.start.Version >= e.Version || v.start.Attempt >= 2 {
					return localrun.ErrAgentVerifyUnproven
				}
				attempt = v.start.Attempt + 1
			}
			v = mergeVerification{start: mergeVerifyStart{Revision: e.Revision, Version: e.Version, Attempt: attempt,
				TargetOID: p.TargetOID, Binding: policy.Binding(p.ResultTreeOID)}}
			ev := event.New(event.BotAgentVerificationStarted, event.ActorSystem, j.Thread, v.start)
			ev.TaskID = e.TaskID
			ev, err = w.Append(ev)
			v.startSeq = ev.Seq
			return err
		})
		if err != nil {
			return err
		}
		if v.resultSeq == 0 {
			r := AgentVerifyRequest{TaskID: e.TaskID, ProjectID: e.ProjectID, PhysicalKey: e.PhysicalKey, TargetOID: p.TargetOID,
				TreeOID: p.ResultTreeOID, Revision: e.Revision, Version: e.Version}
			receipt, err := h.opts.RunVerify(ctx, r)
			if err != nil || receipt.Binding != v.start.Binding || !validVerifyExit(receipt) {
				return errors.Join(localrun.ErrAgentVerifyUnproven, err)
			}
			_, err = s.log.Write(ctx, func(w *store.Writer) error {
				j, live, err := h.verificationJob(ctx, w, e, p)
				if err != nil || live != policy {
					return errors.Join(localrun.ErrAgentVerifyUnproven, botchat.ErrStaleVersion, err)
				}
				prior, err := latestMergeVerification(ctx, w.Tx(), e.TaskID, e.Revision)
				if err != nil || prior != v {
					return errors.Join(localrun.ErrAgentVerifyUnproven, err)
				}
				v.result = mergeVerifyResult{StartSeq: v.startSeq, Receipt: receipt}
				ev := event.New(event.BotAgentVerificationFinished, event.ActorSystem, j.Thread, v.result)
				ev.TaskID = e.TaskID
				ev, err = w.Append(ev)
				v.resultSeq = ev.Seq
				return err
			})
			if err != nil {
				return err
			}
		}
		if v.result.Receipt.ExitCode != 0 {
			return errDeliveryVerifyFailed
		}
		p.host.verification = v
		return nil
	})
}

// Recovery observes this queue attempt's journal only. A verification with
// no recorded result may be tried once again, but no apply intent is replayed.
func (h *storeMergeHost) recoverDeliveryVerification(ctx context.Context, e DeliveryEntry) (string, error) {
	var v mergeVerification
	_, err := h.bridge.s.log.Write(ctx, func(w *store.Writer) error {
		var err error
		v, err = latestMergeVerification(ctx, w.Tx(), e.TaskID, e.Revision)
		return err
	})
	if err != nil {
		return "", err
	}
	if v.startSeq != 0 && v.start.Version == e.Version {
		if v.resultSeq != 0 && v.result.Receipt.ExitCode != 0 {
			return "verify_failed", nil
		}
		if v.resultSeq == 0 && v.start.Attempt >= 2 {
			return "verify_unproven", nil
		}
	}
	return "", nil
}
