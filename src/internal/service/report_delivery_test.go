package service

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

const privateReport = "Private PO details for Root review"

func reportWithArtifacts(t *testing.T) (*Service, job, []string) {
	t.Helper()
	return reportWithArtifactsText(t, privateReport)
}

func reportWithArtifactsText(t *testing.T, reportText string, typed ...runtimeapi.Action) (*Service, job, []string) {
	t.Helper()
	s, review, parent, worker, _ := childReviewFixture(t)
	t.Cleanup(func() { s.Close() })
	names := []string{"worker-proof.txt", "worker-source.txt", "worker-verification.txt"}
	var refs []runtimeapi.Attachment
	if err := s.write(func(tx *sql.Tx) error {
		for _, name := range names {
			id := newID()
			if _, err := tx.Exec(`INSERT INTO attachments VALUES (?,?,?,'text/plain',?)`, id, review.Source, name, []byte(name)); err != nil {
				return err
			}
			refs = append(refs, runtimeapi.Attachment{Path: filepath.Join(s.dir, "attachments", id), Name: name, MediaType: "text/plain"})
		}
		return addMessage(tx, newID(), operator, review.Agent, "operator", "Private operator input", review.Project, parent)
	}); err != nil {
		t.Fatal(err)
	}

	submit := func(j job, report string, refs []runtimeapi.Attachment, actions ...runtimeapi.Action) {
		t.Helper()
		actions = append(actions, runtimeapi.Action{Type: "report", Body: report})
		result := runtimeapi.Result{
			Text:        "Unrelated private commentary",
			Actions:     actions,
			Attachments: refs,
		}
		if err := s.finish(j, result); err != nil {
			t.Fatal(err)
		}
	}

	submit(review, "Accepted child", refs, runtimeapi.Action{Type: "accept_result", Recipient: worker})
	planning, err := s.claim(map[string]bool{root: true})
	if err != nil || planning == nil || planning.Task != parent {
		t.Fatalf("parent planning job: %+v, %v", planning, err)
	}
	if len(typed) == 0 {
		submit(*planning, reportText, refs)
	} else if err := s.finish(*planning, runtimeapi.Result{
		Actions: append([]runtimeapi.Action{{Type: "report", Body: reportText}}, typed...), Attachments: refs,
	}); err != nil {
		t.Fatal(err)
	}
	relay, err := s.claim(nil)
	if err != nil || relay == nil || relay.Kind != "project_report" {
		var diagnostic string
		_ = s.db.QueryRow("SELECT COALESCE(diagnostic,'') FROM jobs WHERE id=?", planning.ID).Scan(&diagnostic)
		t.Fatalf("report relay: %+v, %v, plan %s project %s", relay, err, diagnostic, planning.Project)
	}
	return s, *relay, names
}

func attachmentNames(t *testing.T, s *Service, message string) []string {
	t.Helper()
	names, err := querySlice(s.db, `SELECT a.name FROM message_attachments m JOIN attachments a ON a.id=m.attachment_id WHERE m.message_id=? ORDER BY a.name`, func(rows *sql.Rows) (string, error) {
		var name string
		err := rows.Scan(&name)
		return name, err
	}, message)
	if err != nil {
		t.Fatal(err)
	}
	return names
}

func TestProjectReportDeliversAcceptedPOAndWorkerFiles(t *testing.T) {
	s, relay, want := reportWithArtifacts(t)
	if got := attachmentNames(t, s, relay.Source); !slices.Equal(got, want) {
		t.Fatalf("accepted report attachments: %v", got)
	}
	if err := s.finish(relay, runtimeapi.Result{Text: "Operator-facing summary"}); err != nil {
		t.Fatal(err)
	}
	var message, text, room string
	if err := s.db.QueryRow(`SELECT d.message_id,m.text,m.room_id FROM project_report_deliveries d JOIN messages m ON m.id=d.message_id WHERE d.relay_job_id=?`, relay.ID).
		Scan(&message, &text, &room); err != nil {
		t.Fatal(err)
	}
	if text != "Operator-facing summary" || room != directRoom(root, operator) {
		t.Fatalf("delivery %q in %q", text, room)
	}
	if got := attachmentNames(t, s, message); !slices.Equal(got, want) {
		t.Fatalf("operator attachments: %v", got)
	}
}

