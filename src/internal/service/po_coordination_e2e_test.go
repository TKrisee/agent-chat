package service

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"agentchat/src/internal/runtimeapi"
)

func TestCoordinationDispatchesPinnedProposalAndIndependentWork(t *testing.T) {
	for _, altered := range []bool{false, true} {
		t.Run(fmt.Sprintf("altered=%t", altered), func(t *testing.T) { coordinationDispatchFixture(t, altered) })
	}
}

func coordinationDispatchFixture(t *testing.T, altered bool) {
	f := newFastHandoffE2E(t)
	workspaceRoot, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	other := newID()
	err = f.s.write(func(tx *sql.Tx) error {
		if _, e := tx.Exec(`INSERT INTO project_workspace_roots(project_id,path) VALUES('alpha',?)`, workspaceRoot); e != nil {
			return e
		}
		if e := addMessage(tx, newID(), operator, f.po, "operator", "secret unrelated fixture", "alpha", ""); e != nil {
			return e
		}
		if _, e := tx.Exec(`INSERT INTO agents VALUES(?,'Independent','worker','alpha','model','medium')`, other); e != nil {
			return e
		}
		po, e := getAgent(tx, f.po)
		if e != nil {
			return e
		}
		if _, e := tx.Exec(`DELETE FROM jobs WHERE source_id=? AND kind='assignment'`, f.priorAssignment); e != nil {
			return e
		}
		return f.s.enqueue(tx, po, "alpha", f.task, f.priorAssignment, "assignment", "Plan the existing assignment.")
	})
	if err != nil {
		t.Fatal(err)
	}
	runner := fastHandoffTestRunner(func(ctx context.Context, req runtimeapi.Request) (runtimeapi.Result, error) {
		switch req.Kind {
		case "assignment":
			return runtimeapi.Result{Actions: []runtimeapi.Action{
				{Type: "queue_work_item", Project: "alpha", Recipient: other, Title: "Independent", Body: "Inspect independent fixture."},
				{Type: "request_root_decision", Project: "alpha", Recipient: f.worker, Title: "Pinned", Body: "Inspect pinned fixture."},
			}}, nil
		case "root_coordination":
			if req.TaskID != f.task {
				t.Error("wrong parent")
			}
			for _, m := range req.Context {
				if strings.Contains(m.Text, "secret unrelated fixture") {
					t.Error("unrelated private context leaked")
				}
			}
			return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "answer_po_decision", Project: "alpha", Task: f.task, Body: "fresh_allocation"}}}, nil
		case "po_coordination":
			body := "Inspect pinned fixture."
			if altered {
				body = "Altered fixture."
			}
			return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "queue_work_item", Project: "alpha", Recipient: f.worker, Title: "Pinned", Body: body}}}, nil
		case "work":
			if req.Workspace != filepath.Join(workspaceRoot, req.ID) {
				return runtimeapi.Result{}, fmt.Errorf("work outside managed root")
			}
			if info, err := os.Lstat(req.Workspace); err != nil || !info.IsDir() {
				return runtimeapi.Result{}, fmt.Errorf("fresh workspace unavailable")
			}
			if err := runtimeapi.StartThroughGate(ctx, func() error { return nil }); err != nil {
				return runtimeapi.Result{}, err
			}
			runtimeapi.NotifyStart(ctx)
			return runtimeapi.Result{Text: "fixture complete"}, nil
		case "review", "po_followup":
			return runtimeapi.Result{Text: "No additional action."}, nil
		default:
			return runtimeapi.Result{}, fmt.Errorf("unexpected kind %s", req.Kind)
		}
	})
	stop := runTest(t, f.s, runner)
	defer stop()
	deadline := time.Now().Add(15 * time.Second)
	for {
		var done, work int
		if err := f.s.db.QueryRow(`SELECT (SELECT count(*) FROM jobs WHERE kind='po_coordination' AND status='completed'),(SELECT count(*) FROM jobs j JOIN po_work_items i ON i.child_task_id=j.task_id WHERE i.parent_task_id=? AND j.kind='work' AND j.status='completed')`, f.task).Scan(&done, &work); err != nil {
			t.Fatal(err)
		}
		want := 2
		if altered {
			want = 1
		}
		if done == 1 && work == want {
			break
		}
		if time.Now().After(deadline) {
			rows, err := f.s.db.Query(`SELECT kind,status,COALESCE(diagnostic,'') FROM jobs ORDER BY rowid`)
			if err == nil {
				for rows.Next() {
					var kind, status, diagnostic string
					_ = rows.Scan(&kind, &status, &diagnostic)
					t.Logf("job %s %s %s", kind, status, diagnostic)
				}
				rows.Close()
			}
			t.Fatalf("coordination=%d work=%d", done, work)
		}
		time.Sleep(20 * time.Millisecond)
	}
	var requests, children, starts, holds int
	if err := f.s.db.QueryRow(`SELECT (SELECT count(*) FROM po_coordination_requests WHERE task_id=? AND decision='fresh_allocation'),(SELECT count(*) FROM po_work_items WHERE parent_task_id=?),(SELECT count(*) FROM workflow_notices n JOIN jobs j ON n.event_key='start:'||j.id JOIN po_work_items i ON i.child_task_id=j.task_id WHERE i.parent_task_id=?),(SELECT count(*) FROM task_holds WHERE task_id=?)`, f.task, f.task, f.task, f.task).Scan(&requests, &children, &starts, &holds); err != nil {
		t.Fatal(err)
	}
	want := 2
	if altered {
		want = 1
		var diagnostic string
		if err := f.s.db.QueryRow(`SELECT COALESCE(diagnostic,'') FROM jobs WHERE kind='po_coordination'`).Scan(&diagnostic); err != nil || !strings.Contains(diagnostic, "proposal differs") {
			t.Fatalf("altered proposal diagnostic %q: %v", diagnostic, err)
		}
	}
	if requests != 1 || children != want || starts != want || holds != 0 {
		rows, e := f.s.db.Query(`SELECT kind,status,COALESCE(diagnostic,'') FROM jobs ORDER BY rowid`)
		if e == nil {
			for rows.Next() {
				var k, s, d string
				_ = rows.Scan(&k, &s, &d)
				t.Logf("job %s %s %s", k, s, d)
			}
			rows.Close()
		}
		t.Fatalf("requests=%d children=%d starts=%d holds=%d", requests, children, starts, holds)
	}
	var owned int
	if err := f.s.db.QueryRow(`SELECT count(*) FROM project_workspace_jobs w JOIN jobs j ON j.id=w.job_id JOIN po_work_items i ON i.child_task_id=j.task_id WHERE i.parent_task_id=? AND w.created=1 AND w.path LIKE ?`, f.task, workspaceRoot+string(filepath.Separator)+"%").Scan(&owned); err != nil || owned != want {
		t.Fatalf("fresh managed workspaces=%d: %v", owned, err)
	}
	var status string
	if err := f.s.db.QueryRow(`SELECT status FROM tasks WHERE id=?`, f.task).Scan(&status); err != nil || status != "assigned" {
		t.Fatalf("parent status %q: %v", status, err)
	}
}

