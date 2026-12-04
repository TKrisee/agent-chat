package service

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"agentchat/src/internal/runtimeapi"
)

func sendProjectPlanRequest(t *testing.T, s *Service, body string) string {
	t.Helper()
	id := newID()
	var payload bytes.Buffer
	mw := multipart.NewWriter(&payload)
	for key, value := range map[string]string{"id": id, "recipient": root, "text": body} {
		if err := mw.WriteField(key, value); err != nil {
			t.Fatal(err)
		}
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodPost, "/api/messages/upload", &payload)
	r.Header.Set("Content-Type", mw.FormDataContentType())
	w := httptest.NewRecorder()
	s.Handler(nil).ServeHTTP(w, r)
	if w.Code != http.StatusCreated {
		t.Fatalf("operator ingress = %d, %s", w.Code, w.Body.String())
	}
	return id
}

func waitProjectPlanCount(t *testing.T, s *Service, want int, query string, args ...any) {
	t.Helper()
	waitProjectPlanCountWithin(t, s, 12*time.Second, want, query, args...)
}

func waitProjectPlanCountWithin(t *testing.T, s *Service, timeout time.Duration, want int, query string, args ...any) {
	t.Helper()
	var got int
	var err error
	until := time.Now().Add(timeout)
	for time.Now().Before(until) {
		if err = s.db.QueryRow(query, args...).Scan(&got); err == nil && got == want {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	rows, queryErr := s.db.Query(`SELECT kind,status,COALESCE(diagnostic,'') FROM jobs ORDER BY rowid`)
	if queryErr == nil {
		for rows.Next() {
			var kind, state, diagnostic string
			if rows.Scan(&kind, &state, &diagnostic) == nil {
				t.Log(kind, state, diagnostic)
			}
		}
		rows.Close()
	}
	t.Fatalf("expected %d, got %d (%v), for %s", want, got, err, query)
}

func TestOrdinaryRootProjectPlanStaffsElevenAndStartsSeventeen(t *testing.T) {
	s := openTest(t, t.TempDir())
	var assignments atomic.Int32
	gotWorkspace := make(chan runtimeapi.Request, 17)
	releaseInitialWorkers := make(chan struct{})
	runner := fastHandoffTestRunner(func(ctx context.Context, req runtimeapi.Request) (runtimeapi.Result, error) {
		switch req.Kind {
		case "operator_message":
			return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "create_project", Project: "scaled", Title: "Deliver the authorized plan", Body: "Create the team and dispatch the scoped work."}, {Type: "set_project_goal", Project: "scaled", Body: "Deliver the scoped work."}}}, nil
		case "assignment":
			assignments.Add(1)
			if !req.InitialProjectPlan {
				return runtimeapi.Result{}, errors.New("ordinary PO plan capability unavailable")
			}
			var actions []runtimeapi.Action
			for i := 0; i < 11; i++ {
				actions = append(actions, runtimeapi.Action{Type: "create_worker", Project: req.ProjectID, Title: fmt.Sprintf("Role-%02d", i)})
			}
			for i := 0; i < 17; i++ {
				actions = append(actions, runtimeapi.Action{
					Type: "queue_work_item", Project: req.ProjectID, Recipient: fmt.Sprintf("Role-%02d", i%11),
					Title: "Shared display title", Body: fmt.Sprintf("Deliver bounded fixture %d.", i), PlanKey: fmt.Sprintf("work-%02d", i),
					ExternalIssueSource: "tracker:fixture", ExternalIssueID: fmt.Sprintf("opaque-%02d", i), ExternalIssueRole: "implementation", CleanWorkspace: i == 0,
				})
			}
			actions = append(actions, runtimeapi.Action{Type: "report_progress", Body: "The scoped plan is ready."})
			return runtimeapi.Result{Actions: actions}, nil
		case "work":
			if err := runtimeapi.StartThroughGate(ctx, func() error { return nil }); err != nil {
				return runtimeapi.Result{}, err
			}
			runtimeapi.NotifyStart(ctx)
			gotWorkspace <- req
			select {
			case <-releaseInitialWorkers:
			case <-ctx.Done():
			}
			return runtimeapi.Result{Text: "Fixture evidence complete."}, nil
		case "review":
			return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "accept_result"}, {Type: "report", Body: "Accepted exact receipt."}}}, nil
		default:
			return runtimeapi.Result{Text: "No further fixture changes."}, nil
		}
	})
	stop := runTest(t, s, runner)
	defer stop()
	id := sendProjectPlanRequest(t, s, "Create a project and deliver the authorized issue plan with its team.")
	first := make(map[string]bool)
	for range 2 {
		select {
		case req := <-gotWorkspace:
			if first[req.Workspace] || (filepath.Base(req.Workspace) != req.AgentID && filepath.Base(req.Workspace) != req.ID) {
				t.Fatalf("first workers did not get separate persistent workspaces: %q for %s", req.Workspace, req.AgentID)
			}
			first[req.Workspace] = true
		case <-time.After(12 * time.Second):
			t.Fatal("two distinct workers did not launch concurrently")
		}
	}
	waitProjectPlanCount(t, s, 28, `SELECT count(*) FROM po_assignment_plan_rows WHERE status='applied'`)
	waitProjectPlanCount(t, s, 0, `SELECT count(*) FROM jobs WHERE kind IN ('scope_review','scope_decision','po_followup','po_backlog_plan','root_backlog')`)
	close(releaseInitialWorkers)
	waitProjectPlanCount(t, s, 17, `SELECT count(*) FROM workflow_notices n JOIN jobs j ON n.event_key='start:'||j.id AND j.kind='work'`)
	waitProjectPlanCount(t, s, 11, `SELECT count(*) FROM agents WHERE project_id='scaled' AND role='worker'`)
	waitProjectPlanCount(t, s, 17, `SELECT count(*) FROM project_tracked_issues WHERE project_id='scaled'`)
	waitProjectPlanCount(t, s, 17, `SELECT count(*) FROM project_tracked_issue_work WHERE project_id='scaled'`)
	waitProjectPlanCount(t, s, 1, `SELECT count(*) FROM clean_workspace_jobs c JOIN workflow_notices n ON n.event_key='start:'||c.job_id WHERE c.project_id='scaled'`)
	waitProjectPlanCount(t, s, 1, `SELECT count(*) FROM po_assignment_plans p JOIN task_origins o ON o.task_id=p.parent_task_id WHERE o.message_id=?`, id)
	waitProjectPlanCount(t, s, 1, `SELECT count(*) FROM po_explicit_progress x JOIN messages m ON m.id=x.message_id WHERE m.text='The scoped plan is ready.'`)
	if assignments.Load() != 1 {
		t.Fatalf("expected one PO assignment, got %d", assignments.Load())
	}
}

