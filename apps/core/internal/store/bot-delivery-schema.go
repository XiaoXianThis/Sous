package store

const botDeliverySchema = `
CREATE TABLE bot_merge_manual_intents (
 id TEXT NOT NULL PRIMARY KEY,
 task_id TEXT NOT NULL,
 candidate_rev INTEGER NOT NULL,
 record TEXT NOT NULL CHECK(json_valid(record)),
 FOREIGN KEY(task_id,candidate_rev) REFERENCES bot_merge_entries(task_id,candidate_rev)
);
CREATE INDEX bot_merge_manual_candidate ON bot_merge_manual_intents(task_id,candidate_rev);
CREATE TABLE bot_merge_order_steps (
 project_id TEXT NOT NULL REFERENCES projects(id),
 bot_id TEXT NOT NULL REFERENCES bots(id),
 step_key TEXT NOT NULL,
 record TEXT NOT NULL CHECK(json_valid(record)),
 PRIMARY KEY(project_id,bot_id,step_key)
);
CREATE TABLE bot_merge_agent_notices (
 task_id TEXT NOT NULL,
 candidate_rev INTEGER NOT NULL,
 agent_id TEXT NOT NULL REFERENCES bot_agent_sessions(id),
 message_id TEXT NOT NULL UNIQUE REFERENCES bot_messages(id),
 PRIMARY KEY(task_id,candidate_rev,agent_id),
 FOREIGN KEY(task_id,candidate_rev) REFERENCES bot_merge_entries(task_id,candidate_rev)
);
CREATE INDEX bot_merge_entries_copy ON bot_merge_entries(copy_id,candidate_rev);
CREATE INDEX bot_agent_copies_agent ON bot_agent_copies(json_extract(record,'$.AgentID'));
`
