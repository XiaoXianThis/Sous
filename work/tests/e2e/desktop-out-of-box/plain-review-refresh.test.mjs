import assert from 'node:assert/strict'
import test from 'node:test'
import { assertPlainLedger, assertPlainPin, plainReviewFixture as f, plainReviewOutput, runPlainReviewRefresh } from './plain-review-refresh.mjs'

const manifest = 'a'.repeat(64)
const candidate = { TaskID: 'task', Revision: 1, ManifestDigest: manifest }
const initial = () => ({ work: [{ id: 'task' }], candidates: [candidate], leases: [{ id: 'lease', state: 'released' }], approvals: [], uses: [], intents: [], publications: [] })

function final() {
  return { ...initial(),
    approvals: [{ id: 'approval', candidate_rev: 1, approval_seq: 30, consumed_by: 'task:1', manifest }],
    uses: [{ id: 'approval', entry: 'task:1', seq: 32 }],
    intents: [{ seq: 31, rev: 1, manifest }],
    publications: [{ intent_seq: 31, candidate_rev: 1, manifest, kind: 'plain_apply', outcome: 'applied' }],
  }
}

test('plain pins bind exact rev and manifest, and cannot be Git selections', () => {
  const pin = { candidate_rev: 1, manifest_digest: manifest, invalidation_generation: 'b'.repeat(64) }
  assert.doesNotThrow(() => assertPlainPin(pin, candidate, 'invalidation_generation'))
  for (const changed of [{ candidate_rev: 2 }, { manifest_digest: 'c'.repeat(64) }, { candidate_oid: 'd'.repeat(40) }, { invalidation_generation: '' }]) {
    assert.throws(() => assertPlainPin({ ...pin, ...changed }, candidate, 'invalidation_generation'))
  }
})

test('ledger rejects premature writes, duplicate effects, and substituted work or leases', () => {
  const baseline = initial()
  assert.doesNotThrow(() => assertPlainLedger(initial(), baseline))
  assert.doesNotThrow(() => assertPlainLedger(final(), baseline, 'approval'))
  assert.throws(() => assertPlainLedger(final(), baseline), /premature approvals/)
  for (const key of ['uses', 'intents', 'publications', 'approvals', 'leases', 'work', 'candidates']) {
    const ledger = final()
    ledger[key].push(ledger[key][0])
    assert.throws(() => assertPlainLedger(ledger, baseline, 'approval'))
  }
  const wrongIntent = final()
  wrongIntent.publications[0].intent_seq++
  assert.throws(() => assertPlainLedger(wrongIntent, baseline, 'approval'))
  const wrongConsumption = final()
  wrongConsumption.approvals[0].consumed_by = wrongConsumption.uses[0].entry = 'different:1'
  assert.throws(() => assertPlainLedger(wrongConsumption, baseline, 'approval'))
})

test('offline fixture dispatches one dev without verify and requires a real Guest tool witness', async () => {
  const tools = (...names) => names.map(name => ({ type: 'function', name }))
  const active = { lead: { project_id: 'project' } }
  const ownerTurn = { tools: tools('delegate', 'stay_silent'), input: [{ role: 'user', content: f.instruction }] }
  const [first, concurrent] = await Promise.all([
    plainReviewOutput(ownerTurn, active, async () => 'owner-message'),
    plainReviewOutput(ownerTurn, active, () => assert.fail('fixture must not resolve a second authorization')),
  ])
  assert.equal(first[0].name, 'delegate')
  assert.equal(concurrent[0].name, 'stay_silent')
  const plan = JSON.parse(first[0].arguments)
  assert.equal(plan.authorization_id, 'owner-message')
  assert.equal(plan.kind, 'dev')
  assert.equal(plan.helper, 'codex')
  assert.deepEqual(plan.scope.paths, [f.path])
  assert(!('verify' in plan))

  const guest = { tools: tools('exec_command'), input: [{ role: 'user', content: plan.brief }] }
  const [edit] = await plainReviewOutput(guest, active)
  assert.equal(edit.name, 'exec_command')
  assert.match(JSON.parse(edit.arguments).cmd, / > review-note\.txt /u)
  guest.input.push({ type: 'function_call_output', call_id: edit.call_id, output: 'no witness' })
  await assert.rejects(() => plainReviewOutput(guest, active), /missing Guest edit witness/)
  guest.input[1].output = 'plain-review-edited'
  assert.equal((await plainReviewOutput(guest, active))[0].type, 'message')
})

test('independent reviewer checks the expected plain diff instead of always accepting', async () => {
  const verdict = async content => JSON.parse((await plainReviewOutput({ instructions: 'You are an independent code reviewer', input: [{ content }] }, {}))[0].content[0].text)
  const diff = '### review-note.txt (modified)\n+ reviewed\n- original\n'
  assert.equal((await verdict(diff)).merge, true)
  assert.equal((await verdict(diff.replace('+ reviewed', '+ other'))).merge, false)
  assert.equal((await verdict(`${diff}### keep.txt (modified)\n`)).merge, false)
})

test('missing signed adapter fails before touching a project', async () => {
  await assert.rejects(() => runPlainReviewRefresh({}), /requires the signed OOB adapter/)
})