func TestProjectPlanKeepsBlockedRowsAndReconcilesDependenciesAfterRestart(t *testing.T) {
	dir := t.TempDir()
	s := openTest(t, dir)
	var initialAssignments, earlyStarts atomic.Int32
	workEntered := make(chan struct{}, 1)
	plan := []runtimeapi.Action{
		{Type: "create_worker", Title: "First"}, {Type: "create_worker", Title: "Second"}, {Type: "create_worker", Title: "Third"},
		{Type: "queue_work_item", Recipient: "First", Title: "Ready prerequisite", Body: "Produce the ready prerequisite.", PlanKey: "ready", ExternalIssueSource: "tracker:fixture", ExternalIssueID: "exact-id", ExternalIssueRole: "prerequisite"},
		{Type: "queue_work_item", Recipient: "Second", Title: "Dependent result", Body: "Use the accepted prerequisite.", PlanKey: "wait", DependsOn: []string{"ready"}, ExternalIssueSource: "tracker:fixture", ExternalIssueID: "exact-id", ExternalIssueRole: "integration"},
		{Type: "queue_work_item", Recipient: "Unknown worker", Title: "Bad worker", Body: "Unavailable worker.", PlanKey: "bad"},
		{Type: "queue_work_item", Title: "Held input", PlanKey: "held", PlanBlockedReason: "Need the licensed source first."},
		{Type: "queue_work_item", Recipient: "Third", Title: "Unknown execution", Body: "Return the fixture receipt or signal unresolved work.", PlanKey: "unknown"},
	}
	first := fastHandoffTestRunner(func(ctx context.Context, req runtimeapi.Request) (runtimeapi.Result, error) {
		switch req.Kind {
		case "operator_message":
			return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "create_project", Project: "durable", Title: "Deliver authorized fixture", Body: "Perform the exact authorized fixture plan."}, {Type: "set_project_goal", Project: "durable", Body: "Deliver the fixture."}}}, nil
		case "assignment":
			initialAssignments.Add(1)
			return runtimeapi.Result{Actions: plan}, nil
		case "work":
			select {
			case workEntered <- struct{}{}:
			default:
			}
			<-ctx.Done()
			earlyStarts.Add(1)
			return runtimeapi.Result{}, runtimeapi.ErrStartWithheld
		default:
			return runtimeapi.Result{Text: "No further fixture changes."}, nil
		}
	})
	stop := runTest(t, s, first)
	defer stop()
	_ = sendProjectPlanRequest(t, s, "Create the durable fixture project and deliver its scoped work.")
	waitProjectPlanCount(t, s, 1, `SELECT count(*) FROM po_assignment_plan_rows WHERE item_key='wait' AND status='pending' AND reason='Awaiting required work: ready'`)
	waitProjectPlanCount(t, s, 2, `SELECT count(*) FROM po_assignment_plan_rows WHERE status='blocked'`)
	waitProjectPlanCount(t, s, 1, `SELECT EXISTS(SELECT 1 FROM jobs WHERE kind='work' AND status='submitted')`)
	select {
	case <-workEntered:
	case <-time.After(12 * time.Second):
		t.Fatal("worker callback did not enter before restart")
	}
	waitProjectPlanCount(t, s, 0, `SELECT count(*) FROM workflow_notices WHERE event_key LIKE 'start:%' AND message_id IN (SELECT id FROM messages WHERE text='Worker run launched.')`)
	stop()
	if earlyStarts.Load() == 0 {
		t.Fatal("expected the first runner to withhold worker start before restart")
	}

	s = openTest(t, dir)
	var unknownNative, dependentNative atomic.Int32
	second := fastHandoffTestRunner(func(ctx context.Context, req runtimeapi.Request) (runtimeapi.Result, error) {
		switch req.Kind {
		case "assignment":
			initialAssignments.Add(1)
			// A fresh parent deliberately refers to the same tracker role by a new title,
			// offers one row to the unknown worker, and leaves a separate ready lane.
			return runtimeapi.Result{Actions: []runtimeapi.Action{
				{Type: "queue_work_item", Recipient: "First", Title: "Renamed prerequisite", Body: "Use existing tracked work.", PlanKey: "same", ExternalIssueSource: "tracker:fixture", ExternalIssueID: "exact-id", ExternalIssueRole: "prerequisite"},
				{Type: "queue_work_item", Recipient: "Third", Title: "Do not step over unknown work", Body: "A separate scoped task.", PlanKey: "uncertain-agent"},
				{Type: "queue_work_item", Recipient: "First", Title: "Independent later work", Body: "A new independent scoped task.", PlanKey: "independent"},
			}}, nil
		case "operator_message":
			return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "delegate", Project: "durable", Title: "Follow-on fixture scope", Body: "Continue only the explicitly authorized independent work."}}}, nil
		case "work":
			if err := runtimeapi.StartThroughGate(ctx, func() error { return nil }); err != nil {
				return runtimeapi.Result{}, err
			}
			runtimeapi.NotifyStart(ctx)
			if strings.Contains(req.Instructions, "unresolved work") {
				unknownNative.Add(1)
				return runtimeapi.Result{}, errors.New("fixture execution produced no durable completion")
			}
			if strings.Contains(req.Instructions, "Use the accepted prerequisite.") {
				dependentNative.Add(1)
			}
			return runtimeapi.Result{Text: "Fixture evidence complete."}, nil
		case "review":
			return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "accept_result"}, {Type: "report", Body: "Accepted exact prerequisite."}}}, nil
		default:
			return runtimeapi.Result{Text: "No further fixture changes."}, nil
		}
	})
	stop = runTest(t, s, second)
	defer stop()
	waitProjectPlanCount(t, s, 1, `SELECT count(*) FROM jobs WHERE kind='work' AND status='uncertain'`)
	waitProjectPlanCount(t, s, 1, `SELECT count(*) FROM tasks WHERE title='Ready prerequisite' AND status='completed'`)
	waitProjectPlanCount(t, s, 1, `SELECT count(*) FROM workflow_notices n JOIN jobs j ON n.event_key='start:'||j.id JOIN tasks t ON t.id=j.task_id WHERE t.title='Dependent result' AND j.kind='work'`)
	_ = sendProjectPlanRequest(t, s, "Continue with one independent task in the recorded project.")
	waitProjectPlanCount(t, s, 1, `SELECT count(*) FROM po_assignment_plan_rows WHERE item_key='same' AND status='applied' AND reason='Existing tracked role assignment retained.'`)
	waitProjectPlanCount(t, s, 1, `SELECT count(*) FROM po_assignment_plan_rows WHERE item_key='uncertain-agent' AND status='blocked' AND reason LIKE '%uncertain work outcome%'`)
	waitProjectPlanCount(t, s, 1, `SELECT count(*) FROM workflow_notices n JOIN jobs j ON n.event_key='start:'||j.id JOIN tasks t ON t.id=j.task_id WHERE t.title='Independent later work' AND j.kind='work'`)
	waitProjectPlanCount(t, s, 1, `SELECT count(*) FROM project_tracked_issues WHERE project_id='durable' AND issue_id='exact-id'`)
	if unknownNative.Load() != 1 || initialAssignments.Load() != 2 || dependentNative.Load() != 1 {
		t.Fatalf("duplicate effects: uncertain starts=%d, assignments=%d, dependent starts=%d", unknownNative.Load(), initialAssignments.Load(), dependentNative.Load())
	}
}

