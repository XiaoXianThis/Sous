import assert from 'node:assert/strict'
import test from 'node:test'
import { exerciseGitApproval } from './git-stale-approval.mjs'
import { marker } from './kv-fixture.mjs'
import { startKVModel } from './kv-model.mjs'
import { plainReviewFixture, plainReviewOutput } from './plain-review-refresh.mjs'

function fixture({ replay = false, writeOnRequeue = false, reusePin = false, consumeOld = false } = {}) {
  const original = { commit: 'before', tree: 'original-tree' }
  const old = { approval_version: 'a'.repeat(64), candidate_rev: 2, candidate_oid: 'candidate', candidate_tree_oid: 'written-tree', target_oid: original.commit }
  const fresh = { ...old, approval_version: (reusePin ? 'a' : 'b').repeat(64), target_oid: 'moved' }
  let current = original, requeued = false, queued = false, stale = false
  const opened = new Set(), ledger = [], writes = [], steps = []
  return {
    steps,
    stage: s => steps.push(s), head: () => current, ledger: () => ledger, writes: () => writes,
    open(key) { assert(!opened.has(key)); opened.add(key); return requeued ? fresh : old },
    advance() {
      assert.deepEqual([...opened], ['a', 'b'])
      current = { ...current, commit: 'moved' }
    },
    confirm(key, pin, status, refresh) {
      assert(opened.has(key))
      writes.push(key)
      if (key === 'b') {
        assert.deepEqual([pin, status, current.commit], [old, 202, 'moved'])
        queued = true
        ledger.push({ id: 'old-receipt', consumed: consumeOld, uses: consumeOld ? 1 : 0 })
        return { approval_id: 'old-receipt' }
      }
      if (!requeued) {
        assert(queued)
        assert.deepEqual([pin, status, refresh], [old, 409, true])
        if (replay) writes.push(key)
        stale = true
        return { error: { code: 'stale_version' } }
      }
      assert.deepEqual([pin, status, current.commit], [fresh, 202, 'moved'])
      ledger.push({ id: 'new-receipt', consumed: true, uses: 1 })
      current = { commit: 'merged', tree: 'written-tree' }
      return { approval_id: 'new-receipt' }
    },
    waitMoved: () => assert(queued),
    waitStale(key) { assert(stale && key === 'a') },
    close(key) { assert(opened.delete(key)) },
    requeue(revision) {
      assert(stale && !opened.has('a'))
      assert.equal(revision, old.candidate_rev)
      requeued = true
      if (writeOnRequeue) current = { commit: 'unexpected-write', tree: 'written-tree' }
    },
    waitMerged: (pin, moved, id) => assert.deepEqual([pin, moved.commit, id], [fresh, 'moved', 'new-receipt']),
  }
}

test('one loopback endpoint keeps its probe and switches from Git to plain only when requested', async t => {
  let plain, ownerReads = 0
  const model = await startKVModel({
    userMessage: () => 'git-owner-message',
    scenarioOutput: body => plain ? plainReviewOutput(body, plain, () => { ownerReads++; return 'plain-owner-message' }) : undefined,
  })
  t.after(() => { model.server.closeAllConnections(); model.server.close() })
  model.phase('skeleton', { lead: { project_id: 'git-project' }, jobs: ['skeleton'] })
  async function call(tool, content) {
    const response = await fetch(`${model.config.url}/responses`, { method: 'POST', redirect: 'error',
      body: JSON.stringify({ model: model.config.model, tools: [{ type: 'function', name: tool }],
        input: [{ role: 'user', content }], stream: false }),
    })
    assert.equal(response.status, 200)
    return (await response.json()).output.map(item => JSON.parse(item.arguments))
  }
  assert.equal((await call('delegate', marker('skeleton')))[0].authorization_id, 'git-owner-message')
  plain = { lead: { project_id: 'plain-project' } }
  assert.deepEqual(await call('sous_connection_check', ''), [{ ok: true }])
  assert.deepEqual(await call('delegate', marker('skeleton')), [])
  const [args] = await call('delegate', plainReviewFixture.instruction)
  assert.equal(args.authorization_id, 'plain-owner-message')
  assert.equal(args.scope.objects[0].id, 'plain-project')
  assert.equal(Object.hasOwn(args, 'verify'), false)
  assert.equal(ownerReads, 1)
  assert.equal(model.counts().upstream_requests, 0)
  assert.equal(model.counts().unexpected_requests, 0)
})

test('old previews stay pinned until explicit requeue, reopen and new approval', async () => {
  assert.deepEqual(await exerciseGitApproval(fixture()), { candidate_revision: 2, stale_status: 409, approvals: 2, consumed: 1, merge_posts: 3 })
})

for (const [failure, phase] of [
  ['replay', 'first page rejects stale pin and refreshes without resending'],
  ['consumeOld', 'second page submits old pin; queue discovers target_moved'],
  ['writeOnRequeue', 'real todo requeue; no writeback until another explicit confirmation'],
  ['reusePin', 'real todo requeue; no writeback until another explicit confirmation'],
]) {
  test(`fails closed on ${failure}`, async () => {
    const h = fixture({ [failure]: true })
    await assert.rejects(exerciseGitApproval(h), { code: 'ERR_ASSERTION' })
    assert.equal(h.steps.at(-1), phase)
  })
}