func TestProjectReportFailureKeepsPrivateReceiptAndRecoversOnce(t *testing.T) {
	for _, failure := range []string{"uncertain", "rejected"} {
		t.Run(failure, func(t *testing.T) {
			s, relay, _ := reportWithArtifacts(t)
			if failure == "uncertain" {
				if err := s.disposition(relay.ID, "uncertain", "provider outcome unknown", 0); err != nil {
					t.Fatal(err)
				}
			} else if err := s.finish(relay, runtimeapi.Result{}); err != nil {
				t.Fatal(err)
			}
			var notice, before string
			if err := s.db.QueryRow(`SELECT i.notice_id,j.status FROM project_report_delivery_issues i JOIN jobs j ON j.id=i.relay_job_id WHERE i.relay_job_id=?`, relay.ID).Scan(&notice, &before); err != nil {
				t.Fatal(err)
			}
			view, err := s.state()
			if err != nil {
				t.Fatal(err)
			}
			var found bool
			for _, m := range view.Messages {
				if m.ID == notice {
					found = true
					if m.RoomID != directRoom(root, operator) || len(m.Attachments) != 0 || !strings.Contains(m.Text, "/recover-report") {
						t.Fatalf("bad delivery notice: %+v", m)
					}
				}
				if strings.Contains(m.Text, privateReport) {
					t.Fatal("pending delivery leaked the PO report")
				}
			}
			if !found {
				t.Fatal("delivery pending notice missing")
			}

			request := func(id, parent string) (bool, error) {
				return s.userMessage(context.Background(), id, root, "", "/recover-report", parent, nil)
			}
			if _, err := request(newID(), ""); !errors.Is(err, errInvalid) {
				t.Fatalf("unscoped command accepted: %v", err)
			}
			id := newID()
			if created, err := request(id, notice); !created || err != nil {
				t.Fatalf("scoped request: %t, %v", created, err)
			}
			if created, err := request(id, notice); created || err != nil {
				t.Fatalf("duplicate request: %t, %v", created, err)
			}
			if _, err := request(newID(), notice); !errors.Is(err, errConflict) {
				t.Fatalf("new overlapping request accepted: %v", err)
			}
			recoverJob, err := s.claim(nil)
			if err != nil || recoverJob == nil || recoverJob.Kind != projectReportRecovery || recoverJob.ID == relay.ID ||
				len(recoverJob.Request.Context) != 2 || recoverJob.Request.Context[0].ID != relay.Source {
				t.Fatalf("wrong recovery scope: %+v, %v", recoverJob, err)
			}
			refs := recoverJob.Request.Context[0].Attachments
			if len(refs) != 3 {
				t.Fatalf("expected original receipt candidates, got %v", refs)
			}
			err = s.finish(*recoverJob, runtimeapi.Result{
				Text:        "Do not deliver",
				Attachments: []runtimeapi.Attachment{{Path: filepath.Join(s.dir, "attachments", newID()), Name: refs[0].Name, MediaType: refs[0].MediaType}},
			})
			if err != nil {
				t.Fatal(err)
			}
			var deliveries int
			if err := s.db.QueryRow(`SELECT count(*) FROM project_report_deliveries WHERE relay_job_id=?`, relay.ID).Scan(&deliveries); err != nil || deliveries != 0 {
				t.Fatalf("foreign file advanced delivery: %d, %v", deliveries, err)
			}
			if created, err := request(newID(), notice); !created || err != nil {
				t.Fatalf("explicit recovery after rejection: %t, %v", created, err)
			}
			recoverJob, err = s.claim(nil)
			if err != nil || recoverJob == nil || recoverJob.Kind != projectReportRecovery {
				t.Fatalf("second recovery: %+v, %v", recoverJob, err)
			}
			ref := refs[0]
			accepted := runtimeapi.Attachment{Path: ref.Path, Name: ref.Name, MediaType: ref.MediaType}
			if err := s.finish(*recoverJob, runtimeapi.Result{Text: "Sanitized recovery", Attachments: []runtimeapi.Attachment{accepted}}); err != nil {
				t.Fatal(err)
			}
			var message, after string
			if err := s.db.QueryRow(`SELECT d.message_id,j.status FROM project_report_deliveries d JOIN jobs j ON j.id=d.relay_job_id WHERE j.id=?`, relay.ID).Scan(&message, &after); err != nil {
				t.Fatal(err)
			}
			if after != before || !slices.Equal(attachmentNames(t, s, message), []string{ref.Name}) {
				t.Fatal("recovery changed original status or forwarded unselected artifacts")
			}
			if _, err := request(newID(), notice); !errors.Is(err, errConflict) {
				t.Fatalf("duplicate delivery accepted: %v", err)
			}
		})
	}
}

