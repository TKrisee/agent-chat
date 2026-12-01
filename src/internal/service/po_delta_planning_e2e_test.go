package service

import (
	"agentchat/src/internal/runtimeapi"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"testing"
	"time"
)

func TestDeltaPlanningSeesExistingSameParentRows(t *testing.T) {
	s := openTest(t, t.TempDir())
	defer s.Close()
	got := make(chan runtimeapi.Request, 1)
	runner := fastHandoffTestRunner(func(ctx context.Context, r runtimeapi.Request) (runtimeapi.Result, error) {
		switch r.Kind {
		case "operator_message":
			return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "create_project", Project: "delta", Title: "Project", Body: "Deliver work."}, {Type: "set_project_goal", Project: "delta", Body: "Deliver work."}}}, nil
		case "assignment":
			if r.DeltaPlanning {
				return runtimeapi.Result{}, fmt.Errorf("initial assignment marked delta")
			}
			return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "create_worker", Title: "Worker"}, {Type: "queue_work_item", PlanKey: "ready", Title: "Ready work", Body: "Deliver ready work.", Recipient: "Worker"}, {Type: "queue_work_item", PlanKey: "blocked", Title: "Blocked work", Body: "Deliver when allowed.", Recipient: "Worker", PlanBlockedReason: "Need an exact prerequisite.", ExternalIssueSource: "linear", ExternalIssueID: "issue-1", ExternalIssueRole: "verification"}}}, nil
		case "work":
			if err := runtimeapi.StartThroughGate(ctx, func() error { return nil }); err != nil {
				return runtimeapi.Result{}, err
			}
			runtimeapi.NotifyStart(ctx)
			return runtimeapi.Result{Text: "Done."}, nil
		case "review":
			return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "accept_result"}, {Type: "report", Body: "Accepted."}}}, nil
		case "po_followup":
			got <- r
			return runtimeapi.Result{Text: "Await the prerequisite."}, nil
		default:
			return runtimeapi.Result{}, fmt.Errorf("unexpected kind %s", r.Kind)
		}
	})
	stop := runTest(t, s, runner)
	defer stop()
	sendProjectPlanRequest(t, s, "Create project and deliver authorized work.")
	select {
	case r := <-got:
		if !r.DeltaPlanning || len(r.ReplanPlanRows) == 0 {
			t.Fatal("ordinary continuation must retain delta capability and real predecessor offers")
		}
		states := map[string]string{}
		for _, row := range r.CurrentPlanRows {
			states[row.Key] = row.Status
		}
		if states["ready"] != "applied" || states["blocked"] != "blocked" {
			t.Fatalf("unexpected current states: %v", states)
		}
		if err := s.write(func(tx *sql.Tx) error {
			var plan string
			if err := tx.QueryRow(`SELECT job_id FROM po_assignment_plans WHERE parent_task_id=? LIMIT 1`, r.TaskID).Scan(&plan); err != nil {
				return err
			}
			if _, err := tx.Exec(`UPDATE jobs SET diagnostic='recovered fixture' WHERE id=?`, plan); err != nil {
				return err
			}
			if _, err := tx.Exec(`INSERT INTO po_assignment_plan_recoveries(job_id,original_diagnostic,outcome) VALUES(?,'recovered fixture','admitted')`, plan); err != nil {
				return err
			}
			probe := r
			probe.DeltaPlanning = false
			probe.CurrentPlanRows = nil
			probe.CurrentPlanTruncated = false
			if err := offerDeltaPlanStatus(tx, &probe, ""); err != nil {
				return err
			}
			if !probe.DeltaPlanning || len(probe.CurrentPlanRows) != 2 {
				return fmt.Errorf("recovered plan omitted: %v", probe.CurrentPlanRows)
			}
			// Two saved plan jobs may reuse a key for different tracked roles,
			// and a later alias may name the same issue/role.
			var fixtures []string
			for batch := 0; batch < 2; batch++ {
				src, id := newID(), newID()
				fixtures = append(fixtures, id, src)
				if err := addMessage(tx, src, r.AgentID, r.AgentID, "po", "fixture", "delta", r.TaskID); err != nil {
					return err
				}
				actions := []runtimeapi.Action{{Type: "queue_work_item", PlanKey: "same", Title: "Evidence", Body: "work", Recipient: "Worker", ExternalIssueSource: "linear", ExternalIssueID: "issue-2", ExternalIssueRole: []string{"role-a", "role-b"}[batch]}}
				if batch == 1 {
					actions = append(actions, runtimeapi.Action{Type: "queue_work_item", PlanKey: "alias", Title: "Evidence", Body: "work", Recipient: "Worker", ExternalIssueSource: "linear", ExternalIssueID: "issue-2", ExternalIssueRole: "role-a"})
					for i := 0; i < 70; i++ {
						actions = append(actions, runtimeapi.Action{Type: "queue_work_item", PlanKey: fmt.Sprintf("extra-%d", i), Title: "Other", Body: "work", Recipient: "Worker"})
					}
				}
				payload, err := json.Marshal(runtimeapi.Result{Actions: actions})
				if err != nil {
					return err
				}
				if _, err = tx.Exec(`INSERT INTO jobs(id,agent_id,project_id,task_id,source_id,kind,status,request,result,next_at) VALUES(?,?,'delta',?,?,'po_followup','completed','{}',?,0)`, id, r.AgentID, r.TaskID, src, payload); err != nil {
					return err
				}
				if _, err = tx.Exec(`INSERT INTO po_assignment_plans(job_id,parent_task_id,project_id) VALUES(?,?,'delta')`, id, r.TaskID); err != nil {
					return err
				}
				for i, a := range actions {
					hash, e := planActionFingerprint(a)
					if e != nil {
						return e
					}
					status := "applied"
					if a.ExternalIssueID != "" {
						status = "blocked"
					}
					if _, e = tx.Exec(`INSERT INTO po_assignment_plan_rows(plan_job_id,ordinal,item_key,source_index,action_sha256,status) VALUES(?,?,?,?,?,?)`, id, i, a.PlanKey, i, hash, status); e != nil {
						return e
					}
				}
			}
			probe.CurrentPlanRows = nil
			probe.CurrentPlanTruncated = false
			if err := offerDeltaPlanStatus(tx, &probe, ""); err != nil {
				return err
			}
			roles := map[string]int{}
			for _, row := range probe.CurrentPlanRows {
				if row.ExternalIssueID == "issue-2" {
					roles[row.ExternalIssueRole]++
				}
			}
			if !probe.CurrentPlanTruncated || len(probe.CurrentPlanRows) != 64 || roles["role-a"] != 1 || roles["role-b"] != 1 {
				return fmt.Errorf("incorrect distinct tracked scopes: %v", roles)
			}
			for i := 0; i < len(fixtures); i += 2 {
				id, src := fixtures[i], fixtures[i+1]
				if _, err := tx.Exec(`DELETE FROM po_assignment_plan_rows WHERE plan_job_id=?`, id); err != nil {
					return err
				}
				if _, err := tx.Exec(`DELETE FROM po_assignment_plans WHERE job_id=?`, id); err != nil {
					return err
				}
				if _, err := tx.Exec(`DELETE FROM jobs WHERE id=?`, id); err != nil {
					return err
				}
				if _, err := tx.Exec(`DELETE FROM messages WHERE id=?`, src); err != nil {
					return err
				}
			}
			source := newID()
			if err := addMessage(tx, source, r.AgentID, r.AgentID, "po", "test", "delta", r.TaskID); err != nil {
				return err
			}
			if _, err := tx.Exec(`INSERT INTO po_replan_parent_wakes(prior_task_id,source_id) VALUES(?,?)`, r.TaskID, source); err != nil {
				return err
			}
			probe.DeltaPlanning = false
			probe.CurrentPlanRows = nil
			probe.CurrentPlanTruncated = false
			if err := offerDeltaPlanStatus(tx, &probe, source); err != nil {
				return err
			}
			if probe.DeltaPlanning {
				return fmt.Errorf("marked reconsideration wake was changed")
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	case <-time.After(12 * time.Second):
		t.Fatal("parent followup did not start")
	}
}
