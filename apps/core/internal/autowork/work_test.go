package autowork

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/XiaoXianThis/Sous/apps/core/internal/event"
	"github.com/XiaoXianThis/Sous/apps/core/internal/eventlog"
	"github.com/XiaoXianThis/Sous/apps/core/internal/guestwork"
	"github.com/XiaoXianThis/Sous/apps/core/internal/store"
)

func TestRevocationAndCancellationFenceCompletion(t *testing.T) {
	for _, cancelled := range []bool{false, true} {
		t.Run(map[bool]string{false: "revoked", true: "cancelled"}[cancelled], func(t *testing.T) {
			ctx := context.Background()
			st, err := store.Open(":memory:")
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			log := eventlog.New(st, event.NewBus())
			s := New(log, Config{})
			s.Identity = func() string { return "model" }
			_, err = log.Write(ctx, func(w *store.Writer) error {
				for _, stmt := range []string{`INSERT INTO projects(id,name,created_at,updated_at) VALUES('proj','Fixture',1,1)`, `INSERT INTO threads(id,title,kind,created_at,updated_at,project_id) VALUES('thread','fixture','project',1,1,'proj')`, `INSERT INTO tasks(id,title,detail,project_id,status,kind,created_at,updated_at) VALUES('t','title','detail','proj','running','code',1,1)`, `INSERT INTO auto_work(id,project_id,thread_id,topic_id,first_seq,goal,verify,epoch,model,state,created_at) VALUES('t','proj','thread','',1,'goal','test','epoch','model','running',1)`} {
					if _, err := w.Tx().Exec(stmt); err != nil {
						return err
					}
				}
				if cancelled {
					if _, err := w.Tx().Exec(`UPDATE tasks SET status='cancelled' WHERE id='t'`); err != nil {
						return err
					}
					_, err := w.Tx().Exec(`INSERT INTO auto_work_grants(project_id,directory,identity,model,epoch,since_seq) VALUES('proj','/test','id','model','epoch',0)`)
					return err
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			err = s.transition(ctx, job{ID: "t", Thread: "thread", Epoch: "epoch", Model: "model", State: "running"}, "done", "unexpected", &guestwork.Result{Directory: "sous-result-abcdefghijkl", VerifyExit: 0})
			if err != nil {
				t.Fatal(err)
			}
			var state string
			var retained bool
			if err := st.DB().QueryRow(`SELECT state,result IS NOT NULL FROM auto_work WHERE id='t'`).Scan(&state, &retained); err != nil {
				t.Fatal(err)
			}
			if state != "interrupted" || retained {
				t.Fatalf("completed without permission: %s %v", state, retained)
			}
			task, err := st.Task(ctx, "t")
			if err != nil {
				t.Fatal(err)
			}
			if (cancelled && task.Status != "cancelled") || (!cancelled && task.Status != "blocked") {
				t.Fatal(task.Status)
			}
		})
	}
}

func TestBroadProjectsAndArtifactNamesNeverGrantAccess(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"/", home, filepath.Dir(home), "/System/Library", "/private/tmp", "/Documents/sous-data/keys"} {
		if rejectBroadGrant(p, "/Documents/sous-data", "/private/tmp/sous-vm-test") == nil {
			t.Fatalf("broad grant accepted: %s", p)
		}
	}
	if err := rejectBroadGrant("/private/tmp/fixture/project", "/Documents/sous-data", "/private/tmp/sous-vm-test"); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"../", "/etc/passwd", "sous-result-abc/defghijk", "sous-result-123456789abc"} {
		if validResult(&guestwork.Result{Directory: p, Summary: "fixture"}) {
			t.Fatalf("accepted result path: %s", p)
		}
	}
}
