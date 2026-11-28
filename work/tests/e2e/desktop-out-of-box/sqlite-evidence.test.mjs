import assert from 'node:assert/strict'
import { execFileSync, spawn } from 'node:child_process'
import { mkdtemp, rm } from 'node:fs/promises'
import { devNull, tmpdir } from 'node:os'
import { join } from 'node:path'
import { once } from 'node:events'
import { createInterface } from 'node:readline'
import test from 'node:test'
import { activeAgentExecution, activeAgentLaunch, closedRows, rows } from './sqlite-evidence.mjs'

test('restart evidence reads the live WAL and the checkpointed database in different modes', { timeout: 10000 }, async () => {
  const dir = await mkdtemp(join(tmpdir(), 'sous restart evidence '))
  const db = join(dir, 'hub.db')
  const sql = 'SELECT id,state FROM auto_work'
  const expected = [{ id: 'same-task', state: 'running' }]
  const writer = spawn('sqlite3', ['-init', devNull, '-batch', db], { stdio: ['pipe', 'pipe', 'pipe'] })
  const exit = once(writer, 'exit')
  const output = createInterface({ input: writer.stdout })
  try {
    writer.stdin.write(`PRAGMA journal_mode=WAL;
      CREATE TABLE auto_work(id TEXT PRIMARY KEY, state TEXT NOT NULL);
      INSERT INTO auto_work VALUES ('same-task','running');
.filectrl persist_wal 0
.print ready
`)
    for await (const line of output) {
      if (line === 'ready') break
    }
    assert.deepEqual(rows(db, sql), expected)
    assert.throws(() => closedRows(db, sql), /SQLite sidecars/)
    writer.stdin.end()
    assert.deepEqual(await exit, [0, null])
    assert.deepEqual(closedRows(db, sql), expected)
    assert.throws(() => closedRows(db, "UPDATE auto_work SET state='done'"), /readonly database|database is readonly/)
  } finally {
    output.close()
    if (writer.exitCode === null && writer.signalCode === null) writer.kill()
    await exit
    await rm(dir, { recursive: true, force: true })
  }
})

test('an intended launch with matching Guest progress is active, but preparation and stale evidence are not', async () => {
  const dir = await mkdtemp(join(tmpdir(), 'sous active execution '))
  const db = join(dir, 'hub.db')
  const write = sql => execFileSync('sqlite3', ['-init', devNull, '-batch', db, sql])
  const checkpoint = () => activeAgentExecution(sql => closedRows(db, sql), 'task')
  try {
    write(`CREATE TABLE auto_work(id,state);
      CREATE TABLE bot_agent_sessions(id,task_id,copy_id,record);
      CREATE TABLE bot_agent_progress(task_id,agent_id,turn_no,stage);
      CREATE TABLE bot_agent_turns(agent_id,turn_no,state,record);
      CREATE TABLE bot_work_leases(task_id,kind,state,record);
      INSERT INTO auto_work VALUES ('task','running');
      INSERT INTO bot_agent_sessions VALUES ('agent','task','copy','{"RuntimeEpoch":2,"SessionIncarnation":1}');
      INSERT INTO bot_work_leases VALUES ('task','execution','active','{"RuntimeEpoch":2}');
      INSERT INTO bot_agent_turns VALUES ('agent',2,'intended','{"RuntimeEpoch":2,"SessionIncarnation":1}');`)
    assert.equal(checkpoint(), undefined, 'A lease and an intended prompt alone do not prove execution')
    write("INSERT INTO bot_agent_progress VALUES ('task','agent',2,'agent_started')")
    assert.deepEqual(checkpoint(), { agent_id: 'agent', copy_id: 'copy', state: 'running', runtime_epoch: 2,
      incarnation: 1, turn_no: 2, stage: 'agent_started', leases: 1 })
    write("UPDATE bot_agent_progress SET stage='agent_working'")
    assert.equal(checkpoint()?.stage, 'agent_working')
    write("UPDATE bot_agent_turns SET record=json_set(record,'$.RuntimeEpoch',1)")
    assert.equal(checkpoint(), undefined, 'Do not combine older turn progress with a newer session')
    write("UPDATE bot_agent_turns SET record=json_set(record,'$.RuntimeEpoch',2),state='done'")
    assert.equal(checkpoint(), undefined, 'Do not restart after the prompt settled')
    write("UPDATE bot_agent_turns SET state='intended'; UPDATE bot_work_leases SET state='released'")
    assert.equal(checkpoint(), undefined, 'Do not restart without an active execution lease')
  } finally {
    await rm(dir, { recursive: true, force: true })
  }
})


test('the active launch matches a task-owned lease and excludes the anchor and stale epochs', async t => {
  const dir = await mkdtemp(join(tmpdir(), 'sous active launch '))
  t.after(() => rm(dir, { recursive: true, force: true }))
  const db = join(dir, 'hub.db')
  const write = sql => execFileSync('sqlite3', ['-init', devNull, '-batch', db, sql])
  const checkpoint = () => activeAgentLaunch(sql => closedRows(db, sql), 'task')
  write(`CREATE TABLE bot_agent_sessions(id,task_id,copy_id,record);
    CREATE TABLE bot_work_leases(task_id,agent_id,kind,state,acquired_seq,record);
    CREATE TABLE bot_agent_turns(agent_id,turn_no,intent_key,state,record);
    INSERT INTO bot_agent_sessions VALUES ('agent','task','copy','{"RuntimeEpoch":2}');
    INSERT INTO bot_work_leases VALUES
      ('task',NULL,'execution','released',40,'{"RuntimeEpoch":2}'),
      ('task',NULL,'execution','active',49,'{"RuntimeEpoch":1}'),
      ('other',NULL,'execution','active',50,'{"RuntimeEpoch":2}');
    INSERT INTO bot_agent_turns VALUES
      ('agent',1,'launch-anchor','intended','{"RuntimeEpoch":2}'),
      ('agent',2,'launch','intended','{"RuntimeEpoch":2}');`)
  assert.equal(checkpoint(), undefined)
  write("UPDATE bot_work_leases SET record='{\"RuntimeEpoch\":2}' WHERE acquired_seq=49")
  assert.deepEqual(checkpoint(), { agent_id: 'agent', copy_id: 'copy', acquired_seq: 49, turn_no: 2,
    state: 'intended', runtime_epoch: 2 })
  write("UPDATE bot_work_leases SET agent_id='different' WHERE acquired_seq=49")
  assert.equal(checkpoint(), undefined)
  write("UPDATE bot_work_leases SET agent_id=NULL WHERE acquired_seq=49; UPDATE bot_agent_turns SET state='done' WHERE turn_no=2")
  assert.equal(checkpoint(), undefined)
})
