package store

import (
	"database/sql"
	"errors"
	"fmt"
	"slices"

	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/ids"
	projectkey "github.com/XiaoXianThis/Sous/apps/core/internal/project"
)

const botBackfillWatermark = "bot_chat.backfill_seq"

type botBackfillPayload struct {
	Through int64 `json:"through_seq"`
}

// EnableBotChat is a startup-only opt-in: seed the workspace first, then run
// this before recovering jobs or starting loops. A failed writer transaction
// leaves both the database and the in-process mode unchanged.
func (w *Writer) EnableBotChat() error {
	if w.botChat {
		return nil
	}
	w.botChat = true
	seed := event.New(event.BotBackfilled, event.ActorSystem, "", nil)
	if err := w.ensureBotMain("", "Sous", 0, seed.TS); err != nil {
		return err
	}
	rows, err := w.tx.QueryContext(w.ctx, `SELECT id,name,archived_at FROM projects WHERE id<>? ORDER BY id`, projectkey.MiscID)
	if err != nil {
		return err
	}
	type seedProject struct {
		id, name string
		archived int64
	}
	var projects []seedProject
	if err := collectRows(rows, func(row *sql.Rows) error {
		var p seedProject
		if err := row.Scan(&p.id, &p.name, &p.archived); err != nil {
			return err
		}
		projects = append(projects, p)
		return nil
	}); err != nil {
		return err
	}
	for _, p := range projects {
		if err := w.ensureBotMain(p.id, p.name, p.archived, seed.TS); err != nil {
			return err
		}
	}
	// Projects deleted while the flag was off keep their former bot/history.
	orphans, err := w.orphanBots()
	if err != nil {
		return err
	}
	for _, b := range orphans {
		if err := w.setBotArchived(b, seed.TS, seed.TS); err != nil {
			return err
		}
	}
	if _, err := w.tx.ExecContext(w.ctx, botCollaborationLegacyMembers); err != nil {
		return err
	}

	var through int64
	if err := w.tx.QueryRowContext(w.ctx, `SELECT COALESCE(max(seq),0) FROM events WHERE type NOT GLOB 'bot.*'`).Scan(&through); err != nil {
		return err
	}
	var previous int64
	if err := w.tx.QueryRowContext(w.ctx, `SELECT CAST(value AS INTEGER) FROM settings WHERE key=?`, botBackfillWatermark).Scan(&previous); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	} else if err == nil && previous == through {
		return nil
	}
	if err := w.adoptTopicConversations(seed.TS); err != nil {
		return err
	}
	_, err = w.Append(event.New(event.BotBackfilled, event.ActorSystem, "", botBackfillPayload{Through: through}))
	return err
}

func (w *Writer) orphanBots() ([]Bot, error) {
	rows, err := w.tx.QueryContext(w.ctx, `SELECT `+botCols+` FROM bots b WHERE b.kind='lead' AND b.archived_at=0 AND NOT EXISTS (SELECT 1 FROM projects p WHERE p.id=b.project_id) ORDER BY b.id`)
	if err != nil {
		return nil, err
	}
	var bots []Bot
	err = collectRows(rows, func(row *sql.Rows) error {
		b, err := scanBot(row)
		if err == nil {
			bots = append(bots, b)
		}
		return err
	})
	return bots, err
}

func (w *Writer) syncBotLifecycle(ev event.Event) error {
	var projectID string
	switch ev.Type {
	case event.BotTurnFinished:
		return w.syncCollaborationTurn(ev)
	case event.ProjectPut, event.ProjectDeleted:
		var p event.ProjectPayload
		if err := ev.Decode(&p); err != nil {
			return err
		}
		projectID = p.ProjectID
	case event.ProjectArchived:
		var p event.ProjectArchivedPayload
		if err := ev.Decode(&p); err != nil {
			return err
		}
		projectID = p.ProjectID
	case event.TopicOpened:
		var p event.TopicOpenedPayload
		if err := ev.Decode(&p); err != nil {
			return err
		}
		return w.adoptTopic(p.TopicID, p.ProjectID, p.ThreadID, ev.TS)
	case event.ThreadCompacted:
		c, err := scanConversation(w.tx.QueryRowContext(w.ctx, `SELECT `+conversationCols+` FROM conversations WHERE thread_id=?`, ev.ThreadID))
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		_, err = w.appendBotEvent(event.BotConversationChanged, ev.ThreadID, ev.TS, event.BotConversationChangedPayload{
			ConversationID: c.ID, BotID: c.BotID, ParentID: c.ParentID, LastMessageSeq: c.LastSeq, Reason: "segment",
		})
		return err
	default:
		return nil
	}
	if projectID == "" || projectID == projectkey.MiscID {
		return nil
	}
	var name string
	var archived int64
	err := w.tx.QueryRowContext(w.ctx, `SELECT name,archived_at FROM projects WHERE id=?`, projectID).Scan(&name, &archived)
	if errors.Is(err, sql.ErrNoRows) {
		b, err := botForProject(w.ctx, w.tx, projectID)
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		return w.setBotArchived(b, ev.TS, ev.TS)
	}
	if err != nil {
		return err
	}
	return w.ensureBotMain(projectID, name, archived, ev.TS)
}

