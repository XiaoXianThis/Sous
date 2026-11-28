import assert from 'node:assert/strict'
import { execFileSync } from 'node:child_process'
import { lstatSync } from 'node:fs'
import { devNull } from 'node:os'
import { pathToFileURL } from 'node:url'

const shellPath = execFileSync('getconf', ['PATH'], { encoding: 'utf8' }).trim()

export function rows(db, sql, env = { PATH: shellPath }) {
  return JSON.parse(execFileSync('sqlite3', ['-init', devNull, '-batch', '-readonly', '-json', db, sql],
    { env, encoding: 'utf8', stdio: ['ignore', 'pipe', 'pipe'] }) || '[]')
}

// Only call after the isolated Hub has exited. Immutable SQLite skips WAL
// locking and must never be used to look past an outstanding WAL or SHM file.
export function closedRows(path, sql, env) {
  assert(lstatSync(path).isFile(), 'Expected the isolated workspace database')
  for (const suffix of ['-wal', '-shm', '-journal']) {
    assert(!lstatSync(path + suffix, { throwIfNoEntry: false }), 'Cannot verify a stopped workspace with SQLite sidecars')
  }
  const db = pathToFileURL(path)
  db.search = 'mode=ro&immutable=1'
  return rows(db.href, sql, env)
}

// An execution lease is acquired for the task before a session exists, so
// its agent_id can be NULL. The launch anchor is not the actual Guest prompt.
export function activeAgentLaunch(sqlite, taskId) {
  const id = `'${taskId.replaceAll("'", "''")}'`
  return sqlite(`SELECT s.id AS agent_id,s.copy_id,l.acquired_seq,t.turn_no,t.state,
      json_extract(s.record,'$.RuntimeEpoch') AS runtime_epoch
    FROM bot_agent_sessions s
    JOIN bot_work_leases l ON l.task_id=s.task_id AND l.kind='execution' AND l.state='active'
    JOIN bot_agent_turns t ON t.agent_id=s.id AND t.intent_key='launch'
    WHERE s.task_id=${id} AND t.state IN ('intended','accepted','running')
      AND (l.agent_id IS NULL OR l.agent_id=s.id)
      AND json_extract(l.record,'$.RuntimeEpoch')=json_extract(s.record,'$.RuntimeEpoch')
      AND json_extract(t.record,'$.RuntimeEpoch')=json_extract(s.record,'$.RuntimeEpoch')`)[0]
}

export function activeAgentExecution(sqlite, taskId) {
  const id = `'${taskId.replaceAll("'", "''")}'`
  // A normal launch prompt stays intended until it settles. Only matching
  // Guest progress plus an active lease proves that this generation is executing.
  return sqlite(`SELECT s.id AS agent_id,s.copy_id,a.state,
      json_extract(s.record,'$.RuntimeEpoch') AS runtime_epoch,
      json_extract(s.record,'$.SessionIncarnation') AS incarnation,p.turn_no,p.stage,1 AS leases
    FROM auto_work a JOIN bot_agent_sessions s ON s.task_id=a.id
    JOIN bot_agent_progress p ON p.task_id=a.id AND p.agent_id=s.id
    JOIN bot_agent_turns t ON t.agent_id=p.agent_id AND t.turn_no=p.turn_no
    JOIN bot_work_leases l ON l.task_id=a.id AND l.kind='execution' AND l.state='active'
    WHERE a.id=${id} AND a.state='running' AND t.state IN ('intended','accepted','running')
      AND p.stage IN ('agent_started','agent_working')
      AND json_extract(s.record,'$.SessionIncarnation')>0
      AND json_extract(t.record,'$.SessionIncarnation')=json_extract(s.record,'$.SessionIncarnation')
      AND json_extract(t.record,'$.RuntimeEpoch')=json_extract(s.record,'$.RuntimeEpoch')
      AND json_extract(l.record,'$.RuntimeEpoch')=json_extract(s.record,'$.RuntimeEpoch')`)[0]
}
