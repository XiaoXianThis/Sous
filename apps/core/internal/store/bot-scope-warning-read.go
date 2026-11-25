package store

import "encoding/json"

// ScopeWarningsForWork reads active warnings and prior revisions for the
// current task pairs. Historical pairs alone cannot participate in a refresh.
func (w *Writer) ScopeWarningsForWork(project string, tasks []string, limit int) ([]ScopeWarning, error) {
	ids, err := json.Marshal(tasks)
	if err != nil {
		return nil, err
	}
	records, err := agentRecords[scopeWarningRecord](w.ctx, w.tx, `SELECT record FROM bot_scope_warnings WHERE project_id=?
	 AND kind IN ('declared_overlap','observed_overlap') AND (active=1 OR
	  (task_lo IN (SELECT value FROM json_each(?)) AND task_hi IN (SELECT value FROM json_each(?))))
	 ORDER BY id LIMIT ?`, project, string(ids), string(ids), limit)
	if err != nil {
		return nil, err
	}
	out := make([]ScopeWarning, 0, len(records))
	for _, record := range records {
		warning := record.ScopeWarning
		warning.PathDigest = record.PathDigest
		warning.fillPathTotal()
		out = append(out, warning)
	}
	return out, nil
}