func (w *Writer) ensureBotMain(projectID, name string, archived, ts int64) error {
	b, err := botForProject(w.ctx, w.tx, projectID)
	if errors.Is(err, ErrNotFound) {
		id := event.BotSupervisorID
		if projectID != "" {
			id = ids.New()
		}
		if _, err := w.appendBotEvent(event.BotPut, "", ts, event.BotPutPayload{
			BotID: id, ProjectID: projectID, Name: &name, ArchivedAt: &archived,
		}); err != nil {
			return err
		}
		b = Bot{ID: id, ProjectID: projectID}
	} else if err != nil {
		return err
	} else if err := w.setBotArchived(b, archived, ts); err != nil {
		return err
	}
	if _, err := botMainConversation(w.ctx, w.tx, b.ID); !errors.Is(err, ErrNotFound) {
		return err
	}
	threadID := ids.New()
	if _, err := w.appendBotEvent(event.ThreadCreated, threadID, ts, event.ThreadCreatedPayload{
		Title: name, Kind: event.KindBotMain, ProjectID: projectID,
	}); err != nil {
		return err
	}
	_, err = w.appendBotEvent(event.BotConversationPut, threadID, ts, event.BotConversationPutPayload{
		ConversationID: ids.New(), BotID: b.ID, Kind: "main",
	})
	return err
}

func (w *Writer) setBotArchived(b Bot, archived, ts int64) error {
	if b.ArchivedAt == archived || b.ArchivedAt != 0 && archived != 0 {
		return nil
	}
	_, err := w.appendBotEvent(event.BotPut, "", ts, event.BotPutPayload{BotID: b.ID, ProjectID: b.ProjectID, ArchivedAt: &archived})
	return err
}

func (w *Writer) adoptTopicConversations(ts int64) error {
	rows, err := w.tx.QueryContext(w.ctx, `SELECT t.id,t.project_id,t.discussion_thread_id FROM topics t
	 JOIN threads th ON th.id=t.discussion_thread_id WHERE t.discussion_thread_id<>''
	 AND NOT EXISTS(SELECT 1 FROM conversations c WHERE c.thread_id=th.id) ORDER BY th.created_at,th.id`)
	if err != nil {
		return err
	}
	var topics [][3]string
	if err := collectRows(rows, func(row *sql.Rows) error {
		var t [3]string
		if err := row.Scan(&t[0], &t[1], &t[2]); err != nil {
			return err
		}
		topics = append(topics, t)
		return nil
	}); err != nil {
		return err
	}
	for _, t := range topics {
		if err := w.adoptTopic(t[0], t[1], t[2], ts); err != nil {
			return err
		}
	}
	return nil
}

func (w *Writer) adoptTopic(topicID, projectID, threadID string, ts int64) error {
	if projectID == projectkey.MiscID {
		projectID = ""
	}
	b, err := botForProject(w.ctx, w.tx, projectID)
	if errors.Is(err, ErrNotFound) {
		// Never expose a deleted/unknown project's discussion to another bot.
		return nil
	}
	if err != nil {
		return err
	}
	main, err := botMainConversation(w.ctx, w.tx, b.ID)
	if err != nil {
		return err
	}
	_, err = w.appendBotEvent(event.BotConversationPut, threadID, ts, event.BotConversationPutPayload{
		ConversationID: ids.New(), BotID: b.ID, Kind: "topic", ParentID: main.ID, SubjectID: topicID,
	})
	return err
}

func (w *Writer) appendBotEvent(typ event.Type, threadID string, ts int64, payload any) (event.Event, error) {
	ev := event.New(typ, event.ActorSystem, threadID, payload)
	ev.TS = ts
	return w.Append(ev)
}

