package store

import (
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
)

func v34TodoDatabase(t *testing.T, path string) *sql.DB {
	t.Helper()
	db := v30AgentDatabase(t, path)
	for i := botSchemaVersion; i < botMergeApprovalSchemaVersion; i++ {
		if _, err := db.Exec(migrations[i]); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec(`UPDATE schema_version SET version=34;
 INSERT INTO threads(id,title,kind,created_at,updated_at) VALUES('main','Old todos','main',1,1);
 INSERT INTO bots(id,kind,name,perms,created_at,updated_at) VALUES('sup','supervisor','Owner','{}',1,1);
 INSERT INTO conversations(id,kind,bot_id,thread_id,created_at,updated_at) VALUES('c','main','sup','main',1,1);
 INSERT INTO messages(id,thread_id,role,content,event_seq,created_at) VALUES('m','main','assistant','todo',1,1);
 INSERT INTO bot_todos(id,kind,source_id,conversation_id,message_id,created_at,closed_at) VALUES
 ('p','plan','plan-main','c','m',1,0),('a','ask','ask-main','c','m',2,0),
 ('b','blocked_change','work-main','c','m',3,0),('x','access','access-main','c','m',4,5);
 CREATE INDEX fixture_todo_source ON bot_todos(source_id);
 CREATE TABLE fixture_todo_log(id TEXT);
 CREATE TRIGGER fixture_todo_closed AFTER UPDATE OF closed_at ON bot_todos
 BEGIN INSERT INTO fixture_todo_log(id) VALUES(new.id); END;`); err != nil {
		t.Fatal(err)
	}
	return db
}

func v35TodoBackups(t *testing.T, path string) []string {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(filepath.Dir(path), "hub-pre-v35-*", "hub.db"))
	if err != nil {
		t.Fatal(err)
	}
	return paths
}

func TestBotBlockedWorkV35PreservesTodosAndSchemaObjects(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hub.db")
	if err := v34TodoDatabase(t, path).Close(); err != nil {
		t.Fatal(err)
	}
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := t.Context()
	if v, err := backupVersion(ctx, st.db); err != nil || v != botBlockedWorkSchemaVersion || st.BotAgentsEnabled() {
		t.Fatalf("upgrade version or opt-in: %d %v", v, err)
	}
	paths := v35TodoBackups(t, path)
	if len(paths) != 1 {
		t.Fatalf("pre-v35 backup: %v", paths)
	}
	if err := verifyBotBackup(ctx, paths[0], botMergeApprovalSchemaVersion, map[string]string{"workspace.local_identity": "local-v1"}); err != nil {
		t.Fatal(err)
	}
	var size, indexes, triggerRuns int
	if err := st.db.QueryRow(`SELECT (SELECT count(*) FROM bot_todos WHERE reason_code='' AND revision=0),
 (SELECT count(*) FROM sqlite_schema WHERE tbl_name='bot_todos' AND name IN ('bot_todos_open','fixture_todo_source')),
 (SELECT count(*) FROM fixture_todo_log)`).Scan(&size, &indexes, &triggerRuns); err != nil || size != 4 || indexes != 2 || triggerRuns != 0 {
		t.Fatalf("rows=%d indexes=%d trigger runs=%d: %v", size, indexes, triggerRuns, err)
	}
	var preserved int
	if err := st.db.QueryRow(`SELECT count(*) FROM bot_todos WHERE conversation_id='c' AND message_id='m' AND (
 (rowid=1 AND id='p' AND kind='plan' AND source_id='plan-main' AND created_at=1 AND closed_at=0) OR
 (rowid=2 AND id='a' AND kind='ask' AND source_id='ask-main' AND created_at=2 AND closed_at=0) OR
 (rowid=3 AND id='b' AND kind='blocked_change' AND source_id='work-main' AND created_at=3 AND closed_at=0) OR
 (rowid=4 AND id='x' AND kind='access' AND source_id='access-main' AND created_at=4 AND closed_at=5))`).Scan(&preserved); err != nil || preserved != 4 {
		t.Fatalf("legacy todo rows changed: preserved %d of 4: %v", preserved, err)
	}
	if _, err = st.db.Exec(`INSERT INTO bot_todos(id,kind,source_id,conversation_id,message_id,created_at)
 VALUES('bad','invalid_kind','bad','c','m',1)`); err == nil || !strings.Contains(err.Error(), "CHECK constraint failed") {
		t.Fatalf("invalid kind accepted or failed for the wrong reason: %v", err)
	}
	botWrite(t, st, func(w *Writer) error { return w.EnableBotChat() })
	for _, p := range []event.BotTodoChangedPayload{
		{TodoID: "p", Kind: "plan", SourceID: "plan-main"}, {TodoID: "a", Kind: "ask", SourceID: "ask-main"},
		{TodoID: "b", Kind: "blocked_change", SourceID: "work-main"}, {TodoID: "x", Kind: "access", SourceID: "access-main"},
	} {
		p.ConversationID, p.MessageID, p.Action = "c", "m", "upsert"
		botWrite(t, st, func(w *Writer) error {
			_, err := w.Append(event.New(event.BotTodoChanged, event.ActorSystem, "", p))
			return err
		})
		got, err := st.BotTodos(ctx, p.Kind, "sup", 20)
		if err != nil || len(got) != 1 || got[0].ID != p.TodoID || got[0].SourceID != p.SourceID || got[0].ReasonCode != "" || got[0].Revision != 0 {
			t.Fatalf("legacy %s upsert changed: %+v %v", p.Kind, got, err)
		}
		p.Action = "remove"
		botWrite(t, st, func(w *Writer) error {
			_, err := w.Append(event.New(event.BotTodoChanged, event.ActorSystem, "", p))
			return err
		})
		if got, err := st.BotTodos(ctx, p.Kind, "sup", 20); err != nil || len(got) != 0 {
			t.Fatalf("legacy %s remove changed: %+v %v", p.Kind, got, err)
		}
	}
	if err := st.db.QueryRow(`SELECT count(*) FROM fixture_todo_log`).Scan(&triggerRuns); err != nil || triggerRuns != 8 {
		t.Fatalf("preserved trigger recorded %d updates: %v", triggerRuns, err)
	}
}

