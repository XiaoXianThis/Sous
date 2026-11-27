package store

import (
	"context"
	"database/sql"
	"fmt"
)

// migrations only ever grow; each entry upgrades the schema by one version.
var migrations = []string{
	// 1: events, conversation views, effects, usage, auth and settings.
	`
CREATE TABLE events (
  seq       INTEGER PRIMARY KEY AUTOINCREMENT,
  id        TEXT NOT NULL UNIQUE,
  ts        INTEGER NOT NULL,
  type      TEXT NOT NULL,
  actor     TEXT NOT NULL,
  thread_id TEXT,
  task_id   TEXT,
  run_id    TEXT,
  payload   TEXT NOT NULL
);
CREATE INDEX events_thread ON events(thread_id, seq);

CREATE TABLE threads (
  id         TEXT PRIMARY KEY,
  title      TEXT NOT NULL,
  kind       TEXT NOT NULL,
  created_at INTEGER NOT NULL,
  updated_at INTEGER NOT NULL,
  archived   INTEGER NOT NULL DEFAULT 0
);
CREATE UNIQUE INDEX threads_main ON threads(kind) WHERE kind = 'main';

CREATE TABLE messages (
  id         TEXT PRIMARY KEY,
  thread_id  TEXT NOT NULL REFERENCES threads(id),
  role       TEXT NOT NULL,
  content    TEXT NOT NULL,
  error      INTEGER NOT NULL DEFAULT 0,
  reply_to   INTEGER NOT NULL DEFAULT 0,
  event_seq  INTEGER NOT NULL,
  created_at INTEGER NOT NULL
);
CREATE INDEX messages_thread ON messages(thread_id, event_seq);

CREATE TABLE usage (
  event_seq     INTEGER PRIMARY KEY,
  ts            INTEGER NOT NULL,
  provider      TEXT NOT NULL,
  model         TEXT NOT NULL,
  role          TEXT NOT NULL,
  input_tokens  INTEGER NOT NULL,
  output_tokens INTEGER NOT NULL,
  cached_tokens INTEGER NOT NULL,
  thread_id     TEXT,
  task_id       TEXT,
  run_id        TEXT
);

CREATE TABLE effects (
  id         INTEGER PRIMARY KEY AUTOINCREMENT,
  kind       TEXT NOT NULL,
  key        TEXT NOT NULL,
  payload    BLOB,
  attempts   INTEGER NOT NULL DEFAULT 0,
  last_error TEXT NOT NULL DEFAULT '',
  due_at     INTEGER NOT NULL,
  UNIQUE(kind, key)
);
CREATE INDEX effects_due ON effects(due_at);

CREATE TABLE credentials (
  id         TEXT PRIMARY KEY,
  data       TEXT NOT NULL,
  created_at INTEGER NOT NULL
);

CREATE TABLE sessions (
  token_hash TEXT PRIMARY KEY,
  csrf       TEXT NOT NULL,
  created_at INTEGER NOT NULL,
  expires_at INTEGER NOT NULL
);

CREATE TABLE settings (
  key   TEXT PRIMARY KEY,
  value TEXT NOT NULL
);
`,
	// 2: memories, and a kind for messages (notices, silent turns).
	`
ALTER TABLE messages ADD COLUMN kind TEXT NOT NULL DEFAULT '';

CREATE TABLE memories (
  id           TEXT PRIMARY KEY,
  kind         TEXT NOT NULL,
  content      TEXT NOT NULL,
  source_event INTEGER NOT NULL,
  created_at   INTEGER NOT NULL,
  updated_at   INTEGER NOT NULL
);
CREATE INDEX memories_kind ON memories(kind, updated_at);
`,
	// 3: machines (nodes), agent runs and the approvals they ask for.
	`
CREATE TABLE nodes (
  id         TEXT PRIMARY KEY,
  name       TEXT NOT NULL,
  os         TEXT NOT NULL,
  arch       TEXT NOT NULL,
  hostname   TEXT NOT NULL DEFAULT '',
  version    TEXT NOT NULL DEFAULT '',
  agents     TEXT NOT NULL DEFAULT '[]',
  online     INTEGER NOT NULL DEFAULT 0,
  last_seen  INTEGER NOT NULL DEFAULT 0,
  created_at INTEGER NOT NULL,
  revoked    INTEGER NOT NULL DEFAULT 0
);

-- Device tokens are secrets, not facts: they never enter the event log.
CREATE TABLE node_tokens (
  node_id    TEXT PRIMARY KEY REFERENCES nodes(id),
  token_hash TEXT NOT NULL UNIQUE
);

CREATE TABLE runs (
  id         TEXT PRIMARY KEY,
  thread_id  TEXT NOT NULL DEFAULT '',
  node_id    TEXT NOT NULL,
  agent      TEXT NOT NULL,
  kind       TEXT NOT NULL,
  repo_path  TEXT NOT NULL DEFAULT '',
  prompt     TEXT NOT NULL,
  status     TEXT NOT NULL,
  workdir    TEXT NOT NULL DEFAULT '',
  branch     TEXT NOT NULL DEFAULT '',
  summary    TEXT NOT NULL DEFAULT '',
  diffstat   TEXT NOT NULL DEFAULT '',
  error      TEXT NOT NULL DEFAULT '',
  created_at INTEGER NOT NULL,
  started_at INTEGER NOT NULL DEFAULT 0,
  ended_at   INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX runs_node ON runs(node_id, status);
CREATE INDEX runs_thread ON runs(thread_id, created_at);

CREATE TABLE approvals (
  id          TEXT PRIMARY KEY,
  run_id      TEXT NOT NULL REFERENCES runs(id),
  thread_id   TEXT NOT NULL DEFAULT '',
  title       TEXT NOT NULL,
  tool_kind   TEXT NOT NULL DEFAULT '',
  detail      TEXT NOT NULL DEFAULT '',
  options     TEXT NOT NULL DEFAULT '[]',
  status      TEXT NOT NULL,
  option_id   TEXT NOT NULL DEFAULT '',
  decided_by  TEXT NOT NULL DEFAULT '',
  note        TEXT NOT NULL DEFAULT '',
  created_at  INTEGER NOT NULL,
  decided_at  INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX approvals_status ON approvals(status, created_at);
`,
	// 4: tasks, projects and routing, task runs, approval policy, push subscriptions.
	`
CREATE TABLE projects (
  id            TEXT PRIMARY KEY,
  name          TEXT NOT NULL,
  repo_url      TEXT NOT NULL DEFAULT '',
  default_mode  TEXT NOT NULL DEFAULT '',
  default_agent TEXT NOT NULL DEFAULT '',
  created_at    INTEGER NOT NULL,
  updated_at    INTEGER NOT NULL
);

CREATE TABLE project_nodes (
  project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
  node_id    TEXT NOT NULL,
  path       TEXT NOT NULL,
  priority   INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (project_id, node_id)
);

CREATE TABLE tasks (
  id               TEXT PRIMARY KEY,
  parent_id        TEXT NOT NULL DEFAULT '',
  origin_thread_id TEXT NOT NULL DEFAULT '',
  kind             TEXT NOT NULL,
  title            TEXT NOT NULL,
  detail           TEXT NOT NULL DEFAULT '',
  status           TEXT NOT NULL,
  status_reason    TEXT NOT NULL DEFAULT '',
  priority         INTEGER NOT NULL DEFAULT 0,
  project_id       TEXT NOT NULL DEFAULT '',
  agent_pref       TEXT NOT NULL DEFAULT '',
  node_pref        TEXT NOT NULL DEFAULT '',
  permission_mode  TEXT NOT NULL DEFAULT '',
  branch           TEXT NOT NULL DEFAULT '',
  base_branch      TEXT NOT NULL DEFAULT '',
  pr_url           TEXT NOT NULL DEFAULT '',
  review_note      TEXT NOT NULL DEFAULT '',
  next             TEXT NOT NULL DEFAULT '',
  dismissed        INTEGER NOT NULL DEFAULT 0,
  created_at       INTEGER NOT NULL,
  updated_at       INTEGER NOT NULL
);
CREATE INDEX tasks_status ON tasks(status, priority, created_at);
CREATE INDEX tasks_parent ON tasks(parent_id);

CREATE TABLE task_deps (
  task_id    TEXT NOT NULL,
  depends_on TEXT NOT NULL,
  PRIMARY KEY (task_id, depends_on)
);

ALTER TABLE nodes ADD COLUMN concurrency INTEGER NOT NULL DEFAULT 2;

ALTER TABLE runs ADD COLUMN task_id TEXT NOT NULL DEFAULT '';
ALTER TABLE runs ADD COLUMN purpose TEXT NOT NULL DEFAULT 'work';
ALTER TABLE runs ADD COLUMN permission_mode TEXT NOT NULL DEFAULT 'default';
ALTER TABLE runs ADD COLUMN base_branch TEXT NOT NULL DEFAULT '';
ALTER TABLE runs ADD COLUMN pr_url TEXT NOT NULL DEFAULT '';
ALTER TABLE runs ADD COLUMN conflict INTEGER NOT NULL DEFAULT 0;
ALTER TABLE runs ADD COLUMN title TEXT NOT NULL DEFAULT '';
ALTER TABLE runs ADD COLUMN force INTEGER NOT NULL DEFAULT 0;
CREATE INDEX runs_task ON runs(task_id, created_at);

ALTER TABLE approvals ADD COLUMN task_id TEXT NOT NULL DEFAULT '';
ALTER TABLE approvals ADD COLUMN category TEXT NOT NULL DEFAULT '';
ALTER TABLE approvals ADD COLUMN review TEXT NOT NULL DEFAULT 'user';
ALTER TABLE approvals ADD COLUMN escalation TEXT NOT NULL DEFAULT '';

-- Push subscriptions hold the browser's keys: local state, not events.
CREATE TABLE push_subscriptions (
  endpoint   TEXT PRIMARY KEY,
  p256dh     TEXT NOT NULL,
  auth       TEXT NOT NULL,
  user_agent TEXT NOT NULL DEFAULT '',
  created_at INTEGER NOT NULL
);
`,
	// 5: schedules and trigger state, inspector findings, paused and
	// archived runs, follow-up messages to runs, recovery notes.
	`
CREATE TABLE schedules (
  id         TEXT PRIMARY KEY,
  title      TEXT NOT NULL,
  cron       TEXT NOT NULL,
  tz         TEXT NOT NULL DEFAULT '',
  prompt     TEXT NOT NULL,
  thread_id  TEXT NOT NULL DEFAULT '',
  enabled    INTEGER NOT NULL DEFAULT 1,
  last_run   INTEGER NOT NULL DEFAULT 0,
  created_at INTEGER NOT NULL,
  updated_at INTEGER NOT NULL
);

-- When each trigger key last fired, so nothing is followed up twice.
CREATE TABLE trigger_state (
  key        TEXT PRIMARY KEY,
  last_fired INTEGER NOT NULL
);

CREATE TABLE findings (
  id         TEXT PRIMARY KEY,
  run_id     TEXT NOT NULL DEFAULT '',
  task_id    TEXT NOT NULL DEFAULT '',
  rule       TEXT NOT NULL,
  severity   TEXT NOT NULL,
  action     TEXT NOT NULL,
  reason     TEXT NOT NULL,
  done       INTEGER NOT NULL DEFAULT 0,
  created_at INTEGER NOT NULL
);
CREATE INDEX findings_run ON findings(run_id, rule);

CREATE TABLE run_messages (
  id         TEXT PRIMARY KEY,
  run_id     TEXT NOT NULL,
  text       TEXT NOT NULL,
  delivered  INTEGER NOT NULL DEFAULT 0,
  created_at INTEGER NOT NULL
);
CREATE INDEX run_messages_run ON run_messages(run_id, created_at);

ALTER TABLE runs ADD COLUMN paused INTEGER NOT NULL DEFAULT 0;
ALTER TABLE runs ADD COLUMN pause_reason TEXT NOT NULL DEFAULT '';
ALTER TABLE runs ADD COLUMN archived INTEGER NOT NULL DEFAULT 0;
ALTER TABLE runs ADD COLUMN recovery_note TEXT NOT NULL DEFAULT '';
ALTER TABLE runs ADD COLUMN last_event INTEGER NOT NULL DEFAULT 0;

CREATE INDEX usage_ts ON usage(ts);
`,
	// 6: M5 workbench: personas, repositories found in workspaces, machine
	// roles, project layout and deploy target, message context.
	`
CREATE TABLE personas (
  id           TEXT PRIMARY KEY,
  name         TEXT NOT NULL,
  glyph        TEXT NOT NULL DEFAULT '',
  color        TEXT NOT NULL DEFAULT '',
  agent        TEXT NOT NULL DEFAULT '',
  options      TEXT NOT NULL DEFAULT '{}',
  brief        TEXT NOT NULL DEFAULT '',
  default_mode TEXT NOT NULL DEFAULT '',
  kinds        TEXT NOT NULL DEFAULT '[]',
  builtin      INTEGER NOT NULL DEFAULT 0,
  created_at   INTEGER NOT NULL,
  updated_at   INTEGER NOT NULL
);

CREATE TABLE repo_scans (
  node_id    TEXT NOT NULL,
  path       TEXT NOT NULL,
  remote     TEXT NOT NULL DEFAULT '',
  remote_key TEXT NOT NULL DEFAULT '',
  branch     TEXT NOT NULL DEFAULT '',
  dirty      INTEGER NOT NULL DEFAULT 0,
  wokspace   INTEGER NOT NULL DEFAULT 0,
  seen_at    INTEGER NOT NULL,
  PRIMARY KEY (node_id, path)
);
CREATE INDEX repo_scans_key ON repo_scans(remote_key);

ALTER TABLE projects ADD COLUMN remote_key TEXT NOT NULL DEFAULT '';
ALTER TABLE projects ADD COLUMN default_persona TEXT NOT NULL DEFAULT '';
ALTER TABLE projects ADD COLUMN notes TEXT NOT NULL DEFAULT '';
ALTER TABLE projects ADD COLUMN layout TEXT NOT NULL DEFAULT '';
ALTER TABLE projects ADD COLUMN deploy TEXT NOT NULL DEFAULT '';
ALTER TABLE project_nodes ADD COLUMN source TEXT NOT NULL DEFAULT 'manual';

ALTER TABLE tasks ADD COLUMN persona_id TEXT NOT NULL DEFAULT '';

ALTER TABLE nodes ADD COLUMN role TEXT NOT NULL DEFAULT 'dev';
ALTER TABLE nodes ADD COLUMN workspaces TEXT NOT NULL DEFAULT '[]';
ALTER TABLE nodes ADD COLUMN wok TEXT NOT NULL DEFAULT '';

ALTER TABLE runs ADD COLUMN options TEXT NOT NULL DEFAULT '';
ALTER TABLE runs ADD COLUMN persona TEXT NOT NULL DEFAULT '';
ALTER TABLE runs ADD COLUMN setup TEXT NOT NULL DEFAULT '';

ALTER TABLE messages ADD COLUMN context TEXT NOT NULL DEFAULT '';
`,
	// 7: archived projects (0 means active).
	`
ALTER TABLE projects ADD COLUMN archived_at INTEGER NOT NULL DEFAULT 0;
`,
	// 8: project chats (threads scoped to one project).
	`
ALTER TABLE threads ADD COLUMN project_id TEXT NOT NULL DEFAULT '';
CREATE INDEX threads_project ON threads(project_id, updated_at);
`,
	// 9: where each checkout stands against its upstream (multi-machine-sync),
	// and the model providers configured on the page with their API keys.
	`
ALTER TABLE repo_scans ADD COLUMN git TEXT NOT NULL DEFAULT '';
CREATE TABLE model_providers (
  id          TEXT PRIMARY KEY,
  name        TEXT NOT NULL,
  kind        TEXT NOT NULL,
  base_url    TEXT NOT NULL DEFAULT '',
  api_key_env TEXT NOT NULL DEFAULT '',
  models      TEXT NOT NULL DEFAULT '[]',
  created_at  INTEGER NOT NULL,
  updated_at  INTEGER NOT NULL
);
CREATE TABLE model_keys (
  provider_id TEXT PRIMARY KEY,
  api_key     TEXT NOT NULL
);
`,
	// 10: context segments of a thread (long-main-thread).
	`
CREATE TABLE thread_segments (
  thread_id    TEXT NOT NULL,
  segment      INTEGER NOT NULL,
  covers_up_to INTEGER NOT NULL,
  summary      TEXT NOT NULL,
  profile      TEXT NOT NULL DEFAULT '[]',
  reason       TEXT NOT NULL DEFAULT '',
  model        TEXT NOT NULL DEFAULT '',
  input_tokens INTEGER NOT NULL DEFAULT 0,
  event_seq    INTEGER NOT NULL,
  created_at   INTEGER NOT NULL,
  PRIMARY KEY (thread_id, segment)
);
`,
	// 11: files sent with a message.
	`ALTER TABLE messages ADD COLUMN attachments TEXT NOT NULL DEFAULT '';`,
	// 12: MCP servers the supervisor can use (decision 0021).
	`
CREATE TABLE mcp_servers (
  id             TEXT PRIMARY KEY,
  name           TEXT NOT NULL,
  transport      TEXT NOT NULL,
  command        TEXT NOT NULL DEFAULT '',
  args           TEXT NOT NULL DEFAULT '[]',
  url            TEXT NOT NULL DEFAULT '',
  env            TEXT NOT NULL DEFAULT '{}',
  headers        TEXT NOT NULL DEFAULT '{}',
  disabled_tools TEXT NOT NULL DEFAULT '[]',
  enabled        INTEGER NOT NULL DEFAULT 1,
  pending        INTEGER NOT NULL DEFAULT 0,
  source         TEXT NOT NULL DEFAULT 'user',
  note           TEXT NOT NULL DEFAULT '',
  created_at     INTEGER NOT NULL,
  updated_at     INTEGER NOT NULL
);
`,
	// 13: flexible tasks (decision 0022): where a task works, how it is
	// reviewed, where its branch starts and what became of it; git runs,
	// review runs and project consultants; deployed commits; who wrote a
	// consult message.
	`
ALTER TABLE tasks ADD COLUMN place TEXT NOT NULL DEFAULT '';
ALTER TABLE tasks ADD COLUMN review TEXT NOT NULL DEFAULT '';
ALTER TABLE tasks ADD COLUMN on_fail TEXT NOT NULL DEFAULT '';
ALTER TABLE tasks ADD COLUMN base_from TEXT NOT NULL DEFAULT '';
ALTER TABLE tasks ADD COLUMN base_commit TEXT NOT NULL DEFAULT '';
ALTER TABLE tasks ADD COLUMN git_state TEXT NOT NULL DEFAULT '';
ALTER TABLE tasks ADD COLUMN handoff TEXT NOT NULL DEFAULT '';
ALTER TABLE tasks ADD COLUMN deploy_commit TEXT NOT NULL DEFAULT '';
UPDATE tasks SET place = 'worktree', review = 'model', on_fail = 'rework', base_from = 'remote' WHERE kind = 'code';
UPDATE tasks SET place = 'scratch', review = 'model', on_fail = 'rework' WHERE kind = 'general';
UPDATE tasks SET place = 'in_place', review = 'none', on_fail = 'ask' WHERE kind = 'ops';
UPDATE tasks SET git_state = 'pr' WHERE pr_url != '';
UPDATE tasks SET git_state = 'unmerged' WHERE kind = 'code' AND pr_url = '' AND branch != '' AND status = 'done';

ALTER TABLE runs ADD COLUMN base_from TEXT NOT NULL DEFAULT '';
ALTER TABLE runs ADD COLUMN base_commit TEXT NOT NULL DEFAULT '';
ALTER TABLE runs ADD COLUMN git TEXT NOT NULL DEFAULT '';
ALTER TABLE runs ADD COLUMN git_result TEXT NOT NULL DEFAULT '';
ALTER TABLE runs ADD COLUMN project_id TEXT NOT NULL DEFAULT '';
ALTER TABLE runs ADD COLUMN session TEXT NOT NULL DEFAULT '';
ALTER TABLE runs ADD COLUMN resume_session TEXT NOT NULL DEFAULT '';
ALTER TABLE runs ADD COLUMN consult_closed INTEGER NOT NULL DEFAULT 0;
CREATE INDEX runs_consult ON runs(project_id, purpose, created_at);

ALTER TABLE projects ADD COLUMN deployed_commit TEXT NOT NULL DEFAULT '';
ALTER TABLE repo_scans ADD COLUMN heads TEXT NOT NULL DEFAULT '';

ALTER TABLE messages ADD COLUMN source TEXT NOT NULL DEFAULT '';
`,
	// End-to-end review fixes: how a run ended beyond its status.
	`
ALTER TABLE runs ADD COLUMN outcome TEXT NOT NULL DEFAULT '';
ALTER TABLE runs ADD COLUMN error_kind TEXT NOT NULL DEFAULT '';
ALTER TABLE runs ADD COLUMN refused TEXT NOT NULL DEFAULT '';
ALTER TABLE repo_scans ADD COLUMN head_times TEXT NOT NULL DEFAULT '';
ALTER TABLE tasks ADD COLUMN last_agent TEXT NOT NULL DEFAULT '';
ALTER TABLE tasks ADD COLUMN last_node TEXT NOT NULL DEFAULT '';
UPDATE tasks SET
	last_agent = COALESCE((SELECT r.agent FROM runs r WHERE r.task_id = tasks.id AND r.purpose IN ('work', 'rebase') ORDER BY r.created_at DESC LIMIT 1), ''),
	last_node = COALESCE((SELECT r.node_id FROM runs r WHERE r.task_id = tasks.id AND r.purpose IN ('work', 'rebase') ORDER BY r.created_at DESC LIMIT 1), '');
`,
	// Decision 0024: a task's own session settings (model, effort).
	`ALTER TABLE tasks ADD COLUMN options TEXT NOT NULL DEFAULT '';
`,
	// Decision 0025: the short prompt of a run that goes on in the task's
	// earlier agent session.
	`ALTER TABLE runs ADD COLUMN continue_prompt TEXT NOT NULL DEFAULT '';
`,
	// The supervisor's own tool calls, shown under its messages (JSON list
	// of event.ToolNote).
	`ALTER TABLE messages ADD COLUMN tools TEXT NOT NULL DEFAULT '';
`,
	// Approval evidence is separate from the display detail and is replayable.
	`ALTER TABLE approvals ADD COLUMN facts TEXT NOT NULL DEFAULT '';
 ALTER TABLE approvals ADD COLUMN evidence TEXT NOT NULL DEFAULT '';
 CREATE TABLE approval_checks (id TEXT PRIMARY KEY, approval_id TEXT NOT NULL, run_id TEXT NOT NULL, tool TEXT NOT NULL, args_digest TEXT NOT NULL, summary TEXT NOT NULL, result TEXT NOT NULL, created_at INTEGER NOT NULL);
 CREATE INDEX approval_checks_run ON approval_checks(run_id);
`,
	// Topics within a thread (work/specs/chat-topics); messages and tasks
	// belong to one. Events are looked up by task for the conversation
	// between the supervisor and a task's agents.
	`CREATE TABLE topics (
  id         TEXT PRIMARY KEY,
  thread_id  TEXT NOT NULL,
  title      TEXT NOT NULL,
  summary    TEXT NOT NULL DEFAULT '',
  status     TEXT NOT NULL DEFAULT 'open',
  first_seq  INTEGER NOT NULL,
  created_at INTEGER NOT NULL,
  updated_at INTEGER NOT NULL
);
CREATE INDEX topics_thread ON topics(thread_id, updated_at);
ALTER TABLE messages ADD COLUMN topic_id TEXT NOT NULL DEFAULT '';
ALTER TABLE messages ADD COLUMN task_id TEXT NOT NULL DEFAULT '';
CREATE INDEX messages_topic ON messages(thread_id, topic_id, event_seq);
ALTER TABLE tasks ADD COLUMN topic_id TEXT NOT NULL DEFAULT '';
CREATE INDEX events_task ON events(task_id, seq);
`,
	`CREATE TABLE notes (id TEXT PRIMARY KEY, text TEXT NOT NULL, project_id TEXT NOT NULL DEFAULT '', status TEXT NOT NULL DEFAULT 'open', attachments TEXT NOT NULL DEFAULT '', created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL);
CREATE INDEX notes_status ON notes(status, updated_at);
CREATE TABLE note_sends (note_id TEXT NOT NULL, thread_id TEXT NOT NULL, topic_id TEXT NOT NULL, message_id TEXT NOT NULL, at INTEGER NOT NULL);
CREATE INDEX note_sends_note ON note_sends(note_id);
`,
	`ALTER TABLE threads ADD COLUMN parent_thread_id TEXT NOT NULL DEFAULT '';
ALTER TABLE threads ADD COLUMN parent_topic_id TEXT NOT NULL DEFAULT '';
ALTER TABLE threads ADD COLUMN meeting_topic TEXT NOT NULL DEFAULT '';
ALTER TABLE threads ADD COLUMN brief TEXT NOT NULL DEFAULT '';
ALTER TABLE threads ADD COLUMN host TEXT NOT NULL DEFAULT '';
ALTER TABLE threads ADD COLUMN meeting_status TEXT NOT NULL DEFAULT '';
CREATE INDEX threads_parent ON threads(parent_thread_id);
CREATE TABLE minutes (meeting_id TEXT NOT NULL, version INTEGER NOT NULL, content TEXT NOT NULL, status TEXT NOT NULL, message_id TEXT NOT NULL DEFAULT '', created_at INTEGER NOT NULL, posted_at INTEGER NOT NULL DEFAULT 0, PRIMARY KEY(meeting_id,version));
`,
	// Decision 0028: a direct chat records the task status it interrupted,
	// so a chat without changes puts the task back where it was.
	`ALTER TABLE runs ADD COLUMN chat_from TEXT NOT NULL DEFAULT '';
`,
	// Private desktop dispatch inbox, separate from network Node Runs.
	`CREATE TABLE sandbox_dispatches (
 id TEXT PRIMARY KEY, task_id TEXT NOT NULL REFERENCES tasks(id), task_rev INTEGER NOT NULL,
 title TEXT NOT NULL, detail TEXT NOT NULL, project_id TEXT NOT NULL,
 status TEXT NOT NULL CHECK(status IN ('pending','running','cancel_requested','cancelled','ready','failed','interrupted','expired','stale')),
 lease TEXT NOT NULL DEFAULT '', lease_until INTEGER NOT NULL DEFAULT 0,
 changes INTEGER NOT NULL DEFAULT 0,
 created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL, expires_at INTEGER NOT NULL
);
CREATE INDEX sandbox_dispatch_task ON sandbox_dispatches(task_id, created_at DESC);
CREATE INDEX sandbox_dispatch_pending ON sandbox_dispatches(status, created_at);
CREATE UNIQUE INDEX sandbox_dispatch_active_task ON sandbox_dispatches(task_id) WHERE status IN ('pending','running','cancel_requested');
`,
	`CREATE TABLE cloud_work (
 id TEXT PRIMARY KEY, request_id TEXT NOT NULL UNIQUE, request_hash TEXT NOT NULL,
 task_id TEXT NOT NULL REFERENCES tasks(id), task_rev INTEGER NOT NULL, title TEXT NOT NULL, detail TEXT NOT NULL,
 project_id TEXT NOT NULL, base_job_id TEXT NOT NULL, script TEXT NOT NULL, input BLOB NOT NULL,
 status TEXT NOT NULL CHECK(status IN ('queued','running','cancel_requested','cancelled','succeeded','failed','expired','stale','interrupted')),
 lease_hash TEXT NOT NULL DEFAULT '', lease_until INTEGER NOT NULL DEFAULT 0,
 result BLOB, result_hash TEXT NOT NULL DEFAULT '', files INTEGER NOT NULL DEFAULT 0, exit_code INTEGER NOT NULL DEFAULT -1,
 created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL, expires_at INTEGER NOT NULL
);
CREATE INDEX cloud_work_task ON cloud_work(task_id,created_at DESC);
CREATE INDEX cloud_work_queue ON cloud_work(status,created_at);
CREATE UNIQUE INDEX cloud_work_active_task ON cloud_work(task_id) WHERE status IN ('queued','running','cancel_requested');
CREATE UNIQUE INDEX cloud_work_active_worker ON cloud_work((1)) WHERE status IN ('running','cancel_requested');
`,
	`CREATE TABLE cloud_capacity (
 slot INTEGER PRIMARY KEY CHECK (slot=1), managed INTEGER NOT NULL DEFAULT 0 CHECK (managed IN (0,1)),
 generation INTEGER NOT NULL DEFAULT 0, phase TEXT NOT NULL DEFAULT 'off' CHECK (phase IN ('off','starting','online','retiring')),
 reservation TEXT NOT NULL DEFAULT '', boot_hash TEXT NOT NULL DEFAULT '', boot_until INTEGER NOT NULL DEFAULT 0,
 session_hash TEXT NOT NULL DEFAULT '', session_until INTEGER NOT NULL DEFAULT 0, idle_since INTEGER NOT NULL DEFAULT 0,
 worker_seen INTEGER NOT NULL DEFAULT 0
);
INSERT INTO cloud_capacity(slot) VALUES(1);
`,
	`CREATE TABLE external_mcp_codes (
 code_hash TEXT PRIMARY KEY, client_key TEXT NOT NULL, project_id TEXT NOT NULL,
 challenge TEXT NOT NULL, write_draft INTEGER NOT NULL, expires_at INTEGER NOT NULL
);
CREATE TABLE external_mcp_grants (
 id TEXT PRIMARY KEY, client_id TEXT NOT NULL, client_key TEXT NOT NULL, project_id TEXT NOT NULL,
 write_draft INTEGER NOT NULL, access_hash TEXT NOT NULL UNIQUE, refresh_hash TEXT NOT NULL UNIQUE,
 created_at INTEGER NOT NULL, expires_at INTEGER NOT NULL, access_until INTEGER NOT NULL, revoked_at INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE external_mcp_spent_refresh (
 token_hash TEXT PRIMARY KEY, grant_id TEXT NOT NULL REFERENCES external_mcp_grants(id) ON DELETE CASCADE
);
CREATE INDEX external_mcp_refresh_by_grant ON external_mcp_spent_refresh(grant_id);
`,
	`CREATE TABLE auto_work_grants (
  project_id TEXT PRIMARY KEY, directory TEXT NOT NULL, identity TEXT NOT NULL, model TEXT NOT NULL, epoch TEXT NOT NULL,
  since_seq INTEGER NOT NULL
 );
 CREATE TABLE auto_work (
  id TEXT PRIMARY KEY REFERENCES tasks(id), project_id TEXT NOT NULL, thread_id TEXT NOT NULL, topic_id TEXT NOT NULL,
  first_seq INTEGER NOT NULL, goal TEXT NOT NULL, verify TEXT NOT NULL, epoch TEXT NOT NULL, model TEXT NOT NULL,
  state TEXT NOT NULL, reason TEXT NOT NULL DEFAULT '', result BLOB, created_at INTEGER NOT NULL,
  UNIQUE(thread_id,first_seq)
 );
 CREATE INDEX auto_work_queue ON auto_work(state,created_at);
 `,
	// Helper tasks (autopilot-desktop): several per message, any project,
	// dependencies, confirmation for outside material, git delivery. The
	// table is rebuilt to replace UNIQUE(thread_id,first_seq).
	`CREATE TABLE auto_work_next (
  id TEXT PRIMARY KEY REFERENCES tasks(id), project_id TEXT NOT NULL, thread_id TEXT NOT NULL, topic_id TEXT NOT NULL,
  first_seq INTEGER NOT NULL, idx INTEGER NOT NULL DEFAULT 0, title TEXT NOT NULL DEFAULT '', goal TEXT NOT NULL,
  acceptance TEXT NOT NULL DEFAULT '', verify TEXT NOT NULL, kind TEXT NOT NULL DEFAULT 'dev', plan_id TEXT NOT NULL DEFAULT '',
  depends_on TEXT NOT NULL DEFAULT '[]', external INTEGER NOT NULL DEFAULT 0, helper TEXT NOT NULL DEFAULT 'lite',
  epoch TEXT NOT NULL, model TEXT NOT NULL, state TEXT NOT NULL, reason TEXT NOT NULL DEFAULT '', result BLOB,
  branch TEXT NOT NULL DEFAULT '', base TEXT NOT NULL DEFAULT '', delivery TEXT NOT NULL DEFAULT '',
  created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL DEFAULT 0,
  UNIQUE(thread_id,first_seq,idx)
 );
 INSERT INTO auto_work_next(id,project_id,thread_id,topic_id,first_seq,goal,verify,epoch,model,state,reason,result,created_at,updated_at)
  SELECT id,project_id,thread_id,topic_id,first_seq,goal,verify,epoch,model,state,reason,result,created_at,created_at FROM auto_work;
 DROP TABLE auto_work;
 ALTER TABLE auto_work_next RENAME TO auto_work;
 CREATE INDEX auto_work_queue ON auto_work(state,created_at);
 CREATE INDEX auto_work_project ON auto_work(project_id,created_at);
 `,
	// Topics and plans (decision 0034): signals, project topics with a
	// discussion thread and a board card, topic links, plans.
	`CREATE TABLE signals (
  id TEXT PRIMARY KEY, project_id TEXT NOT NULL DEFAULT '', source TEXT NOT NULL DEFAULT 'manual',
  external_id TEXT NOT NULL DEFAULT '', author TEXT NOT NULL DEFAULT '', url TEXT NOT NULL DEFAULT '',
  content TEXT NOT NULL, attachments TEXT NOT NULL DEFAULT '[]', fingerprint TEXT NOT NULL,
  urgent INTEGER NOT NULL DEFAULT 0, status TEXT NOT NULL DEFAULT 'pending', kind TEXT NOT NULL DEFAULT '',
  urgency TEXT NOT NULL DEFAULT '', reason TEXT NOT NULL DEFAULT '', topic_id TEXT NOT NULL DEFAULT '',
  received_seq INTEGER NOT NULL, created_at INTEGER NOT NULL, triaged_at INTEGER NOT NULL DEFAULT 0,
  updated_at INTEGER NOT NULL
 );
 CREATE UNIQUE INDEX signals_fingerprint ON signals(project_id, fingerprint);
 CREATE INDEX signals_status ON signals(status, created_at);
 CREATE INDEX signals_topic ON signals(topic_id);
 ALTER TABLE topics ADD COLUMN project_id TEXT NOT NULL DEFAULT '';
 ALTER TABLE topics ADD COLUMN kind TEXT NOT NULL DEFAULT '';
 ALTER TABLE topics ADD COLUMN stage TEXT NOT NULL DEFAULT '';
 ALTER TABLE topics ADD COLUMN close_reason TEXT NOT NULL DEFAULT '';
 ALTER TABLE topics ADD COLUMN heat INTEGER NOT NULL DEFAULT 0;
 ALTER TABLE topics ADD COLUMN discussion_thread_id TEXT NOT NULL DEFAULT '';
 ALTER TABLE topics ADD COLUMN board TEXT NOT NULL DEFAULT '';
 ALTER TABLE topics ADD COLUMN origin TEXT NOT NULL DEFAULT '';
 CREATE INDEX topics_project ON topics(project_id, updated_at);
 CREATE TABLE topic_links (
  from_id TEXT NOT NULL, to_id TEXT NOT NULL, kind TEXT NOT NULL, created_at INTEGER NOT NULL,
  PRIMARY KEY(from_id, to_id)
 );
 CREATE INDEX topic_links_to ON topic_links(to_id);
 CREATE TABLE plans (
  id TEXT PRIMARY KEY, project_id TEXT NOT NULL, topic_id TEXT NOT NULL, previous_id TEXT NOT NULL DEFAULT '',
  predecessor_id TEXT NOT NULL DEFAULT '', version INTEGER NOT NULL, title TEXT NOT NULL, status TEXT NOT NULL,
  body TEXT NOT NULL, note TEXT NOT NULL DEFAULT '', approved_by TEXT NOT NULL DEFAULT '',
  approved_via TEXT NOT NULL DEFAULT '', approved_seq INTEGER NOT NULL DEFAULT 0, approved_at INTEGER NOT NULL DEFAULT 0,
  reject_reason TEXT NOT NULL DEFAULT '', task_ids TEXT NOT NULL DEFAULT '[]', submitted_at INTEGER NOT NULL DEFAULT 0,
  created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL
 );
 CREATE INDEX plans_project ON plans(project_id, updated_at);
 CREATE INDEX plans_topic ON plans(topic_id);
 CREATE TABLE plan_topics (plan_id TEXT NOT NULL, topic_id TEXT NOT NULL, PRIMARY KEY(plan_id, topic_id));
 CREATE INDEX plan_topics_topic ON plan_topics(topic_id);
 CREATE TABLE plan_comments (
  id TEXT PRIMARY KEY, plan_id TEXT NOT NULL, section TEXT NOT NULL, idx INTEGER NOT NULL DEFAULT 0,
  text TEXT NOT NULL, created_at INTEGER NOT NULL
 );
 CREATE INDEX plan_comments_plan ON plan_comments(plan_id, created_at);
 `,
	// 30: bot chat (decision 0038); the opt-in backfill runs at Hub startup.
	`CREATE TABLE bots (
  id TEXT PRIMARY KEY NOT NULL,
  kind TEXT NOT NULL CHECK(kind IN ('supervisor','lead')),
  project_id TEXT,
  name TEXT NOT NULL, avatar TEXT NOT NULL DEFAULT '{}', persona TEXT NOT NULL DEFAULT '',
  perms TEXT NOT NULL, perm_version INTEGER NOT NULL DEFAULT 1,
  profile_version INTEGER NOT NULL DEFAULT 0,
  created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL,
  archived_at INTEGER NOT NULL DEFAULT 0,
  CHECK((kind='supervisor' AND id='sup' AND project_id IS NULL) OR
        (kind='lead' AND id<>'sup' AND project_id IS NOT NULL AND project_id<>''))
);
CREATE UNIQUE INDEX bots_project ON bots(project_id) WHERE project_id IS NOT NULL;
CREATE INDEX bots_active ON bots(archived_at,id);
CREATE TABLE conversations (
  id TEXT PRIMARY KEY NOT NULL,
  kind TEXT NOT NULL CHECK(kind IN ('main','topic','agent')),
  bot_id TEXT NOT NULL REFERENCES bots(id),
  thread_id TEXT NOT NULL UNIQUE REFERENCES threads(id),
  parent_id TEXT REFERENCES conversations(id), subject_id TEXT,
  created_at INTEGER NOT NULL, last_seq INTEGER NOT NULL DEFAULT 0,
  updated_at INTEGER NOT NULL, archived_at INTEGER NOT NULL DEFAULT 0,
  CHECK((kind='main' AND parent_id IS NULL AND subject_id IS NULL) OR
        (kind<>'main' AND parent_id IS NOT NULL AND subject_id IS NOT NULL))
);
CREATE UNIQUE INDEX conv_main ON conversations(bot_id) WHERE kind='main';
CREATE UNIQUE INDEX conv_subject ON conversations(kind,subject_id) WHERE subject_id IS NOT NULL;
CREATE INDEX conv_list ON conversations(kind,archived_at,last_seq DESC,id);
CREATE INDEX conv_children ON conversations(parent_id,last_seq DESC,id);
CREATE TABLE conversation_members (
  conversation_id TEXT NOT NULL REFERENCES conversations(id),
  participant TEXT NOT NULL, joined_at INTEGER NOT NULL,
  read_seq INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY(conversation_id,participant)
);
CREATE INDEX conv_member_lists ON conversation_members(participant,conversation_id);
CREATE TABLE conversation_legacy_parts (
  conversation_id TEXT NOT NULL REFERENCES conversations(id),
  thread_id TEXT NOT NULL REFERENCES threads(id),
  kind TEXT NOT NULL CHECK(kind IN ('history','meeting','triage')),
  position INTEGER NOT NULL CHECK(position>=0),
  cutoff_seq INTEGER NOT NULL CHECK(cutoff_seq>=0),
  PRIMARY KEY(conversation_id,thread_id), UNIQUE(conversation_id,position), UNIQUE(thread_id)
);
ALTER TABLE messages ADD COLUMN ref_ids TEXT NOT NULL DEFAULT '[]';
ALTER TABLE messages ADD COLUMN original_message_id TEXT REFERENCES messages(id);
ALTER TABLE messages ADD COLUMN bot_reply_id TEXT REFERENCES messages(id);
ALTER TABLE messages ADD COLUMN quote_id TEXT REFERENCES messages(id);
CREATE UNIQUE INDEX messages_handoff_target ON messages(thread_id,original_message_id) WHERE original_message_id IS NOT NULL;
CREATE INDEX messages_original ON messages(original_message_id) WHERE original_message_id IS NOT NULL;
CREATE INDEX messages_quote ON messages(quote_id) WHERE quote_id IS NOT NULL;
CREATE TABLE bot_messages (
  id TEXT PRIMARY KEY NOT NULL REFERENCES messages(id),
  conversation_id TEXT NOT NULL REFERENCES conversations(id),
  message_seq INTEGER NOT NULL UNIQUE, sender TEXT NOT NULL,
  kind TEXT NOT NULL CHECK(kind IN ('chat','info','ask','delegate','report','steer','stop')),
  origin TEXT NOT NULL CHECK(origin IN ('user','bot','agent','system','legacy')),
  about TEXT NOT NULL DEFAULT '[]', flags TEXT NOT NULL DEFAULT '{}',
  urgent INTEGER NOT NULL DEFAULT 0 CHECK(urgent IN (0,1)),
  wait INTEGER NOT NULL DEFAULT 0 CHECK(wait IN (0,1)),
  deadline INTEGER, expires_action TEXT,
  delivery TEXT CHECK(delivery IN ('queue','piggyback','interrupt')),
  handoff_by TEXT REFERENCES bots(id), delegation_id TEXT REFERENCES bot_delegations(id),
  client_key TEXT, request_hash TEXT,
  CHECK(kind<>'ask' OR (deadline IS NOT NULL AND expires_action IS NOT NULL))
);
CREATE INDEX bot_messages_conv ON bot_messages(conversation_id,message_seq DESC);
CREATE INDEX bot_messages_expiry ON bot_messages(deadline,id) WHERE kind='ask';
CREATE UNIQUE INDEX bot_messages_retry ON bot_messages(sender,client_key) WHERE client_key IS NOT NULL;
CREATE TABLE bot_inbox (
  message_id TEXT NOT NULL REFERENCES bot_messages(id),
  recipient TEXT NOT NULL, copy INTEGER NOT NULL DEFAULT 0 CHECK(copy IN (0,1)),
  authority TEXT NOT NULL CHECK(authority IN ('instruction','data')),
  message_seq INTEGER NOT NULL, ready_at INTEGER NOT NULL,
  state TEXT CHECK(state IN ('sending','delivered','read','replied')),
  delivered_at INTEGER, read_at INTEGER, replied_at INTEGER,
  reply_message_id TEXT REFERENCES messages(id), processed_at INTEGER,
  session_lost INTEGER NOT NULL DEFAULT 0 CHECK(session_lost IN (0,1)),
  PRIMARY KEY(message_id,recipient),
  CHECK((copy=1 AND authority='data' AND state IS NULL) OR (copy=0 AND state IS NOT NULL))
);
CREATE INDEX bot_inbox_ready ON bot_inbox(recipient,ready_at,message_seq) WHERE processed_at IS NULL;
CREATE INDEX bot_inbox_unread ON bot_inbox(recipient,message_seq) WHERE copy=0 AND state IN ('sending','delivered');
CREATE TABLE bot_delegations (
  id TEXT PRIMARY KEY NOT NULL, issuer TEXT NOT NULL, assignee TEXT NOT NULL,
  bot_id TEXT NOT NULL REFERENCES bots(id), project_id TEXT NOT NULL,
  message_id TEXT NOT NULL UNIQUE REFERENCES bot_messages(id),
  parent_id TEXT REFERENCES bot_delegations(id),
  source_kind TEXT NOT NULL CHECK(source_kind IN ('user_grant','plan_approved','delegate')),
  source_seq INTEGER NOT NULL REFERENCES events(seq),
  task_index INTEGER CHECK(task_index>=0),
  scope TEXT NOT NULL, revision INTEGER NOT NULL DEFAULT 1,
  expires_at INTEGER NOT NULL, created_at INTEGER NOT NULL,
  closed_at INTEGER NOT NULL DEFAULT 0,
  state TEXT NOT NULL CHECK(state IN ('active','stopped','expired','completed'))
);
CREATE INDEX bot_delegations_active ON bot_delegations(bot_id,state,expires_at,id);
CREATE INDEX bot_delegations_parent ON bot_delegations(parent_id);
CREATE INDEX bot_delegations_source ON bot_delegations(source_seq);
CREATE TABLE bot_turns (
  conversation_id TEXT NOT NULL REFERENCES conversations(id),
  turn_no INTEGER NOT NULL CHECK(turn_no>0), bot_id TEXT NOT NULL REFERENCES bots(id),
  mode TEXT NOT NULL CHECK(mode IN ('chat','triage')),
  inputs TEXT NOT NULL, snapshot TEXT NOT NULL, input_seq INTEGER NOT NULL,
  perm_version INTEGER NOT NULL, binding_version TEXT NOT NULL,
  state TEXT NOT NULL CHECK(state IN ('started','done','stopped','blocked')),
  is_auto INTEGER NOT NULL CHECK(is_auto IN (0,1)), auto_streak INTEGER NOT NULL,
  created_at INTEGER NOT NULL, ended_at INTEGER, reason TEXT NOT NULL DEFAULT '',
  PRIMARY KEY(conversation_id,turn_no)
);
CREATE UNIQUE INDEX bot_one_running_turn ON bot_turns(bot_id) WHERE state='started';
CREATE INDEX bot_turns_latest ON bot_turns(bot_id,input_seq DESC,turn_no DESC);
CREATE TABLE bot_turn_steps (
  conversation_id TEXT NOT NULL, turn_no INTEGER NOT NULL, ordinal INTEGER NOT NULL CHECK(ordinal>=0),
  tool TEXT NOT NULL, args_hash TEXT NOT NULL,
  state TEXT NOT NULL CHECK(state IN ('intended','committed','rejected','uncertain')),
  result TEXT, effect_ref TEXT, created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL,
  PRIMARY KEY(conversation_id,turn_no,ordinal),
  FOREIGN KEY(conversation_id,turn_no) REFERENCES bot_turns(conversation_id,turn_no)
);
CREATE TABLE bot_todos (
  id TEXT PRIMARY KEY NOT NULL, kind TEXT NOT NULL CHECK(kind IN ('plan','ask','blocked_change','access')),
  source_id TEXT NOT NULL, conversation_id TEXT NOT NULL REFERENCES conversations(id),
  message_id TEXT NOT NULL REFERENCES messages(id),
  created_at INTEGER NOT NULL, closed_at INTEGER NOT NULL DEFAULT 0,
  UNIQUE(kind,source_id)
);
CREATE INDEX bot_todos_open ON bot_todos(kind,created_at DESC,id) WHERE closed_at=0;
ALTER TABLE memories ADD COLUMN scope TEXT NOT NULL DEFAULT '';
CREATE INDEX memories_scope_kind ON memories(scope,kind,updated_at DESC);
ALTER TABLE auto_work ADD COLUMN bot_id TEXT REFERENCES bots(id);
ALTER TABLE auto_work ADD COLUMN delegation_id TEXT REFERENCES bot_delegations(id);
ALTER TABLE auto_work ADD COLUMN bot_policy TEXT NOT NULL DEFAULT '{}';
CREATE INDEX auto_work_bot_state ON auto_work(bot_id,state,created_at,id);
CREATE UNIQUE INDEX auto_work_delegation ON auto_work(delegation_id) WHERE delegation_id IS NOT NULL;
ALTER TABLE memories ADD COLUMN scope_explicit INTEGER NOT NULL DEFAULT 0 CHECK(scope_explicit IN (0,1));
`,
	// 31: persistent bot agent sessions, scheduling, and delivery.
	botAgentsSchema,
	// 32: P3 v1.1 delivery journal; v31 projections remain intact.
	botDeliverySchema,
	// 33: durable P3 delivery outcomes and interrupt fences.
	botMessagingSchema,
	// 34: immutable user merge approvals and atomic one-time consumption.
	botMergeApprovalSchema,
	// 35: blocked P3 work todos, with a stable ID and revisioned reason.
	botBlockedWorkSchema,
	// 36: non-authoritative progress observations.
	agentProgressSchema,
	// 37: explicit input binding for candidate re-review.
	`ALTER TABLE auto_work ADD COLUMN review_task_id TEXT NOT NULL DEFAULT '';`,
	// 38: recover project ownership for automatically created topics.
	`UPDATE topics SET project_id=COALESCE(NULLIF(th.project_id,''),b.project_id)
	 FROM threads th LEFT JOIN conversations c ON c.thread_id=th.id LEFT JOIN bots b ON b.id=c.bot_id
	 WHERE topics.thread_id=th.id AND topics.project_id='' AND COALESCE(NULLIF(th.project_id,''),b.project_id,'')<>'';`,
	// 39: terminal per-recipient receipts. Move the child delivery slots
	// first to keep the composite foreign key intact across the rebuild.
	`CREATE TABLE bot_inbox_next (
  message_id TEXT NOT NULL REFERENCES bot_messages(id),
  recipient TEXT NOT NULL, copy INTEGER NOT NULL DEFAULT 0 CHECK(copy IN (0,1)),
  authority TEXT NOT NULL CHECK(authority IN ('instruction','data')),
  message_seq INTEGER NOT NULL, ready_at INTEGER NOT NULL,
  state TEXT CHECK(state IN ('sending','delivered','read','replied','undelivered')),
  delivered_at INTEGER, read_at INTEGER, replied_at INTEGER,
  reply_message_id TEXT REFERENCES messages(id), processed_at INTEGER,
  session_lost INTEGER NOT NULL DEFAULT 0 CHECK(session_lost IN (0,1)),
  reason TEXT NOT NULL DEFAULT '',
  PRIMARY KEY(message_id,recipient),
  CHECK((copy=1 AND authority='data' AND state IS NULL) OR (copy=0 AND state IS NOT NULL)),
  CHECK(CASE WHEN state='undelivered' THEN reason IN ('stopped','expired','session_lost') ELSE reason='' END)
);
INSERT INTO bot_inbox_next SELECT *,'' FROM bot_inbox;
CREATE TABLE bot_agent_deliveries_next (
 message_id TEXT NOT NULL, recipient TEXT NOT NULL,
 agent_id TEXT NOT NULL, turn_no INTEGER NOT NULL,
 request_id TEXT NOT NULL, runtime_epoch INTEGER NOT NULL, incarnation INTEGER NOT NULL,
 delivered_seq INTEGER NOT NULL DEFAULT 0, processed_seq INTEGER NOT NULL DEFAULT 0,
 claim_state TEXT NOT NULL DEFAULT 'claimed' CHECK(claim_state IN ('claimed','uncertain','released','replay')),
 replayed INTEGER NOT NULL DEFAULT 0 CHECK(replayed IN (0,1)),
 PRIMARY KEY(message_id,recipient),
 FOREIGN KEY(message_id,recipient) REFERENCES bot_inbox_next(message_id,recipient),
 FOREIGN KEY(agent_id,turn_no) REFERENCES bot_agent_turns(agent_id,turn_no)
);
INSERT INTO bot_agent_deliveries_next SELECT * FROM bot_agent_deliveries;
DROP TABLE bot_agent_deliveries;
DROP TABLE bot_inbox;
ALTER TABLE bot_inbox_next RENAME TO bot_inbox;
ALTER TABLE bot_agent_deliveries_next RENAME TO bot_agent_deliveries;
CREATE INDEX bot_inbox_ready ON bot_inbox(recipient,ready_at,message_seq) WHERE processed_at IS NULL;
CREATE INDEX bot_inbox_unread ON bot_inbox(recipient,message_seq) WHERE copy=0 AND state IN ('sending','delivered');
CREATE INDEX bot_agent_delivery_turn ON bot_agent_deliveries(agent_id,turn_no);`,
	// 40: durable conflict follow-up identity, indexed in both directions.
	`CREATE UNIQUE INDEX bot_conflict_followup_child ON events(json_extract(payload,'$.followup_task_id'))
	 WHERE type='bot.agent.merge.owner_action' AND actor='user' AND json_extract(payload,'$.action')='resolve_conflict';
	 CREATE UNIQUE INDEX bot_conflict_followup_source ON events(task_id,json_extract(payload,'$.candidate_rev'))
	 WHERE type='bot.agent.merge.owner_action' AND actor='user' AND json_extract(payload,'$.action')='resolve_conflict';`,
	// 41: collaboration sessions and queues; legacy meetings remain intact.
	botCollaborationSchema,
	// 42: persisted runtime identity; profile writes leave it unchanged.
	`ALTER TABLE bots ADD COLUMN driver TEXT NOT NULL DEFAULT 'builtin';`,
	// 43: durable, source-revision-bound bot rework intents.
	botReworkSchema,
}

