package store

const botMessagingSchema = `
ALTER TABLE bot_agent_deliveries ADD COLUMN claim_state TEXT NOT NULL DEFAULT 'claimed'
 CHECK(claim_state IN ('claimed','uncertain','released','replay'));
ALTER TABLE bot_agent_deliveries ADD COLUMN replayed INTEGER NOT NULL DEFAULT 0 CHECK(replayed IN (0,1));
CREATE TABLE bot_agent_interrupts (
 agent_id TEXT NOT NULL, turn_no INTEGER NOT NULL,
 record TEXT NOT NULL CHECK(json_valid(record)),
 state TEXT GENERATED ALWAYS AS (json_extract(record,'$.State')) VIRTUAL NOT NULL,
 PRIMARY KEY(agent_id,turn_no),
 FOREIGN KEY(agent_id,turn_no) REFERENCES bot_agent_turns(agent_id,turn_no)
);
CREATE UNIQUE INDEX bot_agent_one_interrupt ON bot_agent_interrupts(agent_id) WHERE state IN ('intended','uncertain');
`