func backfillBotChat(w *Writer, ev event.Event) error {
	var p botBackfillPayload
	if err := ev.Decode(&p); err != nil {
		return err
	}
	if p.Through < 0 || p.Through >= ev.Seq {
		return fmt.Errorf("invalid bot backfill watermark")
	}
	// Prefer the thread's own project. A meeting without one can inherit it
	// from a persisted parent topic or thread, but not from its text/title.
	rows, err := w.tx.QueryContext(w.ctx, `SELECT c.id,t.id,
	 CASE t.kind WHEN 'meeting' THEN 'meeting' WHEN 'triage' THEN 'triage' ELSE 'history' END,
	 COALESCE((SELECT max(m.event_seq) FROM messages m WHERE m.thread_id=t.id AND m.event_seq<=?),0),
	 COALESCE(l.position,-1)
	 FROM threads t LEFT JOIN threads parent ON parent.id=t.parent_thread_id
	 LEFT JOIN topics tp ON tp.id=t.parent_topic_id
	 JOIN bots b ON COALESCE(b.project_id,'')=COALESCE(NULLIF(NULLIF(COALESCE(NULLIF(t.project_id,''),
	 CASE WHEN t.kind='meeting' THEN COALESCE(NULLIF(tp.project_id,''),NULLIF(parent.project_id,'')) END,''),?),''),'')
	 JOIN conversations c ON c.bot_id=b.id AND c.kind='main'
	 LEFT JOIN conversation_legacy_parts l ON l.thread_id=t.id
	 WHERE t.kind NOT IN ('bot-main','bot-agent','topic') AND NOT EXISTS(SELECT 1 FROM conversations x WHERE x.thread_id=t.id)
	 AND (l.conversation_id IS NULL OR l.conversation_id=c.id)
	 ORDER BY c.id,t.created_at,t.id`, p.Through, projectkey.MiscID)
	if err != nil {
		return err
	}
	type legacy struct {
		conv, thread, kind string
		cutoff, position   int64
	}
	var parts []legacy
	if err := collectRows(rows, func(row *sql.Rows) error {
		var l legacy
		if err := row.Scan(&l.conv, &l.thread, &l.kind, &l.cutoff, &l.position); err != nil {
			return err
		}
		parts = append(parts, l)
		return nil
	}); err != nil {
		return err
	}
	for len(parts) > 0 {
		end := len(parts)
		if i := slices.IndexFunc(parts, func(l legacy) bool { return l.conv != parts[0].conv }); i >= 0 {
			end = i
		}
		group := parts[:end]
		// Move existing positions out of the target range before reordering.
		// No row or old cutoff gets deleted, including on a guarded rerun.
		moved := false
		for i, l := range group {
			moved = moved || l.position >= 0 && l.position != int64(i)
		}
		if moved {
			var offset int64
			if err := w.tx.QueryRowContext(w.ctx, `SELECT COALESCE(max(position),0)+? FROM conversation_legacy_parts WHERE conversation_id=?`, end+1, group[0].conv).Scan(&offset); err != nil {
				return err
			}
			if _, err := w.tx.ExecContext(w.ctx, `UPDATE conversation_legacy_parts SET position=position+? WHERE conversation_id=?`, offset, group[0].conv); err != nil {
				return err
			}
		}
		var last int64
		for i, l := range group {
			if l.kind != "triage" {
				last = max(last, l.cutoff)
			}
			if _, err := w.tx.ExecContext(w.ctx, `INSERT INTO conversation_legacy_parts(conversation_id,thread_id,kind,position,cutoff_seq) VALUES(?,?,?,?,?)
			 ON CONFLICT(conversation_id,thread_id) DO UPDATE SET position=excluded.position, cutoff_seq=max(cutoff_seq,excluded.cutoff_seq)`,
				l.conv, l.thread, l.kind, i, l.cutoff); err != nil {
				return err
			}
		}
		if _, err := w.tx.ExecContext(w.ctx, `UPDATE conversations SET last_seq=max(last_seq,?) WHERE id=?`, last, group[0].conv); err != nil {
			return err
		}
		parts = parts[end:]
	}
	if _, err := w.tx.ExecContext(w.ctx, `UPDATE memories AS m SET scope=COALESCE((
	 SELECT t.project_id FROM events e JOIN threads t ON t.id=e.thread_id JOIN bots b ON b.project_id=t.project_id
	 WHERE e.seq=m.source_event AND e.type='memory.put'),'') WHERE scope_explicit=0 AND source_event<=?`, p.Through); err != nil {
		return err
	}
	if _, err := w.tx.ExecContext(w.ctx, `UPDATE auto_work AS a SET bot_id=(
	 SELECT b.id FROM bots b WHERE COALESCE(b.project_id,'')=CASE WHEN a.project_id=? THEN '' ELSE a.project_id END
	 ) WHERE a.bot_id IS NULL AND a.delegation_id IS NULL`, projectkey.MiscID); err != nil {
		return err
	}
	_, err = w.tx.ExecContext(w.ctx, `INSERT INTO settings(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, botBackfillWatermark, p.Through)
	return err
}

func collectRows(rows *sql.Rows, collect func(*sql.Rows) error) error {
	defer rows.Close()
	for rows.Next() {
		if err := collect(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}
