package service

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

const visibilityHoldReason = "Private technical prerequisite detail."

func heldSupervisor(t *testing.T) (*Service, string, *job) {
	t.Helper()
	s, task, po, _ := continuationFixture(t)
	origin := newID()
	if err := s.write(func(tx *sql.Tx) error {
		if err := addMessage(tx, origin, operator, root, "operator", "Authorized scope", "", ""); err != nil {
			return err
		}
		_, err := tx.Exec(`INSERT INTO task_origins(task_id,message_id) VALUES(?,?)`, task, origin)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.complete(activeAssignment(t, s, task, po), runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "hold_task", Body: visibilityHoldReason}}}, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	supervisor, err := s.claim(nil)
	if err != nil || supervisor == nil || !supervisor.Request.LocalHoldSupervisor {
		t.Fatalf("supervisor: %+v %v", supervisor, err)
	}
	return s, task, supervisor
}

func holdNotices(t *testing.T, s *Service, prefix string) []string {
	t.Helper()
	rows, err := s.db.Query(`SELECT m.text FROM workflow_notices n JOIN messages m ON m.id=n.message_id WHERE n.event_key LIKE ?`, prefix+"%")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var text string
		if err := rows.Scan(&text); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(text, visibilityHoldReason) {
			t.Fatalf("notice leaked the private hold reason: %q", text)
		}
		out = append(out, text)
	}
	return out
}

func assertHeld(t *testing.T, s *Service, task string) {
	t.Helper()
	var status, hold string
	if err := s.db.QueryRow(`SELECT t.status,h.status FROM tasks t JOIN task_holds h ON h.task_id=t.id WHERE t.id=?`, task).Scan(&status, &hold); err != nil || status != "blocked" || hold != "active" {
		t.Fatalf("hold %s/%s: %v", status, hold, err)
	}
}

func TestHoldSupervisionNoActionIsVisibleOnce(t *testing.T) {
	s, task, supervisor := heldSupervisor(t)
	defer s.Close()
	if err := s.complete(*supervisor, runtimeapi.Result{}, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if err := s.write(func(tx *sql.Tx) error { return s.reconcileProjectWakes(tx, "alpha") }); err != nil {
			t.Fatal(err)
		}
		if next, err := s.claim(nil); err != nil || next != nil {
			t.Fatalf("no-action supervision scheduled work: %+v %v", next, err)
		}
	}
	notices := holdNotices(t, s, "hold-supervision-noop:")
	if len(notices) != 1 || !strings.Contains(notices[0], task) || !strings.Contains(notices[0], "did not select a recovery") || !strings.Contains(notices[0], "current project owner") {
		t.Fatalf("no-action notices %q", notices)
	}
	assertHeld(t, s, task)
}

func TestHoldSupervisionInvestigationStopIsVisible(t *testing.T) {
	for _, uncertain := range []bool{false, true} {
		t.Run(map[bool]string{false: "rejected", true: "uncertain"}[uncertain], func(t *testing.T) { investigationStop(t, uncertain) })
	}
}

func investigationStop(t *testing.T, uncertain bool) {
	s, task, supervisor := heldSupervisor(t)
	defer s.Close()
	if err := s.complete(*supervisor, runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "investigate_hold", Project: "alpha", Task: task, Body: "Assess the existing evidence."}}}, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	if notices := holdNotices(t, s, "hold-supervision-noop:"); len(notices) != 0 {
		t.Fatalf("investigation reported as no action: %q", notices)
	}
	investigation, err := s.claim(nil)
	if err != nil || investigation == nil || investigation.Kind != "po_hold_investigation" {
		t.Fatalf("investigation: %+v %v", investigation, err)
	}
	if uncertain {
		err = s.disposition(investigation.ID, "uncertain", "outcome unknown", 0)
	} else {
		err = s.complete(*investigation, runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "report", Body: "Not allowed here."}}}, nil, nil, nil)
	}
	if err != nil {
		t.Fatal(err)
	}
	notices := holdNotices(t, s, "hold-investigation-stopped:")
	if len(notices) != 1 || !strings.Contains(notices[0], task) || !strings.Contains(notices[0], "did not complete") {
		t.Fatalf("investigation notices %q", notices)
	}
	assertHeld(t, s, task)
}

func TestLinkedRecoveryFailureNamesTheHold(t *testing.T) {
	for _, uncertain := range []bool{false, true} {
		t.Run(map[bool]string{false: "rejected", true: "uncertain"}[uncertain], func(t *testing.T) { linkedRecoveryStop(t, uncertain) })
	}
}