func TestBotBlockedWorkV35FailureLeavesV34Intact(t *testing.T) {
	for _, c := range []struct {
		name, sabotage, failure string
		backups                 int
	}{
		{"backup", `ALTER TABLE settings RENAME TO old_settings`, "pre-v35 backup", 0},
		// Fail after the table rebuild, while stamping the new version.
		{"schema", `CREATE TRIGGER keep_v34 BEFORE UPDATE ON schema_version
 BEGIN SELECT RAISE(ABORT,'fixture refuses version stamp'); END`, "fixture refuses version stamp", 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "hub.db")
			db := v34TodoDatabase(t, path)
			if _, err := db.Exec(c.sabotage); err != nil {
				t.Fatal(err)
			}
			if st, err := Open(path); err == nil || !strings.Contains(err.Error(), c.failure) {
				if st != nil {
					st.Close()
				}
				t.Fatalf("want %q failure, got %v", c.failure, err)
			}
			if v, err := backupVersion(t.Context(), db); err != nil || v != botMergeApprovalSchemaVersion {
				t.Fatalf("failed upgrade left version %d: %v", v, err)
			}
			var todos, newCols, oldObjects int
			if err := db.QueryRow(`SELECT (SELECT count(*) FROM bot_todos),
 (SELECT count(*) FROM pragma_table_info('bot_todos') WHERE name IN ('reason_code','revision')),
 (SELECT count(*) FROM sqlite_schema WHERE tbl_name='bot_todos' AND name IN ('bot_todos_open','fixture_todo_closed','fixture_todo_source'))`).Scan(&todos, &newCols, &oldObjects); err != nil || todos != 4 || newCols != 0 || oldObjects != 3 {
				t.Fatalf("failed upgrade changed v34: todos=%d new columns=%d old objects=%d: %v", todos, newCols, oldObjects, err)
			}
			if paths := v35TodoBackups(t, path); len(paths) != c.backups {
				t.Fatalf("wrong backup disposition after failure: %v", paths)
			}
		})
	}
}

func TestBlockedWorkTextUnknownCode(t *testing.T) {
	const want = "助手工作已暂停，已保留现场，请人工检查。"
	if got := BlockedWorkText("unrecognized_block_code"); got != want {
		t.Fatalf("fallback = %q, want %q", got, want)
	}
}

