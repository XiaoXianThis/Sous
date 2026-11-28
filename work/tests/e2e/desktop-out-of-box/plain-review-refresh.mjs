import assert from 'node:assert/strict'
import { randomUUID } from 'node:crypto'
import { lstat, readFile, realpath, writeFile } from 'node:fs/promises'
import { dirname, join } from 'node:path'

export const plainReviewFixture = Object.freeze({
  path: 'review-note.txt', before: 'original\n', after: 'reviewed\n',
  sentinel: 'keep.txt', sentinelText: 'unchanged\n',
  instruction: '委派 Codex：只把 review-note.txt 改成 reviewed 加换行。不要改 keep.txt，不要配置验收命令。',
})

const guestTitle = 'Plain review refresh fixture'

// Plug into I's loopback Responses fixture before its Git/KV scenario router.
// A real Guest executes the one-file edit; the model never creates ledger rows.
export async function plainReviewOutput(body, active, readOwnerMessage) {
  const input = Array.isArray(body.input) ? body.input : []
  const tools = new Set(body.tools?.filter(t => t.type === 'function').map(t => t.name) ?? [])
  const f = plainReviewFixture
  const text = JSON.stringify(input)
  const done = key => input.some(i => i.type === 'function_call_output' && i.call_id?.startsWith(`plain_${key}_`))
  const call = (key, name, args) => {
    const id = `plain_${key}_${randomUUID().replaceAll('-', '')}`
    return [{ id: `fc_${id}`, type: 'function_call', status: 'completed', call_id: id, name, arguments: JSON.stringify(args) }]
  }
  const chat = text => [{ id: `msg_${randomUUID()}`, type: 'message', role: 'assistant', status: 'completed',
    content: [{ type: 'output_text', text, annotations: [] }] }]
  if (/independent code reviewer/u.test(body.instructions ?? '')) {
    const pass = text.includes(`### ${f.path} (modified)`) && text.includes('- original') && text.includes('+ reviewed') && !text.includes(`### ${f.sentinel} (`)
    return chat(JSON.stringify({ merge: pass, confidence: 'high', reason: pass ? '单一文件修改符合要求' : '差异不符合要求' }))
  }
  if (tools.has('exec_command')) {
    assert(JSON.stringify(input.findLast(i => i.role === 'user') ?? {}).includes(guestTitle), 'unexpected plain-review Guest task')
    if (done('edit')) {
      assert(text.includes('plain-review-edited'), 'missing Guest edit witness')
      return chat('已完成。')
    }
    return call('edit', 'exec_command', { cmd: "printf 'reviewed\\n' > review-note.txt && printf plain-review-edited", yield_time_ms: 1000 })
  }
  if (tools.has('delegate') && text.includes(f.instruction) && !active.dispatched && !done('delegate')) {
    // Claim before awaiting so concurrent model requests cannot emit a second delegate.
    active.dispatched = true
    const authorization = await readOwnerMessage(active)
    assert.equal(typeof authorization, 'string', 'missing owner message for plain review fixture')
    assert(authorization.length > 0, 'empty owner message ID')
    return call('delegate', 'delegate', { helper: 'codex', kind: 'dev', authorization_id: authorization, title: guestTitle,
      brief: `${guestTitle}: ${f.instruction}`, acceptance: 'review-note.txt contains exactly reviewed and a newline.',
      scope: { objects: [{ type: 'project', id: active.lead.project_id }], operations: ['execute'], paths: [f.path] },
      deadline: Date.now() + 3_600_000 })
  }
  return tools.has('stay_silent') ? call('silent', 'stay_silent', {}) : []
}

const digest = /^[a-f0-9]{64}$/u
const positive = n => Number.isSafeInteger(n) && n > 0
const quote = s => `'${s.replaceAll("'", "''")}'`

