package store

import (
	"encoding/json"
	"regexp"
	"strings"
	"time"

	"github.com/XiaoXianThis/Sous/apps/core/internal/redact"
)

const mergeStatusLimit = 10

var mergeStatusOID = regexp.MustCompile(`^(?:[0-9a-f]{40}|[0-9a-f]{64})$`)
var mergeStatusRevision = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,128}:[1-9][0-9]{0,18}$`)

func ValidMergeStatusSelector(by, value string) bool {
	switch by {
	case "task_id":
		return agentKey(value) && !strings.ContainsAny(value, `/\:`)
	case "candidate":
		return mergeStatusOID.MatchString(value) || mergeBranchRef.MatchString(value) || mergeStatusRevision.MatchString(value)
	case "path":
		return agentPaths([]string{value}, 1)
	default:
		return false
	}
}

type MergeStatusResult struct {
	Matches   []MergeStatusMatch `json:"matches"`
	Truncated bool               `json:"truncated,omitempty"`
}

type MergeStatusMatch struct {
	TaskID    string                `json:"task_id"`
	TaskState string                `json:"task_state"`
	Candidate *MergeStatusCandidate `json:"candidate,omitempty"`
}

type MergeStatusCandidate struct {
	Revision      int64    `json:"revision"`
	State         string   `json:"state"`
	DeliveryState string   `json:"delivery_state"`
	TargetBranch  string   `json:"target_branch,omitempty"`
	MergeCommit   string   `json:"merge_commit,omitempty"`
	MergedAt      string   `json:"merged_at,omitempty"`
	Files         []string `json:"files"` // null means there is no retained checkpoint
	FilesClipped  bool     `json:"files_clipped,omitempty"`
}

// ProjectMergeStatus reads only the requested project's committed projections.
// A foreign ID is indistinguishable from an unknown ID. It never opens a
// checkout, reads file contents, or returns raw projection records.
func (w *Writer) ProjectMergeStatus(projectID, by, value string) (MergeStatusResult, error) {
	out := MergeStatusResult{Matches: []MergeStatusMatch{}}
	if projectID == "" || !ValidMergeStatusSelector(by, value) {
		return out, ErrBotConflict
	}
	var predicate string
	switch by {
	case "task_id":
		predicate = `a.id=?1 AND (m.candidate_rev IS NULL OR m.candidate_rev=(SELECT MAX(d.candidate_rev) FROM bot_merge_entries d WHERE d.project_id=a.project_id AND d.task_id=a.id))`
	case "candidate":
		predicate = `m.candidate_rev IS NOT NULL AND ?1 IN (a.id||':'||m.candidate_rev,json_extract(m.record,'$.CandidateOID'),json_extract(m.record,'$.BranchRef'))`
	case "path":
		predicate = `EXISTS (SELECT 1 FROM json_each(cp.record,'$.Paths') f WHERE f.value=?1)`
	}
	rows, err := w.tx.QueryContext(w.ctx, `WITH matches AS (
	 SELECT a.id,a.state AS work_state,m.state,m.candidate_rev,m.record,json_extract(cp.record,'$.Paths') AS paths
	 FROM auto_work a
	 LEFT JOIN bot_merge_entries m ON m.task_id=a.id AND m.project_id=a.project_id
	 LEFT JOIN bot_agent_checkpoints cp ON cp.seq=json_extract(m.record,'$.SourceCheckpointSeq') AND cp.copy_id=m.copy_id
	 WHERE a.project_id=?2 AND `+predicate+`
	 ORDER BY json_extract(m.record,'$.Version') DESC,a.id,m.candidate_rev DESC LIMIT ?3
	)
	SELECT id,work_state,COALESCE(state,''),COALESCE(candidate_rev,0),COALESCE(json_extract(record,'$.TargetRef'),''),COALESCE(paths,'null'),
	 CASE WHEN state IN ('queued','reviewing') THEN EXISTS (
	  SELECT 1 FROM bot_merge_approvals ap JOIN events ev ON ev.seq=ap.approval_seq
	  WHERE ap.id=(SELECT i.id FROM bot_merge_manual_intents i WHERE i.task_id=m.id AND i.candidate_rev=m.candidate_rev
	   AND json_extract(i.record,'$.Version')>COALESCE(json_extract(m.record,'$.ManualReviewAfter'),0)
	   ORDER BY json_extract(i.record,'$.Version') DESC LIMIT 1)
	  AND ap.consumed_by='' AND (CASE WHEN json_extract(m.record,'$.TargetRef')='' THEN
	   json_extract(ev.payload,'$.ManifestDigest')=json_extract(m.record,'$.ManifestDigest')
	  ELSE json_extract(ev.payload,'$.CandidateTreeOID')=json_extract(m.record,'$.CandidateTreeOID')
	   AND COALESCE(json_extract(ev.payload,'$.TargetOID'),'')<>'' END)
	 ) ELSE 0 END,
	 COALESCE((SELECT p.record FROM bot_merge_publications p WHERE p.task_id=m.id AND p.candidate_rev=m.candidate_rev
	  AND m.state='merged' AND json_extract(p.record,'$.Outcome')='applied'
	  AND json_extract(p.record,'$.Kind') IN ('merge','plain_apply') ORDER BY intent_seq DESC LIMIT 1),'{}')
	FROM matches m ORDER BY json_extract(record,'$.Version') DESC,id,candidate_rev DESC`, value, projectID, mergeStatusLimit+1)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		if len(out.Matches) == mergeStatusLimit {
			out.Truncated = true
			break
		}
		var m MergeStatusMatch
		var c MergeStatusCandidate
		var files, target, evidence string
		var approved bool
		if err := rows.Scan(&m.TaskID, &m.TaskState, &c.DeliveryState, &c.Revision, &target, &files, &approved, &evidence); err != nil {
			return out, err
		}
		if c.Revision != 0 {
			c.State = publicMergeCandidateState(c.DeliveryState, approved)
			if branch, ok := strings.CutPrefix(target, "refs/heads/"); ok && agentPaths([]string{branch}, 1) {
				c.TargetBranch = redact.Mask(branch)
			}
			var paths []string
			if err := json.Unmarshal([]byte(files), &paths); err != nil {
				return out, err
			}
			if paths != nil {
				c.Files = []string{}
			}
			var bytes int
			for _, p := range paths {
				if !agentPaths([]string{p}, 1) {
					c.FilesClipped = true
					continue
				}
				if bytes+len(p) > 2048 || len(c.Files) == 32 {
					c.FilesClipped = true
					break
				}
				bytes += len(p)
				c.Files = append(c.Files, redact.Mask(p))
			}
			if c.State == "merged" {
				var proof PublishEvidence
				if err := json.Unmarshal([]byte(evidence), &proof); err != nil {
					return out, err
				}
				if proof.Kind == "merge" && mergeStatusOID.MatchString(proof.ObservedResultOID) {
					c.MergeCommit = proof.ObservedResultOID
				}
				if proof.ObservedAt > 0 {
					c.MergedAt = time.UnixMilli(proof.ObservedAt).UTC().Format(time.RFC3339Nano)
				}
			}
			m.Candidate = &c
		}
		out.Matches = append(out.Matches, m)
	}
	return out, rows.Err()
}

func publicMergeCandidateState(state string, approved bool) string {
	switch state {
	case "merged", "superseded", "rejected":
		return state
	case "apply_intended", "uncertain":
		return "approved"
	default:
		if approved {
			return "approved"
		}
		return "pending"
	}
}
