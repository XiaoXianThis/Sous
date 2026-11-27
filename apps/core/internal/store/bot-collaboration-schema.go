package store

const botCollaborationSchema = `
CREATE TABLE bot_collaborations (
 id TEXT PRIMARY KEY, topic TEXT NOT NULL, started_at INTEGER NOT NULL,
 ended_at INTEGER, legacy_thread_id TEXT UNIQUE REFERENCES threads(id),
 stop_reason TEXT NOT NULL DEFAULT '', rounds INTEGER NOT NULL DEFAULT 0,
 no_progress INTEGER NOT NULL DEFAULT 0, pause_until INTEGER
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
CREATE INDEX bot_turns_auto_hourly_budget ON bot_turns(bot_id,created_at) WHERE is_auto=1;
CREATE VIEW bot_auto_hourly_turns AS
 SELECT bot_id,started_at FROM bot_collaboration_turns
 UNION ALL SELECT t.bot_id,t.created_at FROM bot_turns t WHERE t.is_auto=1 AND NOT EXISTS (
 SELECT 1 FROM bot_collaboration_turns c WHERE c.id=t.conversation_id||'/'||t.turn_no);
CREATE UNIQUE INDEX bot_collaboration_one_turn ON bot_collaboration_turns(collaboration_id) WHERE finished_at IS NULL;
CREATE TABLE bot_collaboration_questions (
 source_id TEXT PRIMARY KEY, conversation_id TEXT NOT NULL REFERENCES conversations(id),
 collaboration_id TEXT REFERENCES bot_collaborations(id), owner_bot TEXT NOT NULL REFERENCES bots(id),
 holder TEXT NOT NULL, sender TEXT NOT NULL, deadline INTEGER, state TEXT NOT NULL DEFAULT 'open',
 user_message_id TEXT, created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL
);
CREATE UNIQUE INDEX bot_collaboration_user_question ON bot_collaboration_questions(user_message_id) WHERE user_message_id IS NOT NULL;
CREATE INDEX bot_collaboration_due_questions ON bot_collaboration_questions(deadline) WHERE state='open';
CREATE TABLE bot_collaboration_subscriptions (
 bot_id TEXT NOT NULL REFERENCES bots(id), task_id TEXT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
 fulfilled_at INTEGER, PRIMARY KEY(bot_id, task_id)
);
CREATE INDEX bot_collaboration_subscriptions_waiting ON bot_collaboration_subscriptions(task_id) WHERE fulfilled_at IS NULL;
INSERT INTO bot_collaborations(id,topic,started_at,ended_at,legacy_thread_id,stop_reason)
 SELECT 'legacy-meeting:'||id,COALESCE(NULLIF(meeting_topic,''),title),created_at,updated_at,id,'legacy_meeting'
 FROM threads WHERE kind='meeting';` + botCollaborationLegacyMembers

const botCollaborationLegacyMembers = `
INSERT OR IGNORE INTO bot_collaboration_members(collaboration_id,bot_id)
 SELECT c.id,b.id FROM bot_collaborations c JOIN threads t ON t.id=c.legacy_thread_id
 LEFT JOIN threads p ON p.id=t.parent_thread_id JOIN bots b ON b.kind='lead' AND b.archived_at=0
 WHERE (t.project_id!='' AND b.project_id=t.project_id) OR (p.project_id!='' AND b.project_id=p.project_id)
 OR EXISTS(SELECT 1 FROM conversation_legacy_parts h JOIN conversations v ON v.id=h.conversation_id
 WHERE h.thread_id=t.id AND h.kind='meeting' AND v.bot_id=b.id);`