// Apply a candidate's schema as a single commit. The running Hub never
// observes a partially migrated version, and an error leaves the previous
// schema version and data intact. The first commit can also identify the DB.
func (s *Store) migrate(ctx context.Context, initial *initialSetting) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_version (version INTEGER NOT NULL)`); err != nil {
		return err
	}
	var count int
	var current sql.NullInt64
	if err := tx.QueryRowContext(ctx, `SELECT count(*),min(version) FROM schema_version`).Scan(&count, &current); err != nil {
		return err
	}
	if count > 1 || count == 1 && (!current.Valid || current.Int64 < 0) {
		return fmt.Errorf("database has invalid schema version records")
	}
	if count == 0 {
		if _, err := tx.ExecContext(ctx, `INSERT INTO schema_version(version) VALUES (0)`); err != nil {
			return err
		}
	}
	v := current.Int64
	if v > int64(len(migrations)) {
		return fmt.Errorf("database schema %d is newer than this build (%d)", v, len(migrations))
	}
	if initial != nil && v != 0 {
		return fmt.Errorf("cannot replace the identity of an existing workspace")
	}
	for i := int(v); i < len(migrations); i++ {
		var err error
		if i+1 == botBlockedWorkSchemaVersion {
			err = migrateBotBlockedWork(ctx, tx)
		} else {
			_, err = tx.ExecContext(ctx, migrations[i])
		}
		if err != nil {
			return fmt.Errorf("migration %d: %w", i+1, err)
		}
		if initial != nil && i == 0 {
			if _, err := tx.ExecContext(ctx, `INSERT INTO settings(key,value) VALUES(?,?)`, initial.Key, initial.Value); err != nil {
				return fmt.Errorf("workspace identity: %w", err)
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE schema_version SET version=?`, i+1); err != nil {
			return err
		}
	}
	return tx.Commit()
}