func TestHeldCoordinationLeafDoesNotBlockLaterSameWorker(t *testing.T) {
	f := newFastHandoffE2E(t)
	defer f.s.Close()
	laterParent := addFastHandoffAssignment(t, f, "Other parent", "assigned")
	var older, later, assignmentJob string
	err := f.s.write(func(tx *sql.Tx) error {
		po, e := getAgent(tx, f.po)
		if e != nil {
			return e
		}
		if e = f.s.queuePOWorkItem(tx, job{Project: "alpha", Task: f.task}, po, runtimeapi.Action{Type: "queue_work_item", Project: "alpha", Recipient: f.worker, Title: "Older", Body: "Old work"}); e != nil {
			return e
		}
		if e = f.s.queuePOWorkItem(tx, job{Project: "alpha", Task: laterParent}, po, runtimeapi.Action{Type: "queue_work_item", Project: "alpha", Recipient: f.worker, Title: "Later", Body: "New work"}); e != nil {
			return e
		}
		if e = tx.QueryRow(`SELECT j.id FROM jobs j JOIN tasks t ON t.id=j.task_id WHERE t.title='Older' AND j.kind='work'`).Scan(&older); e != nil {
			return e
		}
		if e = tx.QueryRow(`SELECT j.id FROM jobs j JOIN tasks t ON t.id=j.task_id WHERE t.title='Later' AND j.kind='work'`).Scan(&later); e != nil {
			return e
		}
		if e = tx.QueryRow(`SELECT id FROM jobs WHERE source_id=? AND kind='assignment'`, f.priorAssignment).Scan(&assignmentJob); e != nil {
			return e
		}
		source, response := newID(), newID()
		if e = addMessage(tx, source, f.po, root, "po", "decision", "alpha", f.task); e != nil {
			return e
		}
		if e = addMessage(tx, response, root, f.po, "root", "fresh", "alpha", f.task); e != nil {
			return e
		}
		if _, e = tx.Exec(`INSERT INTO po_coordination_requests(source_id,source_job_id,project_id,task_id,po_id,assignment_id,origin_id,goal_revision,worker_id,title,body,prior_job_id,response_id,decision) VALUES(?,?,'alpha',?,?,?,?,?,?,'Older','Old work','',?,'fresh_allocation')`, source, assignmentJob, f.task, f.po, f.priorAssignment, f.priorOrigin, f.revision, f.worker, response); e != nil {
			return e
		}
		if _, e = tx.Exec(`INSERT INTO po_coordination_children(job_id,response_id) VALUES(?,?)`, older, response); e != nil {
			return e
		}
		_, e = tx.Exec(`INSERT INTO task_holds(job_id,task_id,project_id,po_id,phase,assignment_id,root_source_id,status) VALUES(?,?,'alpha',?,'assigned',?,?,'active')`, assignmentJob, f.task, f.po, f.priorAssignment, source)
		return e
	})
	if err != nil {
		t.Fatal(err)
	}
	got, err := f.s.claim(map[string]bool{f.po: true, root: true})
	if err != nil || got == nil || got.ID != later {
		t.Fatalf("held older: got=%+v err=%v", got, err)
	}
	if _, err = f.s.db.Exec(`UPDATE jobs SET status='pending' WHERE id=?`, later); err != nil {
		t.Fatal(err)
	}
	for _, status := range []string{"submitted", "running", "uncertain"} {
		if _, err = f.s.db.Exec(`UPDATE jobs SET status=?,next_at=9223372036854775807 WHERE id=?`, status, older); err != nil {
			t.Fatal(err)
		}
		got, err = f.s.claim(map[string]bool{f.po: true, root: true})
		if err != nil || got != nil {
			t.Fatalf("%s must fence later: got=%+v err=%v", status, got, err)
		}
	}
}
