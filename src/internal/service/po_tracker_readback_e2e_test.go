package service

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

func TestPOWorkerTrackerReadbackSupportsDependentWork(t *testing.T) {
	s := openTest(t, t.TempDir())
	const project = "tracker-readback"
	const trackerEvidence = "READ-17 revision 5, ready. Fixture contract: response must contain the selected fixture label."
	const dependentBrief = "Implement the checked fixture contract from READ-17 revision 5."
	runner := fastHandoffTestRunner(func(ctx context.Context, req runtimeapi.Request) (runtimeapi.Result, error) {
		if err := runtimeapi.StartThroughGate(ctx, func() error { return nil }); err != nil {
			return runtimeapi.Result{}, err
		}
		runtimeapi.NotifyStart(ctx)
		containsEvidence, readbackReceipt := false, false
		for _, m := range req.Context {
			readbackReceipt = readbackReceipt || m.Role == "worker" && m.Text == "Exact tracker evidence attached."
			for _, a := range m.Attachments {
				if a.InlineText != nil && a.InlineText.Text == trackerEvidence && len(a.InlineText.SHA256) == 64 {
					containsEvidence = true
				}
			}
		}
		switch req.Kind {
		case "operator_message":
			return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "create_project", Project: project, Title: "Scoped tracker work", Body: "Read the authorized tracker fixture first. Plan dependent work from verified readiness."}}}, nil
		case "assignment":
			return runtimeapi.Result{Actions: []runtimeapi.Action{
				{Type: "create_worker", Title: "TrackerReader"},
				{Type: "create_worker", Title: "FixtureWorker"},
				{Type: "queue_work_item", Recipient: "TrackerReader", Title: "Read existing tracker evidence", Body: "Retrieve read-only tracker evidence and exact revision.", PlanKey: "read-tracker"},
			}}, nil
		case "work":
			if strings.Contains(req.Instructions, "Retrieve read-only tracker evidence") {
				path := filepath.Join(req.Workspace, "tracker-readback.txt")
				if err := os.WriteFile(path, []byte(trackerEvidence), 0600); err != nil {
					return runtimeapi.Result{}, err
				}
				return runtimeapi.Result{Text: "Exact tracker evidence attached.", Attachments: []runtimeapi.Attachment{{Path: path, Name: "tracker-readback.txt", MediaType: "text/plain"}}}, nil
			}
			if !strings.Contains(req.Instructions, dependentBrief) {
				return runtimeapi.Result{}, fmt.Errorf("unscoped dependent worker instruction")
			}
			return runtimeapi.Result{Text: "Verified fixture delivered."}, nil
		case "review":
			if readbackReceipt && !containsEvidence {
				return runtimeapi.Result{}, fmt.Errorf("readback was only available as a path")
			}
			return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "accept_result"}, {Type: "report", Body: "Verified exact worker receipt."}}}, nil
		case "po_followup":
			var exists bool
			if err := s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM tasks WHERE project_id=? AND title='Implement the verified fixture')`, project).Scan(&exists); err != nil {
				return runtimeapi.Result{}, err
			}
			if containsEvidence && !exists {
				return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "queue_work_item", Recipient: "FixtureWorker", Title: "Implement the verified fixture", Body: dependentBrief, PlanKey: "fix-verified-fixture"}}}, nil
			}
		}
		return runtimeapi.Result{Text: "Awaiting independent evidence."}, nil
	})
	stop := runTest(t, s, runner)
	defer stop()
	defer func() {
		if !t.Failed() {
			return
		}
		rows, err := s.db.Query(`SELECT item_key,status,reason FROM po_assignment_plan_rows`)
		if err != nil {
			t.Log(err)
			return
		}
		defer rows.Close()
		for rows.Next() {
			var key, status, reason string
			if err := rows.Scan(&key, &status, &reason); err == nil {
				t.Logf("%s %s %s", key, status, reason)
			}
		}
	}()
	sendProjectPlanRequest(t, s, "Read the authorized tracker fixture, then implement the verified ready item.")
	waitProjectPlanCount(t, s, 1, `SELECT count(*) FROM jobs j JOIN tasks t ON t.id=j.task_id JOIN agents a ON a.id=j.agent_id
		WHERE j.project_id='tracker-readback' AND j.kind='work' AND j.status='completed'
		AND t.title='Implement the verified fixture' AND a.name='FixtureWorker'`)
	waitProjectPlanCount(t, s, 1, `SELECT count(*) FROM messages WHERE sender='operator'`)
	waitProjectPlanCount(t, s, 1, `SELECT count(*) FROM attachments WHERE name='tracker-readback.txt'`)
}
