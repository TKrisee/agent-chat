package service

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"agentchat/src/internal/runtimeapi"
)

// The scheduler reloads its model cache from the runtime catalog on start.
type modelCatalogRunner struct{ runnerFuncs }

func (modelCatalogRunner) Models(context.Context) ([]string, error) {
	return []string{"gpt-terra", "gpt-astra"}, nil
}

const routedWorkItemReason = "Only worker declarations can select a model, provider, or reasoning effort."

func seedModelSelection(t *testing.T, s *Service) {
	t.Helper()
	s.setupMu.Lock()
	s.models = []string{"gpt-terra", "gpt-astra"}
	s.modelDetails = map[string]runtimeapi.ModelDescriptor{"gpt-terra": {ID: "gpt-terra", DefaultEffort: "medium", Efforts: []string{"medium", "high"}}, "gpt-astra": {ID: "gpt-astra", DefaultEffort: "medium", Efforts: []string{"medium", "high"}}}
	s.modelsSource = "fixture"
	s.modelsAt = time.Now()
	s.setupMu.Unlock()
	r := httptest.NewRequest("POST", "/api/model-preferences", strings.NewReader(`{"preferences":{"reasoning":"gpt-terra","implementation":"gpt-terra","precise_edits":"","research":"","routine_checks":""},"reasoning_efforts":{}}`))
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	s.setModelPreferences(w, r)
	if w.Code != 204 {
		t.Fatalf("save preferences %d %s", w.Code, w.Body.String())
	}
}

// A parent planning follow-up with model selection returns plan rows whose
// required model field is filled on some work items, plus progress. Only those
// rows are rejected; the remaining rows and the progress apply.
func TestParentPlanningFollowupAppliesValidRowsBesideRoutedWorkItems(t *testing.T) {
	s := openTest(t, t.TempDir())
	seedModelSelection(t, s)
	var planning atomic.Value
	var followups atomic.Int32
	work := func(key string) runtimeapi.Action {
		return runtimeapi.Action{Type: "queue_work_item", Recipient: "Reviewer", Title: key, Body: "Produce the scoped evidence.", PlanKey: key, Category: "implementation"}
	}
	runner := modelCatalogRunner{fastHandoffTestRunner(func(ctx context.Context, req runtimeapi.Request) (runtimeapi.Result, error) {
		switch req.Kind {
		case "operator_message":
			return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "create_project", Project: "fixture", Title: "Verification", Body: "Plan the authorized verification steps."}}}, nil
		case "assignment":
			return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "create_worker", Title: "Reviewer"}, work("Survey")}}, nil
		case "work":
			if err := runtimeapi.StartThroughGate(ctx, func() error { return nil }); err != nil {
				return runtimeapi.Result{}, err
			}
			runtimeapi.NotifyStart(ctx)
			return runtimeapi.Result{Text: "The scoped evidence is ready."}, nil
		case "review":
			return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "accept_result"}, {Type: "report", Body: "Accepted the exact evidence."}}}, nil
		case "po_followup":
			if !req.ParentPlanning || followups.Add(1) != 1 {
				return runtimeapi.Result{Text: "Waiting for the queued steps."}, nil
			}
			if !req.ModelSelection || !req.InitialProjectPlan {
				return runtimeapi.Result{}, fmt.Errorf("parent planning lacked model selection or plan capability: model=%v plan=%v refs=%v", req.ModelSelection, req.InitialProjectPlan, req.ReferenceSelection)
			}
			planning.Store(req.ID)
			var actions []runtimeapi.Action
			for i := range 12 {
				a := work(fmt.Sprintf("Step %02d", i))
				switch i {
				case 0, 5:
					a.Model = "gpt-astra"
				case 9:
					a.Effort = "high"
				}
				actions = append(actions, a)
			}
			actions = append(actions, runtimeapi.Action{Type: "report_progress", Body: "Planned the next verification round."})
			return runtimeapi.Result{Actions: actions}, nil
		}
		return runtimeapi.Result{Text: "Recorded."}, nil
	})}
	stop := runTest(t, s, runner)
	defer stop()
	for until := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if _, ok := s.cachedModels(); ok {
			break
		}
		if time.Now().After(until) {
			t.Fatal("model catalog was not loaded")
		}
	}
	sendProjectPlanRequest(t, s, "Set up the authorized verification project.")
	waitProjectPlanCount(t, s, 1, `SELECT count(*) FROM jobs WHERE kind='po_followup' AND status='completed' AND COALESCE(diagnostic,'')='' AND id IN (SELECT job_id FROM po_assignment_plans)`)
	id, _ := planning.Load().(string)
	if id == "" {
		t.Fatal("parent planning follow-up did not run")
	}
	waitProjectPlanCount(t, s, 12, `SELECT count(*) FROM po_assignment_plan_rows WHERE plan_job_id=?`, id)
	waitProjectPlanCount(t, s, 9, `SELECT count(*) FROM po_assignment_plan_rows r JOIN tasks c ON c.id=r.child_task_id WHERE r.plan_job_id=? AND r.status='applied'`, id)
	waitProjectPlanCount(t, s, 3, `SELECT count(*) FROM po_assignment_plan_rows WHERE plan_job_id=? AND status='blocked' AND child_task_id IS NULL AND reason=? AND item_key IN ('Step 00','Step 05','Step 09')`, id, routedWorkItemReason)
	waitProjectPlanCount(t, s, 1, `SELECT count(*) FROM po_explicit_progress x JOIN messages m ON m.id=x.message_id WHERE m.text='Planned the next verification round.'`)
	var parent string
	if err := s.db.QueryRow(`SELECT task_id FROM jobs WHERE id=?`, id).Scan(&parent); err != nil {
		t.Fatal(err)
	}
	waitProjectPlanCount(t, s, 1, `SELECT count(*) FROM tasks WHERE id=? AND status='assigned'`, parent)
	waitProjectPlanCount(t, s, 0, `SELECT count(*) FROM jobs WHERE status='uncertain'`)
}