func TestOperatorArtifactReplyStartsOnlyItsBlockedPlanItem(t *testing.T) {
	f := newFastHandoffE2E(t)
	source, rootJob := newID(), newID()
	if err := f.s.write(func(tx *sql.Tx) error {
		if err := addMessage(tx, source, operator, f.po, "operator", "The source file belongs to this task.", "alpha", f.task); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO jobs(id,agent_id,source_id,kind,status,request,next_at) VALUES(?,'root',?,'operator_message','completed',?,0)`, rootJob, f.priorOrigin, []byte("{}")); err != nil {
			return err
		}
		if err := recordDirectRootAssignment(tx, job{ID: rootJob, Source: f.priorOrigin}, "alpha", f.task, f.po, f.priorAssignment); err != nil {
			return err
		}
		var id string
		if err := tx.QueryRow(`SELECT id FROM jobs WHERE source_id=? AND kind='assignment'`, f.priorAssignment).Scan(&id); err != nil {
			return err
		}
		request, err := json.Marshal(runtimeapi.Request{ID: id, AgentID: f.po, Role: "po", ProjectID: "alpha", TaskID: f.task, Kind: "assignment", Workspace: f.s.workspace("alpha"),
			InitialProjectPlan: true, ArtifactRecovery: true, ReferenceSelection: true, Context: []runtimeapi.Message{{ID: source, Role: "operator"}}})
		if err != nil {
			return err
		}
		_, err = tx.Exec(`UPDATE jobs SET status='pending',request=?,next_at=0 WHERE id=?`, request, id)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	const content = "Replacement bytes from the original source."
	var starts, assignments atomic.Int32
	runner := fastHandoffTestRunner(func(ctx context.Context, req runtimeapi.Request) (runtimeapi.Result, error) {
		switch req.Kind {
		case "assignment":
			assignments.Add(1)
			return runtimeapi.Result{Actions: []runtimeapi.Action{
				{Type: "queue_work_item", Project: "alpha", Recipient: f.worker, Title: "Use original evidence", Body: "Use only the replacement evidence for this assignment.", PlanKey: "needs-evidence", PlanBlockedReason: "The original evidence was missing."},
				{Type: "request_artifact", Project: "alpha", ReplyTo: source, PlanKey: "needs-evidence", Title: "Missing review file", Body: "Please reattach the evidence for this exact task."},
			}}, nil
		case "work":
			var supplied int
			for _, m := range req.Context {
				for _, ref := range m.Attachments {
					data, err := os.ReadFile(ref.Path)
					if err != nil || string(data) != content {
						return runtimeapi.Result{}, fmt.Errorf("wrong staged evidence: %w", err)
					}
					supplied++
				}
			}
			if supplied != 1 {
				return runtimeapi.Result{}, fmt.Errorf("expected one staged reference, got %d", supplied)
			}
			if err := runtimeapi.StartThroughGate(ctx, func() error { return nil }); err != nil {
				return runtimeapi.Result{}, err
			}
			runtimeapi.NotifyStart(ctx)
			starts.Add(1)
			return runtimeapi.Result{Text: "Exact replacement evidence used."}, nil
		case "review":
			return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "accept_result"}, {Type: "report", Body: "Accepted exact receipt."}}}, nil
		default:
			return runtimeapi.Result{Text: "No further fixture changes."}, nil
		}
	})
	stop := runTest(t, f.s, runner)
	defer stop()
	waitProjectPlanCount(t, f.s, 1, `SELECT count(*) FROM po_artifact_requests WHERE item_key='needs-evidence' AND replacement_attachment_id IS NULL`)
	waitProjectPlanCount(t, f.s, 0, `SELECT count(*) FROM jobs WHERE kind='work'`)
	var parent, text string
	if err := f.s.db.QueryRow(`SELECT r.request_message_id,m.text FROM po_artifact_requests r
		JOIN messages m ON m.id=r.request_message_id`).Scan(&parent, &text); err != nil {
		t.Fatal(err)
	}
	if text != "Missing review file\n\nPlease reattach the evidence for this exact task." {
		t.Fatalf("artifact request omitted its title or exact body: %q", text)
	}
	waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM message_replies WHERE parent_id=?", source)
	var payload bytes.Buffer
	mw := multipart.NewWriter(&payload)
	for key, value := range map[string]string{"id": newID(), "recipient": f.po, "text": "Here is the original evidence.", "reply_to": parent} {
		if err := mw.WriteField(key, value); err != nil {
			t.Fatal(err)
		}
	}
	part, err := mw.CreateFormFile("files", "evidence.txt")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = part.Write([]byte(content)); err != nil {
		t.Fatal(err)
	}
	if err = mw.Close(); err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodPost, "/api/messages/upload", &payload)
	r.Header.Set("Content-Type", mw.FormDataContentType())
	w := httptest.NewRecorder()
	f.s.Handler(nil).ServeHTTP(w, r)
	if w.Code != http.StatusCreated {
		t.Fatalf("replacement ingress = %d, %s", w.Code, w.Body.String())
	}
	waitProjectPlanCount(t, f.s, 1, `SELECT count(*) FROM po_artifact_requests r JOIN po_assignment_plan_rows p ON p.plan_job_id=r.plan_job_id AND p.item_key=r.item_key AND p.child_task_id=r.admitted_child_task_id AND p.status='applied' JOIN jobs j ON j.task_id=p.child_task_id AND j.kind='work' JOIN workflow_notices n ON n.event_key='start:'||j.id JOIN worker_reference_inputs ref ON ref.source_id=j.source_id AND ref.attachment_id=r.replacement_attachment_id`)
	if assignments.Load() != 1 || starts.Load() != 1 {
		t.Fatalf("unexpected actions: assignments=%d, worker starts=%d", assignments.Load(), starts.Load())
	}
}

func TestWorkerArtifactRecoveryWaitsForReviewBeforeStartingBlockedWork(t *testing.T) {
	s := openTest(t, t.TempDir())
	const original = "Original source note without the required evidence."
	const content = "Replacement managed evidence from the original worker."
	var baseline, evidence, target, planning atomic.Int32
	runner := fastHandoffTestRunner(func(ctx context.Context, req runtimeapi.Request) (runtimeapi.Result, error) {
		switch req.Kind {
		case "operator_message":
			return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "create_project", Project: "artifact", Title: "Deliver the authorized fixture", Body: "Complete the fixture with reviewed evidence."}, {Type: "set_project_goal", Project: "artifact", Body: "Complete the fixture."}}}, nil
		case "assignment":
			return runtimeapi.Result{Actions: []runtimeapi.Action{
				{Type: "create_worker", Title: "Finder"}, {Type: "create_worker", Title: "Consumer"},
				{Type: "queue_work_item", Recipient: "Finder", Title: "Original input", Body: "Produce the original source note.", PlanKey: "baseline"},
			}}, nil
		case "po_followup":
			if planning.Add(1) > 1 {
				return runtimeapi.Result{Text: "Wait for the existing work."}, nil
			}
			for _, m := range req.Context {
				if m.Role == "worker" && m.Text == original {
					return runtimeapi.Result{Actions: []runtimeapi.Action{
						{Type: "queue_work_item", Recipient: "Consumer", Title: "Dependent target", Body: "Use the verified replacement only.", PlanKey: "target", PlanBlockedReason: "The original evidence was missing."},
						{Type: "request_artifact", Project: req.ProjectID, ReplyTo: m.ID, PlanKey: "target", Body: "Reattach the original required evidence."},
					}}, nil
				}
			}
			return runtimeapi.Result{}, errors.New("prior accepted source not pinned in PO input")
		case "work":
			if err := runtimeapi.StartThroughGate(ctx, func() error { return nil }); err != nil {
				return runtimeapi.Result{}, err
			}
			runtimeapi.NotifyStart(ctx)
			switch {
			case strings.Contains(req.Instructions, "Produce the original source note."):
				baseline.Add(1)
				return runtimeapi.Result{Text: original}, nil
			case strings.Contains(req.Instructions, "Use the verified replacement only."):
				for _, m := range req.Context {
					for _, ref := range m.Attachments {
						b, err := os.ReadFile(ref.Path)
						if err == nil && string(b) == content {
							target.Add(1)
							return runtimeapi.Result{Text: "Verified replacement consumed."}, nil
						}
					}
				}
				return runtimeapi.Result{}, errors.New("replacement was not staged")
			default:
				evidence.Add(1)
				path := filepath.Join(req.Workspace, "evidence.txt")
				if err := os.WriteFile(path, []byte(content), 0600); err != nil {
					return runtimeapi.Result{}, err
				}
				return runtimeapi.Result{Text: "Returning the requested evidence.", Attachments: []runtimeapi.Attachment{{Path: path, Name: "evidence.txt", MediaType: "text/plain"}}}, nil
			}
		case "review":
			return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "accept_result"}, {Type: "report", Body: "Accepted exact scoped receipt."}}}, nil
		default:
			return runtimeapi.Result{Text: "Await remaining fixture work."}, nil
		}
	})
	stop := runTest(t, s, runner)
	defer stop()
	_ = sendProjectPlanRequest(t, s, "Create a project and complete its approved fixture with the reviewed evidence.")
	waitProjectPlanCount(t, s, 1, `SELECT count(*) FROM po_artifact_requests r JOIN jobs w ON w.task_id=r.sender_child_task_id AND w.kind='work' JOIN jobs review ON review.task_id=w.task_id AND review.source_id=r.replacement_message_id AND review.kind='review' AND review.status='completed' AND COALESCE(review.diagnostic,'')='' JOIN jobs target ON target.task_id=r.admitted_child_task_id AND target.kind='work' JOIN job_attempt_timing target_time ON target_time.job_id=target.id JOIN job_attempt_timing review_time ON review_time.job_id=review.id WHERE target_time.invoked_at>=review_time.settled_at AND target.status='completed' AND COALESCE(target.diagnostic,'')=''`)
	if baseline.Load() != 1 || evidence.Load() != 1 || target.Load() != 1 {
		t.Fatalf("expected one start per scoped work item, got baseline=%d, evidence=%d, target=%d", baseline.Load(), evidence.Load(), target.Load())
	}
}