func TestProjectReportUncertainRecoveryPreventsAnotherAttempt(t *testing.T) {
	s, relay, _ := reportWithArtifacts(t)
	if err := s.disposition(relay.ID, "uncertain", "provider outcome unknown", 0); err != nil {
		t.Fatal(err)
	}
	var notice string
	if err := s.db.QueryRow(`SELECT notice_id FROM project_report_delivery_issues WHERE relay_job_id=?`, relay.ID).Scan(&notice); err != nil {
		t.Fatal(err)
	}
	request := func() error {
		_, err := s.userMessage(context.Background(), newID(), root, "", "/recover-report", notice, nil)
		return err
	}
	if err := request(); err != nil {
		t.Fatal(err)
	}
	attempt, err := s.claim(nil)
	if err != nil || attempt == nil || attempt.Kind != projectReportRecovery {
		t.Fatalf("report recovery job: %+v, %v", attempt, err)
	}
	if err := s.disposition(attempt.ID, "uncertain", "fresh report review outcome unknown", 0); err != nil {
		t.Fatal(err)
	}
	if err := request(); !errors.Is(err, errConflict) {
		t.Fatalf("another recovery accepted after uncertain attempt: %v", err)
	}
}

func TestRecoveredCheckoutReportDecisionIsPrivateAndInert(t *testing.T) {
	const accepted = "Recovered checkout is readable. Host authorization is needed to open the project, run tests, and verify that it plays in the editor."
	s, relay, _ := reportWithArtifactsText(t, accepted)
	result := runtimeapi.Result{
		Text: "The recovered checkout is ready for an editor check once host access is available.",
		Actions: []runtimeapi.Action{{
			Type: "request_approval", Project: relay.Project, Title: "Would you like the editor check to proceed?",
			Body: "Approve to record that you want the editor check. Host access remains a separate requirement.",
		}},
	}
	for range 2 {
		if err := s.finish(relay, result); err != nil {
			t.Fatal(err)
		}
	}
	var id, room string
	if err := s.db.QueryRow(`SELECT a.id,m.room_id FROM project_report_decisions d
		JOIN approvals a ON a.id=d.approval_id JOIN approval_deliveries link ON link.approval_id=a.id JOIN messages m ON m.id=link.message_id
		WHERE d.report_message_id=? AND a.project_id=? AND a.task_id=? AND a.status='pending'`, relay.Source, relay.Project, relay.Task).Scan(&id, &room); err != nil {
		t.Fatal(err)
	}
	if room != directRoom(root, operator) {
		t.Fatalf("report approval room %q", room)
	}
	for range 2 {
		response := choiceRequest(s, http.MethodPost, "/api/approvals/"+id, `{"decision":"approved","note":"Use normal host controls."}`)
		if response.Code != http.StatusOK {
			t.Fatalf("decision returned %d: %s", response.Code, response.Body)
		}
	}
	var status, note string
	if err := s.db.QueryRow(`SELECT a.status,n.note FROM approvals a JOIN approval_decision_notes n ON n.approval_id=a.id WHERE a.id=?`, id).Scan(&status, &note); err != nil {
		t.Fatal(err)
	}
	if status != "approved" || note != "Use normal host controls." {
		t.Fatalf("unexpected decision %q / %q", status, note)
	}
	var card, receipt string
	if err := s.db.QueryRow(`SELECT d.message_id,r.decision_message_id FROM project_report_decisions r
		JOIN approval_deliveries d ON d.approval_id=r.approval_id WHERE r.approval_id=?`, id).Scan(&card, &receipt); err != nil {
		t.Fatal(err)
	}
	historyPath := "/api/approvals/" + id + "/label-historical-choice"
	historyBody := fmt.Sprintf(`{"card_message_id":%q,"decision_message_id":%q,"option_a":"Perform the editor check when access is ready","option_b":"Defer the editor check"}`, card, receipt)
	if w := choiceRequest(s, http.MethodPost, historyPath, strings.Replace(historyBody, receipt, newID(), 1)); w.Code != http.StatusConflict {
		t.Fatalf("unrelated annotation receipt returned %d", w.Code)
	}
	for range 2 {
		if w := choiceRequest(s, http.MethodPost, historyPath, historyBody); w.Code != http.StatusNoContent {
			t.Fatalf("annotate returned %d: %s", w.Code, w.Body)
		}
	}
	if w := choiceRequest(s, http.MethodPost, historyPath, strings.Replace(historyBody, "Defer the editor check", "Abandon the editor check", 1)); w.Code != http.StatusConflict {
		t.Fatalf("annotation overwrite returned %d", w.Code)
	}
	state := choiceRequest(s, http.MethodGet, "/api/state", "").Body.String()
	for _, text := range []string{`"historical_choice":{`, `"option_a":"Perform the editor check when access is ready"`, `"option_b":"Defer the editor check"`, `"status":"approved","at":`, note} {
		if !strings.Contains(state, text) {
			t.Fatalf("historical projection omitted %q", text)
		}
	}
	if w := choiceRequest(s, http.MethodPost, "/api/messages/"+card+"/choose", `{"selected_ids":["a"]}`); w.Code == http.StatusOK {
		t.Fatal("historical annotation reopened the answer")
	}
	var count int
	if err := s.db.QueryRow(`SELECT count(*) FROM jobs WHERE agent_id='root' AND kind IN ('approval_approved','approval_denied')`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("report decision conferred execution authority: %d / %v", count, err)
	}
	assessment := claimBacklogStep(t, s, runtimeapi.ProjectReportDecisionAssessmentKind)
	if len(assessment.Request.Context) != 2 || assessment.Request.Context[0].ID != relay.Source ||
		assessment.Request.Context[0].Text != accepted || !strings.Contains(assessment.Request.Context[1].Text, note) ||
		assessment.Agent != assessment.Request.Context[0].Sender {
		t.Fatalf("decision assessment lost accepted owner/source/answer: %+v", assessment.Request.Context)
	}
	if err := s.finish(assessment, runtimeapi.Result{Text: "The operator can provide host access through the normal controls."}); err != nil {
		t.Fatal(err)
	}
	var nextStep bool
	if err := s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM messages WHERE room_id='dm:operator:root' AND task_id=?
		AND text='The operator can provide host access through the normal controls.')`, relay.Task).Scan(&nextStep); err != nil || !nextStep {
		t.Fatalf("decision's supported next step was not delivered: %v / %v", nextStep, err)
	}
}

func TestReportRejectsActionsOutsideItsDecisionScope(t *testing.T) {
	for _, action := range []runtimeapi.Action{
		{Type: "request_approval", Project: "other", Title: "Decision", Body: "Choose an option."},
		{Type: "delegate", Project: "alpha", Title: "Run the check", Body: "Open the checkout."},
	} {
		t.Run(action.Type, func(t *testing.T) {
			s, relay, _ := reportWithArtifacts(t)
			if err := s.finish(relay, runtimeapi.Result{Text: "Operator summary", Actions: []runtimeapi.Action{action}}); err != nil {
				t.Fatal(err)
			}
			var delivered, ignored, noticed bool
			if err := s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM project_report_deliveries WHERE relay_job_id=?),
				EXISTS(SELECT 1 FROM project_report_decisions WHERE report_message_id=?),
				EXISTS(SELECT 1 FROM project_report_delivery_issues WHERE relay_job_id=?)`, relay.ID, relay.Source, relay.ID).
				Scan(&delivered, &ignored, &noticed); err != nil {
				t.Fatal(err)
			}
			if delivered || ignored || !noticed {
				t.Fatalf("bad report disposition delivered=%v approval=%v notice=%v", delivered, ignored, noticed)
			}
		})
	}
}

