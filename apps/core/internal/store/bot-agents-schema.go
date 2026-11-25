package store

// v31 keeps the keys, indexes and concurrency constraints relational. The
// remainder of each projection is the internal record written by its event.
const botAgentsSchema = `
ALTER TABLE auto_work ADD COLUMN execution_protocol TEXT NOT NULL DEFAULT '' CHECK(execution_protocol IN ('','p3'));
CREATE INDEX auto_work_protocol_state ON auto_work(execution_protocol,state,created_at,id);

CREATE TABLE bot_agent_copies (
 id TEXT NOT NULL PRIMARY KEY,
 task_id TEXT NOT NULL UNIQUE REFERENCES auto_work(id),
 physical_key TEXT NOT NULL,
 record TEXT NOT NULL CHECK(json_valid(record)),
 state TEXT GENERATED ALWAYS AS (json_extract(record,'$.State')) VIRTUAL NOT NULL,
 mode TEXT GENERATED ALWAYS AS (json_extract(record,'$.Mode')) VIRTUAL NOT NULL
);
CREATE INDEX bot_agent_copy_physical ON bot_agent_copies(physical_key,state);
CREATE TABLE bot_agent_checkpoints (
 seq INTEGER NOT NULL PRIMARY KEY REFERENCES events(seq),
 copy_id TEXT NOT NULL REFERENCES bot_agent_copies(id),
 record TEXT NOT NULL CHECK(json_valid(record))
);
CREATE INDEX bot_agent_checkpoint_latest ON bot_agent_checkpoints(copy_id,seq DESC);

CREATE TABLE bot_work_pools (
 id TEXT NOT NULL PRIMARY KEY,
 source_ref TEXT NOT NULL UNIQUE,
 record TEXT NOT NULL CHECK(json_valid(record))
);
CREATE TABLE bot_work_scheduler (
 pool_id TEXT NOT NULL, priority INTEGER NOT NULL CHECK(priority BETWEEN 0 AND 2),
 bot_id TEXT NOT NULL REFERENCES bots(id),
 PRIMARY KEY(pool_id,priority)
);
CREATE TABLE bot_agent_sessions (
 id TEXT NOT NULL PRIMARY KEY,
 task_id TEXT NOT NULL UNIQUE REFERENCES auto_work(id),
 conversation_id TEXT NOT NULL UNIQUE REFERENCES conversations(id),
 bot_id TEXT NOT NULL REFERENCES bots(id),
 copy_id TEXT NOT NULL UNIQUE REFERENCES bot_agent_copies(id),
 pool_id TEXT NOT NULL REFERENCES bot_work_pools(id),
 record TEXT NOT NULL CHECK(json_valid(record))
);
CREATE INDEX bot_agent_sessions_bot ON bot_agent_sessions(bot_id,id);
CREATE TABLE bot_work_leases (
 id TEXT NOT NULL PRIMARY KEY,
 task_id TEXT REFERENCES auto_work(id),
 agent_id TEXT REFERENCES bot_agent_sessions(id),
 bot_id TEXT REFERENCES bots(id),
 pool_id TEXT NOT NULL REFERENCES bot_work_pools(id),
 record TEXT NOT NULL CHECK(json_valid(record)),
 state TEXT GENERATED ALWAYS AS (json_extract(record,'$.State')) VIRTUAL NOT NULL,
 kind TEXT GENERATED ALWAYS AS (json_extract(record,'$.Kind')) VIRTUAL NOT NULL,
 acquired_seq INTEGER GENERATED ALWAYS AS (json_extract(record,'$.AcquiredSeq')) VIRTUAL NOT NULL
);
CREATE UNIQUE INDEX bot_work_one_lease ON bot_work_leases(task_id) WHERE task_id IS NOT NULL AND state<>'released';
CREATE INDEX bot_work_lease_task ON bot_work_leases(task_id,acquired_seq DESC);
CREATE INDEX bot_work_lease_pool ON bot_work_leases(pool_id,state);
CREATE INDEX bot_work_lease_bot ON bot_work_leases(bot_id,kind,state);
CREATE TABLE bot_work_throttle_observations (
 id TEXT NOT NULL PRIMARY KEY,
 lease_id TEXT NOT NULL REFERENCES bot_work_leases(id),
 record TEXT NOT NULL CHECK(json_valid(record))
);

CREATE TABLE bot_agent_turns (
 agent_id TEXT NOT NULL REFERENCES bot_agent_sessions(id),
 turn_no INTEGER NOT NULL CHECK(turn_no>0),
 intent_key TEXT NOT NULL,
 record TEXT NOT NULL CHECK(json_valid(record)),
 state TEXT GENERATED ALWAYS AS (json_extract(record,'$.State')) VIRTUAL NOT NULL,
 PRIMARY KEY(agent_id,turn_no), UNIQUE(agent_id,intent_key)
);
CREATE UNIQUE INDEX bot_agent_one_prompt ON bot_agent_turns(agent_id) WHERE state IN ('intended','accepted','running','cancelling');
CREATE UNIQUE INDEX bot_agent_one_recovery_prompt ON bot_agent_turns(agent_id,json_extract(record,'$.InterruptionSeq'))
 WHERE json_extract(record,'$.InterruptionSeq')>0;
CREATE TABLE bot_agent_deliveries (
 message_id TEXT NOT NULL, recipient TEXT NOT NULL,
 agent_id TEXT NOT NULL, turn_no INTEGER NOT NULL,
 request_id TEXT NOT NULL, runtime_epoch INTEGER NOT NULL, incarnation INTEGER NOT NULL,
 delivered_seq INTEGER NOT NULL DEFAULT 0, processed_seq INTEGER NOT NULL DEFAULT 0,
 PRIMARY KEY(message_id,recipient),
 FOREIGN KEY(message_id,recipient) REFERENCES bot_inbox(message_id,recipient),
 FOREIGN KEY(agent_id,turn_no) REFERENCES bot_agent_turns(agent_id,turn_no)
);
CREATE INDEX bot_agent_delivery_turn ON bot_agent_deliveries(agent_id,turn_no);
CREATE TABLE bot_agent_delivery_evidence (
 agent_id TEXT NOT NULL REFERENCES bot_agent_sessions(id),
 message_id TEXT NOT NULL REFERENCES bot_messages(id),
 evidence_id TEXT NOT NULL, kind TEXT NOT NULL,
 record TEXT NOT NULL CHECK(json_valid(record)),
 PRIMARY KEY(agent_id,message_id,evidence_id,kind)
);
CREATE TABLE bot_agent_calls (
 agent_id TEXT NOT NULL, request_id TEXT NOT NULL,
 turn_no INTEGER NOT NULL, record TEXT NOT NULL CHECK(json_valid(record)),
 PRIMARY KEY(agent_id,request_id),
 FOREIGN KEY(agent_id,turn_no) REFERENCES bot_agent_turns(agent_id,turn_no)
);
CREATE TABLE bot_agent_asks (
 message_id TEXT NOT NULL PRIMARY KEY REFERENCES bot_messages(id),
 agent_id TEXT NOT NULL REFERENCES bot_agent_sessions(id),
 record TEXT NOT NULL CHECK(json_valid(record)),
 state TEXT GENERATED ALWAYS AS (json_extract(record,'$.State')) VIRTUAL NOT NULL,
 deadline INTEGER GENERATED ALWAYS AS (json_extract(record,'$.Deadline')) VIRTUAL NOT NULL,
 wait INTEGER GENERATED ALWAYS AS (json_extract(record,'$.Wait')) VIRTUAL NOT NULL
);
CREATE UNIQUE INDEX bot_agent_one_waiting_ask ON bot_agent_asks(agent_id) WHERE state='open' AND wait=1;
CREATE INDEX bot_agent_ask_deadline ON bot_agent_asks(state,deadline,message_id);
CREATE INDEX bot_agent_ask_agent ON bot_agent_asks(agent_id,state,deadline,message_id);
CREATE TABLE bot_agent_recoveries (
 agent_id TEXT NOT NULL REFERENCES bot_agent_sessions(id),
 interruption_seq INTEGER NOT NULL REFERENCES events(seq),
 record TEXT NOT NULL CHECK(json_valid(record)),
 state TEXT GENERATED ALWAYS AS (json_extract(record,'$.State')) VIRTUAL NOT NULL,
 PRIMARY KEY(agent_id,interruption_seq)
);
CREATE UNIQUE INDEX bot_agent_one_recovery ON bot_agent_recoveries(agent_id) WHERE state IN ('intended','accepted');

CREATE TABLE bot_merge_entries (
 task_id TEXT NOT NULL REFERENCES auto_work(id),
 candidate_rev INTEGER NOT NULL CHECK(candidate_rev>0),
 project_id TEXT NOT NULL,
 copy_id TEXT NOT NULL REFERENCES bot_agent_copies(id),
 physical_key TEXT NOT NULL,
 record TEXT NOT NULL CHECK(json_valid(record)),
 state TEXT GENERATED ALWAYS AS (json_extract(record,'$.State')) VIRTUAL NOT NULL,
 ready_seq INTEGER GENERATED ALWAYS AS (json_extract(record,'$.ReadySeq')) VIRTUAL NOT NULL,
 rank INTEGER GENERATED ALWAYS AS (json_extract(record,'$.Rank')) VIRTUAL NOT NULL,
 PRIMARY KEY(task_id,candidate_rev)
);
CREATE UNIQUE INDEX bot_merge_one_apply ON bot_merge_entries(physical_key) WHERE state IN ('apply_intended','uncertain');
CREATE UNIQUE INDEX bot_merge_one_project_apply ON bot_merge_entries(project_id) WHERE state IN ('apply_intended','uncertain');
CREATE INDEX bot_merge_project_queue ON bot_merge_entries(project_id,state,ready_seq,task_id);
CREATE TABLE bot_merge_publications (
 task_id TEXT NOT NULL, candidate_rev INTEGER NOT NULL,
 intent_seq INTEGER NOT NULL REFERENCES events(seq),
 evidence_id TEXT NOT NULL, record TEXT NOT NULL CHECK(json_valid(record)),
 PRIMARY KEY(task_id,candidate_rev,intent_seq),
 FOREIGN KEY(task_id,candidate_rev) REFERENCES bot_merge_entries(task_id,candidate_rev)
);
CREATE TABLE bot_scope_warnings (
 id TEXT NOT NULL PRIMARY KEY,
 project_id TEXT NOT NULL,
 task_lo TEXT NOT NULL REFERENCES auto_work(id), task_hi TEXT NOT NULL REFERENCES auto_work(id),
 kind TEXT NOT NULL CHECK(kind IN ('declared_overlap','observed_overlap','merge_conflict')),
 record TEXT NOT NULL CHECK(json_valid(record)),
 active INTEGER GENERATED ALWAYS AS (json_extract(record,'$.Active')) VIRTUAL NOT NULL,
 UNIQUE(project_id,task_lo,task_hi,kind), CHECK(task_lo<=task_hi)
);
CREATE INDEX bot_scope_warnings_project ON bot_scope_warnings(project_id,active,id);
CREATE TABLE bot_agent_summaries (
 conversation_id TEXT NOT NULL REFERENCES conversations(id),
 through_seq INTEGER NOT NULL REFERENCES events(seq),
 record TEXT NOT NULL CHECK(json_valid(record)),
 PRIMARY KEY(conversation_id,through_seq)
);
`