// Normal desktop owner cookie + CSRF. No alternate authentication or mocked API.
async function ownerJSON(page, method, path, body) {
  return page.evaluate(async ({ method, path, body }) => {
    const url = new URL(path, location.origin)
    if (url.origin !== location.origin || !url.pathname.startsWith('/api/v1/')) throw new Error('Expected same-origin Hub API')
    const csrf = document.cookie.split(/;\s*/u).find(c => c.startsWith('sous_csrf='))?.slice('sous_csrf='.length)
    const response = await fetch(url, {
      method, credentials: 'same-origin', redirect: 'error', cache: 'no-store',
      headers: { 'Content-Type': 'application/json', 'X-CSRF-Token': csrf ?? '' },
      body: body === undefined ? undefined : JSON.stringify(body), signal: AbortSignal.timeout(10_000),
    })
    return { status: response.status, json: await response.json() }
  }, { method, path, body })
}

export function assertPlainPin(pin, candidate, field) {
  assert(positive(candidate.Revision), 'invalid persisted candidate revision')
  assert.equal(pin?.candidate_rev, candidate.Revision, 'candidate revision changed')
  assert.match(pin?.manifest_digest ?? '', digest, 'missing plain manifest')
  assert.equal(pin.manifest_digest, candidate.ManifestDigest, 'candidate manifest changed')
  for (const key of ['candidate_oid', 'target_oid', 'candidate_tree_oid']) assert(!pin[key], `unexpected Git pin: ${key}`)
  assert.match(pin[field] ?? '', digest, `missing ${field}`)
}

export function assertPlainLedger(ledger, baseline, approvalID) {
  assert.deepEqual(ledger.leases, baseline.leases, 'execution leases changed after the initial Guest')
  assert.deepEqual(ledger.work, baseline.work, 'a different or additional task was dispatched')
  assert.deepEqual(ledger.candidates, baseline.candidates, 'candidate identity changed')
  if (!approvalID) {
    for (const key of ['approvals', 'uses', 'intents', 'publications']) assert.deepEqual(ledger[key], [], `premature ${key}`)
    return
  }
  assert.equal(ledger.approvals.length, 1, 'expected one persisted approval')
  assert.equal(ledger.uses.length, 1, 'expected one approval consumption')
  assert.equal(ledger.intents.length, 1, 'expected one writeback intent')
  assert.equal(ledger.publications.length, 1, 'expected one writeback publication')
  const [approval] = ledger.approvals, [use] = ledger.uses, [intent] = ledger.intents, [publication] = ledger.publications
  const { TaskID, Revision, ManifestDigest } = baseline.candidates[0]
  assert.equal(approval.id, approvalID)
  assert.equal(approval.candidate_rev, Revision)
  assert.equal(approval.manifest, ManifestDigest)
  assert.equal(approval.consumed_by, `${TaskID}:${Revision}`, 'approval not consumed for this candidate')
  assert.deepEqual({ id: use.id, entry: use.entry }, { id: approvalID, entry: approval.consumed_by })
  assert.equal(intent.rev, Revision)
  assert.equal(intent.manifest, ManifestDigest)
  assert(approval.approval_seq < intent.seq && intent.seq < use.seq, 'approval/intent/consumption ordering changed')
  assert.deepEqual(publication, { intent_seq: intent.seq, candidate_rev: Revision, kind: 'plain_apply', outcome: 'applied', manifest: ManifestDigest })
}

function ledgerReader(sqlite, projectID, taskID) {
  const project = quote(projectID), task = quote(taskID)
  const candidate = (path, field) => `json_extract(${path},'$.${field}')`
  const identity = ['TaskID', 'Revision', 'ManifestDigest', 'CopyID', 'RuntimeEpoch', 'SourceCheckpointSeq', 'ReadySeq', 'TargetRef', 'BranchRef', 'CandidateOID']
  return () => ({
    work: sqlite(`SELECT id FROM auto_work WHERE project_id=${project} ORDER BY id`),
    candidates: sqlite(`SELECT ${identity.map(k => `${candidate('record', k)} AS ${k}`).join(', ')}
      FROM bot_merge_entries WHERE task_id=${task} ORDER BY candidate_rev`),
    leases: sqlite(`SELECT id,agent_id,state,acquired_seq FROM bot_work_leases WHERE task_id=${task} AND kind='execution' ORDER BY acquired_seq`),
    approvals: sqlite(`SELECT a.id,a.candidate_rev,a.approval_seq,a.consumed_by,json_extract(e.payload,'$.ManifestDigest') AS manifest
      FROM bot_merge_approvals a JOIN events e ON e.seq=a.approval_seq WHERE a.task_id=${task}`),
    uses: sqlite(`SELECT seq,json_extract(payload,'$.ID') AS id,json_extract(payload,'$.MergeEntryID') AS entry
      FROM events WHERE task_id=${task} AND type='bot.agent.merge.approval.used'`),
    intents: sqlite(`SELECT seq,json_extract(payload,'$.value.Revision') AS rev,json_extract(payload,'$.value.ManifestDigest') AS manifest
      FROM events WHERE task_id=${task} AND type='bot.agent.merge.put'
      AND json_extract(payload,'$.value.State')='apply_intended'`),
    publications: sqlite(`SELECT intent_seq,candidate_rev,json_extract(record,'$.Kind') AS kind,json_extract(record,'$.Outcome') AS outcome,
      json_extract(record,'$.ManifestDigest') AS manifest FROM bot_merge_publications WHERE task_id=${task}`),
  })
}

