package service

import (
	"agentchat/src/internal/runtimeapi"
	"database/sql"
	"testing"
	"time"
)

func TestRootFastHandoffExistingAssignment(t *testing.T) {
	for _, mode := range []string{"eligible", "stale-goal", "hold", "uncertain", "wrong-project", "ordinary", "status", "new-scope", "quoted", "mixed"} {
		t.Run(mode, func(t *testing.T) {
			s, task, po, worker := continuationFixture(t)
			defer s.Close()
			if _, err := s.db.Exec(`UPDATE agents SET model='gpt-6.2-sol',effort='high' WHERE id IN (?,?)`, root, po); err != nil {
				t.Fatal(err)
			}
			s.setupMu.Lock()
			s.models = []string{"gpt-6.2-sol"}
			s.modelsSource = "fixture"
			s.modelsAt = time.Now()
			s.modelDetails = map[string]runtimeapi.ModelDescriptor{"gpt-6.2-sol": {ID: "gpt-6.2-sol", Efforts: []string{"low", "high"}}}
			s.setupMu.Unlock()
			origin := newID()
			if err := s.write(func(tx *sql.Tx) error {
				if e := addMessage(tx, origin, operator, root, "operator", "Original scoped work", "", ""); e != nil {
					return e
				}
				if _, e := tx.Exec(`INSERT INTO task_origins(task_id,message_id) VALUES(?,?)`, task, origin); e != nil {
					return e
				}
				return setProjectGoal(tx, runtimeapi.Action{Type: "set_project_goal", Project: "alpha", Body: "Advance the authorized assignment"})
			}); err != nil {
				t.Fatal(err)
			}
			message := newID()
			input := "Please continue " + task + "."
			switch mode {
			case "ordinary":
				input = "Start a new separately authorized fixture check."
			case "status":
				input = "What is the status of the work?"
			case "new-scope":
				input = "Create a new feature."
			case "quoted":
				input = `"Continue the original work"`
			case "mixed":
				input = "Continue the work and publish it."
			}
			if got := postBacklogIntake(s, message, input); got != 201 {
				t.Fatalf("post=%d", got)
			}
			if got := postBacklogIntake(s, message, input); got != 201 && got != 200 {
				t.Fatalf("idempotent post=%d", got)
			}
			rootJob, err := s.claim(nil)
			wantsFast := mode != "ordinary" && mode != "status" && mode != "new-scope" && mode != "quoted" && mode != "mixed"
			if err != nil || rootJob == nil || rootJob.Agent != root || rootJob.Request.FastRouting != wantsFast {
				t.Fatalf("root=%+v %v", rootJob, err)
			}
			wantEffort := "high"
			if wantsFast {
				wantEffort = "low"
			}
			if rootJob.Request.Effort != wantEffort {
				t.Fatalf("Root effort=%s want=%s", rootJob.Request.Effort, wantEffort)
			}
			switch mode {
			case "stale-goal":
				if err = s.write(func(tx *sql.Tx) error {
					return setProjectGoal(tx, runtimeapi.Action{Type: "set_project_goal_status", Project: "alpha", Body: "paused"})
				}); err != nil {
					t.Fatal(err)
				}
			case "hold":
				if _, err = s.db.Exec(`INSERT INTO task_holds(job_id,task_id,project_id,po_id,phase,assignment_id,root_source_id,status) SELECT id,task_id,project_id,agent_id,'assigned',source_id,source_id,'active' FROM jobs WHERE task_id=? AND kind='assignment'`, task); err != nil {
					t.Fatal(err)
				}
			case "uncertain":
				src := newID()
				if err = s.write(func(tx *sql.Tx) error {
					if e := addMessage(tx, src, po, worker, "po", "unknown", "alpha", task); e != nil {
						return e
					}
					_, e := tx.Exec(`INSERT INTO jobs(id,agent_id,project_id,task_id,source_id,kind,status,request,next_at) VALUES(?,?,'alpha',?,?,'work','uncertain',?,0)`, newID(), worker, task, src, []byte("{}"))
					return e
				}); err != nil {
					t.Fatal(err)
				}
			}
			action := runtimeapi.Action{Type: "fast_delegate", Project: "alpha", Task: task, Body: "Continue the existing approved work."}
			if mode == "wrong-project" {
				action.Project = "other"
			}
			if mode == "ordinary" {
				action = runtimeapi.Action{Type: "delegate", Project: "alpha", Title: "New scope", Body: "Check the separately authorized fixture."}
			}
			if err = s.complete(*rootJob, runtimeapi.Result{Actions: []runtimeapi.Action{action}}, nil, nil, nil); err != nil {
				t.Fatal(err)
			}
			var fast, direct, scope int
			if err = s.db.QueryRow(`SELECT (SELECT count(*) FROM root_fast_handoffs WHERE operator_source_id=?),
				(SELECT count(*) FROM direct_root_assignments WHERE origin_id=? AND project_id='alpha' AND po_id=?),
				(SELECT count(*) FROM jobs WHERE kind IN ('scope_review','scope_decision') AND project_id='alpha')`, message, message, po).Scan(&fast, &direct, &scope); err != nil {
				t.Fatal(err)
			}
			if mode == "ordinary" {
				if fast != 0 || direct != 1 || scope != 0 {
					t.Fatalf("fast=%d direct=%d scope=%d", fast, direct, scope)
				}
				next, err := s.claim(nil)
				if err != nil || next == nil || next.Agent != po || next.Task == task || next.Kind != "assignment" || next.Request.FastHandoff {
					t.Fatalf("direct PO assignment=%+v %v", next, err)
				}
				return
			}
			if mode != "eligible" {
				if fast != 0 || direct != 0 || scope != 0 {
					t.Fatalf("unexpected handoff fast=%d direct=%d scope=%d", fast, direct, scope)
				}
				return
			}
			if fast != 1 || direct != 0 || scope != 0 {
				t.Fatalf("fast=%d direct=%d scope=%d", fast, direct, scope)
			}
			next, err := s.claim(nil)
			if err != nil || next == nil || next.Agent != po || next.Task != task || next.Kind != "po_continue" || !next.Request.FastHandoff {
				t.Fatalf("PO=%+v %v", next, err)
			}
			if next.Request.Effort != "low" {
				t.Fatalf("PO effort=%s", next.Request.Effort)
			}
			seen := false
			for _, m := range next.Request.Context {
				if m.ID == message {
					seen = true
				}
			}
			if !seen {
				t.Fatal("current authenticated operator input absent")
			}
			if err = s.complete(*next, runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "queue_work_item", Project: "alpha", Recipient: worker, Title: "Independent authorized work", Body: "Complete the scoped work."}}}, nil, nil, nil); err != nil {
				t.Fatal(err)
			}
			var n int
			if err = s.db.QueryRow(`SELECT count(*) FROM jobs WHERE project_id='alpha' AND agent_id=? AND kind='work' AND status='pending'`, worker).Scan(&n); err != nil || n != 1 {
				t.Fatalf("work=%d %v", n, err)
			}
		})
	}
}

