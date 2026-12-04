package service

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

func TestLegacyReportDecisionAssociationReusesOriginalCard(t *testing.T) {
	for _, scenario := range []string{"before approved", "after denied", "old answer without durable receipt"} {
		t.Run(scenario, func(t *testing.T) {
			s, relay, _ := reportWithArtifactsText(t, "The local check needs a separate operator decision.")
			completeBacklogStep(t, s, relay, runtimeapi.Result{Text: "The separately permissioned check remains open."})
			var delivery string
			if err := s.db.QueryRow("SELECT message_id FROM project_report_deliveries WHERE relay_job_id=?", relay.ID).Scan(&delivery); err != nil {
				t.Fatal(err)
			}
			body := "May the project owner prepare the bounded local validation in receipt " + delivery + "? Host access remains separate."
			solicitation := "Ask me one private decision about accepted report receipt " + delivery + "."
			if got := postBacklogIntake(s, newID(), solicitation); got != http.StatusCreated {
				t.Fatalf("posting original exact question returned %d", got)
			}
			ask := claimBacklogStep(t, s, "operator_message")
			runner := fastHandoffTestRunner(func(ctx context.Context, req runtimeapi.Request) (runtimeapi.Result, error) {
				if err := runtimeapi.StartThroughGate(ctx, func() error { return nil }); err != nil {
					return runtimeapi.Result{}, err
				}
				runtimeapi.NotifyStart(ctx)
				return runtimeapi.Result{Actions: []runtimeapi.Action{{
					Type: "request_approval", Title: "One local verification", Body: body,
				}}}, nil
			})
			if err := s.runJob(t.Context(), runner, ask); err != nil {
				t.Fatal(err)
			}
			var id string
			if err := s.db.QueryRow("SELECT id FROM approvals WHERE title='One local verification' AND project_id IS NULL AND task_id IS NULL").Scan(&id); err != nil {
				t.Fatal(err)
			}
			associate := "/api/approvals/" + id + "/associate-accepted-report"
			packet := fmt.Sprintf(`{"root_job_id":%q,"report_delivery_id":%q,"share_answer_with_report_owner":true}`, ask.ID, delivery)
			wrong := fmt.Sprintf(`{"root_job_id":%q,"report_delivery_id":%q,"share_answer_with_report_owner":true}`, ask.ID, newID())
			if reply := choiceRequest(s, http.MethodPost, associate, strings.Replace(packet, "true", "false", 1)); reply.Code != http.StatusBadRequest {
				t.Fatalf("association without explicit answer-sharing authority returned %d: %s", reply.Code, reply.Body)
			}
			if reply := choiceRequest(s, http.MethodPost, associate, wrong); reply.Code != http.StatusConflict {
				t.Fatalf("unrelated report association returned %d: %s", reply.Code, reply.Body)
			}
			decision := "approved"
			if scenario == "after denied" {
				decision = "denied"
			}
			decide := func() {
				t.Helper()
				if reply := choiceRequest(s, http.MethodPost, "/api/approvals/"+id,
					fmt.Sprintf(`{"decision":%q,"note":"Do not run the editor until the cache is verified."}`, decision)); reply.Code != http.StatusOK {
					t.Fatalf("decision returned %d: %s", reply.Code, reply.Body)
				}
			}
			if scenario == "after denied" {
				decide()
			}
			if scenario == "old answer without durable receipt" {
				err := s.write(func(tx *sql.Tx) error {
					if err := persistApprovalDecision(tx, id, "approved", ""); err != nil {
						return err
					}
					return addMessage(tx, newID(), operator, root, "operator",
						rootApprovalAnswerText("approved", "One local verification", body, ""), "", "")
				})
				if err != nil {
					t.Fatal(err)
				}
				if reply := choiceRequest(s, http.MethodPost, associate, packet); reply.Code != http.StatusConflict ||
					!strings.Contains(reply.Body.String(), "no authenticated application receipt") {
					t.Fatalf("unbound historical answer was adopted: %d / %s", reply.Code, reply.Body)
				}
				return
			}
			if reply := choiceRequest(s, http.MethodPost, associate, packet); reply.Code != http.StatusAccepted {
				t.Fatalf("exact association returned %d: %s", reply.Code, reply.Body)
			}
			if scenario == "before approved" {
				var routed int
				if err := s.db.QueryRow("SELECT count(*) FROM jobs WHERE kind=?", runtimeapi.ProjectReportDecisionAssessmentKind).Scan(&routed); err != nil || routed != 0 {
					t.Fatalf("association started work before the operator decided: %d / %v", routed, err)
				}
				decide()
			}
			decide()
			if reply := choiceRequest(s, http.MethodPost, associate, packet); reply.Code != http.StatusOK {
				t.Fatalf("association repeat returned %d: %s", reply.Code, reply.Body)
			}
			assessment := claimBacklogStep(t, s, runtimeapi.ProjectReportDecisionAssessmentKind)
			if assessment.Project != relay.Project || assessment.Task != relay.Task || len(assessment.Request.Context) != 2 ||
				assessment.Request.Context[0].ID != relay.Source || assessment.Agent != assessment.Request.Context[0].Sender ||
				!strings.Contains(assessment.Request.Context[1].Text, "Operator "+decision) ||
				!strings.Contains(assessment.Request.Context[1].Text, body) ||
				!strings.Contains(assessment.Request.Context[1].Text, "Do not run the editor until the cache is verified.") {
				t.Fatalf("legacy assessment diverged from the accepted report and precise scoped answer: %+v", assessment.Request.Context)
			}
			if scenario == "before approved" {
				if _, err := s.db.Exec("UPDATE agents SET model=? WHERE id=?", "different-model", assessment.Agent); err != nil {
					t.Fatal(err)
				}
				started := false
				enter := false
				err := s.startGateForAttempt(t.Context(), assessment, func() error { started = true; return nil }, &enter)
				if !errors.Is(err, runtimeapi.ErrStartWithheld) || started || enter {
					t.Fatalf("changed model route reached the native start callback: started=%v entered=%v error=%v", started, enter, err)
				}
				if _, err := s.db.Exec("UPDATE agents SET model=? WHERE id=?", assessment.Request.Model, assessment.Agent); err != nil {
					t.Fatal(err)
				}
			}
			completeBacklogStep(t, s, assessment, runtimeapi.Result{Text: "Further work still follows the original host and project controls."})
			var cards, reviews, originalNotes int
			err := s.db.QueryRow(`SELECT (SELECT count(*) FROM approvals WHERE title='One local verification'),
				(SELECT count(*) FROM jobs WHERE kind=?),
				(SELECT count(*) FROM messages WHERE room_id='dm:operator:root' AND text LIKE '%Do not run the editor until the cache is verified.%')`,
				runtimeapi.ProjectReportDecisionAssessmentKind).Scan(&cards, &reviews, &originalNotes)
			if err != nil || cards != 1 || reviews != 1 || originalNotes != 1 {
				t.Fatalf("legacy idempotency or private note failed: cards=%d reviews=%d notes=%d / %v", cards, reviews, originalNotes, err)
			}
		})
	}
}
