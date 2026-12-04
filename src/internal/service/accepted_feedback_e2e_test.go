package service

import (
	"bytes"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

func exerciseAcceptedFeedback(t *testing.T, f fastHandoffE2E, mode string, original job, accept func(string, string, string, string) (string, string, string, string)) {
	t.Helper()
	png, err := base64.StdEncoding.DecodeString("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+aVu8AAAAASUVORK5CYII=")
	if err != nil {
		t.Fatal(err)
	}
	prior, priorImage, _, priorChild := accept("earlier.png", string(png), "Earlier layout review.", "")
	shown, answer, author := newID(), newID(), newID()
	if err := f.s.write(func(tx *sql.Tx) error {
		if _, err := tx.Exec("INSERT INTO project_tracked_issues VALUES('alpha','fixture','settings')"); err != nil {
			return err
		}
		if _, err := tx.Exec("INSERT INTO project_tracked_issue_work VALUES('alpha','fixture','settings','earlier',?)", priorChild); err != nil {
			return err
		}
		for _, m := range []struct{ id, from, to, role, text string }{
			{author, f.po, root, "po", "Which earlier direction?"},
			{shown, root, operator, "root", "Which earlier direction?"},
			{answer, operator, root, "operator", "Revise with the theme references."},
		} {
			if err := addMessage(tx, m.id, m.from, m.to, m.role, m.text, "alpha", original.Task); err != nil {
				return err
			}
		}
		if _, err := tx.Exec("INSERT INTO message_replies VALUES(?,?)", answer, shown); err != nil {
			return err
		}
		if _, err := tx.Exec("INSERT INTO attachment_shares VALUES(?,?)", shown, priorImage); err != nil {
			return err
		}
		if _, err := tx.Exec("INSERT INTO po_product_questions(po_message_id,parent_id,report_id,root_message_id,answer_id) VALUES(?,?,?,?,?)",
			author, original.Task, prior, shown, answer); err != nil {
			return err
		}
		// Relate the new work to the same issue before its report is accepted.
		if _, err := tx.Exec("INSERT INTO project_tracked_issue_work SELECT 'alpha','fixture','settings','revision',id FROM tasks WHERE title='Unrelated measurement'"); err != nil {
			return err
		}
		if mode == "feedback-fresh" {
			if _, err := tx.Exec("INSERT INTO project_tracked_issue_work SELECT 'alpha','fixture','settings','successor',id FROM tasks WHERE title='Follow-on evidence'"); err != nil {
				return err
			}
		}
		// An unrelated old PO job remains uncertain while the review runs.
		if _, err := tx.Exec("UPDATE jobs SET status='uncertain' WHERE task_id=? AND kind='assignment'", f.task); err != nil {
			return err
		}
		if _, err := tx.Exec("UPDATE tasks SET status='blocked' WHERE id=?", f.task); err != nil {
			return err
		}
		if _, err := tx.Exec("INSERT INTO projects VALUES('foreign','Other project','other-owner','/unused',0)"); err != nil {
			return err
		}
		_, err := tx.Exec("INSERT INTO agents VALUES('other-owner','Other PO','po','foreign','model','medium')")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	cue := acceptedFeedbackCue
	local := mode == "feedback-local-provider"
	if mode == "feedback-recovery" || local {
		cue = ""
	}
	report, image, receipt, _ := accept("revision.png", string(png), "Accepted revised Settings designs.", cue)
	command := acceptedFeedbackCommand + " alpha " + report
	var provider, supersededReview string
	if local {
		provider = "local:" + newID()
		if _, err := f.s.db.Exec("INSERT INTO local_model_providers(id,name,enabled,port) VALUES(?,'Approved test endpoint',0,9123)", provider); err != nil {
			t.Fatal(err)
		}
		if _, err := f.s.db.Exec("INSERT INTO agent_model_providers(agent_id,provider,port) VALUES(?,?,9123)", f.po, provider); err != nil {
			t.Fatal(err)
		}
		denied := choiceRequest(f.s, http.MethodPost, "/api/messages", fmt.Sprintf(`{"id":%q,"recipient":"root","text":%q}`, newID(), command))
		if denied.Code != 409 || !strings.Contains(denied.Body.String(), "configured model provider is unavailable") {
			t.Fatalf("disabled provider did not fail closed: %d %s", denied.Code, denied.Body)
		}
		waitProjectPlanCount(t, f.s, 0, "SELECT count(*) FROM accepted_report_feedback")
		if _, err := f.s.db.Exec("UPDATE local_model_providers SET enabled=1 WHERE id=?", provider); err != nil {
			t.Fatal(err)
		}
		if code := postBacklogIntake(f.s, newID(), command); code != 201 {
			t.Fatalf("enabled provider refused authenticated recovery: %d", code)
		}
		if err := f.s.db.QueryRow("SELECT review_job_id FROM accepted_report_feedback WHERE report_id=?", report).Scan(&supersededReview); err != nil {
			t.Fatal(err)
		}
		changeFeedbackProviderPort(t, f, provider, 9124)
	}

	if mode == "feedback-recovery" {
		waitProjectPlanCount(t, f.s, 0, "SELECT count(*) FROM accepted_report_feedback")
		if code := postBacklogIntake(f.s, newID(), acceptedFeedbackCommand+" foreign "+report); code != http.StatusConflict {
			t.Fatalf("cross-project recovery: HTTP %d", code)
		}
		if code := postBacklogIntake(f.s, newID(), acceptedFeedbackCommand+" alpha "+receipt); code != http.StatusConflict {
			t.Fatalf("unreviewed source recovery: HTTP %d", code)
		}
		if code := postBacklogIntake(f.s, newID(), command); code != http.StatusCreated {
			t.Fatalf("accepted report recovery: HTTP %d", code)
		}
	}
	if code := postBacklogIntake(f.s, newID(), command); code != http.StatusCreated {
		t.Fatalf("repeat recovery: HTTP %d", code)
	}
	if code := postBacklogIntake(f.s, newID(), acceptedFeedbackCommand+" foreign "+report); code != http.StatusConflict {
		t.Fatalf("cross-project recovery of known report: HTTP %d", code)
	}
	waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM accepted_report_feedback")
	var review *job
	for range 6 {
		next, err := f.s.claim(map[string]bool{root: true, f.worker: true})
		if err != nil || next == nil {
			t.Fatalf("missing accepted feedback job: %+v %v", next, err)
		}
		if next.Kind == runtimeapi.AcceptedReportFeedbackKind {
			review = next
			break
		}
		if next.Kind != "po_followup" {
			t.Fatalf("unexpected job %s", next.Kind)
		}
		completeBacklogStep(t, f.s, *next, runtimeapi.Result{Text: "Accepted work remains recorded."})
	}
	if review == nil || review.Task != "" || review.Agent != f.po || (!local && review.Source != report) ||
		len(review.Request.Context) != 2 || review.Request.Context[0].ID != report || review.Request.Context[1].ID != shown ||
		!strings.Contains(review.Request.Context[1].Text, "Revise with the theme references.") ||
		len(review.Request.Context[0].Attachments) != 1 || review.Request.Context[0].Attachments[0].ID != image ||
		len(review.Request.Context[1].Attachments) != 1 || review.Request.Context[1].Attachments[0].ID != priorImage {
		t.Fatalf("feedback evidence scope is wrong: %+v", review)
	}
	if local {
		if review.ID == supersededReview || review.Request.Provider != "agentchat-local" || review.Request.ProviderID != provider || review.Request.ProviderPort != 9124 {
			t.Fatal("review did not use the exact approved replacement route")
		}
		waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM jobs WHERE id=? AND status='completed' AND diagnostic LIKE '%model route changed%'", supersededReview)
	}
	if mode == "feedback-schema-recovery" {
		review = exerciseAcceptedFeedbackSchemaRetry(t, f, *review, report, command)
	}
	if mode == "feedback-already-settled" {
		completeBacklogStep(t, f.s, *review, runtimeapi.Result{Text: "The prior answer already specifies the only relevant choice."})
		waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM accepted_report_feedback WHERE assessment_id IS NOT NULL AND question_id IS NULL")
		return
	}
	completeChoice := func(j job, selected string) {
		t.Helper()
		completeBacklogStep(t, f.s, j, runtimeapi.Result{Text: "The old request asks for revisions and does not choose among revised options.",
			Actions: []runtimeapi.Action{{
				Type: runtimeapi.RequestProductChoiceAction, Project: "alpha", Title: "Settings layout", Body: "Which revised layout works best?",
				ReferenceIDs: []string{selected},
				ProductChoice: &runtimeapi.ProductChoice{Mode: "single", MinSelections: 1, MaxSelections: 1,
					Options: []runtimeapi.ProductChoiceOption{{ID: "a", Label: "Compact"}, {ID: "b", Label: "Expanded"}}},
			}}})
	}
	selected := image
	retry := mode == "feedback-reference-correction" || mode == "feedback-reference-after-upgrade"
	if retry || mode == "feedback-foreign-file" {
		selected = priorImage
	}
	oldID := review.ID
	setTiming := func() {
		t.Helper()
		if _, err := f.s.db.Exec(`UPDATE job_attempt_timing SET invoked_at=claimed_at,returned_at=claimed_at WHERE job_id=? AND ordinal=1`, oldID); err != nil {
			t.Fatal(err)
		}
	}
	if mode == "feedback-reference-correction" {
		setTiming()
	}
	completeChoice(*review, selected)
	if selected != image {
		waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM jobs WHERE id=? AND diagnostic LIKE '%exact accepted report%'", oldID)
		waitProjectPlanCount(t, f.s, 0, "SELECT count(*) FROM product_choice_cards")
		if !retry {
			return
		}
		if mode == "feedback-reference-after-upgrade" {
			waitProjectPlanCount(t, f.s, 0, "SELECT count(*) FROM accepted_report_feedback_reference_corrections")
			setTiming()
		}
		for range 2 {
			if err := f.s.reconcileFencedParentOutcomes(); err != nil {
				t.Fatal(err)
			}
		}
		waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM accepted_report_feedback_reference_corrections WHERE prior_job_id=?", oldID)
		var next *job
		for range 6 {
			claimed, err := f.s.claim(map[string]bool{root: true, f.worker: true})
			if err != nil || claimed == nil {
				t.Fatalf("corrective turn missing: %v", err)
			}
			if claimed.Kind == runtimeapi.AcceptedReportFeedbackKind {
				next = claimed
				break
			}
			if claimed.Kind != "po_followup" {
				t.Fatalf("unexpected corrective queue item %s", claimed.Kind)
			}
			completeBacklogStep(t, f.s, *claimed, runtimeapi.Result{Text: "Keep independent work recorded."})
		}
		if next == nil || next.ID == oldID || next.Agent != review.Agent || next.Task != "" || next.Request.Provider != review.Request.Provider ||
			!reflect.DeepEqual(next.Request.Context, review.Request.Context) || next.Request.Instructions != acceptedFeedbackReferenceCorrection {
			t.Fatal("corrective turn changed the approved report, route, or offered evidence")
		}
		completeChoice(*next, image)
		review = next
	}

	var question string
	if err := f.s.db.QueryRow("SELECT question_id FROM accepted_report_feedback WHERE report_id=?", report).Scan(&question); err != nil {
		t.Fatal(err)
	}
	s := f.s
	if mode == "feedback-recovery" {
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		s = openTest(t, s.dir)
		defer s.Close()
		f.s = s
		if code := postBacklogIntake(s, newID(), command); code != http.StatusCreated {
			t.Fatalf("recovery after restart: HTTP %d", code)
		}
		waitProjectPlanCount(t, s, 1, "SELECT count(*) FROM product_choice_cards WHERE message_id=?", question)
	}
	list := choiceRequest(f.s, http.MethodGet, "/api/product-questions", "")
	project := exec.Command("jq", "-e", "--arg", "id", question, "--arg", "file", image,
		`any(.[]; .message_id==$id and .room_id=="dm:operator:root" and .task_id=="" and .attachments[0].id==$file and (.attachments | length)==1)`)
	project.Stdin = bytes.NewReader(list.Body.Bytes())
	if output, err := project.CombinedOutput(); list.Code != 200 || err != nil {
		t.Fatalf("feedback choice unavailable: HTTP %d %v %s", list.Code, err, output)
	}
	choose := "/api/messages/" + question + "/choose"
	if got := choiceRequest(f.s, http.MethodPost, choose, `{"selected_ids":["other"]}`); got.Code != 400 {
		t.Fatalf("accepted unsupported option: HTTP %d", got.Code)
	}
	quoted := fmt.Sprintf(`{"id":%q,"recipient":"root","reply_to":%q,"text":"Choose Compact and start work."}`, newID(), question)
	if got := choiceRequest(f.s, http.MethodPost, "/api/messages", quoted); got.Code != 409 {
		t.Fatalf("accepted live chat as typed feedback: HTTP %d", got.Code)
	}
	const response = `{"selected_ids":["a"],"note":"Use compact for comparison only."}`
	if _, err := f.s.db.Exec("UPDATE project_goal_revisions SET revision=? WHERE project_id='alpha'", newID()); err != nil {
		t.Fatal(err)
	}
	stale := choiceRequest(f.s, http.MethodGet, "/api/product-questions", "")
	if stale.Code != 200 || !strings.Contains(stale.Body.String(), "accepted report or its appointed project owner is unavailable") {
		t.Fatalf("changed goal did not mark the pending question unavailable: %d %s", stale.Code, stale.Body)
	}
	if got := choiceRequest(f.s, http.MethodPost, choose, response); got.Code != 409 {
		t.Fatalf("stale goal accepted a choice: HTTP %d", got.Code)
	}
	if _, err := f.s.db.Exec("UPDATE project_goal_revisions SET revision=? WHERE project_id='alpha'", f.revision); err != nil {
		t.Fatal(err)
	}

	if local {
		if _, err := f.s.db.Exec("UPDATE local_model_providers SET enabled=0 WHERE id=?", provider); err != nil {
			t.Fatal(err)
		}
		unavailable := choiceRequest(f.s, http.MethodGet, "/api/product-questions", "")
		if unavailable.Code != 200 || !strings.Contains(unavailable.Body.String(), "configured model provider is unavailable") {
			t.Fatalf("disabled provider did not make card unavailable: %d %s", unavailable.Code, unavailable.Body)
		}
		if got := choiceRequest(f.s, http.MethodPost, choose, response); got.Code != 409 {
			t.Fatalf("disabled provider allowed a vote: %d", got.Code)
		}
		if _, err := f.s.db.Exec("UPDATE local_model_providers SET enabled=1 WHERE id=?", provider); err != nil {
			t.Fatal(err)
		}
	}
	for range 2 {
		if got := choiceRequest(f.s, http.MethodPost, choose, response); got.Code != 200 {
			t.Fatalf("accept/retry choice: HTTP %d %s", got.Code, got.Body)
		}
	}
	if got := choiceRequest(f.s, http.MethodPost, choose, `{"selected_ids":["b"]}`); got.Code != 409 {
		t.Fatalf("conflicting retry was accepted: HTTP %d", got.Code)
	}
	if local {
		changeFeedbackProviderPort(t, f, provider, 9125)
		if code := postBacklogIntake(f.s, newID(), command); code != 201 {
			t.Fatalf("same-scope authenticated answer recovery: HTTP %d", code)
		}
		waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM product_choice_cards WHERE message_id=? AND answer_id IS NOT NULL", question)
	}
	var assess *job
	for range 6 {
		next, err := f.s.claim(map[string]bool{root: true, f.worker: true})
		if err != nil || next == nil {
			t.Fatalf("missing accepted feedback answer job: %v", err)
		}
		if next.Kind == runtimeapi.AcceptedReportFeedbackAnswerKind {
			assess = next
			break
		}
		if next.Kind != "po_followup" {
			t.Fatalf("unexpected job %s", next.Kind)
		}
		completeBacklogStep(t, f.s, *next, runtimeapi.Result{Text: "Keep the accepted report recorded."})
	}
	if assess == nil || assess.Agent != f.po || assess.Task != "" || len(assess.Request.Context) != 2 ||
		!strings.Contains(assess.Request.Context[1].Text, "Use compact for comparison only.") {
		t.Fatal("exact feedback reply missing or sent outside the appointed PO context")
	}
	if local && (assess.Request.Provider != "agentchat-local" || assess.Request.ProviderID != provider || assess.Request.ProviderPort != 9125) {
		t.Fatal("authenticated choice was not delivered to the revised approved provider")
	}
	completeBacklogStep(t, f.s, *assess, runtimeapi.Result{Text: "Recorded option a, Compact, for informational comparison."})
	waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM accepted_report_feedback WHERE acknowledgment_id IS NOT NULL AND answer_job_id=?", assess.ID)
	answerJobs := 1
	if local {
		answerJobs = 2
		waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM jobs WHERE kind=? AND diagnostic LIKE '%model route changed%'", runtimeapi.AcceptedReportFeedbackAnswerKind)
	}
	waitProjectPlanCount(t, f.s, answerJobs, "SELECT count(*) FROM jobs WHERE kind=?", runtimeapi.AcceptedReportFeedbackAnswerKind)
	waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM jobs WHERE task_id=? AND status='uncertain'", f.task)
	waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM tasks WHERE id=? AND status='blocked'", f.task)
	waitProjectPlanCount(t, f.s, 0, "SELECT count(*) FROM approvals")
	if mode == "feedback-schema-recovery" {
		waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM product_choice_cards")
		waitProjectPlanCount(t, f.s, 1, `SELECT count(*) FROM accepted_report_feedback_schema_recoveries recovery
		 JOIN jobs original ON original.id=recovery.prior_job_id AND original.status='uncertain' AND original.result IS NULL
		 WHERE recovery.report_id=? AND recovery.replacement_job_id=?`, report, review.ID)
	}

	if mode == "feedback-fresh" {
		successor, _, _, _ := accept("follow-on.png", string(png), "Accepted follow-on evidence.", acceptedFeedbackCue)
		for range 6 {
			next, err := f.s.claim(map[string]bool{root: true, f.worker: true})
			if err != nil || next == nil {
				t.Fatalf("missing successor assessment: %v", err)
			}
			if next.Kind == runtimeapi.AcceptedReportFeedbackKind {
				if next.Source != successor || len(next.Request.Context) != 3 || next.Request.Context[1].ID != question ||
					!strings.Contains(next.Request.Context[1].Text, "Use compact for comparison only.") ||
					len(next.Request.Context[1].Attachments) != 1 || next.Request.Context[1].Attachments[0].ID != image ||
					next.Request.Context[2].ID != shown {
					t.Fatal("successor lost the prior new-path answer or the older authentic history")
				}
				completeBacklogStep(t, f.s, *next, runtimeapi.Result{Text: "The operator already specified the relevant comparison choice."})
				break
			}
			if next.Kind != "po_followup" {
				t.Fatalf("unexpected successor job %s", next.Kind)
			}
			completeBacklogStep(t, f.s, *next, runtimeapi.Result{Text: "Keep the accepted report recorded."})
		}
		waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM accepted_report_feedback WHERE report_id=? AND assessment_id IS NOT NULL AND question_id IS NULL", successor)
		waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM product_choice_cards")
	}

}

func changeFeedbackProviderPort(t *testing.T, f fastHandoffE2E, provider string, port int) {
	t.Helper()
	if err := f.s.write(func(tx *sql.Tx) error {
		if _, err := tx.Exec("UPDATE local_model_providers SET port=? WHERE id=?", port, provider); err != nil {
			return err
		}
		_, err := tx.Exec("UPDATE agent_model_providers SET port=? WHERE agent_id=? AND provider=?", port, f.po, provider)
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

func exerciseAcceptedFeedbackSchemaRetry(t *testing.T, f fastHandoffE2E, old job, report, command string) *job {
	t.Helper()
	canonicalSchema, err := os.ReadFile("testdata/accepted_feedback_046_schema.json")
	if err != nil {
		t.Fatal(err)
	}
	jobHash := sha256.Sum256([]byte(old.ID))
	journal := filepath.Join(f.s.dir, "codex", hex.EncodeToString(jobHash[:]))
	if err := os.MkdirAll(journal, 0700); err != nil {
		t.Fatal(err)
	}
	write := func(name string, data []byte) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(journal, name), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("intent", []byte(strings.Repeat("a", 64)))
	write("execution", []byte("exit:1"))
	write("schema.json", canonicalSchema)
	write("result.json", nil)
	if err := f.s.write(func(tx *sql.Tx) error {
		if _, err := tx.Exec(`UPDATE job_attempt_timing SET invoked_at=claimed_at+1,returned_at=claimed_at+2,settled_at=claimed_at+3,outcome='uncertain' WHERE job_id=? AND ordinal=1`, old.ID); err != nil {
			return err
		}
		_, err := tx.Exec(`UPDATE jobs SET status='uncertain',diagnostic='Native process exited with code 1; effects remain uncertain.' WHERE id=?`, old.ID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	reject := func(why string) {
		t.Helper()
		if code := postBacklogIntake(f.s, newID(), command); code != http.StatusConflict {
			t.Fatalf("recovered unsafe case %s: HTTP %d", why, code)
		}
		waitProjectPlanCount(t, f.s, 0, "SELECT count(*) FROM accepted_report_feedback_schema_recoveries")
	}
	write("result.json", []byte("retained output"))
	reject("nonempty native output")
	write("result.json", nil)
	write("complete", []byte("completion marker"))
	reject("native completion receipt")
	if err := os.Remove(filepath.Join(journal, "complete")); err != nil {
		t.Fatal(err)
	}
	otherSchema := bytes.Clone(canonicalSchema)
	otherSchema[0] = ' '
	write("schema.json", otherSchema)
	reject("unrecognized schema")
	write("schema.json", canonicalSchema)
	if _, err := f.s.db.Exec("UPDATE agents SET model='different' WHERE id=?", f.po); err != nil {
		t.Fatal(err)
	}
	reject("changed model route")
	if _, err := f.s.db.Exec("UPDATE agents SET model=? WHERE id=?", old.Request.Model, f.po); err != nil {
		t.Fatal(err)
	}
	request := newID()
	if code := postBacklogIntake(f.s, request, command); code != http.StatusCreated {
		t.Fatalf("exact legacy schema failure recovery: HTTP %d", code)
	}
	for i := 0; i < 2; i++ {
		if code := postBacklogIntake(f.s, newID(), command); code != http.StatusCreated {
			t.Fatalf("repeat recovery: HTTP %d", code)
		}
	}
	waitProjectPlanCount(t, f.s, 2, "SELECT count(*) FROM jobs WHERE kind=?", runtimeapi.AcceptedReportFeedbackKind)
	waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM accepted_report_feedback_schema_recoveries WHERE report_id=? AND request_id=?", report, request)

	for range 6 {
		next, err := f.s.claim(map[string]bool{root: true, f.worker: true})
		if err != nil || next == nil {
			t.Fatalf("missing explicit schema recovery: %v", err)
		}
		if next.Kind == runtimeapi.AcceptedReportFeedbackKind {
			if next.ID == old.ID || next.Source != request || next.Task != "" || next.Request.Workspace == old.Request.Workspace ||
				!reflect.DeepEqual(next.Request.Context, old.Request.Context) || next.Request.Model != old.Request.Model ||
				next.Request.Provider != old.Request.Provider || next.Request.ProviderID != old.Request.ProviderID || next.Request.ProviderPort != old.Request.ProviderPort {
				t.Fatal("replacement disturbed the old record or changed pinned scope/model route")
			}
			return next
		}
		if next.Kind != "po_followup" {
			t.Fatalf("unexpected work while claiming recovery: %s", next.Kind)
		}
		completeBacklogStep(t, f.s, *next, runtimeapi.Result{Text: "Keep accepted evidence available."})
	}
	t.Fatal("legacy schema recovery was not claimed")
	return nil
}