func TestTypedPOReportDecisionDoesNotDependOnRootClassification(t *testing.T) {
	request := runtimeapi.Action{Type: "request_approval", Project: "alpha", Title: "Choose whether to check the editor",
		Body: "This records the choice. Host permission follows the normal host controls."}
	s, relay, _ := reportWithArtifactsText(t, "The local artifact was produced. Opening the editor requires a separate decision.", request)
	if !relay.Request.ProjectReportDecisionRecorded {
		t.Fatal("Root relay was not told an exact decision card already exists")
	}
	var id string
	if err := s.db.QueryRow(`SELECT a.id FROM project_report_decisions d JOIN approvals a ON a.id=d.approval_id
		WHERE d.report_message_id=? AND a.title=? AND a.body=? AND a.status='pending'`, relay.Source, request.Title, request.Body).Scan(&id); err != nil {
		t.Fatal(err)
	}
	if err := s.finish(relay, runtimeapi.Result{Text: "The local artifact was produced.", Actions: []runtimeapi.Action{request}}); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := s.db.QueryRow(`SELECT count(*) FROM approvals WHERE project_id=? AND task_id=? AND status='pending'`, relay.Project, relay.Task).Scan(&count); err != nil || count != 1 {
		t.Fatalf("typed ask was lost or duplicated: %d / %v", count, err)
	}
	response := choiceRequest(s, http.MethodPost, "/api/approvals/"+id, `{"decision":"denied","note":"Keep the checkout read-only."}`)
	if response.Code != http.StatusOK {
		t.Fatalf("decision returned %d: %s", response.Code, response.Body)
	}
	assessment := claimBacklogStep(t, s, runtimeapi.ProjectReportDecisionAssessmentKind)
	if !strings.Contains(assessment.Request.Context[1].Text, "Operator denied") ||
		!strings.Contains(assessment.Request.Context[1].Text, "Keep the checkout read-only.") {
		t.Fatalf("denial changed on owner handoff: %+v", assessment.Request.Context[1])
	}
	if err := s.finish(assessment, runtimeapi.Result{Text: "I will change the project.", Actions: []runtimeapi.Action{
		{Type: "queue_work_item", Project: relay.Project, Title: "Run work", Body: "Open the project."},
	}}); err != nil {
		t.Fatal(err)
	}
	var refused bool
	if err := s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM jobs WHERE id=? AND diagnostic LIKE '%requires private text only%')
		AND EXISTS(SELECT 1 FROM messages WHERE room_id='dm:operator:root' AND text LIKE '%assessment did not return a usable next step%')`, assessment.ID).
		Scan(&refused); err != nil || !refused {
		t.Fatalf("unauthorized follow-through was not refused visibly: %v / %v", refused, err)
	}
}

func TestAcceptedProjectReportOffersInformationalChoice(t *testing.T) {
	s, relay, _ := reportWithArtifactsText(t, "The project can keep the current layout or switch to the proposed layout.")
	defer s.Close()
	result := runtimeapi.Result{
		Text: "The layouts are ready to compare.",
		Actions: []runtimeapi.Action{{
			Type: runtimeapi.RequestProductChoiceAction, Project: relay.Project, Title: "Which layout should we plan around?",
			Body: "This records a preference for planning.",
			ProductChoice: &runtimeapi.ProductChoice{
				Mode: "single", MinSelections: 1, MaxSelections: 1,
				Options: []runtimeapi.ProductChoiceOption{{ID: "current", Label: "Keep the current layout"}, {ID: "proposed", Label: "Use the proposed layout"}},
			},
		}},
	}
	for range 2 {
		if err := s.finish(relay, result); err != nil {
			t.Fatal(err)
		}
	}
	var card, room string
	if err := s.db.QueryRow(`SELECT c.card_message_id,m.room_id FROM project_report_choices c
		JOIN messages m ON m.id=c.card_message_id WHERE c.report_message_id=?`, relay.Source).Scan(&card, &room); err != nil || room != "dm:operator:root" {
		t.Fatalf("card room %q: %v", room, err)
	}
	for range 2 {
		w := choiceRequest(s, http.MethodPost, "/api/messages/"+card+"/choose", `{"selected_ids":["proposed"],"note":"Use it only for comparison."}`)
		if w.Code != http.StatusOK {
			t.Fatalf("choice returned %d: %s", w.Code, w.Body)
		}
	}
	if w := choiceRequest(s, http.MethodPost, "/api/messages/"+card+"/choose", `{"selected_ids":["current"]}`); w.Code != http.StatusConflict {
		t.Fatalf("changed choice returned %d", w.Code)
	}
	assessment := claimBacklogStep(t, s, runtimeapi.ProjectReportDecisionAssessmentKind)
	ctx := assessment.Request.Context
	if len(ctx) != 3 || ctx[0].ID != relay.Source || ctx[0].Sender != assessment.Agent ||
		ctx[1].ID != card || !strings.Contains(ctx[2].Text, "Use the proposed layout") ||
		!strings.Contains(ctx[2].Text, "Use it only for comparison.") {
		t.Fatalf("wrong assessment receipt: %+v", ctx)
	}
	if err := s.finish(assessment, runtimeapi.Result{Text: "We can compare the proposed layout."}); err != nil {
		t.Fatal(err)
	}
	var assessments, approvals int
	if err := s.db.QueryRow(`SELECT
		(SELECT count(*) FROM jobs WHERE kind=?),
		(SELECT count(*) FROM approvals WHERE task_id=?)`,
		runtimeapi.ProjectReportDecisionAssessmentKind, relay.Task).Scan(&assessments, &approvals); err != nil || assessments != 1 || approvals != 0 {
		t.Fatalf("assessment count %d, approvals %d: %v", assessments, approvals, err)
	}
}