// Independent scenario, not a second desktop launcher. Adapter signatures are
// the existing OOB helpers except openPlainProject (offline model + fresh bind).
export async function runPlainReviewRefresh(h) {
  const { project, sqlite, poll, sendChat, openPlainProject, todoRail, rowBy, openDialog, openApproval, checkApproval, setStage } = h
  for (const fn of [sqlite, poll, sendChat, openPlainProject, todoRail, rowBy, openDialog, openApproval, checkApproval, setStage, h.page]) {
    assert.equal(typeof fn, 'function', 'plain review requires the signed OOB adapter (I 5aeabda + scenario wiring)')
  }
  const f = plainReviewFixture
  setStage('plain review: seed ordinary directory and dispatch exactly one task')
  // Git discovers parent repos even without a .git entry in the project itself.
  for (let dir = await realpath(project); ; dir = dirname(dir)) {
    await assert.rejects(lstat(join(dir, '.git')), { code: 'ENOENT' }, 'test project must be outside any Git checkout')
    if (dirname(dir) === dir) break
  }
  await writeFile(join(project, f.path), f.before, { flag: 'wx' })
  await writeFile(join(project, f.sentinel), f.sentinelText, { flag: 'wx' })
  const lead = await openPlainProject(f)
  const page = h.page()
  const owner = (...args) => ownerJSON(page, ...args)
  const sourceBoth = async after => {
    assert.equal(await readFile(join(project, f.path), 'utf8'), after ? f.after : f.before)
    assert.equal(await readFile(join(project, f.sentinel), 'utf8'), f.sentinelText)
  }
  const request = await sendChat(lead.id, f.instruction)
  assert(positive(request.message_seq), 'owner message not committed')
  const task = await poll('exact owner input and committed delegate', () => {
    const rows = sqlite(`SELECT w.id AS task_id,w.helper,w.kind,w.verify FROM bot_turn_steps s
      JOIN bot_turns t USING(conversation_id,turn_no) JOIN auto_work w ON w.id=s.effect_ref
      WHERE s.conversation_id=${quote(lead.id)} AND s.tool='delegate' AND s.state='committed'
        AND w.project_id=${quote(lead.project_id)} AND w.bot_id=${quote(lead.bot_id)}
        AND EXISTS(SELECT 1 FROM json_each(t.inputs) i WHERE json_extract(i.value,'$.id')=${quote(request.id)}
          AND json_extract(i.value,'$.seq')=${request.message_seq})`)
    assert(rows.length <= 1, 'more than one delegate committed for the owner request')
    return rows[0]
  })
  assert.equal(task.helper, 'codex')
  assert.equal(task.kind, 'dev')
  assert.equal(task.verify.trim(), '', 'plain refresh requires no verification command')
  const id = quote(task.task_id)
  const path = `/api/v1/auto-tasks/${encodeURIComponent(task.task_id)}`
  const mergePath = `${path}/merge`
  const readMerge = async () => {
    const res = await owner('GET', path)
    assert.equal(res.status, 200)
    return res.json.merge
  }
  const readLedger = ledgerReader(sqlite, lead.project_id, task.task_id)
  const todo = () => sqlite(`SELECT id FROM bot_todos WHERE source_id=${id} AND kind='blocked_change' AND closed_at=0`)[0]
  const trigger = async label => {
    const row = await poll('open todo for this candidate', todo)
    await todoRail()
    return rowBy('bot-row', row.id).getByRole('button', { name: label, exact: true })
  }
  const closePreview = async () => {
    await page.keyboard.press('Escape')
    await openDialog().waitFor({ state: 'hidden' })
  }
  const captureClick = async (endpoint, label) => {
    const [response] = await Promise.all([
      page.waitForResponse(r => new URL(r.url()).pathname === endpoint && r.request().method() === 'POST'),
      openDialog().getByRole('button', { name: label, exact: true }).click(),
    ])
    return response
  }

  setStage('plain review: hold initial candidate and record old approval')
  await poll('plain candidate with initial approval', async () => (await readMerge())?.approval, 240_000)
  const old = await openApproval(task, await trigger('合并'))
  const initial = readLedger()
  assert.deepEqual(initial.work, [{ id: task.task_id }])
  assert.equal(initial.candidates.length, 1)
  assert.equal(initial.leases.length, 1)
  assert.equal(initial.leases[0].state, 'released')
  const [candidate] = initial.candidates
  assert(!candidate.TargetRef && !candidate.BranchRef && !candidate.CandidateOID)
  assertPlainPin(old, candidate, 'approval_version')
  await openDialog().getByRole('button', { name: '文件', exact: true }).click()
  const fileList = openDialog().getByRole('navigation', { name: '改动文件' })
  await fileList.getByRole('button', { name: f.path, exact: true }).waitFor()
  assert.equal(await fileList.getByRole('button').count(), 1)
  const diff = openDialog().getByRole('region', { name: '改动对比' })
  for (const line of [`− ${f.before.trimEnd()}`, `+ ${f.after.trimEnd()}`]) await diff.getByText(line, { exact: true }).waitFor()
  const [initialReview] = sqlite(`SELECT json_extract(m.record,'$.ReviewSeq') AS seq,json_extract(m.record,'$.PolicyVersion') AS policy,
    json_extract(s.record,'$.State') AS agent_state,c.state AS copy_state,c.mode AS copy_mode
    FROM bot_merge_entries m JOIN bot_agent_copies c ON c.id=m.copy_id
    JOIN bot_agent_sessions s ON s.copy_id=c.id AND s.task_id=m.task_id
    JOIN bot_work_leases l ON l.task_id=s.task_id AND l.bot_id=s.bot_id AND l.pool_id=s.pool_id
      AND (l.agent_id IS NULL OR l.agent_id=s.id)
      AND json_extract(l.record,'$.RuntimeEpoch')=json_extract(m.record,'$.RuntimeEpoch')
    WHERE m.task_id=${id} AND m.candidate_rev=${candidate.Revision} AND l.id=${quote(initial.leases[0].id)}`)
  assert(positive(initialReview?.seq) && positive(initialReview?.policy))
  assert.deepEqual([initialReview.agent_state, initialReview.copy_state, initialReview.copy_mode], ['ended', 'retained', 'serial_rw'])
  await sourceBoth(false)
  assertPlainLedger(initial, initial)
  await closePreview()

  setStage('plain review: advance owner policy without enabling auto-merge')
  const permissions = `/api/v1/bots/${encodeURIComponent(lead.bot_id)}/permissions`
  const current = await owner('GET', permissions)
  assert.equal(current.status, 200)
  assert.equal(current.json.permissions.version, initialReview.policy)
  assert.equal(current.json.permissions.requested.auto_merge, false)
  assert.equal(current.json.permissions.effective.auto_merge, false)
  const saved = await owner('PATCH', permissions, { version: initialReview.policy, changes: { auto_merge: false } })
  assert.equal(saved.status, 200, 'owner policy PATCH did not succeed')
  const policy = saved.json.permissions.version
  assert(positive(policy) && policy > initialReview.policy, 'need a fresh lead with no explicit auto-merge setting')
  assert.equal(saved.json.permissions.requested.auto_merge, false)
  assert.equal(saved.json.permissions.effective.auto_merge, false)
  const oldRejected = async () => {
    const stale = await owner('POST', mergePath, old)
    assert.equal(stale.status, 409)
    assert.equal(stale.json.error?.code, 'stale_version')
    await sourceBoth(false)
    assertPlainLedger(readLedger(), initial)
  }
  const pin = await poll('old approval withdrawn; plain refresh available', async () => {
    const merge = await readMerge()
    return !merge?.approval && merge?.review_refresh
  })
  assertPlainPin(pin, candidate, 'invalidation_generation')
  await oldRejected()

  setStage('plain review: click refresh and wait for a fresh independent review')
  await (await trigger('查看改动')).click()
  const refreshed = await captureClick(`${path}/delivery-action`, '按新规则重新审查')
  assert.equal(refreshed.status(), 202)
  assert.deepEqual(refreshed.request().postDataJSON(), { action: 'refresh_review', ...pin })
  const { seq } = await refreshed.json()
  assert(positive(seq) && seq > initialReview.seq)
  const refreshes = sqlite(`SELECT seq FROM events WHERE task_id=${id} AND type='bot.agent.merge.owner_action' AND actor='user'
    AND json_extract(payload,'$.action')='refresh_review' AND json_extract(payload,'$.candidate_rev')=${candidate.Revision}`)
  assert.deepEqual(refreshes, [{ seq }])
  const fresh = await poll('new approval projection for same candidate', async () => (await readMerge())?.approval)
  assertPlainPin(fresh, candidate, 'approval_version')
  assert.notEqual(fresh.approval_version, old.approval_version)
  const [review] = sqlite(`SELECT e.seq,e.actor,e.type,e.payload,json_extract(m.record,'$.ManualReviewAfter') AS after
    FROM bot_merge_entries m JOIN events e ON e.seq=json_extract(m.record,'$.ReviewSeq') AND e.task_id=m.task_id
    WHERE m.task_id=${id} AND m.candidate_rev=${candidate.Revision}`)
  assert(positive(review?.seq) && review.seq > seq)
  assert.equal(review.after, seq)
  assert.equal(review.type, 'task.reviewed')
  assert.equal(review.actor, 'supervisor')
  const verdict = JSON.parse(review.payload)
  assert.equal(verdict.policy_version, policy)
  assert.equal(verdict.require_independent, true)
  assert.equal(verdict.candidate.ProjectID, lead.project_id)
  assert.equal(verdict.candidate.TaskID, task.task_id)
  assert.equal(verdict.candidate.Revision, candidate.Revision)
  assert.equal(verdict.candidate.ManifestDigest, candidate.ManifestDigest)
  for (const check of ['verified', 'hard_gate_ok', 'independent_ok']) assert.equal(verdict[check], true)
  await oldRejected()

  setStage('plain review: approve once from a reopened preview and verify host writeback')
  await closePreview()
  const newSelection = await openApproval(task, await trigger('合并'))
  assert.deepEqual(newSelection, fresh)
  const approved = await captureClick(mergePath, '合并')
  checkApproval(approved, fresh)
  const { approval_id: approvalID, seq: enqueueSeq } = await approved.json()
  assert(typeof approvalID === 'string' && approvalID && positive(enqueueSeq) && enqueueSeq > review.seq)
  assert.deepEqual(sqlite(`SELECT seq FROM events WHERE task_id=${id} AND type='bot.agent.merge.manual' AND actor='user'
    AND json_extract(payload,'$.value.ID')=${quote(approvalID)} AND json_extract(payload,'$.value.Revision')=${candidate.Revision}`), [{ seq: enqueueSeq }])
  await poll('merged and todo closed', async () => (await readMerge())?.state === 'merged' && !todo())
  await sourceBoth(true)
  const final = readLedger()
  assertPlainLedger(final, initial, approvalID)
  const approvalSeq = final.approvals[0].approval_seq
  assert(review.seq < approvalSeq && approvalSeq < enqueueSeq && enqueueSeq < final.intents[0].seq)
  return { task_id: task.task_id, candidate_rev: candidate.Revision, manifest_digest: candidate.ManifestDigest,
    initial_review_seq: initialReview.seq, refresh_seq: seq, review_seq: review.seq, approval_seq: approvalSeq, enqueue_seq: enqueueSeq,
    write_intent_seq: final.intents[0].seq, old_pin_conflicts: 2, added_execution_leases: 0 }
}