// Outside a durable plan the ordinary result stays all-or-nothing, so a work
// item carrying worker routing becomes one PO planning correction rather than
// a blocked parent.
func TestOrdinaryWorkItemRoutingRequestsPOPlanningCorrection(t *testing.T) {
	s := openTest(t, t.TempDir())
	defer s.Close()
	seedModelSelection(t, s)
	if _, err := s.userMessage(context.Background(), newID(), root, "", "Create a project for evidence.", "", nil); err != nil {
		t.Fatal(err)
	}
	j, err := s.claim(nil)
	if err != nil || j == nil {
		t.Fatalf("root %v", err)
	}
	if err = s.complete(*j, runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "create_project", Project: "alpha", Title: "Evidence", Body: "Review evidence."}}}, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	j, err = s.claim(nil)
	if err != nil || j == nil || j.Kind != "assignment" || !j.Request.ModelSelection {
		t.Fatalf("assignment unavailable: %+v %v", j, err)
	}
	actions := []runtimeapi.Action{{Type: "create_worker", Title: "Analyst"}, {Type: "queue_work_item", Title: "Assess", Body: "Inspect evidence.", Recipient: "Analyst", Category: "reasoning", Model: "gpt-astra"}}
	if err = s.complete(*j, runtimeapi.Result{Actions: actions}, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	var diagnostic, status string
	if err = s.db.QueryRow(`SELECT COALESCE(j.diagnostic,''),t.status FROM jobs j JOIN tasks t ON t.id=j.task_id WHERE j.id=?`, j.ID).Scan(&diagnostic, &status); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(diagnostic, "leave them empty on queue_work_item") || status != "assigned" {
		t.Fatalf("diagnostic %q status %q", diagnostic, status)
	}
	var workers, children, corrections int
	if err = s.db.QueryRow(`SELECT (SELECT count(*) FROM agents WHERE project_id='alpha' AND role='worker'),(SELECT count(*) FROM po_work_items WHERE parent_task_id=?),(SELECT count(*) FROM jobs WHERE task_id=? AND kind='po_followup' AND status='pending')`, j.Task, j.Task).Scan(&workers, &children, &corrections); err != nil {
		t.Fatal(err)
	}
	if workers != 0 || children != 0 || corrections != 1 {
		t.Fatalf("workers=%d children=%d corrections=%d", workers, children, corrections)
	}
}

