import assert from 'node:assert/strict'
import { DatabaseSync } from 'node:sqlite'
import test from 'node:test'
import { serialPhaseGuard } from './serial-phase-guard.mjs'

const a = { project_id: 'git', bot_id: 'a', conversation_id: 'a-main' }
const b = { project_id: 'plain', bot_id: 'b', conversation_id: 'b-main' }
const c = { project_id: 'child', bot_id: 'c', conversation_id: 'c-main' }

function setup(t) {
  const db = new DatabaseSync(':memory:')
  t.after(() => db.close())
  db.exec(`CREATE TABLE bots(id,project_id,kind);
    CREATE TABLE conversations(id,bot_id,kind);
    INSERT INTO bots VALUES ('a','git','lead'),('b','plain','lead'),('c','child','lead');
    INSERT INTO conversations VALUES ('a-main','a','main'),('b-main','b','main'),('c-main','c','main');
    CREATE TABLE bot_turns(conversation_id,turn_no,bot_id,state);
    CREATE TABLE bot_messages(id,conversation_id,origin,message_seq);
    CREATE TABLE auto_work(id,project_id,state);
    CREATE TABLE bot_work_leases(id,bot_id,state,kind);
    CREATE TABLE bot_agent_turns(state);
    CREATE TABLE bot_collaborations(ended_at);
    CREATE TABLE bot_collaboration_messages(state,reported);
    CREATE TABLE bot_collaboration_turns(finished_at);
    CREATE TABLE bot_collaboration_questions(source_id,state,holder,owner_bot);
    CREATE TABLE bot_agent_asks(state);
    CREATE TABLE bot_auto_hourly_turns(bot_id,started_at);`)
  const read = sql => db.prepare(sql).all().map(row => ({ ...row }))
  return { write: sql => db.exec(sql), guard: serialPhaseGuard(read, read) }
}

test('fresh roles can reuse the Home only after a drained phase', t => {
  const { guard, write } = setup(t)
  guard.begin('git', [a])
  assert.throws(() => guard.begin('plain', [b]), /has not drained/u)
  write("INSERT INTO bot_turns VALUES ('a-main',1,'a','done'); INSERT INTO auto_work VALUES ('a-task','git','merged')")
  assert.deepEqual(guard.finish(), { phase: 'git', last: false, automatic_turns: 0 })
  assert.throws(() => guard.begin('plain', [a]), /reused project_id/u)
  assert.throws(() => guard.begin('plain', [{ ...b, conversation_id: 'not-the-main' }]))
  guard.begin('plain', [b])
  write("INSERT INTO bot_messages VALUES ('request','b-main','user',21),('wrong','a-main','user',22)")
  guard.ownerRequest(b, { id: 'request', message_seq: 21 })
  assert.throws(() => guard.ownerRequest(a, { id: 'wrong', message_seq: 22 }), /outside the phase/u)
  assert.throws(() => guard.ownerRequest(b, { id: 'wrong', message_seq: 22 }))
  assert.throws(() => guard.ownerRequest(b, { id: 'request', message_seq: 22 }))
  write("DELETE FROM bot_messages WHERE id='wrong'")
  assert.deepEqual(guard.finish(), { phase: 'plain', last: false, automatic_turns: 0 })
  guard.begin('child', [c])
  write("INSERT INTO bot_agent_asks VALUES ('open'); INSERT INTO bot_collaboration_questions VALUES ('ask','open','c','c')")
  assert.throws(() => guard.finish(), /live questions/u)
  assert.equal(guard.finish({ last: true }).last, true)
  assert.throws(() => guard.begin('stop', [b]), /sealed/u)
})

test('a later phase cannot spend quota or change an earlier ledger', t => {
  const { guard, write } = setup(t)
  guard.begin('git', [a])
  guard.finish()
  write("INSERT INTO bot_auto_hourly_turns VALUES ('b',100)")
  assert.throws(() => guard.begin('plain', [b]), /already has auto/u)
  write("DELETE FROM bot_auto_hourly_turns WHERE bot_id='b'")
  guard.begin('plain', [b])
  write("INSERT INTO bot_auto_hourly_turns VALUES ('sup',150)")
  assert.throws(() => guard.finish(), /another role's automatic budget/u)
  write("DELETE FROM bot_auto_hourly_turns WHERE bot_id='sup'; INSERT INTO bot_auto_hourly_turns VALUES ('a',200)")
  assert.throws(() => guard.finish({ last: true }), /earlier phase ledger/u)
})

test('retained stop controls may be last, but cannot hand off to another phase', t => {
  const { guard, write } = setup(t)
  guard.begin('stop', [a, b])
  write("INSERT INTO bot_collaborations VALUES (NULL); INSERT INTO bot_work_leases VALUES ('lease','a','active','execution')")
  assert.throws(() => guard.finish(), /live leases/u)
  write("UPDATE bot_work_leases SET state='released'")
  assert.throws(() => guard.finish(), /live collaborations/u)
  assert.equal(guard.finish({ last: true }).last, true)
})
