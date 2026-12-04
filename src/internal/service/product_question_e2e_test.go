package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"fmt"
	"image"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

func TestProductQuestionRoutesAcceptedEvidenceWithoutBlockingIndependentWork(t *testing.T) {
	for _, scenario := range []string{"after_idle_followups", "while_child_running", "root_relay_delayed", "root_relay_failed", "root_relay_uncertain", "structured_multiple", "structured_held_parent", "structured_held_parent_independent_wake", "same_issue_independent", "same_issue_unattested", "same_issue_artifact", "same_issue_reuse", "same_issue_auto_assessed", "same_issue_auto_unrelated", "same_issue_auto_stale"} {
		t.Run(scenario, func(t *testing.T) { exerciseProductQuestion(t, scenario) })
	}
}

func TestProductQuestionAnswerOnCleanBlockedParent(t *testing.T) {
	for _, scenario := range []string{"clean_block_fresh", "clean_block_legacy", "clean_block_ambiguous"} {
		t.Run(scenario, func(t *testing.T) { exerciseProductQuestion(t, scenario) })
	}
}

func exerciseProductQuestion(t *testing.T, scenario string) {
	t.Helper()
	sameIssue := strings.HasPrefix(scenario, "same_issue_")
	autoAfterAnswer := strings.HasPrefix(scenario, "same_issue_auto_")
	duringWork := scenario == "while_child_running"
	delayed := strings.HasPrefix(scenario, "root_relay_")
	f := newFastHandoffE2E(t)
	defer f.s.Close()
	if code := postBacklogIntake(f.s, newID(), "Complete the two separately scoped fixture checks."); code != 201 {
		t.Fatal(code)
	}
	rootTurn := claimBacklogStep(t, f.s, "operator_message")
	completeBacklogStep(t, f.s, rootTurn, runtimeapi.Result{Actions: []runtimeapi.Action{
		{Type: "delegate", Project: "alpha", Title: "Product question fixture", Body: "Review the candidate and continue the independent inventory under this assignment."},
	}})
	owner := claimBacklogStep(t, f.s, "assignment")
	candidate := runtimeapi.Action{Type: "queue_work_item", Project: "alpha", Recipient: f.worker, Title: "Candidate", Body: "Produce one candidate evidence file."}
	if sameIssue {
		candidate.PlanKey, candidate.ExternalIssueSource, candidate.ExternalIssueID, candidate.ExternalIssueRole = "candidate", "tracker", "FIX-1", "visual"
	}
	completeBacklogStep(t, f.s, owner, runtimeapi.Result{Actions: []runtimeapi.Action{candidate}})
	work, err := f.s.claim(map[string]bool{f.po: true})
	if err != nil || work == nil || work.Kind != "work" {
		t.Fatalf("candidate work: %v", err)
	}
	var candidateImage bytes.Buffer
	if err := png.Encode(&candidateImage, image.NewRGBA(image.Rect(0, 0, 2, 2))); err != nil {
		t.Fatal(err)
	}
	content := candidateImage.String()
	runner := fastHandoffTestRunner(func(ctx context.Context, req runtimeapi.Request) (runtimeapi.Result, error) {
		if err := runtimeapi.StartThroughGate(ctx, func() error { return nil }); err != nil {
			return runtimeapi.Result{}, err
		}
		runtimeapi.NotifyStart(ctx)
		path := filepath.Join(req.Workspace, "candidate.png")
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			return runtimeapi.Result{}, err
		}
		return runtimeapi.Result{Text: "Prepared a candidate for product selection.", Attachments: []runtimeapi.Attachment{{Path: path, Name: "candidate.png", MediaType: "image/png"}}}, nil
	})
	if err = f.s.runJob(context.Background(), runner, *work); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 6; i++ {
		next, err := f.s.claim(map[string]bool{f.worker: true})
		if err != nil || next == nil {
			t.Fatalf("PO review unavailable: %v", err)
		}
		if next.Kind == "review" && next.Task == work.Task {
			completeBacklogStep(t, f.s, *next, runtimeapi.Result{Actions: []runtimeapi.Action{
				{Type: "accept_result", Recipient: f.worker}, {Type: "report", Body: "Accepted the candidate evidence."},
			}})
			break
		}
		if next.Kind != "po_followup" {
			t.Fatalf("unexpected job: %s", next.Kind)
		}
		completeBacklogStep(t, f.s, *next, runtimeapi.Result{Text: "Await the candidate review."})
	}
	var report, file string
	if err = f.s.db.QueryRow(`SELECT a.message_id,link.attachment_id FROM accepted_task_reports a
   JOIN message_attachments link ON link.message_id=a.message_id WHERE a.task_id=?`, work.Task).Scan(&report, &file); err != nil {
		t.Fatal(err)
	}
	ask := claimBacklogStep(t, f.s, "po_followup")
	if !runtimeapi.ProductQuestionAllowed(ask.Request) || !strings.Contains(ask.Request.Instructions, report) || !strings.Contains(ask.Request.Instructions, file) {
		t.Fatal("ordinary PO planning did not offer accepted question evidence")
	}
	title := "Authoritative final-exit extraction credit"
	original := "Should the server award a passenger their own extraction credit when it confirms they were carried through the final exit? A. Award the passenger their own extraction credit. B. Require them to cross on their own."
	plain := "If a teammate carries a player through the exit, should it count as that player escaping? A. Yes, when the server confirms the player went through the exit. B. No, the player must cross on their own to get credit."
	action := runtimeapi.Action{Type: runtimeapi.ProductQuestionAction, Project: "alpha", ReplyTo: report, Title: title, Body: original, ReferenceIDs: []string{file}}
	heldParent := strings.HasPrefix(scenario, "structured_held_parent")
	structured := scenario == "structured_multiple" || heldParent
	if structured {
		title = "Orthographic preview adjustments"
		original = "Which proposed lighting, focus or background adjustments should the reviewed preview use? Choose one or two."
		plain = "Which changes should we make to the preview? Choose one or two."
		action.Title, action.Body = title, original
		action.ProductChoice = &runtimeapi.ProductChoice{Mode: "multiple", MinSelections: 1, MaxSelections: 2,
			Options: []runtimeapi.ProductChoiceOption{{ID: "a", Label: "Softer light"}, {ID: "b", Label: "Sharper focus"}, {ID: "c", Label: "Neutral background"}}}
	}
	for _, invalid := range []runtimeapi.Action{
		{Type: runtimeapi.ProductQuestionAction, Project: "alpha", ReplyTo: work.Source, Title: action.Title, Body: action.Body},
		{Type: runtimeapi.ProductQuestionAction, Project: "foreign", ReplyTo: report, Title: action.Title, Body: action.Body},
		{Type: runtimeapi.ProductQuestionAction, Project: "alpha", ReplyTo: report, Title: action.Title, Body: action.Body, ReferenceIDs: []string{newID()}},
	} {
		if err := f.s.write(func(tx *sql.Tx) error {
			return f.s.requestProductQuestion(tx, ask, runtimeapi.Result{Actions: []runtimeapi.Action{invalid}}, nil)
		}); err == nil {
			t.Fatal("invalid receipt question was accepted")
		}
	}
	independent := runtimeapi.Action{Type: "queue_work_item", Project: "alpha", Recipient: f.worker, Title: "Independent inventory", Body: "Read the separately authorized inventory without using the candidate."}
	if sameIssue {
		independent.PlanKey, independent.ExternalIssueSource, independent.ExternalIssueID, independent.ExternalIssueRole = "inventory", "tracker", "FIX-1", "inventory"
		if scenario != "same_issue_unattested" && !autoAfterAnswer {
			independent.IndependentProductReportID = report
		}
		if scenario == "same_issue_artifact" {
			independent.ReferenceIDs = []string{file}
		}
		if scenario == "same_issue_reuse" {
			independent.ReuseWorkspaceJob = work.ID
			// Give the retained predecessor a real, digest-checked input pin
			// and prove the ordinary carry routine would inherit these bytes.
			if err := f.s.write(func(tx *sql.Tx) error {
				priorAuthorizer := newID()
				if _, err := tx.Exec(`INSERT INTO jobs(id,agent_id,project_id,task_id,source_id,kind,status,request,next_at)
					SELECT ?,agent_id,project_id,task_id,source_id,'po_continue','completed',request,next_at FROM jobs WHERE id=?`, priorAuthorizer, ask.ID); err != nil {
					return err
				}
				digest := fmt.Sprintf("%x", sha256.Sum256([]byte(content)))
				if _, err := tx.Exec("INSERT INTO worker_reference_inputs VALUES(?,?,?,?,?)", work.Source, file, priorAuthorizer, digest, len(content)); err != nil {
					return err
				}
				if _, err := tx.Exec("SAVEPOINT prove_carry"); err != nil {
					return err
				}
				probe := newID()
				if err := addMessage(tx, probe, f.po, f.worker, "po", "Probe inherited input", "alpha", work.Task); err != nil {
					return err
				}
				po, err := getAgent(tx, ask.Agent)
				if err != nil {
					return fmt.Errorf("test PO: %w", err)
				}
				if err = f.s.carryWorkerReferences(tx, ask, po, f.worker, probe, work.ID); err != nil {
					return fmt.Errorf("carry probe: %w", err)
				}
				var inherited int
				if err = tx.QueryRow("SELECT count(*) FROM worker_reference_inputs WHERE source_id=? AND attachment_id=?", probe, file).Scan(&inherited); err != nil {
					return err
				}
				if inherited != 1 {
					return fmt.Errorf("reference carry did not inherit exact question artifact")
				}
				if _, err = tx.Exec("ROLLBACK TO prove_carry"); err != nil {
					return err
				}
				_, err = tx.Exec("RELEASE prove_carry")
				return err
			}); err != nil {
				t.Fatal(err)
			}
		}
	}
	actions := []runtimeapi.Action{action, independent}
	if heldParent || strings.HasPrefix(scenario, "clean_block_") {
		actions = actions[:1]
	}
	completeBacklogStep(t, f.s, ask, runtimeapi.Result{Actions: actions})
	if sameIssue {
		var status, reason string
		if err := f.s.db.QueryRow("SELECT status,reason FROM po_assignment_plan_rows WHERE plan_job_id=? AND item_key='inventory'", ask.ID).Scan(&status, &reason); err != nil {
			t.Fatal(err)
		}
		if scenario == "same_issue_unattested" {
			if status != "blocked" || reason != pendingTrackedProductReason {
				t.Fatalf("unattested work must preserve the issue fence: %s %s", status, reason)
			}
			if code := postContinuation(f.s, ask.Task, "Review the existing independent inventory row."); code != 202 {
				t.Fatalf("continue existing PO assignment: %d", code)
			}
			retry, err := f.s.claim(map[string]bool{f.worker: true, root: true})
			if err != nil || retry == nil || retry.Kind != "po_continue" {
				t.Fatalf("existing PO continuation unavailable: %v", err)
			}
			if len(retry.Request.ReplanPlanRows) != 1 || retry.Request.ReplanPlanRows[0].ProductIndependenceReport != report ||
				!strings.Contains(retry.Request.ReplanPlanRows[0].ProductIndependenceAction, independent.Body) {
				t.Fatal("PO continuation did not receive the exact question and prior action")
			}
			independent.PlanPredecessor = ask.ID + "/inventory"
			independent.IndependentProductReportID = report
			completeBacklogStep(t, f.s, *retry, runtimeapi.Result{Actions: []runtimeapi.Action{independent}})
			if err = f.s.db.QueryRow("SELECT status,reason FROM po_assignment_plan_rows WHERE plan_job_id=? AND item_key='inventory'", retry.ID).Scan(&status, &reason); err != nil || status != "applied" {
				t.Fatalf("exact prior row was not admitted: %s %s (%v)", status, reason, err)
			}
			return
		}
		if scenario == "same_issue_artifact" {
			if status != "blocked" || !strings.Contains(reason, "exact reviewed artifact") {
				t.Fatalf("product attestation must preserve the artifact fence: %s %s", status, reason)
			}
			return
		}
		if scenario == "same_issue_reuse" {
			if status != "blocked" || !strings.Contains(reason, "cannot inherit a prior workspace") {
				t.Fatalf("product attestation must reject a workspace that would inherit the artifact: %s %s", status, reason)
			}
			return
		}
		if autoAfterAnswer {
			if status != "blocked" || reason != pendingTrackedProductReason {
				t.Fatalf("unanswered question must gate exact work: %s %s", status, reason)
			}
		} else if status != "applied" {
			t.Fatalf("attested independent tracked work was not admitted: %s %s", status, reason)
		}
	}
	var poSource string
	if err = f.s.db.QueryRow("SELECT po_message_id FROM po_product_questions WHERE report_id=?", report).Scan(&poSource); err != nil {
		var diagnostic string
		_ = f.s.db.QueryRow("SELECT COALESCE(diagnostic,'') FROM jobs WHERE id=?", ask.ID).Scan(&diagnostic)
		t.Fatalf("question unavailable: %v (%s)", err, diagnostic)
	}
	relay, err := f.s.claim(map[string]bool{f.po: true, f.worker: true})
	if err != nil || relay == nil || relay.Kind != runtimeapi.RootWorkerQuestionKind || relay.Source != poSource {
		t.Fatalf("Root did not receive the exact PO question: %v", err)
	}
	if strings.Contains(relay.Request.Instructions, "Agent Chat displays the recorded option labels separately") != structured {
		t.Fatal("Root's question presentation did not distinguish typed choices from a legacy text question")
	}
	forward := runtimeapi.Action{Type: runtimeapi.ForwardWorkerQuestionAction, Project: "alpha", ReplyTo: poSource}
	visible := title + "\n\n" + original
	if !delayed {
		forward.Body = plain
		visible = plain
	}
	if err = f.s.write(func(tx *sql.Tx) error {
		if _, e := tx.Exec(`UPDATE jobs SET diagnostic='superseded review' WHERE id=(SELECT job_id FROM accepted_task_reports WHERE message_id=?)`, report); e != nil {
			return e
		}
		manager, e := getAgent(tx, root)
		if e != nil {
			return e
		}
		return f.s.forwardWorkerQuestion(tx, manager, *relay, forward)
	}); err == nil {
		t.Fatal("stale receipt was forwarded")
	}
	waitProjectPlanCount(t, f.s, 0, "SELECT count(*) FROM po_product_questions WHERE report_id=? AND root_message_id IS NOT NULL", report)
	var shown string
	finishRelay := func() {
		t.Helper()
		completeBacklogStep(t, f.s, *relay, runtimeapi.Result{Actions: []runtimeapi.Action{forward}})
		if err = f.s.db.QueryRow(`SELECT q.root_message_id FROM po_product_questions q JOIN messages m ON m.id=q.root_message_id
  JOIN message_attachments f ON f.message_id=m.id AND f.attachment_id=?
  WHERE q.report_id=? AND m.sender='root' AND m.recipient='operator' AND m.task_id=? AND m.text=?`, file, report, owner.Task, visible).Scan(&shown); err != nil {
			t.Fatal(err)
		}
		waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM po_product_questions q JOIN messages saved ON saved.id=q.po_message_id WHERE q.root_message_id=? AND saved.text=? AND q.report_id=?", shown, title+"\n\n"+original, report)
		response := httptest.NewRecorder()
		f.s.Handler(nil).ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/state", nil))
		if response.Code != 200 {
			t.Fatalf("operator state: %d", response.Code)
		}
		jq, err := exec.LookPath("jq")
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(jq, "-e", "--arg", "id", shown, "--arg", "visible", visible, "--arg", "source", poSource,
			`.messages | (any(.[]; .id==$id and .text==$visible)) and (all(.[]; .id!=$source))`)
		cmd.Stdin = response.Body
		if data, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("operator state question copy or privacy changed: %v %s", err, data)
		}
		dl := httptest.NewRecorder()
		f.s.Handler(nil).ServeHTTP(dl, httptest.NewRequest(http.MethodGet, "/api/attachments/"+file+"/preview", nil))
		if dl.Code != 200 || dl.Header().Get("Content-Type") != "image/png" || dl.Body.String() != content {
			t.Fatalf("operator cannot read exact attachment: HTTP %d", dl.Code)
		}
	}
	if !delayed {
		finishRelay()
	}

	if heldParent {
		exerciseAnswerWhileParentHeld(t, f, owner.Task, shown, work.Task, scenario == "structured_held_parent_independent_wake")
		return
	}
	waitProjectPlanCount(t, f.s, 0, "SELECT count(*) FROM approvals WHERE task_id=?", owner.Task)

	if err = f.s.write(func(tx *sql.Tx) error {
		po, err := getAgent(tx, f.po)
		if err != nil {
			return err
		}
		return f.s.applyAction(tx, po, ask, runtimeapi.Action{Type: "report", Recipient: root, Body: "Invalid premature closure."})
	}); err == nil {
		t.Fatal("unanswered question allowed parent closeout")
	}
	if err = f.s.write(func(tx *sql.Tx) error {
		return guardPendingProductDependency(tx, owner.Task, runtimeapi.Action{ReferenceIDs: []string{file}}, nil)
	}); err == nil {
		t.Fatal("exact receipt-dependent work was not gated")
	}

	if scenario == "resolved_elsewhere" || scenario == "resolved_elsewhere_race" {
		exerciseProductQuestionResolution(t, f, ask, shown, report, file, scenario == "resolved_elsewhere_race")
		return
	}

	if strings.HasPrefix(scenario, "clean_block_") {
		exerciseCleanBlockedProductReply(t, f.s, ask, shown, scenario)
		return
	}

	if autoAfterAnswer {
		answer := newID()
		req := httptest.NewRequest(http.MethodPost, "/api/messages", strings.NewReader(fmt.Sprintf(`{"id":%q,"recipient":"root","reply_to":%q,"text":"Select B for the existing concept only."}`, answer, shown)))
		req.Header.Set("Content-Type", "application/json")
		reply := httptest.NewRecorder()
		f.s.Handler(nil).ServeHTTP(reply, req)
		if reply.Code != http.StatusCreated {
			t.Fatalf("exact operator answer HTTP %d: %s", reply.Code, reply.Body)
		}
		assessment := claimBacklogStep(t, f.s, runtimeapi.LocalHoldAnswerAssessmentKind)
		if !assessment.Request.ProductAnswerEvidence || len(assessment.Request.Context) != 1 || len(assessment.Request.Context[0].Attachments) != 1 || assessment.Request.Context[0].Attachments[0].ID != file {
			t.Fatal("the authenticated answer lost the exact image shown with its question")
		}
		if err := f.s.materialize(assessment.Request); err != nil {
			t.Fatal(err)
		}
		if err := f.s.write(func(tx *sql.Tx) error {
			foreign := assessment
			foreign.Project = "other-project"
			bound, current, err := f.s.productQuestionAssessmentCurrent(tx, foreign)
			if err != nil {
				return err
			}
			if !bound || current {
				return fmt.Errorf("cross-project assessment was accepted")
			}
			tampered := assessment
			tampered.Request.Context = append([]runtimeapi.Message(nil), assessment.Request.Context...)
			tampered.Request.Context[0].Attachments = append([]runtimeapi.AttachmentRef(nil), assessment.Request.Context[0].Attachments...)
			tampered.Request.Context[0].Attachments[0].ID = newID()
			bound, current, err = f.s.productQuestionAssessmentCurrent(tx, tampered)
			if err != nil {
				return err
			}
			if !bound || current {
				return fmt.Errorf("altered image evidence was accepted")
			}
			if _, err = tx.Exec("SAVEPOINT stale_evidence"); err != nil {
				return err
			}
			if _, err = tx.Exec("UPDATE jobs SET diagnostic='stale' WHERE id=(SELECT job_id FROM accepted_task_reports WHERE message_id=?)", report); err != nil {
				return err
			}
			bound, current, err = f.s.productQuestionAssessmentCurrent(tx, assessment)
			if err != nil {
				return err
			}
			if !bound || current {
				return fmt.Errorf("stale report assessment was accepted")
			}
			if _, err = tx.Exec("ROLLBACK TO stale_evidence"); err != nil {
				return err
			}
			if _, err = tx.Exec("RELEASE stale_evidence"); err != nil {
				return err
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		completeBacklogStep(t, f.s, assessment, runtimeapi.Result{Text: "The answer selects B for this candidate only."})
		waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM po_followups WHERE trigger_id=? AND phase='assigned' AND ordinal=2", assessment.ID)
		if scenario == "same_issue_auto_stale" {
			if err := f.s.write(func(tx *sql.Tx) error {
				_, err := tx.Exec("UPDATE po_assignment_plan_rows SET status='pending' WHERE plan_job_id=? AND item_key='inventory'", ask.ID)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if next, err := f.s.claim(map[string]bool{root: true, f.worker: true}); err != nil || next != nil {
				t.Fatalf("stale planned wake reached a runner: %v %v", next, err)
			}
			waitProjectPlanCount(t, f.s, 1, `SELECT count(*) FROM po_followups f JOIN jobs j ON j.source_id=f.source_id
				WHERE f.trigger_id=? AND j.status='completed' AND j.diagnostic LIKE 'The saved work or its authority changed%'`, assessment.ID)
			return
		}
		wake := claimBacklogStep(t, f.s, "po_followup")
		if wake.Agent != f.po || wake.Task != ask.Task || !strings.Contains(wake.Request.Instructions, independent.Body) {
			t.Fatal("automatic wake missed its exact PO, parent or saved action")
		}
		independent.PlanPredecessor = ask.ID + "/inventory"
		if scenario == "same_issue_auto_unrelated" {
			independent.Body = "Work outside the saved scope."
		}
		completeBacklogStep(t, f.s, wake, runtimeapi.Result{Actions: []runtimeapi.Action{independent}})
		if scenario == "same_issue_auto_unrelated" {
			waitProjectPlanCount(t, f.s, 0, "SELECT count(*) FROM tasks WHERE title='Independent inventory'")
		} else {
			waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM jobs j JOIN tasks t ON t.id=j.task_id WHERE j.kind='work' AND j.status='pending' AND t.title='Independent inventory'")
			worker := claimBacklogStep(t, f.s, "work")
			started := false
			runner := fastHandoffTestRunner(func(ctx context.Context, req runtimeapi.Request) (runtimeapi.Result, error) {
				if err := runtimeapi.StartThroughGate(ctx, func() error { started = true; return nil }); err != nil {
					return runtimeapi.Result{}, err
				}
				runtimeapi.NotifyStart(ctx)
				return runtimeapi.Result{Text: "Completed exact assessed work."}, nil
			})
			if err := f.s.runJob(context.Background(), runner, worker); err != nil || !started {
				t.Fatalf("exact work did not pass the normal worker start gate: %v", err)
			}
		}
		waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM po_followups WHERE trigger_id=?", assessment.ID)
		return
	}
	separate, err := f.s.claim(map[string]bool{f.po: true})
	if err != nil || separate == nil || separate.Kind != "work" || separate.Task == work.Task {
		t.Fatalf("independent child could not claim: %v", err)
	}
	answer := newID()
	text := "Select B for the existing concept only."
	postAnswer := func() {
		if structured {
			list := choiceRequest(f.s, http.MethodGet, "/api/product-questions", "")
			if list.Code != 200 || !strings.Contains(list.Body.String(), shown) || !strings.Contains(list.Body.String(), "Softer light") {
				t.Fatalf("forwarded choice missing in public list: %d %s", list.Code, list.Body)
			}
			projection := exec.Command("jq", "-e", "--arg", "id", shown, "--arg", "plain", visible, "--arg", "file", file,
				`any(.[]; .message_id==$id and .room_id=="dm:operator:root" and .title=="Project decision" and .body==$plain and
				.attachments==[{id:$file,name:"candidate.png",media_type:"image/png",url:("/api/attachments/"+$file)}])`)
			projection.Stdin = strings.NewReader(list.Body.String())
			if out, err := projection.CombinedOutput(); err != nil {
				t.Fatalf("structured sidebar did not use visible plain copy: %v %s", err, out)
			}
			path := "/api/messages/" + shown + "/choose"
			parentStatus := func(status string) {
				t.Helper()
				if err := f.s.write(func(tx *sql.Tx) error {
					_, err := tx.Exec("UPDATE tasks SET status=? WHERE id=?", status, owner.Task)
					return err
				}); err != nil {
					t.Fatal(err)
				}
			}
			parentStatus("blocked")
			blocked := choiceRequest(f.s, http.MethodGet, "/api/product-questions", "")
			if blocked.Code != 200 || !strings.Contains(blocked.Body.String(), shown) ||
				!strings.Contains(blocked.Body.String(), `"answerable":false`) ||
				!strings.Contains(blocked.Body.String(), `"unavailable_reason":`) {
				t.Fatalf("temporarily blocked question disappeared: %d %s", blocked.Code, blocked.Body)
			}
			if attempted := choiceRequest(f.s, http.MethodPost, path, `{"selected_ids":["a"]}`); attempted.Code != 409 {
				t.Fatalf("stale answer used unavailable parent: %d", attempted.Code)
			}
			waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM product_choice_cards WHERE message_id=? AND answer_id IS NULL", shown)
			parentStatus("assigned")
			write := func(query string, args ...any) {
				t.Helper()
				if err := f.s.write(func(tx *sql.Tx) error { _, err := tx.Exec(query, args...); return err }); err != nil {
					t.Fatal(err)
				}
			}
			write("INSERT INTO task_holds(job_id,task_id,project_id,po_id,phase,assignment_id,root_source_id,status) VALUES(?,?,'alpha',?,'assigned',?,?,'active')",
				separate.ID, separate.Task, f.po, separate.Source, separate.Source)
			independent := choiceRequest(f.s, http.MethodGet, "/api/product-questions", "")
			if independent.Code != 200 || !strings.Contains(independent.Body.String(), shown) || strings.Contains(independent.Body.String(), `"answerable":false`) {
				t.Fatalf("unrelated child hold affected question: %d %s", independent.Code, independent.Body)
			}
			retirement := newID()
			write("INSERT INTO operator_task_retirements(request_id,task_id,uncertain_job_id,note,retired_at) VALUES(?,?,?,?,?)", retirement, work.Task, work.ID, "fixture retirement", now())
			write("INSERT INTO project_team_retired(kind,id,task_retirement_id) VALUES('task',?,?)", work.Task, retirement)
			retired := choiceRequest(f.s, http.MethodGet, "/api/product-questions", "")
			if retired.Code != 200 || strings.Contains(retired.Body.String(), shown) {
				t.Fatalf("retired evidence left an actionable question: %d %s", retired.Code, retired.Body)
			}
			if attempted := choiceRequest(f.s, http.MethodPost, path, `{"selected_ids":["a"]}`); attempted.Code != 409 {
				t.Fatalf("retired receipt accepted a selection: %d", attempted.Code)
			}
			write("DELETE FROM project_team_retired WHERE kind='task' AND id=?", work.Task)
			write("DELETE FROM operator_task_retirements WHERE request_id=?", retirement)
			for _, ids := range []string{`["a","a"]`, `["a","b","c"]`, `["foreign"]`} {
				invalid := choiceRequest(f.s, http.MethodPost, path, `{"selected_ids":`+ids+`}`)
				if invalid.Code != 400 {
					t.Fatalf("invalid multiple choice: %d", invalid.Code)
				}
			}
			freeTextID := newID()
			ordinary := make(chan *httptest.ResponseRecorder, 1)
			go func() {
				ordinary <- choiceRequest(f.s, http.MethodPost, "/api/messages", fmt.Sprintf(`{"id":%q,"recipient":"root","reply_to":%q,"text":"Choose another option."}`, freeTextID, shown))
			}()
			first := choiceRequest(f.s, http.MethodPost, path, `{"selected_ids":["b","a"]}`)
			rejected := <-ordinary
			if rejected.Code != http.StatusConflict {
				t.Fatalf("free-text submit won against structured card: %d %s", rejected.Code, rejected.Body)
			}
			waitProjectPlanCount(t, f.s, 0, "SELECT count(*) FROM messages WHERE id=?", freeTextID)
			retry := choiceRequest(f.s, http.MethodPost, path, `{"selected_ids":["a","b"]}`)
			if first.Code != 200 || retry.Code != 200 || first.Body.String() != retry.Body.String() ||
				!strings.Contains(first.Body.String(), `"selected_ids":["a","b"]`) {
				t.Fatalf("multiple choice canonical receipt: %d %s and %d %s", first.Code, first.Body, retry.Code, retry.Body)
			}
			if err := f.s.db.QueryRow("SELECT answer_id FROM product_choice_cards WHERE message_id=?", shown).Scan(&answer); err != nil {
				t.Fatal(err)
			}
			text = "Softer light (a)"
			return
		}
		for _, id := range []string{answer, answer, newID()} {
			req := httptest.NewRequest(http.MethodPost, "/api/messages", strings.NewReader(fmt.Sprintf(`{"id":%q,"recipient":"root","reply_to":%q,"text":%q}`, id, shown, text)))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			f.s.Handler(nil).ServeHTTP(w, req)
			if w.Code != 201 && w.Code != 200 {
				t.Fatalf("quoted answer HTTP %d: %s", w.Code, w.Body.String())
			}
		}
	}
	started := false
	dry := fastHandoffTestRunner(func(ctx context.Context, req runtimeapi.Request) (runtimeapi.Result, error) {
		if err := runtimeapi.StartThroughGate(ctx, func() error { started = true; return nil }); err != nil {
			return runtimeapi.Result{}, err
		}
		runtimeapi.NotifyStart(ctx)
		if duringWork {
			waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM jobs WHERE id=? AND status='running'", separate.ID)
			postAnswer()
		}
		return runtimeapi.Result{Text: "Independent inventory complete."}, nil
	})
	if err = f.s.runJob(context.Background(), dry, *separate); err != nil || !started {
		t.Fatalf("independent child did not start while awaiting answer: %v", err)
	}

	if !duringWork {
		reviewed := false
		for i := 0; i < 6; i++ {
			next, err := f.s.claim(map[string]bool{f.worker: true, root: true})
			if err != nil {
				t.Fatal(err)
			}
			if next == nil {
				break
			}
			switch {
			case next.Kind == "review" && next.Task == separate.Task:
				completeBacklogStep(t, f.s, *next, runtimeapi.Result{Actions: []runtimeapi.Action{
					{Type: "accept_result", Recipient: f.worker}, {Type: "report", Body: "Accepted the independent inventory."},
				}})
				reviewed = true
			case next.Kind == "po_followup" && next.Task == owner.Task:
				completeBacklogStep(t, f.s, *next, runtimeapi.Result{Text: "The independent inventory is complete. Waiting for the product choice."})
			default:
				t.Fatalf("unexpected job before late answer: %s", next.Kind)
			}
		}
		if !reviewed {
			t.Fatal("independent result was not reviewed before the late answer")
		}
		var parentStatus string
		if err := f.s.db.QueryRow("SELECT status FROM tasks WHERE id=?", owner.Task).Scan(&parentStatus); err != nil || parentStatus != "assigned" {
			t.Fatalf("passive planning exhausted into a hold instead of waiting for the exact question: status=%q err=%v", parentStatus, err)
		}
		if delayed {
			waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM workflow_notices WHERE event_key=?", "product-question-wait:"+owner.Task)
			waitProjectPlanCount(t, f.s, 0, "SELECT count(*) FROM po_product_questions WHERE report_id=? AND root_message_id IS NOT NULL", report)
			switch scenario {
			case "root_relay_failed":
				completeBacklogStep(t, f.s, *relay, runtimeapi.Result{Text: "No forward action."})
				waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM jobs WHERE id=? AND status='completed' AND diagnostic IS NOT NULL", relay.ID)
			case "root_relay_uncertain":
				if err := f.s.disposition(relay.ID, "uncertain", "Fixture relay outcome unknown", 0); err != nil {
					t.Fatal(err)
				}
				waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM jobs WHERE id=? AND status='uncertain' AND diagnostic='Fixture relay outcome unknown'", relay.ID)
			default:
				finishRelay()
			}
			if scenario != "root_relay_delayed" {
				waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM tasks WHERE id=? AND status='blocked'", owner.Task)
				waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM workflow_notices WHERE event_key=?", "product-question-relay-ended:"+relay.ID)
				waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM po_product_questions WHERE report_id=? AND root_message_id IS NULL AND answer_id IS NULL", report)
				waitProjectPlanCount(t, f.s, 0, "SELECT count(*) FROM jobs WHERE task_id=? AND status IN ('pending','submitted','running')", owner.Task)
				return
			}
		}
		postAnswer()
	}
	waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM po_product_questions WHERE answer_id=? AND assessment_job_id IS NOT NULL", answer)
	var assessmentJob string
	if err = f.s.db.QueryRow("SELECT assessment_job_id FROM po_product_questions WHERE answer_id=?", answer).Scan(&assessmentJob); err != nil {
		t.Fatal(err)
	}
	for range 6 {
		next, err := f.s.claim(map[string]bool{f.worker: true})
		if err != nil || next == nil {
			t.Fatalf("PO answer assessment not claimable: %v", err)
		}
		if next.ID == assessmentJob {
			if next.Agent != f.po || next.Kind != runtimeapi.LocalHoldAnswerAssessmentKind || len(next.Request.Context) != 1 ||
				!strings.Contains(next.Request.Context[0].Text, text) || !strings.Contains(next.Request.Context[0].Text, answer) {
				t.Fatal("exact authenticated answer did not reach the originally appointed PO")
			}
			completeBacklogStep(t, f.s, *next, runtimeapi.Result{Text: "The answer selects B for this candidate only."})
			break
		}
		if next.Kind == "review" {
			completeBacklogStep(t, f.s, *next, runtimeapi.Result{Actions: []runtimeapi.Action{
				{Type: "accept_result", Recipient: f.worker}, {Type: "report", Body: "Accepted independent progress."},
			}})
		} else if next.Kind == "po_followup" {
			completeBacklogStep(t, f.s, *next, runtimeapi.Result{Text: "Await the scoped answer."})
		} else {
			t.Fatalf("unexpected job %s", next.Kind)
		}
	}
	waitProjectPlanCount(t, f.s, 1, `SELECT count(*) FROM po_product_questions q JOIN messages m ON m.id=q.assessment_id
  JOIN message_replies edge ON edge.message_id=m.id AND edge.parent_id=q.po_message_id WHERE q.answer_id=? AND m.sender=? AND m.recipient='root'`, answer, f.po)
}

func exerciseAnswerWhileParentHeld(t *testing.T, f fastHandoffE2E, parent, question, child string, independentTarget bool) {
	t.Helper()
	if code := postContinuation(f.s, parent, "Keep implementation paused while the already delivered question is answered."); code != http.StatusAccepted {
		t.Fatalf("ordinary PO planning continuation HTTP %d", code)
	}
	planning := claimBacklogStep(t, f.s, "po_continue")
	completeBacklogStep(t, f.s, planning, runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "hold_task", Body: "Wait for the operator's recorded choice before any implementation."}}})
	waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM task_holds WHERE job_id=? AND task_id=? AND status='active'", planning.ID, parent)
	var target string
	if independentTarget {
		target = addFastHandoffAssignment(t, f, "Separately authorized independent work", "assigned")
		waitProjectPlanCount(t, f.s, 0, "SELECT count(*) FROM jobs WHERE task_id=? AND status IN ('pending','submitted','running')", target)
	}

	setStopped := func(stopped int) {
		t.Helper()
		if err := f.s.write(func(tx *sql.Tx) error {
			_, err := tx.Exec("UPDATE projects SET stopped=? WHERE id='alpha'", stopped)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	setStopped(1)
	path := "/api/messages/" + question + "/choose"
	const choice = `{"selected_ids":["a"],"note":"Reviewed visual direction only."}`
	stopped := choiceRequest(f.s, http.MethodGet, "/api/product-questions", "")
	if stopped.Code != http.StatusOK || !strings.Contains(stopped.Body.String(), "This project is stopped.") {
		t.Fatalf("a stopped project exposed an answerable question: %d %s", stopped.Code, stopped.Body)
	}
	if rejected := choiceRequest(f.s, http.MethodPost, path, choice); rejected.Code != http.StatusConflict {
		t.Fatalf("a stopped project recorded the choice: %d %s", rejected.Code, rejected.Body)
	}
	setStopped(0)
	setEvidenceStatus := func(status string) {
		t.Helper()
		if err := f.s.write(func(tx *sql.Tx) error {
			_, err := tx.Exec("UPDATE tasks SET status=? WHERE id=?", status, child)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	setEvidenceStatus("blocked")
	if rejected := choiceRequest(f.s, http.MethodPost, path, choice); rejected.Code != http.StatusConflict {
		t.Fatalf("a held parent accepted a choice after loss of completed evidence: %d %s", rejected.Code, rejected.Body)
	}
	setEvidenceStatus("completed")
	list := choiceRequest(f.s, http.MethodGet, "/api/product-questions", "")
	projection := exec.Command("jq", "-e", "--arg", "id", question, `any(.[]; .message_id==$id and .answerable!=false and .choice.mode=="multiple")`)
	projection.Stdin = list.Body
	if data, err := projection.CombinedOutput(); list.Code != http.StatusOK || err != nil {
		t.Fatalf("authentic parent hold hid its delivered question: HTTP %d %v %s", list.Code, err, data)
	}
	for i := 0; i < 2; i++ {
		if answer := choiceRequest(f.s, http.MethodPost, path, choice); answer.Code != http.StatusOK {
			t.Fatalf("exact held question refused a valid structured answer: %d %s", answer.Code, answer.Body)
		}
	}
	var answerJob string
	if err := f.s.db.QueryRow("SELECT assessment_job_id FROM po_product_questions WHERE root_message_id=? AND answer_id IS NOT NULL", question).Scan(&answerJob); err != nil {
		t.Fatal(err)
	}
	var assessment *job
	for range 5 {
		next, err := f.s.claim(map[string]bool{root: true, f.worker: true})
		if err != nil || next == nil {
			t.Fatalf("exact PO assessment was not claimable: %v", err)
		}
		if next.ID == answerJob {
			assessment = next
			break
		}
		if next.Task == parent || next.Kind != "po_followup" {
			t.Fatalf("held parent unexpectedly received or displaced assessment with %s on task %s", next.Kind, next.Task)
		}
		completeBacklogStep(t, f.s, *next, runtimeapi.Result{Text: "No change to the separately owned task."})
	}
	if assessment == nil || assessment.Agent != f.po || assessment.Kind != runtimeapi.LocalHoldAnswerAssessmentKind ||
		len(assessment.Request.Context) != 1 || !strings.Contains(assessment.Request.Context[0].Text, "Reviewed visual direction only.") {
		t.Fatal("exact scoped PO assessment did not receive the authenticated answer")
	}
	completeBacklogStep(t, f.s, *assessment, runtimeapi.Result{Text: "The answer records the visual choice only. The hold remains active."})
	waitProjectPlanCount(t, f.s, 1, `SELECT count(*) FROM po_product_questions q JOIN jobs j ON j.id=q.assessment_job_id
		WHERE q.root_message_id=? AND q.assessment_id IS NOT NULL AND j.status='completed' AND COALESCE(j.diagnostic,'')=''`, question)
	waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM task_holds h JOIN tasks t ON t.id=h.task_id WHERE h.job_id=? AND h.status='active' AND t.status='blocked'", planning.ID)
	waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM po_work_items WHERE parent_task_id=? AND child_task_id=?", parent, child)
	waitProjectPlanCount(t, f.s, 0, "SELECT count(*) FROM po_work_items WHERE parent_task_id=? AND child_task_id<>?", parent, child)
	waitProjectPlanCount(t, f.s, 0, "SELECT count(*) FROM po_followups WHERE trigger_id=?", answerJob)
	waitProjectPlanCount(t, f.s, 0, "SELECT count(*) FROM jobs WHERE kind='root_independent_backlog'")
	if target == "" {
		waitProjectPlanCount(t, f.s, 0, "SELECT count(*) FROM independent_parent_wakes WHERE source_job_id=? AND wake_source_id IS NOT NULL", answerJob)
		return
	}
	var planJob string
	if err := f.s.db.QueryRow(`SELECT j.id FROM independent_parent_wakes w
	 JOIN jobs j ON j.source_id=w.wake_source_id AND j.task_id=w.target_task_id AND j.kind='po_followup'
	 WHERE w.source_job_id=? AND w.target_task_id=? AND w.outcome='po'`, answerJob, target).Scan(&planJob); err != nil {
		t.Fatalf("the exact assessment did not wake the distinct authorized parent: %v", err)
	}
	if err := f.s.write(func(tx *sql.Tx) error { return f.s.wakeIndependentAfterProductAssessment(tx, *assessment) }); err != nil {
		t.Fatal(err)
	}
	waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM jobs WHERE task_id=? AND kind='po_followup'", target)
	plan := claimBacklogStep(t, f.s, "po_followup")
	if plan.ID != planJob && plan.Task == f.task {
		completeBacklogStep(t, f.s, plan, runtimeapi.Result{Text: "No further work on the original independent assignment."})
		plan = claimBacklogStep(t, f.s, "po_followup")
	}
	if plan.ID != planJob || plan.Task != target || strings.Contains(plan.Request.Instructions, "Reviewed visual direction only.") {
		t.Fatalf("unexpected claimed follow-up: job %s, task %s", plan.ID, plan.Task)
	}
	completeBacklogStep(t, f.s, plan, runtimeapi.Result{Actions: []runtimeapi.Action{{
		Type: "queue_work_item", Project: "alpha", Recipient: f.worker, Title: "Independent inventory", Body: "Inspect only the separately authorized fixture.",
	}}})
	worker := claimBacklogStep(t, f.s, "work")
	runner := fastHandoffTestRunner(func(ctx context.Context, req runtimeapi.Request) (runtimeapi.Result, error) {
		if err := runtimeapi.StartThroughGate(ctx, func() error { return nil }); err != nil {
			return runtimeapi.Result{}, err
		}
		runtimeapi.NotifyStart(ctx)
		return runtimeapi.Result{Text: "Completed independent inventory."}, nil
	})
	if err := f.s.runJob(context.Background(), runner, worker); err != nil {
		t.Fatal(err)
	}
	waitProjectPlanCount(t, f.s, 1, `SELECT count(*) FROM po_work_items i JOIN jobs j ON j.task_id=i.child_task_id
	 JOIN job_attempt_timing t ON t.job_id=j.id AND t.invoked_at IS NOT NULL WHERE i.parent_task_id=? AND j.id=?`, target, worker.ID)
	waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM task_holds h JOIN tasks t ON t.id=h.task_id WHERE h.job_id=? AND h.status='active' AND t.status='blocked'", planning.ID)
}

func exerciseCleanBlockedProductReply(t *testing.T, s *Service, ask job, question, scenario string) {
	t.Helper()
	answer := newID()
	const text = "Use neither of the supplied concepts. Review the other references."
	reply := func(id string) *httptest.ResponseRecorder {
		return choiceRequest(s, http.MethodPost, "/api/messages", fmt.Sprintf(`{"id":%q,"recipient":"root","reply_to":%q,"text":%q}`, id, question, text))
	}
	adopt := func(id string) *httptest.ResponseRecorder {
		return choiceRequest(s, http.MethodPost, "/api/product-questions/"+question+"/adopt-reply", fmt.Sprintf(`{"reply_message_id":%q}`, id))
	}
	legacy := func(id string) {
		t.Helper()
		if err := s.write(func(tx *sql.Tx) error {
			if err := addMessage(tx, id, operator, root, "operator", text, "", ""); err != nil {
				return err
			}
			_, err := tx.Exec("INSERT INTO message_replies(message_id,parent_id) VALUES(?,?)", id, question)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	// Reproduce a legacy snapshot: assigned-phase PO follow-up persisted a clean
	// blocked notification after the exact question, without imposing a hold.
	if err := s.write(func(tx *sql.Tx) error {
		_, err := tx.Exec("UPDATE tasks SET status='blocked' WHERE id=?", ask.Task)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if rejected := reply(answer); rejected.Code != http.StatusConflict {
		t.Fatalf("unproven block must reject the quote atomically: %d %s", rejected.Code, rejected.Body)
	}
	waitProjectPlanCount(t, s, 0, "SELECT count(*) FROM messages WHERE id=?", answer)
	if scenario != "clean_block_fresh" {
		legacy(answer)
	}
	if scenario == "clean_block_ambiguous" {
		legacy(newID())
	}
	if err := s.write(func(tx *sql.Tx) error {
		return workflowNotice(tx, ask.Project, "blocked:"+ask.ID, genericBlockedNotice)
	}); err != nil {
		t.Fatal(err)
	}
	updateProjectStopped := func(stopped int) {
		t.Helper()
		if err := s.write(func(tx *sql.Tx) error {
			_, err := tx.Exec("UPDATE projects SET stopped=? WHERE id=?", stopped, ask.Project)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	if scenario == "clean_block_legacy" {
		updateProjectStopped(1)
		if stopped := adopt(answer); stopped.Code != http.StatusConflict {
			t.Fatalf("adoption accepted on a stopped project: %d %s", stopped.Code, stopped.Body)
		}
		updateProjectStopped(0)
		if wrong := adopt(newID()); wrong.Code != http.StatusConflict {
			t.Fatalf("adoption replaced the original reply's identity: %d %s", wrong.Code, wrong.Body)
		}
	}
	list := choiceRequest(s, http.MethodGet, "/api/product-questions", "")
	projected := exec.Command("jq", "-e", "--arg", "id", question, `any(.[]; .message_id==$id and .answerable!=false)`)
	projected.Stdin = strings.NewReader(list.Body.String())
	if out, err := projected.CombinedOutput(); list.Code != http.StatusOK || err != nil {
		t.Fatalf("clean blocker discarded the answer lane: HTTP %d %v %s", list.Code, err, out)
	}
	if scenario == "clean_block_ambiguous" {
		if result := adopt(answer); result.Code != http.StatusConflict {
			t.Fatalf("ambiguous legacy replies must not be interpreted: %d %s", result.Code, result.Body)
		}
		waitProjectPlanCount(t, s, 0, "SELECT count(*) FROM po_product_questions WHERE root_message_id=? AND answer_id IS NOT NULL", question)
		return
	}
	if scenario == "clean_block_legacy" {
		if rejected := reply(newID()); rejected.Code != http.StatusConflict {
			t.Fatalf("fresh quote must not replace the historical quote: %d %s", rejected.Code, rejected.Body)
		}
		first, retry, wrong := adopt(answer), adopt(answer), adopt(newID())
		if first.Code != http.StatusOK || retry.Code != http.StatusOK || first.Body.String() != retry.Body.String() || wrong.Code != http.StatusConflict {
			t.Fatalf("legacy adoption must preserve one exact assessment receipt: %d %s / %d %s / %d", first.Code, first.Body, retry.Code, retry.Body, wrong.Code)
		}
	} else if result := reply(answer); result.Code != http.StatusCreated {
		t.Fatalf("authentic quote did not reach clean blocked lane: %d %s", result.Code, result.Body)
	}
	waitProjectPlanCount(t, s, 1, "SELECT count(*) FROM message_replies WHERE parent_id=? AND message_id=?", question, answer)
	next := claimBacklogStep(t, s, runtimeapi.LocalHoldAnswerAssessmentKind)
	if next.Task != ask.Task || next.Agent != ask.Agent || len(next.Request.Context) != 1 || !strings.Contains(next.Request.Context[0].Text, text) {
		t.Fatal("assessment did not receive the exact existing PO, parent, and answer")
	}
	completeBacklogStep(t, s, next, runtimeapi.Result{Text: "The answer says to review the other references."})
	waitProjectPlanCount(t, s, 1, "SELECT count(*) FROM po_product_questions WHERE answer_id=? AND assessment_id IS NOT NULL", answer)
	waitProjectPlanCount(t, s, 1, "SELECT count(*) FROM tasks WHERE id=? AND status='blocked'", ask.Task)
	waitProjectPlanCount(t, s, 0, "SELECT count(*) FROM po_followups WHERE trigger_id=?", next.ID)
}
