package service

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"image"
	"image/png"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

func TestPlanRowDecisionKeepsIndependentDispatchRunning(t *testing.T) {
	s := openTest(t, t.TempDir())
	started, resume := make(chan struct{}), make(chan struct{})
	runner := fastHandoffTestRunner(func(ctx context.Context, req runtimeapi.Request) (runtimeapi.Result, error) {
		switch req.Kind {
		case "operator_message":
			return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "create_project", Project: "row-decision", Title: "Review choices", Body: "Work the independent ready rows."}}}, nil
		case "assignment":
			return runtimeapi.Result{Actions: []runtimeapi.Action{
				{Type: "create_worker", Title: "Evidence-Worker"},
				{Type: "queue_work_item", Recipient: "Evidence-Worker", Title: "First round", Body: "Produce prerequisite.", PlanKey: "first"},
				{Type: "queue_work_item", Recipient: "Evidence-Worker", Title: "Second round", Body: "Continue when prerequisite finishes.", PlanKey: "second", DependsOn: []string{"first"}},
				{Type: "queue_work_item", Recipient: "Evidence-Worker", Title: "Select a supported option", Body: "Act after an explicit recorded choice.", PlanKey: "choice", PlanBlockedReason: "Operator must choose an option."},
			}}, nil
		case "work":
			if err := runtimeapi.StartThroughGate(ctx, func() error { return nil }); err != nil {
				return runtimeapi.Result{}, err
			}
			runtimeapi.NotifyStart(ctx)
			if strings.Contains(req.Instructions, "Produce prerequisite.") {
				close(started)
				select {
				case <-resume:
				case <-ctx.Done():
					return runtimeapi.Result{}, ctx.Err()
				}
			}
			return runtimeapi.Result{Text: "Completed independent evidence."}, nil
		case "review":
			return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "accept_result"}, {Type: "report", Body: "Accepted."}}}, nil
		case runtimeapi.PlanRowDecisionKind:
			if len(req.Context) == 1 && req.Context[0].Text == "No choice is ready yet." {
				return runtimeapi.Result{}, nil
			}
			if len(req.Context) != 1 || req.Context[0].Text != "Two actual options are supported by the attached evidence." {
				t.Errorf("wrong scoped context: %+v", req.Context)
				return runtimeapi.Result{}, nil
			}
			return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "request_approval", Project: req.ProjectID, Title: "Choose A or B", Body: "Choose option A or B from this evidence. Record the option in your note."}}}, nil
		case runtimeapi.PlanRowAnswerKind:
			if len(req.Context) != 1 || !strings.Contains(req.Context[0].Text, "Choose B.") {
				t.Errorf("wrong answer context: %+v", req.Context)
			}
			return runtimeapi.Result{Text: "Recorded choice B for this exact row."}, nil
		default:
			return runtimeapi.Result{}, nil
		}
	})
	stop := runTest(t, s, runner)
	defer stop()
	sendProjectPlanRequest(t, s, "Create the row decision fixture.")
	waitProjectPlanCount(t, s, 1, `SELECT count(*) FROM po_assignment_plan_rows WHERE item_key='choice' AND status='blocked'`)
	select {
	case <-started:
	default:
		waitProjectPlanCount(t, s, 1, `SELECT count(*) FROM jobs WHERE kind='work' AND status='running'`)
	}
	var plan, task, po string
	var ordinal int
	if err := s.db.QueryRow(`SELECT p.job_id,p.parent_task_id,j.agent_id,r.ordinal FROM po_assignment_plans p
  JOIN jobs j ON j.id=p.job_id JOIN po_assignment_plan_rows r ON r.plan_job_id=p.job_id WHERE r.item_key='choice'`).
		Scan(&plan, &task, &po, &ordinal); err != nil {
		t.Fatal(err)
	}
	evidence, attachment, unrelated := newID(), newID(), newID()
	attachmentEvidence := evidence
	var visual bytes.Buffer
	if err := png.Encode(&visual, image.NewRGBA(image.Rect(0, 0, 2, 2))); err != nil {
		t.Fatal(err)
	}
	if err := s.write(func(tx *sql.Tx) error {
		if err := addMessage(tx, evidence, po, operator, "po", "Two actual options are supported by the attached evidence.", "row-decision", ""); err != nil {
			return err
		}
		_, err := tx.Exec(`INSERT INTO attachments VALUES(?,?,'options.png','image/png',?),(?,?,'unrelated.txt','text/plain','Other')`, attachment, evidence, visual.Bytes(), unrelated, evidence)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	id := newID()
	post := func(path, payload string) (int, string) {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		s.Handler(nil).ServeHTTP(w, req)
		return w.Code, w.Body.String()
	}
	payload := func(message, ref string) string {
		return fmt.Sprintf(`{"id":%q,"plan_job_id":%q,"ordinal":%d,"evidence_message_id":%q,"attachment_evidence_message_id":%q,"attachment_ids":[%q],"requires_visual_evidence":true}`, id, plan, ordinal, message, attachmentEvidence, ref)
	}
	path := "/api/tasks/" + task + "/review-plan-row-decision"
	if code, _ := post(path, payload(newID(), attachment)); code != 409 {
		t.Fatalf("foreign evidence %d", code)
	}
	quotedEvidence, quotedAnswer := newID(), newID()
	if err := s.write(func(tx *sql.Tx) error {
		if err := addMessage(tx, quotedEvidence, po, operator, "po", "Earlier choice evidence.", "row-decision", ""); err != nil {
			return err
		}
		if err := addMessage(tx, quotedAnswer, operator, po, "operator", "Existing exact quoted reply.", "row-decision", ""); err != nil {
			return err
		}
		_, err := tx.Exec(`INSERT INTO message_replies VALUES(?,?)`, quotedAnswer, quotedEvidence)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if code, _ := post(path, fmt.Sprintf(`{"id":%q,"plan_job_id":%q,"ordinal":%d,"evidence_message_id":%q,"attachment_ids":[]}`, id, plan, ordinal, quotedEvidence)); code != 409 {
		t.Fatalf("already-quoted source %d", code)
	}
	empty := newID()
	if err := s.write(func(tx *sql.Tx) error {
		return addMessage(tx, empty, po, operator, "po", "No choice is ready yet.", "row-decision", "")
	}); err != nil {
		t.Fatal(err)
	}
	if code, body := post(path, payload(empty, attachment)); code != 202 {
		t.Fatalf("first empty review %d %s", code, body)
	}
	waitProjectPlanCount(t, s, 1, `SELECT count(*) FROM po_plan_row_decisions WHERE evidence_id=? AND review_active=0 AND approval_id IS NULL`, empty)
	id = newID()
	evidence = newID()
	if err := s.write(func(tx *sql.Tx) error {
		return addMessage(tx, evidence, po, operator, "po", "Two actual options are supported by the attached evidence.", "row-decision", "")
	}); err != nil {
		t.Fatal(err)
	}
	if code, _ := post(path, payload(evidence, newID())); code != 409 {
		t.Fatalf("foreign attachment %d", code)
	}
	if code, _ := post(path, payload(evidence, unrelated)); code != 409 {
		t.Fatalf("text-only visual request: %d", code)
	}
	code, receipt := post(path, payload(evidence, attachment))
	if code != 202 {
		t.Fatalf("review %d %s", code, receipt)
	}
	if code, replay := post(path, payload(evidence, attachment)); code != 202 || replay != receipt {
		t.Fatalf("replay %d %s", code, replay)
	}
	if code, _ := post(path, payload(evidence, unrelated)); code != 409 {
		t.Fatalf("changed replay %d", code)
	}
	id = newID()
	if code, _ := post(path, payload(evidence, attachment)); code != 409 {
		t.Fatalf("duplicate row question %d", code)
	}
	waitProjectPlanCount(t, s, 1, `SELECT count(*) FROM approvals WHERE status='pending'`)

	var approval, linked string
	var taskNull bool
	if err := s.db.QueryRow(`SELECT a.id,a.task_id IS NULL,m.attachment_id FROM approvals a JOIN approval_deliveries d ON d.approval_id=a.id JOIN message_attachments m ON m.message_id=d.message_id`).
		Scan(&approval, &taskNull, &linked); err != nil || !taskNull || linked != attachment {
		t.Fatalf("approval %q %v attachment %q: %v", approval, taskNull, linked, err)
	}
	waitProjectPlanCount(t, s, 1, `SELECT count(*) FROM approval_deliveries d JOIN message_attachments m ON m.message_id=d.message_id`)
	close(resume)
	waitProjectPlanCount(t, s, 1, `SELECT count(*) FROM po_assignment_plan_rows WHERE item_key='second' AND status='applied' AND child_task_id IS NOT NULL`)
	waitProjectPlanCount(t, s, 1, `SELECT count(*) FROM approvals WHERE status='pending'`)
	ordinary := newID()
	if _, err := s.db.Exec(`INSERT INTO approvals(id,project_id,task_id,requested_by,title,body,status)
	 VALUES(?,'row-decision',?,?,'Different item','Independent ordinary approval.','pending')`, ordinary, task, po); err != nil {
		t.Fatal(err)
	}
	if code, body := post("/api/projects/row-decision/stop", ""); code != 200 {
		t.Fatalf("stop %d %s", code, body)
	}
	approvalPath := "/api/approvals/" + approval
	if code, _ := post(approvalPath, `{"decision":"approved"}`); code != 400 {
		t.Fatalf("empty choice %d", code)
	}
	for range 2 {
		if code, body := post(approvalPath, `{"decision":"approved","note":"Choose B."}`); code != 200 {
			t.Fatalf("approve %d %s", code, body)
		}
	}
	waitProjectPlanCount(t, s, 1, `SELECT count(*) FROM messages WHERE sender='service' AND recipient=? AND task_id=? AND text LIKE '%Choose B.%'`, po, task)
	waitProjectPlanCount(t, s, 1, `SELECT count(*) FROM po_assignment_plan_rows WHERE item_key='choice' AND status='blocked' AND child_task_id IS NULL`)
	waitProjectPlanCount(t, s, 1, `SELECT count(*) FROM jobs WHERE kind='po_plan_row_answer' AND status='pending'`)
	if code, body := post("/api/projects/row-decision/resume", ""); code != 200 {
		t.Fatalf("resume %d %s", code, body)
	}
	waitProjectPlanCount(t, s, 1, `SELECT count(*) FROM jobs WHERE kind='po_plan_row_answer' AND status='completed'`)
	waitProjectPlanCount(t, s, 1, `SELECT count(*) FROM approvals WHERE id=? AND task_id=? AND status='pending'`, ordinary, task)
	waitProjectPlanCount(t, s, 1, `SELECT count(*) FROM messages WHERE sender=? AND recipient='operator' AND task_id=? AND text='Recorded choice B for this exact row.'`, po, task)
	waitProjectPlanCount(t, s, 0, `SELECT count(*) FROM jobs WHERE kind IN ('approval_approved','approval_denied')`)
}

func TestOrdinaryPOPlanCanAskOneTypedRowDecision(t *testing.T) {
	s := openTest(t, t.TempDir())
	resume := make(chan struct{})
	runner := fastHandoffTestRunner(func(ctx context.Context, req runtimeapi.Request) (runtimeapi.Result, error) {
		switch req.Kind {
		case "operator_message":
			return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "create_project", Project: "typed-decisions", Title: "Test", Body: "Work independent available items."}}}, nil
		case "assignment":
			if !req.InitialProjectPlan {
				t.Errorf("typed intent unavailable: %+v", req)
			}
			return runtimeapi.Result{Actions: []runtimeapi.Action{
				{Type: "create_worker", Title: "Worker"},
				{Type: "queue_work_item", Recipient: "Worker", Title: "Independent", Body: "Do available work.", PlanKey: "ready"},
				{Type: "queue_work_item", Recipient: "Worker", Title: "Exact operator choice", Body: "Follow selected option.", PlanKey: "choice", PlanBlockedReason: "Operator chooses.", DependsOn: []string{"ready"}},
				{Type: runtimeapi.PlanDecisionAction, Project: req.ProjectID, PlanKey: "choice", Title: "Choose A or B", Body: "Which of these supported options should the task use? A or B."},
				{Type: runtimeapi.PlanDecisionAction, Project: req.ProjectID, PlanKey: "ready", Title: "Wrong row", Body: "Should be rejected."},
				{Type: "queue_work_item", Recipient: "Worker", Title: "Visual choice", Body: "Apply selected visual.", PlanKey: "visual", PlanBlockedReason: "Operator requires artwork."},
				{Type: runtimeapi.PlanDecisionAction, Project: req.ProjectID, PlanKey: "visual", Title: "Choose visual", Body: "Should be rejected without a visual.", PlanDecisionEvidence: "visual"},
			}}, nil
		case runtimeapi.PlanRowAnswerKind:
			if !req.PlanRowAnswerAuthorized || !strings.Contains(req.Context[0].Text, "Option A only.") {
				t.Errorf("missing exact approved choice: %+v", req)
				return runtimeapi.Result{}, nil
			}
			return runtimeapi.Result{Text: "I recorded option A.", Actions: []runtimeapi.Action{{Type: "queue_work_item", Project: req.ProjectID}}}, nil
		case "work":
			if err := runtimeapi.StartThroughGate(ctx, func() error { return nil }); err != nil {
				return runtimeapi.Result{}, err
			}
			runtimeapi.NotifyStart(ctx)
			if strings.Contains(req.Instructions, "Do available work.") {
				select {
				case <-resume:
				case <-ctx.Done():
					return runtimeapi.Result{}, ctx.Err()
				}
			}
			if strings.Contains(req.Instructions, "Follow selected option.") && (!strings.Contains(req.Instructions, "Option A only.") || !strings.Contains(req.Instructions, "Implement only that selection")) {
				t.Errorf("worker omitted exact answer: %q", req.Instructions)
			}
			return runtimeapi.Result{Text: "Independent work ran."}, nil
		case "review":
			return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "accept_result"}, {Type: "report", Body: "Accepted."}}}, nil
		default:
			return runtimeapi.Result{}, nil
		}
	})
	stop := runTest(t, s, runner)
	defer stop()
	sendProjectPlanRequest(t, s, "Exercise a direct PO operator choice.")
	waitProjectPlanCount(t, s, 1, `SELECT count(*) FROM approvals a JOIN approval_deliveries d ON d.approval_id=a.id JOIN messages m ON m.id=d.message_id
	 JOIN po_plan_row_decisions x ON x.approval_id=a.id JOIN po_assignment_plan_rows r ON r.plan_job_id=x.plan_job_id AND r.ordinal=x.ordinal
	 WHERE a.status='pending' AND a.task_id IS NULL AND a.title='Choose A or B' AND m.recipient='operator'
	 AND r.item_key='choice' AND r.action_sha256=x.action_sha256 AND r.status='blocked'`)
	waitProjectPlanCount(t, s, 2, `SELECT count(*) FROM po_assignment_plan_communications WHERE action_type='request_plan_decision' AND status='rejected'`)
	waitProjectPlanCount(t, s, 1, `SELECT count(*) FROM jobs WHERE project_id='typed-decisions' AND kind='work' AND status='running'`)
	var approval string
	if err := s.db.QueryRow(`SELECT id FROM approvals WHERE title='Choose A or B'`).Scan(&approval); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		req := httptest.NewRequest(http.MethodPost, "/api/approvals/"+approval, strings.NewReader(`{"decision":"approved","note":"Option A only."}`))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		s.Handler(nil).ServeHTTP(w, req)
		if w.Code != 200 {
			t.Fatalf("decision %d %s", w.Code, w.Body.String())
		}
	}
	waitProjectPlanCount(t, s, 1, `SELECT count(*) FROM jobs WHERE kind='po_plan_row_answer' AND status='completed' AND COALESCE(diagnostic,'')=''`)
	waitProjectPlanCount(t, s, 1, `SELECT count(*) FROM po_plan_row_decisions d JOIN po_assignment_plan_rows r
	  ON r.plan_job_id=d.plan_job_id AND r.ordinal=d.ordinal WHERE d.authorized_for_admission=1 AND r.item_key='choice' AND r.status='pending' AND r.child_task_id IS NULL`)
	close(resume)
	waitProjectPlanCount(t, s, 1, `SELECT count(*) FROM po_assignment_plan_rows r JOIN jobs j ON j.task_id=r.child_task_id AND j.kind='work' AND j.status='completed'
	  WHERE r.status='applied' AND r.item_key='choice' AND r.reason='Admitted with the exact operator decision.'`)
	waitProjectPlanCount(t, s, 2, `SELECT count(*) FROM jobs WHERE project_id='typed-decisions' AND kind='work' AND status='completed'`)

}