func linkedRecoveryStop(t *testing.T, uncertain bool) {
	s, task, supervisor := heldSupervisor(t)
	defer s.Close()
	if err := s.complete(*supervisor, runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "delegate", Project: "alpha", Title: "Independent evidence review", Body: "Review already authorized evidence without changing the held work.", ReplyTo: supervisor.Source}}}, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	if notices := holdNotices(t, s, "hold-supervision-noop:"); len(notices) != 0 {
		t.Fatalf("delegation reported as no action: %q", notices)
	}
	assignment, err := s.claim(nil)
	if err != nil || assignment == nil || assignment.Kind != "assignment" || assignment.Task == task {
		t.Fatalf("recovery assignment: %+v %v", assignment, err)
	}
	if uncertain {
		err = s.disposition(assignment.ID, "uncertain", "outcome unknown", 0)
	} else {
		err = s.complete(*assignment, runtimeapi.Result{}, nil, nil, fmt.Errorf("%w: recovery rejected", errWorkflow))
	}
	if err != nil {
		t.Fatal(err)
	}
	notices := holdNotices(t, s, "blocked:"+assignment.ID)
	if len(notices) != 1 || !strings.Contains(notices[0], assignment.Task) || !strings.Contains(notices[0], "local hold on task "+task) {
		t.Fatalf("recovery notices %q", notices)
	}
	assertHeld(t, s, task)
}

func TestUnlinkedFailureKeepsGenericNotice(t *testing.T) {
	s, task, po, _ := continuationFixture(t)
	defer s.Close()
	j := activeAssignment(t, s, task, po)
	if err := s.complete(j, runtimeapi.Result{}, nil, nil, fmt.Errorf("%w: rejected", errWorkflow)); err != nil {
		t.Fatal(err)
	}
	if notices := holdNotices(t, s, "blocked:"+j.ID); len(notices) != 1 || notices[0] != genericBlockedNotice {
		t.Fatalf("generic notices %q", notices)
	}
}

func TestTechnicalHoldReviewOutcomeIsVisible(t *testing.T) {
	for _, mode := range []string{"kept", "stopped"} {
		t.Run(mode, func(t *testing.T) {
			s := openTest(t, t.TempDir())
			var reviews atomic.Int32
			runner := fastHandoffTestRunner(func(ctx context.Context, req runtimeapi.Request) (runtimeapi.Result, error) {
				switch req.Kind {
				case "operator_message":
					return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "create_project", Project: "technical", Title: "Original", Body: "Execute the authorized scope."}}}, nil
				case "assignment":
					return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "hold_task", Body: visibilityHoldReason, TechnicalHold: true}}}, nil
				case "task_blocked":
					return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "investigate_hold", Project: req.ProjectID, Task: req.TaskID, Body: "Assess the blocker."}}}, nil
				case "po_hold_investigation":
					if !req.AllowTechnicalHoldResolution {
						return runtimeapi.Result{Text: "The evidence is partial."}, nil
					}
					reviews.Add(1)
					if mode == "kept" {
						return runtimeapi.Result{Text: "The blocker is not yet resolved."}, nil
					}
					return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "resolve_hold", Project: req.ProjectID, Task: "another-task", Body: "Wrong task."}}}, nil
				}
				return runtimeapi.Result{Text: "No additional action."}, nil
			})
			stop := runTest(t, s, runner)
			defer stop()
			sendProjectPlanRequest(t, s, "Create the technical project and execute the authorized scope.")
			key := map[string]string{"kept": "technical-hold-kept:", "stopped": "hold-investigation-stopped:"}[mode]
			waitProjectPlanCount(t, s, 1, `SELECT count(*) FROM workflow_notices WHERE event_key LIKE '`+key+`%'`)
			notices := holdNotices(t, s, key)
			want := map[string]string{"kept": "reviewed new evidence for the technical hold", "stopped": "review of new evidence for the technical hold"}[mode]
			if len(notices) != 1 || !strings.Contains(notices[0], want) || reviews.Load() != 1 {
				t.Fatalf("notices %q reviews=%d", notices, reviews.Load())
			}
			var active int
			if err := s.db.QueryRow(`SELECT count(*) FROM task_holds h JOIN po_technical_holds x ON x.job_id=h.job_id WHERE h.status='active'`).Scan(&active); err != nil || active != 1 {
				t.Fatalf("technical hold active=%d: %v", active, err)
			}
		})
	}
}
