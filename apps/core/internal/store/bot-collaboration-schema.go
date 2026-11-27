package store

const botCollaborationSchema = `
CREATE TABLE bot_collaborations (
 id TEXT PRIMARY KEY, topic TEXT NOT NULL, started_at INTEGER NOT NULL,
 ended_at INTEGER, legacy_thread_id TEXT UNIQUE REFERENCES threads(id),
 stop_reason TEXT NOT NULL DEFAULT '', rounds INTEGER NOT NULL DEFAULT 0,
 no_progress INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE bot_collaboration_members (
 collaboration_id TEXT NOT NULL REFERENCES bot_collaborations(id),
 bot_id TEXT NOT NULL REFERENCES bots(id), PRIMARY KEY(collaboration_id, bot_id)
);
CREATE INDEX bot_collaboration_member_lookup ON bot_collaboration_members(bot_id,collaboration_id);
CREATE TABLE bot_collaboration_messages (
 id TEXT PRIMARY KEY, seq INTEGER NOT NULL UNIQUE REFERENCES events(seq),
 collaboration_id TEXT NOT NULL REFERENCES bot_collaborations(id),
 sender TEXT NOT NULL REFERENCES bots(id), recipient TEXT NOT NULL REFERENCES bots(id),
 intent TEXT NOT NULL CHECK(intent IN ('tell','ask')),
 priority TEXT NOT NULL CHECK(priority IN ('interrupt','normal','low')),
 body TEXT NOT NULL, summary TEXT NOT NULL, digest TEXT NOT NULL,
 created_at INTEGER NOT NULL, expires_at INTEGER NOT NULL,
 supersedes TEXT NOT NULL, merge_key TEXT NOT NULL,
 state TEXT NOT NULL CHECK(state IN ('pending','claimed','expired','superseded','dropped','closed')),
 reported INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX bot_collaboration_thread ON bot_collaboration_messages(collaboration_id,seq);
CREATE INDEX bot_collaboration_queue ON bot_collaboration_messages(recipient,seq) WHERE state='pending' OR reported=0;
CREATE INDEX bot_collaboration_digest ON bot_collaboration_messages(collaboration_id,sender,recipient,digest,expires_at);
CREATE TABLE bot_collaboration_turns (
 id TEXT PRIMARY KEY, collaboration_id TEXT NOT NULL REFERENCES bot_collaborations(id),
 bot_id TEXT NOT NULL REFERENCES bots(id), started_at INTEGER NOT NULL,
 finished_at INTEGER, digest TEXT NOT NULL DEFAULT ''
);
CREATE INDEX bot_collaboration_turn_budget ON bot_collaboration_turns(bot_id,started_at);
CREATE UNIQUE INDEX bot_collaboration_one_turn ON bot_collaboration_turns(collaboration_id) WHERE finished_at IS NULL;
CREATE TABLE bot_collaboration_questions (
 source_id TEXT PRIMARY KEY, conversation_id TEXT NOT NULL REFERENCES conversations(id),
 collaboration_id TEXT REFERENCES bot_collaborations(id), owner_bot TEXT NOT NULL REFERENCES bots(id),
 holder TEXT NOT NULL, sender TEXT NOT NULL, deadline INTEGER, state TEXT NOT NULL DEFAULT 'open',
 user_message_id TEXT, created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL
);
CREATE INDEX bot_collaboration_due_questions ON bot_collaboration_questions(deadline) WHERE state='open';
CREATE TABLE bot_collaboration_subscriptions (
 bot_id TEXT NOT NULL REFERENCES bots(id), task_id TEXT NOT NULL REFERENCES tasks(id),
 fulfilled_at INTEGER, PRIMARY KEY(bot_id, task_id)
);
CREATE INDEX bot_collaboration_subscriptions_waiting ON bot_collaboration_subscriptions(task_id) WHERE fulfilled_at IS NULL;
INSERT INTO bot_collaborations(id,topic,started_at,ended_at,legacy_thread_id,stop_reason)
 SELECT 'legacy-meeting:'||id,COALESCE(NULLIF(meeting_topic,''),title),created_at,updated_at,id,'legacy_meeting'
 FROM threads WHERE kind='meeting';`