func TestBotBlockedWorkTodoRevisesAndCloses(t *testing.T) {
	f := newAgentStoreFixture(t)
	a := f.task(t, "p", "pending", true) // No agent session, copy or lease is needed.
	legacy := f.task(t, "p", "legacy", false)
	ctx := t.Context()
	setState := func(w *Writer, id, state string) error {
		// Stand in for C's task state transition in the same writer.
		return w.agentExec(`UPDATE auto_work SET state=? WHERE id=?`, state, id)
	}
	var first BotTodo
	botWrite(t, f.st, func(w *Writer) error {
		for _, attempt := range []struct{ id, code string }{{a.TaskID, "detached_head"}, {a.TaskID, "arbitrary text"}} {
			if _, err := w.PutBlockedWorkTodo(attempt.id, attempt.code); !errors.Is(err, ErrBotConflict) {
				t.Fatalf("invalid state or code not rejected: %v", err)
			}
		}
		if err := setState(w, legacy.TaskID, "blocked"); err != nil {
			return err
		}
		if _, err := w.PutBlockedWorkTodo(legacy.TaskID, "binding_changed"); !errors.Is(err, ErrBotConflict) {
			t.Fatalf("P2 task got a blocked_work todo: %v", err)
		}
		if err := setState(w, a.TaskID, "blocked"); err != nil {
			return err
		}
		var err error
		first, err = w.PutBlockedWorkTodo(a.TaskID, "detached_head")
		return err
	})
	if first.SourceID != a.TaskID || first.BotID != a.BotID || first.Revision != 1 || first.ReasonCode != "detached_head" || first.MessageID == "" {
		t.Fatalf("bad first todo: %+v", first)
	}
	oldMessage, err := f.st.ResolveMessage(ctx, first.ConversationID, first.MessageID)
	if err != nil || oldMessage.Content != blockedWorkText(first.ReasonCode) {
		t.Fatalf("bad anchor: %+v %v", oldMessage, err)
	}
	var second BotTodo
	evs := botWrite(t, f.st, func(w *Writer) error {
		if err := w.CloseBlockedWorkTodo(a.TaskID); !errors.Is(err, ErrBotConflict) {
			t.Fatalf("closed a still-blocked task: %v", err)
		}
		var err error
		second, err = w.PutBlockedWorkTodo(a.TaskID, "unreported_changes")
		return err
	})
	var changedCount int
	if err := f.st.db.QueryRow(`SELECT count(*) FROM events WHERE type=? AND json_extract(payload,'$.todo_id')=?`, event.BotTodoChanged, first.ID).Scan(&changedCount); err != nil || changedCount != 2 {
		t.Fatalf("failed close persisted an event: got %d todo changes: %v", changedCount, err)
	}
	if second.ID != first.ID || second.Revision != 2 || second.MessageID == first.MessageID || second.ReasonCode != "unreported_changes" {
		t.Fatalf("new observation did not revise the same todo: %+v -> %+v", first, second)
	}
	var changed event.BotTodoChangedPayload
	last := evs[len(evs)-1]
	if err := last.Decode(&changed); err != nil || last.Type != event.BotTodoChanged || changed.Action != "upsert" || changed.Revision != 2 || changed.ReasonCode != second.ReasonCode {
		t.Fatalf("public upsert: %+v %v", changed, err)
	}
	if got, err := f.st.BotTodos(ctx, blockedWorkTodoKind, a.BotID, 10); err != nil || len(got) != 1 || got[0] != second {
		t.Fatalf("updated todo not unique: %+v %v", got, err)
	}
	if got, err := f.st.ResolveMessage(ctx, first.ConversationID, first.MessageID); err != nil || got.Content != oldMessage.Content {
		t.Fatalf("old anchor was changed: %+v %v", got, err)
	}
	closed := botWrite(t, f.st, func(w *Writer) error {
		if err := setState(w, a.TaskID, "cancelled"); err != nil {
			return err
		}
		if err := w.CloseBlockedWorkTodo(a.TaskID); err != nil {
			return err
		}
		return w.CloseBlockedWorkTodo(a.TaskID)
	})
	changed = event.BotTodoChangedPayload{}
	if len(closed) != 1 || closed[0].Decode(&changed) != nil || changed.Action != "remove" || changed.ReasonCode != "" || changed.Revision != 2 {
		t.Fatalf("public close: events=%+v payload=%+v", closed, changed)
	}
	if got, err := f.st.BotTodos(ctx, blockedWorkTodoKind, a.BotID, 10); err != nil || len(got) != 0 {
		t.Fatalf("closed todo still listed: %+v %v", got, err)
	}
	botWrite(t, f.st, func(w *Writer) error {
		if err := setState(w, a.TaskID, "blocked"); err != nil {
			return err
		}
		third, err := w.PutBlockedWorkTodo(a.TaskID, "recovery_uncertain")
		if err == nil && (third.ID != first.ID || third.Revision != 3 || third.ClosedAt != 0) {
			t.Fatalf("reopened as a new todo: %+v", third)
		}
		return err
	})
}
