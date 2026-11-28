import assert from 'node:assert/strict'

const identityKeys = ['project_id', 'bot_id', 'conversation_id']
const quote = value => `'${value.replaceAll("'", "''")}'`
const list = values => values.map(quote).join(',')

// No external Home is accepted here. The caller is the signed runner that
// allocated the Home and owns its desktop/Hub shutdown and read-only DB handle.
export function serialPhaseGuard(sqlite, closedSQLite) {
  const previous = new Map()
  let current, sealed = false
  const ledger = (scope, query = sqlite) => {
    const read = (key, select) => query(`SELECT ${select} ORDER BY ${key}`)
    const bots = list(scope.map(x => x.bot_id))
    const projects = list(scope.map(x => x.project_id))
    return {
      turns: read('conversation_id,turn_no', `conversation_id,turn_no,state FROM bot_turns WHERE bot_id IN (${bots})`),
      messages: read('id', `id,conversation_id FROM bot_messages WHERE conversation_id IN
        (SELECT id FROM conversations WHERE bot_id IN (${bots})) AND origin='user'`),
      tasks: read('id', `id,state FROM auto_work WHERE project_id IN (${projects})`),
      leases: read('id', `id,state,kind FROM bot_work_leases WHERE bot_id IN (${bots})`),
      questions: read('source_id', `source_id,state,holder FROM bot_collaboration_questions WHERE owner_bot IN (${bots})`),
      auto: read('bot_id,started_at', `bot_id,started_at FROM bot_auto_hourly_turns WHERE bot_id IN (${bots})`),
    }
  }
  const otherAuto = (scope, query) => query(`SELECT bot_id,started_at FROM bot_auto_hourly_turns
    WHERE bot_id NOT IN (${list(scope.map(x => x.bot_id))}) ORDER BY bot_id,started_at`)
  const verifyPrevious = query => {
    for (const [name, { scope, snapshot }] of previous) {
      assert.deepEqual(ledger(scope, query), snapshot, `${name}: a later phase changed an earlier phase ledger`)
    }
  }
  return {
    // Register all fresh leads while idle, before sending any phase instructions.
    begin(name, scope) {
      assert(!current && !sealed && !previous.has(name), 'Previous phase has not drained or suite is sealed')
      assert(scope.length > 0)
      const used = [...previous.values()].flatMap(phase => phase.scope)
      for (const lead of scope) {
        for (const key of identityKeys) {
          assert.equal(typeof lead[key], 'string')
          assert(lead[key] && !used.some(old => lead[key] === old[key]), `Phase reused ${key}`)
        }
        assert.deepEqual(sqlite(`SELECT b.project_id,b.id AS bot_id,c.id AS conversation_id
          FROM bots b JOIN conversations c ON c.bot_id=b.id WHERE b.kind='lead' AND c.kind='main'
          AND b.project_id=${quote(lead.project_id)} AND b.id=${quote(lead.bot_id)} AND c.id=${quote(lead.conversation_id)}`),
        [Object.fromEntries(identityKeys.map(key => [key, lead[key]]))])
        used.push(lead)
      }
      verifyPrevious()
      const copy = scope.map(lead => Object.fromEntries(identityKeys.map(key => [key, lead[key]])))
      for (const [kind, rows] of Object.entries(ledger(copy))) assert.equal(rows.length, 0, `${name}: new phase already has ${kind}`)
      current = { name, scope: copy, otherAutoBefore: otherAuto(copy, sqlite) }
    },
    // Check the exact ID returned by the composer, not a marker found in history.
    ownerRequest(lead, request) {
      assert(current?.scope.some(x => identityKeys.every(key => x[key] === lead[key])), 'Request role is outside the phase')
      assert.equal(typeof request.id, 'string')
      assert(Number.isSafeInteger(request.message_seq) && request.message_seq > 0)
      assert.deepEqual(sqlite(`SELECT id,message_seq FROM bot_messages WHERE id=${quote(request.id)}
        AND conversation_id=${quote(lead.conversation_id)} AND origin='user'`),
      [{ id: request.id, message_seq: request.message_seq }])
    },
    // Call only after the controller observed browser, desktop and Hub exit.
    // The caller must provide a closed read-only handle, not a live WAL snapshot.
    finish({ last = false } = {}) {
      assert(current, 'No phase owns the Home')
      verifyPrevious(closedSQLite)
      const { name, scope, otherAutoBefore } = current
      assert.deepEqual(otherAuto(scope, closedSQLite), otherAutoBefore, `${name}: phase consumed another role's automatic budget`)
      const snapshot = ledger(scope, closedSQLite)
      if (!last) {
        // A restart is not cleanup. Treat unknown/nonterminal states as live.
        const busy = closedSQLite(`SELECT
          (SELECT count(*) FROM auto_work WHERE state NOT IN ('done','merged','failed','cancelled','discarded')) AS tasks,
          (SELECT count(*) FROM bot_work_leases WHERE state<>'released') AS leases,
          (SELECT count(*) FROM bot_turns WHERE state='started') AS turns,
          (SELECT count(*) FROM bot_agent_turns WHERE state IN ('intended','accepted','running','cancelling')) AS prompts,
          (SELECT count(*) FROM bot_collaborations WHERE ended_at IS NULL) AS collaborations,
          (SELECT count(*) FROM bot_collaboration_messages WHERE state='pending' OR (state='claimed' AND reported=0)) AS queue,
          (SELECT count(*) FROM bot_collaboration_turns WHERE finished_at IS NULL) AS auto,
          (SELECT count(*) FROM bot_collaboration_questions WHERE state='open') AS questions,
          (SELECT count(*) FROM bot_agent_asks WHERE state='open') AS asks`)
        assert.equal(busy.length, 1)
        for (const [kind, n] of Object.entries(busy[0])) assert.equal(n, 0, `${name}: cannot reuse Home with live ${kind}`)
      }
      previous.set(name, { scope, snapshot })
      current = undefined
      sealed = last
      return { phase: name, last, automatic_turns: snapshot.auto.length }
    },
  }
}
