package service

import (
	"agentchat/src/internal/runtimeapi"
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestRootFastHandoffLaunchesThroughNormalOperatorIngress(t *testing.T) {
	for _, transport := range []string{"direct", "reply", "plain"} {
		t.Run(transport, func(t *testing.T) {
			f := newFastHandoffE2E(t)
			requestID := newID()
			message := map[string]string{
				"id": requestID, "recipient": root,
				"text": "Continue " + f.task + ".",
			}
			if transport == "reply" {
				message["reply_to"] = f.priorOrigin
				message["text"] = "Resume " + fastHandoffFixtureTitle + "."
			}
			if transport == "plain" {
				message["text"] = "Have the project owner assign the existing “" + fastHandoffFixtureTitle + "” task to a worker and send me the resulting text file."
			}
			const rootBrief = "Finish the approved read-only comparison."
			const workerBrief = "Inspect the existing sample read-only and report the exact comparison."
			privateText := []string{
				message["text"], rootBrief,
				storedMessageForTest(t, f.s, f.priorOrigin).Text,
				storedMessageForTest(t, f.s, f.priorAssignment).Text,
			}
			workerMayFinish := make(chan struct{})
			runner := fastHandoffTestRunner(func(ctx context.Context, req runtimeapi.Request) (runtimeapi.Result, error) {
				switch req.Kind {
				case "operator_message":
					if !req.FastRouting || req.RootExistingTask == nil || req.RootExistingTask.TaskID != f.task || req.RootExistingTask.Confirmed != (transport != "plain") || !strings.Contains(req.Instructions, f.task) || !hasFastHandoffInput(req, requestID) {
						t.Error("Root did not receive the exact current request and eligible prior task")
					}
					return runtimeapi.Result{Actions: []runtimeapi.Action{
						{Type: "fast_delegate", Project: "alpha", Task: f.task, Body: rootBrief},
					}}, nil
				case "po_continue":
					if !req.FastHandoff || req.TaskID != f.task || req.AgentID != f.po ||
						!hasFastHandoffInput(req, f.priorAssignment) || !hasFastHandoffInput(req, requestID) ||
						!slices.ContainsFunc(req.Context, func(m runtimeapi.Message) bool { return m.Sender == root && m.Text == rootBrief }) {
						t.Error("appointed PO did not receive the exact authorized continuation")
					}
					return runtimeapi.Result{Actions: []runtimeapi.Action{
						{Type: "queue_work_item", Project: "alpha", Recipient: f.worker, Title: "Compare the authorized fixture", Body: workerBrief},
					}}, nil
				case "work":
					if req.AgentID != f.worker || req.ProjectID != "alpha" || !strings.Contains(req.Instructions, workerBrief) ||
						!slices.ContainsFunc(req.Context, func(m runtimeapi.Message) bool { return m.Sender == f.po && m.Text == workerBrief }) {
						t.Error("worker did not receive its scoped PO brief")
					}
					for _, id := range []string{requestID, f.priorOrigin, f.priorAssignment} {
						if hasFastHandoffInput(req, id) {
							t.Error("worker received a private upstream message")
						}
					}
					for _, body := range privateText {
						if strings.Contains(req.Instructions, body) || slices.ContainsFunc(req.Context, func(m runtimeapi.Message) bool { return strings.Contains(m.Text, body) }) {
							t.Error("worker received private upstream text")
						}
					}
					if err := runtimeapi.StartThroughGate(ctx, func() error { return nil }); err != nil {
						return runtimeapi.Result{}, err
					}
					runtimeapi.NotifyStart(ctx)
					select {
					case <-workerMayFinish:
						return runtimeapi.Result{Text: "Read-only comparison finished. Recorded exact fixture evidence."}, nil
					case <-ctx.Done():
						return runtimeapi.Result{}, ctx.Err()
					}
				case "review":
					return runtimeapi.Result{Actions: []runtimeapi.Action{
						{Type: "accept_result", Recipient: f.worker}, {Type: "report", Body: "Exact comparison receipt reviewed."},
					}}, nil
				case "po_followup":
					return runtimeapi.Result{Text: "The authorized scope is complete."}, nil
				default:
					return runtimeapi.Result{}, fmt.Errorf("unexpected runner turn %q", req.Kind)
				}
			})
			stop := runTest(t, f.s, runner)
			defer stop()
			server := httptest.NewServer(f.s.Handler(nil))
			defer server.Close()

			call(t, server.URL+"/api/messages", http.MethodPost, message, http.StatusCreated)
			running := await(t, server.URL, func(view State) bool {
				return slices.ContainsFunc(view.Jobs, func(j Job) bool {
					return j.Agent == f.worker && j.Kind == "work" && j.Status == "running"
				})
			})
			var work Job
			for _, j := range running.Jobs {
				if j.Agent == f.worker && j.Kind == "work" && j.Status == "running" {
					work = j
					break
				}
			}
			var startDeltaMs int64
			err := f.s.db.QueryRow(`SELECT launched.at-source.at FROM workflow_notices n JOIN messages launched ON launched.id=n.message_id JOIN messages source ON source.id=? WHERE n.event_key='start:'||? AND source.sender='operator' AND source.role='operator' AND source.room_id='dm:operator:root'`, requestID, work.ID).Scan(&startDeltaMs)
			if err != nil || startDeltaMs < 0 || startDeltaMs >= (60*time.Second).Milliseconds() {
				t.Fatalf("operator acceptance to worker start notice = %dms: %v", startDeltaMs, err)
			}
			call(t, server.URL+"/api/messages", http.MethodPost, message, http.StatusOK)

			var oldOrigin, assignment, revision, owner string
			var rootTurns, poTurns, scopeTurns, workTurns int
			err = f.s.db.QueryRow(`SELECT h.prior_origin_id,h.assignment_id,h.goal_revision,h.po_id,
			 (SELECT count(*) FROM jobs WHERE agent_id='root' AND kind='operator_message' AND source_id=h.operator_source_id),
			 (SELECT count(*) FROM jobs WHERE agent_id=h.po_id AND kind='po_continue' AND source_id=h.source_id AND task_id=h.task_id),
			 (SELECT count(*) FROM jobs WHERE task_id=h.task_id AND kind IN ('scope_decision','scope_review')),
			 (SELECT count(*) FROM jobs j JOIN po_work_items i ON i.child_task_id=j.task_id WHERE i.parent_task_id=h.task_id AND j.kind='work')
			 FROM root_fast_handoffs h WHERE h.operator_source_id=? AND h.task_id=?`, requestID, f.task).
				Scan(&oldOrigin, &assignment, &revision, &owner, &rootTurns, &poTurns, &scopeTurns, &workTurns)
			if err != nil || oldOrigin != f.priorOrigin || assignment != f.priorAssignment || revision != f.revision || owner != f.po ||
				rootTurns != 1 || poTurns != 1 || scopeTurns != 0 || workTurns != 1 {
				t.Fatalf("handoff origin=%q assignment=%q revision=%q owner=%q, turns root=%d po=%d scope=%d worker=%d: %v",
					oldOrigin, assignment, revision, owner, rootTurns, poTurns, scopeTurns, workTurns, err)
			}
			close(workerMayFinish)
			await(t, server.URL, func(view State) bool {
				return slices.ContainsFunc(view.Tasks, func(task Task) bool {
					return task.ID == work.Task && task.Status == "completed"
				})
			})
			var accepted int
			if err := f.s.db.QueryRow(`SELECT count(*) FROM accepted_task_reports WHERE task_id=?`, work.Task).Scan(&accepted); err != nil || accepted != 1 {
				t.Fatalf("tracked worker review = %d: %v", accepted, err)
			}
		})
	}
}

func TestRootFastHandoffResumedAdmissionReachesPO(t *testing.T) {
	f := newFastHandoffE2E(t)
	heldTask := addFastHandoffAssignment(t, f, "Awaiting operator scope decision", "blocked")
	uncertainWorker, uncertainTask, uncertainJob := newID(), newID(), newID()
	const oldNotice = "New dispatch is paused; 1 job is active or unresolved."
	workspace, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := f.s.write(func(tx *sql.Tx) error {
		if _, err := tx.Exec(`INSERT INTO project_workspace_roots VALUES('alpha',?)`, workspace); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO agents VALUES(?,'PriorWorker','worker','alpha','model','medium')`, uncertainWorker); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO tasks VALUES(?,'alpha','Unresolved prior execution','blocked',?)`, uncertainTask, uncertainWorker); err != nil {
			return err
		}
		source := newID()
		if err := addMessage(tx, source, f.po, uncertainWorker, "po", "Inspect the earlier sample.", "alpha", uncertainTask); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO jobs(id,agent_id,project_id,task_id,source_id,kind,status,request,next_at) VALUES(?,?,'alpha',?,?,'work','uncertain',?,0)`, uncertainJob, uncertainWorker, uncertainTask, source, []byte("{}")); err != nil {
			return err
		}
		_, err := tx.Exec(`INSERT INTO task_holds(job_id,task_id,project_id,po_id,phase,assignment_id,root_source_id,status)
			SELECT id,task_id,project_id,agent_id,'assigned',source_id,source_id,'active' FROM jobs WHERE task_id=? AND kind='assignment'`, heldTask)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	workerMayFinish := make(chan struct{})
	var firstPORequest *runtimeapi.Request
	stop := runTest(t, f.s, fastHandoffTestRunner(func(ctx context.Context, req runtimeapi.Request) (runtimeapi.Result, error) {
		switch req.Kind {
		case "operator_message":
			return runtimeapi.Result{Actions: []runtimeapi.Action{
				{Type: "fast_delegate", Project: "alpha", Task: f.task, Body: "Continue the approved read-only fixture comparison."},
			}}, nil
		case "po_continue":
			if !req.FastHandoff || req.TaskID != f.task || req.AgentID != f.po ||
				!strings.Contains(req.Instructions, "App-owned fast handoff dispatch snapshot v1 at") ||
				!strings.Contains(req.Instructions, "Project admission: open") {
				t.Error("fast PO turn did not receive current open admission for its exact assignment")
			}
			if !strings.Contains(req.Instructions, "Prior conversation and service notices are historical") ||
				!slices.ContainsFunc(req.Context, func(m runtimeapi.Message) bool { return m.Role == "system" && m.Text == oldNotice }) {
				t.Error("fast PO turn did not distinguish the previous pause notice from current admission")
			}
			if !strings.Contains(req.Instructions, "Active task holds: 1;") ||
				!strings.Contains(req.Instructions, fmt.Sprintf("(%s): 0, 0, 1\n", uncertainWorker)) ||
				!strings.Contains(req.Instructions, fmt.Sprintf("(%s): 0, 0, 0\n", f.worker)) {
				t.Error("fast PO turn did not distinguish the scoped hold and unresolved worker from the independent worker")
			}
			if firstPORequest == nil {
				firstPORequest = &req
				return runtimeapi.Result{}, runtimeapi.CapacityError{RetryAfter: time.Millisecond, Reason: "fixture launch was withheld before execution"}
			}
			if !reflect.DeepEqual(*firstPORequest, req) || strings.Count(req.Instructions, "App-owned fast handoff dispatch snapshot v1 at") != 1 {
				t.Error("safe PO retry changed its durable native request")
			}
			return runtimeapi.Result{Actions: []runtimeapi.Action{
				{Type: "queue_work_item", Project: "alpha", Recipient: f.worker, Title: "Compare the authorized sample", Body: "Inspect the distinct sample read-only."},
			}}, nil
		case "work":
			if req.AgentID != f.worker {
				return runtimeapi.Result{}, fmt.Errorf("unexpected worker %s after project resume", req.AgentID)
			}
			if err := runtimeapi.StartThroughGate(ctx, func() error { return nil }); err != nil {
				return runtimeapi.Result{}, err
			}
			runtimeapi.NotifyStart(ctx)
			select {
			case <-workerMayFinish:
				return runtimeapi.Result{Text: "Independent comparison completed."}, nil
			case <-ctx.Done():
				return runtimeapi.Result{}, ctx.Err()
			}
		case "review":
			return runtimeapi.Result{Actions: []runtimeapi.Action{
				{Type: "accept_result", Recipient: f.worker}, {Type: "report", Body: "Independent comparison receipt reviewed."},
			}}, nil
		case "po_followup":
			return runtimeapi.Result{Text: "The scoped comparison is complete."}, nil
		default:
			return runtimeapi.Result{}, fmt.Errorf("unexpected runner turn %q", req.Kind)
		}
	}))
	defer stop()
	server := httptest.NewServer(f.s.Handler(nil))
	defer server.Close()

	call(t, server.URL+"/api/projects/alpha/stop", http.MethodPost, nil, http.StatusOK)
	call(t, server.URL+"/api/projects/alpha/resume", http.MethodPost, nil, http.StatusOK)
	post(t, server.URL, newID(), root, "Continue "+f.task+".", http.StatusCreated)
	await(t, server.URL, func(view State) bool {
		return slices.ContainsFunc(view.Jobs, func(j Job) bool {
			return j.Kind == "work" && j.Agent == f.worker && j.Status == "running"
		})
	})
	var paused, started, poAttempts, preservedUncertain, preservedHold int
	err = f.s.db.QueryRow(`SELECT
		(SELECT count(*) FROM workflow_notices n JOIN messages m ON m.id=n.message_id WHERE n.event_key LIKE 'stop:%' AND m.project_id='alpha' AND m.text=?),
		(SELECT count(*) FROM workflow_notices n JOIN jobs j ON n.event_key='start:'||j.id WHERE j.agent_id=? AND j.kind='work'),
		(SELECT count(*) FROM job_attempt_timing a JOIN jobs j ON j.id=a.job_id WHERE j.task_id=? AND j.kind='po_continue'),
		(SELECT count(*) FROM jobs WHERE id=? AND status='uncertain' AND agent_id=?),
		(SELECT count(*) FROM task_holds h JOIN tasks t ON t.id=h.task_id WHERE h.task_id=? AND h.status='active' AND t.status='blocked')`,
		oldNotice, f.worker, f.task, uncertainJob, uncertainWorker, heldTask).Scan(&paused, &started, &poAttempts, &preservedUncertain, &preservedHold)
	if err != nil || paused != 1 || started != 1 || poAttempts != 2 || preservedUncertain != 1 || preservedHold != 1 {
		t.Fatalf("old notice=%d, fresh start=%d, PO attempts=%d, original uncertainty=%d, original hold=%d: %v", paused, started, poAttempts, preservedUncertain, preservedHold, err)
	}
	close(workerMayFinish)
}

func TestRootFastHandoffOrdinaryIntakeKeepsItsRoute(t *testing.T) {
	for _, mode := range []string{"new-scope", "project-group", "status", "mixed", "quoted", "unrelated-target", "ambiguous-title", "attachment"} {
		t.Run(mode, func(t *testing.T) {
			f := newFastHandoffE2E(t)
			if mode == "ambiguous-title" {
				addFastHandoffAssignment(t, f, fastHandoffFixtureTitle, "blocked")
			}
			requestID := newID()
			const newBrief = "Identify checks for the separate fixture and flag changes requiring approval."
			runner := fastHandoffTestRunner(func(_ context.Context, req runtimeapi.Request) (runtimeapi.Result, error) {
				if req.FastRouting || req.FastHandoff {
					t.Errorf("ordinary %s turn received a fast capability", mode)
				}
				switch req.Kind {
				case "operator_message":
					if mode == "attachment" && !slices.ContainsFunc(req.Context, func(m runtimeapi.Message) bool {
						return m.ID == requestID && len(m.Attachments) == 1 && m.Attachments[0].Name == "new-scope.txt"
					}) {
						t.Error("ordinary Root turn lost the operator's attached input")
					}
					if mode != "new-scope" {
						return runtimeapi.Result{Text: "No verified existing assignment was continued."}, nil
					}
					return runtimeapi.Result{Actions: []runtimeapi.Action{
						{Type: "delegate", Project: "alpha", Title: "New fixture scope", Body: newBrief},
					}}, nil
				case "assignment":
					if mode != "new-scope" || req.AgentID != f.po || req.TaskID == f.task ||
						!strings.HasSuffix(req.Instructions, "Event: assignment\n"+newBrief) {
						t.Error("ordinary assignment did not deliver the new Root brief to the appointed PO")
					}
					return runtimeapi.Result{Text: "Changes to the fixture require a separate operator decision."}, nil
				case "project_message":
					if req.AgentID != f.po || req.Role != "po" || !hasFastHandoffInput(req, requestID) {
						t.Error("ordinary group message did not reach the current PO")
					}
					return runtimeapi.Result{Text: "The existing project remains ready for its authorized work."}, nil
				default:
					return runtimeapi.Result{}, fmt.Errorf("unexpected turn %q", req.Kind)
				}
			})
			stop := runTest(t, f.s, runner)
			defer stop()
			server := httptest.NewServer(f.s.Handler(nil))
			defer server.Close()
			body := map[string]string{"id": requestID, "recipient": root, "text": "Plan checks for a new fixture. Ask before making changes."}
			doneKind := "operator_message"
			switch mode {
			case "new-scope":
				doneKind = "assignment"
			case "project-group":
				body = map[string]string{"id": requestID, "project_id": "alpha", "text": "What is the current project status?"}
				doneKind = "project_message"
			case "status":
				body["text"] = "Continue reporting the current status."
			case "mixed":
				body["text"] = "Continue " + f.task + " with write access."
			case "quoted":
				body["text"] = "> Continue " + f.task + "."
			case "unrelated-target":
				body["text"] = "Continue " + newID() + "."
			case "ambiguous-title":
				body["text"] = "Resume " + fastHandoffFixtureTitle + "."
			}
			if mode == "attachment" {
				postFastHandoffAttachment(t, server, requestID, "Continue "+f.task+".")
			} else {
				call(t, server.URL+"/api/messages", http.MethodPost, body, http.StatusCreated)
			}
			await(t, server.URL, func(view State) bool {
				return slices.ContainsFunc(view.Jobs, func(j Job) bool {
					if j.Kind != doneKind || j.Status != "completed" || j.Diagnostic != "" {
						return false
					}
					if doneKind == "assignment" {
						return j.Agent == f.po && j.Task != f.task
					}
					return j.Source == requestID
				})
			})
			wantDirect := 0
			if mode == "new-scope" {
				wantDirect = 1
			}
			var fast, direct, scope, workers int
			err := f.s.db.QueryRow(`SELECT (SELECT count(*) FROM root_fast_handoffs WHERE operator_source_id=?),
				(SELECT count(*) FROM direct_root_assignments WHERE origin_id=? AND project_id='alpha' AND po_id=?),
				(SELECT count(*) FROM jobs WHERE kind IN ('scope_review','scope_decision')),
				(SELECT count(*) FROM jobs WHERE kind='work')`, requestID, requestID, f.po).Scan(&fast, &direct, &scope, &workers)
			if err != nil || fast != 0 || direct != wantDirect || scope != 0 || workers != 0 {
				t.Fatalf("ordinary ingress created fast=%d direct=%d scope=%d worker=%d: %v", fast, direct, scope, workers, err)
			}
		})
	}
}

func postFastHandoffAttachment(t *testing.T, server *httptest.Server, requestID, message string) {
	t.Helper()
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	for key, value := range map[string]string{"id": requestID, "recipient": root, "text": message} {
		if err := form.WriteField(key, value); err != nil {
			t.Fatal(err)
		}
	}
	part, err := form.CreateFormFile("files", "new-scope.txt")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = io.WriteString(part, "Use a separate fixture with new write access."); err != nil {
		t.Fatal(err)
	}
	if err = form.Close(); err != nil {
		t.Fatal(err)
	}
	response, err := server.Client().Post(server.URL+"/api/messages/upload", form.FormDataContentType(), &body)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("multipart operator message: %s", response.Status)
	}
}

func TestRootFastHandoffRejectsStaleAuthorizationThroughRun(t *testing.T) {
	for _, mode := range []string{"missing-prior-origin", "changed-goal-revision", "changed-goal-before-worker-launch", "uncertain-worker"} {
		t.Run(mode, func(t *testing.T) {
			f := newFastHandoffE2E(t)
			if mode == "missing-prior-origin" {
				if _, err := f.s.db.Exec(`DELETE FROM task_origins WHERE task_id=?`, f.task); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "uncertain-worker" {
				if err := f.s.write(func(tx *sql.Tx) error {
					taskID, source := newID(), newID()
					if _, err := tx.Exec(`INSERT INTO tasks VALUES(?,'alpha','Earlier incomplete run','blocked',?)`, taskID, f.worker); err != nil {
						return err
					}
					if err := addMessage(tx, source, f.po, f.worker, "po", "Previous work.", "alpha", taskID); err != nil {
						return err
					}
					_, err := tx.Exec(`INSERT INTO jobs(id,agent_id,project_id,task_id,source_id,kind,status,request,next_at) VALUES(?,?,'alpha',?,?,'work','uncertain',?,0)`, newID(), f.worker, taskID, source, []byte("{}"))
					return err
				}); err != nil {
					t.Fatal(err)
				}
			}
			requestID := newID()
			runner := fastHandoffTestRunner(func(ctx context.Context, req runtimeapi.Request) (runtimeapi.Result, error) {
				switch req.Kind {
				case "operator_message":
					if req.FastRouting != (mode != "missing-prior-origin") {
						t.Errorf("unexpected fast routing capability for %s", mode)
					}
					return runtimeapi.Result{Actions: []runtimeapi.Action{
						{Type: "fast_delegate", Project: "alpha", Task: f.task, Body: "Finish the approved read-only comparison."},
					}}, nil
				case "po_continue":
					if !req.FastHandoff {
						t.Error("PO did not start with a valid preexisting handoff")
					}
					if mode == "changed-goal-revision" {
						if _, err := f.s.db.Exec(`UPDATE project_goal_revisions SET revision=? WHERE project_id='alpha'`, newID()); err != nil {
							return runtimeapi.Result{}, err
						}
					}
					return runtimeapi.Result{Actions: []runtimeapi.Action{
						{Type: "queue_work_item", Project: "alpha", Recipient: f.worker, Title: "Compare the authorized fixture", Body: "Inspect the existing sample read-only."},
					}}, nil
				case "work":
					if mode != "changed-goal-before-worker-launch" {
						return runtimeapi.Result{}, fmt.Errorf("unexpected worker turn after %s", mode)
					}
					if strings.Contains(req.Instructions, "Inspect the separate sample.") {
						if err := runtimeapi.StartThroughGate(ctx, func() error { return nil }); err != nil {
							return runtimeapi.Result{}, err
						}
						runtimeapi.NotifyStart(ctx)
						return runtimeapi.Result{Text: "Separate sample inspected."}, nil
					}
					if err := f.s.write(func(tx *sql.Tx) error {
						return setProjectGoal(tx, runtimeapi.Action{Type: "set_project_goal", Project: "alpha", Body: "Inspect only the separate sample."})
					}); err != nil {
						return runtimeapi.Result{}, err
					}
					if err := runtimeapi.StartThroughGate(ctx, func() error {
						t.Error("worker launch callback ran after goal authority changed")
						return nil
					}); err != nil {
						return runtimeapi.Result{}, err
					}
					runtimeapi.NotifyStart(ctx)
					return runtimeapi.Result{Text: "The worker should not have launched."}, nil
				case "review":
					return runtimeapi.Result{Actions: []runtimeapi.Action{
						{Type: "accept_result", Recipient: f.worker}, {Type: "report", Body: "Separate sample receipt reviewed."},
					}}, nil
				case "po_followup":
					return runtimeapi.Result{Text: "No eligible worker action."}, nil
				default:
					return runtimeapi.Result{}, fmt.Errorf("unexpected turn %q", req.Kind)
				}
			})
			stop := runTest(t, f.s, runner)
			defer stop()
			server := httptest.NewServer(f.s.Handler(nil))
			defer server.Close()
			post(t, server.URL, requestID, root, "Continue "+f.task+".", http.StatusCreated)
			wantKind := "po_continue"
			wantWorkItems := 0
			switch mode {
			case "missing-prior-origin":
				wantKind = "operator_message"
			case "changed-goal-before-worker-launch":
				wantKind = "work"
				wantWorkItems = 1
			}
			await(t, server.URL, func(view State) bool {
				return slices.ContainsFunc(view.Jobs, func(j Job) bool {
					if wantKind == "work" {
						return j.Kind == "work" && j.Status == "completed" && strings.Contains(j.Diagnostic, "goal revision changed before launch; no execution started")
					}
					return j.Kind == wantKind && j.Status == "completed"
				})
			})
			var work, starts int
			err := f.s.db.QueryRow(`SELECT (SELECT count(*) FROM po_work_items WHERE parent_task_id=?), (SELECT count(*) FROM workflow_notices WHERE event_key LIKE 'start:%')`, f.task).Scan(&work, &starts)
			if err != nil || work != wantWorkItems || starts != 0 {
				t.Fatalf("handoff created %d work items (want %d) and %d launch notices: %v", work, wantWorkItems, starts, err)
			}
			if mode == "changed-goal-before-worker-launch" {
				var retained int
				if err := f.s.db.QueryRow(`SELECT count(*) FROM root_fast_children marker JOIN jobs j ON j.id=marker.job_id JOIN tasks child ON child.id=j.task_id JOIN po_work_items i ON i.child_task_id=child.id WHERE i.parent_task_id=? AND child.status='blocked' AND j.result IS NULL`, f.task).Scan(&retained); err != nil || retained != 1 {
					t.Fatalf("stale work must preserve its blocked child and no-result provenance: %d, %v", retained, err)
				}
				independentTask := addFastHandoffAssignment(t, f, "Independent sample audit", "assigned")
				if err := f.s.write(func(tx *sql.Tx) error {
					po, err := getAgent(tx, f.po)
					if err != nil {
						return err
					}
					return f.s.queuePOWorkItem(tx, job{Task: independentTask, Project: "alpha"}, po, runtimeapi.Action{
						Type: "queue_work_item", Project: "alpha", Recipient: f.worker, Title: "Separate sample", Body: "Inspect the separate sample.",
					})
				}); err != nil {
					t.Fatal(err)
				}
				await(t, server.URL, func(view State) bool {
					return slices.ContainsFunc(view.Jobs, func(j Job) bool {
						return j.Kind == "work" && j.Agent == f.worker && j.Status == "completed" && j.Diagnostic == ""
					})
				})
				if err := f.s.db.QueryRow(`SELECT count(*) FROM workflow_notices n JOIN jobs j ON n.event_key='start:'||j.id JOIN po_work_items i ON i.child_task_id=j.task_id WHERE j.agent_id=? AND i.parent_task_id=?`, f.worker, independentTask).Scan(&starts); err != nil || starts != 1 {
					t.Fatalf("independent follow-on worker launches=%d: %v", starts, err)
				}
			}
		})
	}
}

func TestRootFastHandoffCannotSwitchOfferedAssignment(t *testing.T) {
	f := newFastHandoffE2E(t)
	otherTask := addFastHandoffAssignment(t, f, "Separate fixture audit", "assigned")
	requestID := newID()
	stop := runTest(t, f.s, fastHandoffTestRunner(func(_ context.Context, req runtimeapi.Request) (runtimeapi.Result, error) {
		if req.Kind != "operator_message" || !req.FastRouting || !strings.Contains(req.Instructions, "prior_root_assignment=") || strings.Contains(req.Instructions, "Audit a different authorized fixture.") {
			t.Errorf("Root did not receive only the requested eligible assignment: %s", req.Kind)
		}
		return runtimeapi.Result{Actions: []runtimeapi.Action{
			{Type: "fast_delegate", Project: "alpha", Task: otherTask, Body: "Continue the separate authorized fixture audit."},
		}}, nil
	}))
	defer stop()
	server := httptest.NewServer(f.s.Handler(nil))
	defer server.Close()
	post(t, server.URL, requestID, root, "Continue "+f.task+".", http.StatusCreated)
	await(t, server.URL, func(view State) bool {
		return slices.ContainsFunc(view.Jobs, func(j Job) bool {
			return j.Kind == "operator_message" && j.Status == "completed" && j.Diagnostic != ""
		})
	})
	var handoffs, continuations int
	if err := f.s.db.QueryRow(`SELECT (SELECT count(*) FROM root_fast_handoffs WHERE operator_source_id=?),(SELECT count(*) FROM jobs WHERE kind='po_continue')`, requestID).Scan(&handoffs, &continuations); err != nil || handoffs != 0 || continuations != 0 {
		t.Fatalf("wrong assignment produced %d handoffs and %d PO continuations: %v", handoffs, continuations, err)
	}
}

func TestRootFastHandoffRejectsMultiplePOEffectsThroughRun(t *testing.T) {
	for _, actionType := range []string{"queue_work_item", "create_worker"} {
		t.Run(actionType, func(t *testing.T) {
			f := newFastHandoffE2E(t)
			requestID := newID()
			stop := runTest(t, f.s, fastHandoffTestRunner(func(_ context.Context, req runtimeapi.Request) (runtimeapi.Result, error) {
				switch req.Kind {
				case "operator_message":
					return runtimeapi.Result{Actions: []runtimeapi.Action{
						{Type: "fast_delegate", Project: "alpha", Task: f.task, Body: "Continue the approved read-only comparison."},
					}}, nil
				case "po_continue":
					if !req.FastHandoff {
						t.Error("PO continuation lacks the scoped handoff capability")
					}
					second := runtimeapi.Action{Type: actionType, Title: "SecondWorker"}
					if actionType == "queue_work_item" {
						second.Recipient = f.worker
						second.Body = "Inspect the second sample."
					}
					return runtimeapi.Result{Actions: []runtimeapi.Action{
						{Type: "queue_work_item", Project: "alpha", Recipient: f.worker, Title: "Inspect sample", Body: "Read the authorized sample."}, second,
					}}, nil
				default:
					return runtimeapi.Result{}, fmt.Errorf("unexpected runner turn %q", req.Kind)
				}
			}))
			defer stop()
			server := httptest.NewServer(f.s.Handler(nil))
			defer server.Close()
			post(t, server.URL, requestID, root, "Continue "+f.task+".", http.StatusCreated)
			await(t, server.URL, func(view State) bool {
				return slices.ContainsFunc(view.Jobs, func(j Job) bool {
					return j.Kind == "po_continue" && j.Status == "completed" && j.Diagnostic != ""
				})
			})
			var items, workers, launches int
			if err := f.s.db.QueryRow(`SELECT (SELECT count(*) FROM po_work_items WHERE parent_task_id=?),(SELECT count(*) FROM agents WHERE project_id='alpha' AND role='worker'),(SELECT count(*) FROM jobs WHERE kind='work')`, f.task).Scan(&items, &workers, &launches); err != nil || items != 0 || workers != 1 || launches != 0 {
				t.Fatalf("rejected PO effects left items=%d workers=%d jobs=%d: %v", items, workers, launches, err)
			}
		})
	}
}

const fastHandoffFixtureTitle = "Read-only fixture comparison"

type fastHandoffE2E struct {
	s                                                        *Service
	task, po, worker, priorOrigin, priorAssignment, revision string
}

func addFastHandoffAssignment(t *testing.T, f fastHandoffE2E, title, status string) string {
	t.Helper()
	task, assignment := newID(), newID()
	if err := f.s.write(func(tx *sql.Tx) error {
		if _, err := tx.Exec(`INSERT INTO tasks VALUES(?,'alpha',?,?,?)`, task, title, status, f.po); err != nil {
			return err
		}
		if err := addMessage(tx, assignment, root, f.po, "root", "Audit a different authorized fixture.", "alpha", task); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO task_origins(task_id,message_id) VALUES(?,?)`, task, f.priorOrigin); err != nil {
			return err
		}
		_, err := tx.Exec(`INSERT INTO jobs(id,agent_id,project_id,task_id,source_id,kind,status,request,next_at) VALUES(?,?,'alpha',?,?,'assignment','completed',?,0)`, newID(), f.po, task, assignment, []byte("{}"))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return task
}

func newFastHandoffE2E(t *testing.T) fastHandoffE2E {
	t.Helper()
	s, task, po, worker := continuationFixture(t)
	f := fastHandoffE2E{s: s, task: task, po: po, worker: worker, priorOrigin: newID(), revision: newID()}
	if err := s.write(func(tx *sql.Tx) error {
		if err := tx.QueryRow(`SELECT source_id FROM jobs WHERE task_id=? AND agent_id=? AND kind='assignment'`, task, po).Scan(&f.priorAssignment); err != nil {
			return err
		}
		if err := addMessage(tx, f.priorOrigin, operator, root, "operator", "Inspect the existing fixture read-only.", "", ""); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO task_origins(task_id,message_id) VALUES(?,?)`, task, f.priorOrigin); err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE tasks SET title=? WHERE id=?`, fastHandoffFixtureTitle, task); err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE projects SET workspace=? WHERE id='alpha'`, s.workspace("alpha")); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO project_goals(project_id,objective,status) VALUES('alpha','Inspect the fixture and review the findings.','active')`); err != nil {
			return err
		}
		_, err := tx.Exec(`INSERT INTO project_goal_revisions(project_id,revision) VALUES('alpha',?)`, f.revision)
		return err
	}); err != nil {
		_ = s.Close()
		t.Fatal(err)
	}
	return f
}

func hasFastHandoffInput(req runtimeapi.Request, id string) bool {
	return slices.ContainsFunc(req.Context, func(m runtimeapi.Message) bool { return m.ID == id })
}

func fastHandoffTestRunner(execute func(context.Context, runtimeapi.Request) (runtimeapi.Result, error)) runnerFuncs {
	return runnerFuncs{
		execute: execute,
		recover: func(context.Context, runtimeapi.Request) (runtimeapi.Result, runtimeapi.State, error) {
			return runtimeapi.Result{}, runtimeapi.Unknown, nil
		},
	}
}
