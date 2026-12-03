package service

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

func exerciseLocalCandidateLifecycle(t *testing.T, f fastHandoffE2E, report, attachment, wanted string, produceFile bool) {
	t.Helper()
	var oldID, oldPath string
	if err := f.s.write(func(tx *sql.Tx) error {
		if err := tx.QueryRow("SELECT id FROM jobs WHERE task_id=? AND kind='assignment'", f.task).Scan(&oldID); err != nil {
			return err
		}
		if err := tx.QueryRow("SELECT path FROM persistent_workspace_jobs WHERE job_id=?", oldID).Scan(&oldPath); err != nil {
			po, e := getAgent(tx, f.po)
			if e != nil {
				return e
			}
			oldPath, _, err = f.s.bindPersistentWorkspace(tx, po, "alpha", oldID)
			if err != nil {
				return err
			}
		}
		if _, err := tx.Exec("UPDATE tasks SET status='blocked' WHERE id=?", f.task); err != nil {
			return err
		}
		_, err := tx.Exec("UPDATE jobs SET status='uncertain',diagnostic='prior effects unknown' WHERE id=?", oldID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	const brief = "Assemble one independent local review candidate using the selected measurement."
	origin := newID()
	list := choiceRequest(f.s, http.MethodGet, "/api/local-candidate/reports?project_id=alpha", "")
	if list.Code != 200 || !strings.Contains(list.Body.String(), report+"\tEarlier measurement") || strings.Contains(list.Body.String(), wanted) {
		t.Fatalf("report picker failed or leaked bytes: %d %s", list.Code, list.Body)
	}
	body := fmt.Sprintf(`{"id":%q,"recipient":"root","text":%q,"local_candidate":{"project_id":"alpha","report_ids":[%q]}}`, origin, brief, report)
	if created := choiceRequest(f.s, http.MethodPost, "/api/messages", body); created.Code != http.StatusCreated {
		t.Fatalf("local candidate ingress HTTP %d: %s", created.Code, created.Body)
	}
	if retry := choiceRequest(f.s, http.MethodPost, "/api/messages", body); retry.Code != http.StatusOK {
		t.Fatalf("candidate duplicate HTTP %d: %s", retry.Code, retry.Body)
	}
	if bad := choiceRequest(f.s, http.MethodPost, "/api/messages", strings.Replace(body, report, newID(), 1)); bad.Code != http.StatusConflict {
		t.Fatalf("candidate changed report HTTP %d: %s", bad.Code, bad.Body)
	}
	rootTurn := claimBacklogStep(t, f.s, "operator_message")
	if !rootTurn.Request.LocalCandidateIntake || len(rootTurn.Request.Context) != 1 || rootTurn.Request.Context[0].ID != origin {
		t.Fatal("Root did not get the exact candidate-only input")
	}
	completeBacklogStep(t, f.s, rootTurn, runtimeapi.Result{Actions: []runtimeapi.Action{
		{Type: "delegate", Project: "alpha", Title: "Local candidate", Body: "This alternative scope must not be used."},
	}})
	var candidateJob string
	if err := f.s.db.QueryRow("SELECT assignment_job_id FROM local_candidate_intents WHERE origin_id=?", origin).Scan(&candidateJob); err != nil {
		t.Fatal(err)
	}
	po := claimBacklogStep(t, f.s, "assignment")
	if po.ID != candidateJob || !po.Request.IsolatedOperatorIntake || po.Request.Workspace == oldPath || len(po.Request.Context) < 4 ||
		po.Request.Context[0].Text != brief || po.Request.Context[1].Text != brief || !strings.Contains(po.Request.Instructions, report) {
		t.Fatal("PO did not receive the exact brief and evidence in a new workspace")
	}
	completeBacklogStep(t, f.s, po, runtimeapi.Result{Actions: []runtimeapi.Action{
		{Type: "queue_work_item", Project: "alpha", Recipient: f.worker, ReferenceIDs: []string{attachment}},
	}})
	work := claimBacklogStep(t, f.s, "work")
	const blocked = "The licensed Editor was unavailable, so no build ran."
	const output = "New candidate output from the selected input."
	runner := fastHandoffTestRunner(func(ctx context.Context, req runtimeapi.Request) (runtimeapi.Result, error) {
		if !req.LocalCandidateWork || req.Workspace == oldPath || len(req.Context) != 1 {
			return runtimeapi.Result{}, fmt.Errorf("wrong candidate worker workspace or context")
		}
		if len(req.Context[0].Attachments) != 1 {
			return runtimeapi.Result{}, fmt.Errorf("wrong candidate file selection")
		}
		input, err := os.ReadFile(req.Context[0].Attachments[0].Path)
		if err != nil || string(input) != wanted {
			return runtimeapi.Result{}, fmt.Errorf("worker did not receive exact approved bytes")
		}
		if err = runtimeapi.StartThroughGate(ctx, func() error { return nil }); err != nil {
			return runtimeapi.Result{}, err
		}
		runtimeapi.NotifyStart(ctx)
		if !produceFile {
			return runtimeapi.Result{Text: blocked}, nil
		}
		path := filepath.Join(req.Workspace, "candidate.txt")
		if err = os.WriteFile(path, []byte(output), 0600); err != nil {
			return runtimeapi.Result{}, err
		}
		return runtimeapi.Result{Text: "Locally validated a review candidate.", Attachments: []runtimeapi.Attachment{{Name: "candidate.txt", Path: path, MediaType: "text/plain"}}}, nil
	})
	if err := f.s.runJob(context.Background(), runner, work); err != nil {
		t.Fatal(err)
	}
	review := claimBacklogStep(t, f.s, "review")
	if !review.Request.IndependentReviewIsolation || review.Task != work.Task || review.Request.Workspace == oldPath {
		t.Fatal("candidate receipt did not get its clean scoped review")
	}
	reviewText := "The exit opens once after a successful arrival and stays closed during an incomplete arrival. The source change passed offline tests. A playable build was not made."
	rootText := "The exit now opens once after a successful arrival in offline tests. Open the attached candidate.txt to inspect the change. A playable build is still pending."
	if !produceFile {
		reviewText = blocked
		rootText = "A playable build was produced and delivered."
	}
	completeBacklogStep(t, f.s, review, runtimeapi.Result{Actions: []runtimeapi.Action{
		{Type: "accept_result", Recipient: f.worker}, {Type: "report", Body: reviewText},
	}})
	reportJob := claimBacklogStep(t, f.s, "project_report")
	_, source, found := strings.Cut(reportJob.Request.Instructions, "\n\nEvent: project_report\n")
	if !found || !strings.Contains(source, reviewText) {
		t.Fatalf("the isolated Root summary event did not include the accepted finding: %q", source)
	}
	if produceFile && !strings.Contains(source, `Files attached to the operator update: "candidate.txt".`) {
		t.Fatalf("the isolated Root summary event did not identify its actual file: %q", source)
	}
	completeBacklogStep(t, f.s, reportJob, runtimeapi.Result{Text: rootText})
	waitProjectPlanCount(t, f.s, 1, `SELECT count(*) FROM jobs j JOIN persistent_workspace_jobs w ON w.job_id=j.id
		WHERE j.id=? AND j.status='uncertain' AND w.path=?`, oldID, oldPath)
	waitProjectPlanCount(t, f.s, 1, `SELECT count(*) FROM local_candidate_intents i JOIN jobs j ON j.id=i.assignment_job_id JOIN tasks t ON t.id=j.task_id
		WHERE i.origin_id=? AND t.status='completed' AND i.worker_job_id=?`, origin, work.ID)
	waitProjectPlanCount(t, f.s, 0, "SELECT count(*) FROM jobs WHERE task_id=? AND kind='po_followup'", po.Task)
	if produceFile {
		var obsolete string
		if err := f.s.write(func(tx *sql.Tx) error {
			if err := f.s.enqueueParentOutcomeFollowup(tx, review, po.Task, po.Agent, false); err != nil {
				return err
			}
			return tx.QueryRow("SELECT id FROM jobs WHERE task_id=? AND kind='po_followup' AND status='pending'", po.Task).Scan(&obsolete)
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := f.s.db.Exec("INSERT INTO job_attempt_timing(job_id,ordinal,claimed_at) VALUES(?,1,?)", obsolete, now()); err != nil {
			t.Fatal(err)
		}
		if err := f.s.reconcileFencedParentOutcomes(); err != nil {
			t.Fatal(err)
		}
		waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM jobs WHERE id=? AND status='pending'", obsolete)
		if _, err := f.s.db.Exec("DELETE FROM job_attempt_timing WHERE job_id=?", obsolete); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			if err := f.s.reconcileFencedParentOutcomes(); err != nil {
				t.Fatal(err)
			}
		}
		waitProjectPlanCount(t, f.s, 1, `SELECT count(*) FROM jobs j WHERE j.id=? AND j.status='completed' AND j.result IS NULL
			AND j.diagnostic='Superseded before start by the delivered local candidate outcome.'
			AND NOT EXISTS(SELECT 1 FROM job_attempt_timing a WHERE a.job_id=j.id)`, obsolete)
	}
	if produceFile {
		waitProjectPlanCount(t, f.s, 1, `SELECT count(*) FROM messages m JOIN message_attachments ma ON ma.message_id=m.id
		JOIN attachments a ON a.id=ma.attachment_id WHERE m.sender='root' AND m.recipient='operator' AND m.task_id=?
		AND m.text=? AND a.name='candidate.txt' AND a.content=?`, po.Task, rootText, []byte(output))
	} else {
		waitProjectPlanCount(t, f.s, 1, `SELECT count(*) FROM messages m
			WHERE m.sender='root' AND m.recipient='operator' AND m.task_id=?
			AND instr(m.text,'No candidate files were delivered.')=1 AND instr(m.text,?)>0
			AND instr(m.text,?)=0 AND NOT EXISTS(SELECT 1 FROM message_attachments a WHERE a.message_id=m.id)`,
			po.Task, blocked, rootText)
		waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM jobs WHERE task_id=? AND kind='work'", work.Task)
	}
	waitProjectPlanCount(t, f.s, 0, `SELECT count(*) FROM messages m JOIN message_attachments ma ON ma.message_id=m.id
		WHERE m.sender='root' AND m.recipient='operator' AND m.task_id=? AND ma.attachment_id=?`, po.Task, attachment)
}