func TestScopedContinuationRoutingRejectsOverrideAndCorrects(t *testing.T) {
	for _, mode := range []string{"approval_approved", "fast_handoff"} {
		t.Run(mode, func(t *testing.T) {
			f := newFastHandoffE2E(t)
			s := f.s
			defer s.Close()
			seedModelSelection(t, s)

			originalKind := "po_continue"
			if mode == "approval_approved" {
				originalKind = mode
			}
			operatorSource := newID()
			const decisionNote = "Approve the read-only fixture comparison."
			const workBrief = "Compare the existing fixture read-only and report the evidence."
			work := runtimeapi.Action{Type: "queue_work_item", Project: "alpha", Recipient: f.worker, Title: "Fixture comparison", Body: workBrief}
			correction := make(chan runtimeapi.Request, 1)
			releaseCorrection := make(chan struct{})
			runner := modelCatalogRunner{fastHandoffTestRunner(func(ctx context.Context, req runtimeapi.Request) (runtimeapi.Result, error) {
				if err := runtimeapi.StartThroughGate(ctx, func() error { return nil }); err != nil {
					return runtimeapi.Result{}, err
				}
				runtimeapi.NotifyStart(ctx)
				switch {
				case req.Kind == "operator_message" && mode == "fast_handoff":
					if !req.FastRouting || !hasFastHandoffInput(req, operatorSource) {
						t.Error("Root did not receive the eligible operator continuation")
					}
					return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "fast_delegate", Project: "alpha", Task: f.task, Body: workBrief}}}, nil
				case req.Kind == "po_continue" && mode == "approval_approved":
					return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "request_approval", Title: "Fixture comparison", Body: workBrief}}}, nil
				case req.Kind == originalKind:
					if req.TaskID != f.task || !req.ModelSelection || req.FastHandoff != (mode == "fast_handoff") {
						t.Errorf("unexpected scoped planning mode: kind=%s task=%s selection=%v fast=%v", req.Kind, req.TaskID, req.ModelSelection, req.FastHandoff)
					}
					invalid := work
					invalid.Model, invalid.Provider, invalid.Effort = "gpt-astra", "local:unavailable", "high"
					return runtimeapi.Result{Actions: []runtimeapi.Action{invalid}}, nil
				case req.Kind == "po_followup":
					select {
					case correction <- req:
					case <-ctx.Done():
						return runtimeapi.Result{}, ctx.Err()
					}
					select {
					case <-releaseCorrection:
						return runtimeapi.Result{Actions: []runtimeapi.Action{work}}, nil
					case <-ctx.Done():
						return runtimeapi.Result{}, ctx.Err()
					}
				case req.Kind == "work":
					if req.AgentID != f.worker || req.Model != "model" || req.Effort != "medium" || req.Provider != "" {
						t.Error("worker did not launch with its unchanged registered route")
					}
					<-ctx.Done()
					return runtimeapi.Result{}, ctx.Err()
				default:
					return runtimeapi.Result{}, fmt.Errorf("unexpected %s after %s", req.Kind, mode)
				}
			})}
			stop := runTest(t, s, runner)
			defer stop()
			post := func(path, contentType, body string, status int) {
				t.Helper()
				r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
				r.Header.Set("Content-Type", contentType)
				w := httptest.NewRecorder()
				s.Handler(nil).ServeHTTP(w, r)
				if w.Code != status {
					t.Fatalf("%s: status=%d body=%s", path, w.Code, w.Body.String())
				}
			}
			if mode == "fast_handoff" {
				post("/api/messages", "application/json", fmt.Sprintf(`{"id":%q,"recipient":"root","text":%q}`, operatorSource, "Continue "+f.task+"."), http.StatusCreated)
			} else {
				form := url.Values{"id": {operatorSource}, "note": {"Confirm the prerequisite before comparison."}}
				post("/api/tasks/"+f.task+"/continue-po", "application/x-www-form-urlencoded", form.Encode(), http.StatusAccepted)
				waitProjectPlanCount(t, s, 1, `SELECT count(*) FROM approvals WHERE task_id=? AND status='pending'`, f.task)
				var approval string
				if err := s.db.QueryRow(`SELECT id FROM approvals WHERE task_id=? AND status='pending'`, f.task).Scan(&approval); err != nil {
					t.Fatal(err)
				}
				post("/api/approvals/"+approval, "application/json", fmt.Sprintf(`{"decision":"approved","note":%q}`, decisionNote), http.StatusOK)
			}
			var req runtimeapi.Request
			select {
			case req = <-correction:
			case <-time.After(5 * time.Second):
				t.Fatal("the scoped work-item correction did not start")
			}
			if req.TaskID != f.task || req.AgentID != f.po || !strings.Contains(req.Instructions, "leave them empty on queue_work_item") || !hasFastHandoffInput(req, f.priorAssignment) {
				t.Fatal("correction lost the original assignment or exact routing error")
			}
			var priorJob, priorNote string
			err := s.db.QueryRow(`SELECT original.id,original.source_id FROM jobs original
				JOIN po_followups follow ON follow.trigger_id=original.id AND follow.note_id=original.source_id
				JOIN jobs correction ON correction.source_id=follow.source_id
				WHERE correction.id=? AND original.kind=? AND original.status='completed' AND original.diagnostic=?`,
				req.ID, originalKind, invalidWorkItemRouting.Error()).Scan(&priorJob, &priorNote)
			if err != nil {
				t.Fatalf("rejected turn and correction provenance: %v", err)
			}
			if !hasFastHandoffInput(req, priorNote) || (mode == "fast_handoff" && !hasFastHandoffInput(req, operatorSource)) ||
				(mode == "approval_approved" && !slices.ContainsFunc(req.Context, func(message runtimeapi.Message) bool {
					return message.ID == priorNote && message.Role == "operator" && strings.Contains(message.Text, decisionNote)
				})) {
				t.Fatal("correction lost the exact operator decision or continued scope")
			}
			waitProjectPlanCount(t, s, 1, `SELECT count(*) FROM tasks WHERE id=? AND status='assigned'`, f.task)
			waitProjectPlanCount(t, s, 0, `SELECT count(*) FROM po_work_items WHERE parent_task_id=?`, f.task)
			waitProjectPlanCount(t, s, 0, `SELECT count(*) FROM po_assignment_plans WHERE job_id=?`, priorJob)
			waitProjectPlanCount(t, s, 1, `SELECT count(*) FROM agents WHERE id=? AND model='model' AND effort='medium' AND NOT EXISTS(SELECT 1 FROM agent_model_providers WHERE agent_id=agents.id)`, f.worker)

			close(releaseCorrection)
			waitProjectPlanCount(t, s, 1, `SELECT count(*) FROM jobs j JOIN po_work_items i ON i.child_task_id=j.task_id
				WHERE i.parent_task_id=? AND j.agent_id=? AND j.kind='work' AND j.status='running'`, f.task, f.worker)
			waitProjectPlanCount(t, s, 1, `SELECT count(*) FROM po_work_items WHERE parent_task_id=?`, f.task)
			waitProjectPlanCount(t, s, 1, `SELECT count(*) FROM jobs WHERE id=? AND status='completed' AND COALESCE(diagnostic,'')=''`, req.ID)
			waitProjectPlanCount(t, s, 0, `SELECT count(*) FROM jobs WHERE status='uncertain'`)
		})
	}
}