func TestFastRoutineEffortNeedsCurrentCatalogEvidence(t *testing.T) {
	s := openTest(t, t.TempDir())
	defer s.Close()
	req := runtimeapi.Request{Model: "gpt-6.2-sol", Effort: "high"}
	s.fastRoutineEffort(&req)
	if req.Effort != "high" {
		t.Fatal("missing catalog changed effort")
	}
	s.setupMu.Lock()
	s.models = []string{"gpt-6.2-sol"}
	s.modelsSource = "fixture"
	s.modelsAt = time.Now()
	s.modelDetails = map[string]runtimeapi.ModelDescriptor{"gpt-6.2-sol": {ID: "gpt-6.2-sol", Efforts: []string{"high"}}}
	s.setupMu.Unlock()
	s.fastRoutineEffort(&req)
	if req.Effort != "high" {
		t.Fatal("unsupported low effort selected")
	}
	s.setupMu.Lock()
	s.modelDetails["gpt-6.2-sol"] = runtimeapi.ModelDescriptor{ID: "gpt-6.2-sol", Efforts: []string{"low", "high"}}
	s.setupMu.Unlock()
	s.fastRoutineEffort(&req)
	if req.Effort != "low" {
		t.Fatal("advertised low effort not selected")
	}
}

func TestContinuationReferenceRequiresWholeExactReference(t *testing.T) {
	for _, tc := range []struct {
		input, want string
		ok          bool
	}{
		{`Continue "World: Route?".`, `World: Route?`, true},
		{"Please resume task 12345678-1234-4123-8123-123456789abc.", "12345678-1234-4123-8123-123456789abc", true},
		{`Continue "World" and publish it.`, "", false},
		{`"Continue World"`, "", false},
		{"What is the status?", "", false},
	} {
		got, ok := continuationReference(tc.input)
		if ok != tc.ok || (ok && got != tc.want) {
			t.Fatalf("%q => %q %v", tc.input, got, ok)
		}
	}
}
