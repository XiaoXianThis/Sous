package autowork

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

// AgentQuotaQuiesceReceipt is a trusted host fact, not a Guest ACK or proof
// of process exit. It confirms no more writes or relay calls from this turn
// while retaining the exact ACP session. Seq increases within the incarnation.
type AgentQuotaQuiesceReceipt struct {
	ID, TaskID, AgentID, LeaseID          string
	RuntimeEpoch, SessionIncarnation, Seq int64
}

const quotaQuiescePrefix = "quota-quiesce:"

type committedQuotaPause struct {
	id                      string
	epoch, incarnation, seq int64
}

func readPriorQuotaPause(ctx context.Context, w *store.Writer, lease store.ResourceLease, quotaOnly bool) (committedQuotaPause, error) {
	// Requiring the previous execution lease (rather than any quota pause)
	// prevents an unrelated idle/ask release from authorizing this continuation.
	var p committedQuotaPause
	var evidence, kind string
	err := w.Tx().QueryRowContext(ctx, `SELECT COALESCE(json_extract(record,'$.release.EvidenceID'),''),
 COALESCE(json_extract(record,'$.release.Kind'),''), json_extract(record,'$.RuntimeEpoch')
 FROM bot_work_leases WHERE task_id=? AND kind='execution' AND acquired_seq<?
 AND (NOT ? OR json_extract(record,'$.release.EvidenceID') LIKE 'quota-quiesce:%')
 ORDER BY acquired_seq DESC LIMIT 1`, lease.TaskID, lease.AcquiredSeq, quotaOnly).Scan(&evidence, &kind, &p.epoch)
	if errors.Is(err, sql.ErrNoRows) {
		return p, store.ErrNotFound
	}
	if err != nil {
		return p, err
	}
	encoded, ok := strings.CutPrefix(evidence, quotaQuiescePrefix)
	if !ok || kind != "paused" {
		return p, store.ErrBotConflict
	}
	inc, rest, ok := strings.Cut(encoded, ":")
	if !ok {
		return p, store.ErrBotConflict
	}
	seq, id, ok := strings.Cut(rest, ":")
	if !ok || id == "" {
		return p, store.ErrBotConflict
	}
	p.incarnation, err = strconv.ParseInt(inc, 10, 64)
	if err != nil || p.incarnation <= 0 || p.epoch <= 0 {
		return p, store.ErrBotConflict
	}
	p.seq, err = strconv.ParseInt(seq, 10, 64)
	if err != nil || p.seq <= 0 {
		return p, store.ErrBotConflict
	}
	p.id = id
	return p, nil
}

func checkQuotaQuiesce(ctx context.Context, w *store.Writer, a store.AgentRef, l store.ResourceLease, r AgentQuotaQuiesceReceipt, id string) (string, error) {
	if r.ID == "" || r.ID != id || r.AgentID != a.ID || r.TaskID != a.TaskID || r.LeaseID != l.ID ||
		r.RuntimeEpoch != a.RuntimeEpoch || r.RuntimeEpoch != l.RuntimeEpoch || r.SessionIncarnation != a.SessionIncarnation || r.Seq <= 0 {
		return "", store.ErrBotConflict
	}
	old, err := readPriorQuotaPause(ctx, w, l, true)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return "", err
	}
	if err == nil && (old.id == id || old.incarnation == r.SessionIncarnation && old.seq >= r.Seq) {
		return "", store.ErrBotConflict
	}
	// The scoped sequence is durable in the same release fact as the lease.
	// An older unscoped paused release is not accepted as quota evidence.
	return fmt.Sprintf("%s%d:%d:%s", quotaQuiescePrefix, r.SessionIncarnation, r.Seq, r.ID), nil
}

func bindQuotaContinuation(ctx context.Context, w *store.Writer, claim *agentClaim, ref store.AgentRef) error {
	p, err := readPriorQuotaPause(ctx, w, claim.lease, false)
	if errors.Is(err, store.ErrNotFound) {
		return store.ErrBotConflict
	}
	if err != nil {
		return err
	}
	if p.epoch != ref.RuntimeEpoch || p.incarnation != ref.SessionIncarnation {
		return store.ErrBotConflict
	}
	key := sha256.Sum256(fmt.Appendf(nil, "%s:%d:%d:%s", claim.lease.ID, p.incarnation, p.seq, p.id))
	claim.quotaPauseSeq, claim.quotaContinueKey = p.seq, fmt.Sprintf("quota-continue:%x", key)
	return nil
}

func checkQuotaContinuation(w *store.Writer, claim agentClaim, ref store.AgentRef) error {
	p, err := w.AgentPromptByKey(ref.ID, claim.quotaContinueKey)
	if errors.Is(err, store.ErrNotFound) {
		return store.ErrBotConflict
	}
	if err != nil {
		return err
	}
	if claim.quotaPauseSeq <= 0 || p.State != "intended" || p.CreatedEpoch != ref.RuntimeEpoch || p.RuntimeEpoch != ref.RuntimeEpoch ||
		p.SessionIncarnation != ref.SessionIncarnation || p.Version <= claim.lease.AcquiredSeq {
		return store.ErrBotConflict
	}
	return nil
}
