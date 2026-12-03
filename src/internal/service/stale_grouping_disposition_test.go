package service

import (
	"database/sql"
	"strings"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

const (
	staleGroupingNoticeText   = "The assignment for “Mixed result fixture” changed before the project owner could use that plan. None of its proposed actions were applied. Root is checking what to do next."
	staleCorrectionNoticeText = "The assignment for “Mixed result fixture” changed before the project owner's planning correction could start, so it did not run. Root is checking what to do next."
	staleCorrectionSkipped    = "Planning correction authority changed before start; no action was taken."
)

type staleGroupingFixture struct {
	f                        fastHandoffE2E
	rootTurn, assignment     job
	first                    job
	dispatch, hold, progress runtimeapi.Action
}

func newStaleGroupingFixture(t *testing.T) staleGroupingFixture {
	t.Helper()
	f := newFastHandoffE2E(t)
	if code := postBacklogIntake(f.s, newID(), "Complete the authorized fixture scope."); code != 201 {
		t.Fatal(code)
	}
	rootTurn := claimBacklogStep(t, f.s, "operator_message")
	completeBacklogStep(t, f.s, rootTurn, runtimeapi.Result{Actions: []runtimeapi.Action{
		{Type: "delegate", Project: "alpha", Title: "Mixed result fixture", Body: "Finish evidence and separately run the independent archive check."},
	}})
	assignment := claimBacklogStep(t, f.s, "assignment")
	completeBacklogStep(t, f.s, assignment, runtimeapi.Result{Actions: []runtimeapi.Action{
		{Type: "queue_work_item", Recipient: f.worker, Title: "Existing evidence", Body: "Provide fixture evidence.", PlanKey: "evidence"},
		{Type: "queue_work_item", Title: "Obsolete prerequisite", Body: "Old input.", PlanKey: "obsolete", PlanBlockedReason: "Awaiting input."},
	}})
	work := claimBacklogStep(t, f.s, "work")
	completeBacklogStep(t, f.s, work, runtimeapi.Result{Text: "Evidence supplied."})
	review := claimBacklogStep(t, f.s, "review")
	completeBacklogStep(t, f.s, review, runtimeapi.Result{Actions: []runtimeapi.Action{
		{Type: "accept_result", Recipient: f.worker}, {Type: "report", Body: "Accepted."},
	}})
	first := claimBacklogStep(t, f.s, "po_followup")
	if len(first.Request.PlanRetirementRows) != 1 {
		t.Fatalf("expected exact retirement offer, got %d", len(first.Request.PlanRetirementRows))
	}
	return staleGroupingFixture{f: f, rootTurn: rootTurn, assignment: assignment, first: first,
		dispatch: runtimeapi.Action{Type: "queue_work_item", Recipient: f.worker, Title: "Independent archive check", Body: "Verify the authorized local fixture.", PlanKey: "archive-check"},
		hold:     runtimeapi.Action{Type: "hold_task", Project: "alpha", Body: "A separate fixture prerequisite is unavailable."},
		progress: runtimeapi.Action{Type: "report_progress", Project: "alpha", Recipient: root, Body: "Fixture progress for Root."},
	}
}

func (x staleGroupingFixture) mixedHold() runtimeapi.Result {
	return runtimeapi.Result{Actions: []runtimeapi.Action{x.dispatch, x.progress, x.hold}}
}

// Root later changes the project goal, so the direct assignment no longer
// binds current authority.
func (x staleGroupingFixture) changeGoal(t *testing.T) {
	t.Helper()
	if _, err := x.f.s.db.Exec("UPDATE project_goal_revisions SET revision=? WHERE project_id='alpha'", newID()); err != nil {
		t.Fatal(err)
	}
}

func (x staleGroupingFixture) count(t *testing.T, query string, args ...any) int {
	t.Helper()
	var n int
	if err := x.f.s.db.QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func (x staleGroupingFixture) requireCount(t *testing.T, want int, query string, args ...any) {
	t.Helper()
	if got := x.count(t, query, args...); got != want {
		t.Fatalf("expected %d, got %d, for %s", want, got, query)
	}
}

// requireUntouched checks that no rejected action applied and that the parent
// kept its status, owner and latest job.
func (x staleGroupingFixture) requireUntouched(t *testing.T, rejected job, status string) {
	t.Helper()
	task := x.assignment.Task
	x.requireCount(t, 1, "SELECT count(*) FROM tasks WHERE id=? AND status=? AND owner_id=?", task, status, rejected.Agent)
	x.requireCount(t, 0, "SELECT count(*) FROM task_holds WHERE task_id=? AND job_id=?", task, rejected.ID)
	x.requireCount(t, 0, "SELECT count(*) FROM messages WHERE sender=? AND recipient='root' AND text=?", rejected.Agent, x.progress.Body)
	x.requireCount(t, 0, "SELECT count(*) FROM tasks WHERE title='Independent archive check'")
	x.requireCount(t, 0, "SELECT count(*) FROM po_plan_row_retirements")
	x.requireCount(t, 0, "SELECT count(*) FROM jobs WHERE agent_id=? AND status IN ('pending','submitted','running')", rejected.Agent)
	x.requireCount(t, 0, "SELECT count(*) FROM jobs WHERE task_id=? AND status IN ('pending','submitted','running')", task)
	x.requireCount(t, 1, "SELECT count(*) FROM jobs WHERE id=(SELECT id FROM jobs WHERE task_id=? ORDER BY rowid DESC LIMIT 1) AND id=?", task, rejected.ID)
}

// requireDisposition checks the one Root report turn and the one operator
// notice for a stale job, the notice's Root-conversation route and state
// projection, and that no ID or raw diagnostic reached the operator. It
// returns the Root turn's instructions.
func (x staleGroupingFixture) requireDisposition(t *testing.T, rejected job, text string) string {
	t.Helper()
	x.requireCount(t, 1, "SELECT count(*) FROM workflow_notices WHERE event_key=?", planRetirementGroupingRootKey(rejected.ID))
	x.requireCount(t, 1, "SELECT count(*) FROM jobs WHERE agent_id='root' AND kind='task_blocked'")
	x.requireCount(t, 1, `SELECT count(*) FROM jobs w JOIN workflow_notices n ON n.message_id=w.source_id AND n.event_key=?
		WHERE w.agent_id='root' AND w.kind='task_blocked' AND w.task_id IS NULL AND w.project_id='alpha'`, planRetirementGroupingRootKey(rejected.ID))
	var notice string
	if err := x.f.s.db.QueryRow(`SELECT m.id FROM workflow_notices n JOIN messages m ON m.id=n.message_id
		WHERE n.event_key=? AND m.sender='service' AND m.recipient='operator' AND m.role='system' AND m.room_id='dm:operator:root' AND m.text=?`,
		"retirement-grouping:"+rejected.ID, text).Scan(&notice); err != nil {
		t.Fatalf("operator notice in the Root conversation: %v", err)
	}
	x.requireCount(t, 1, "SELECT count(*) FROM messages WHERE sender='service' AND recipient='operator'")
	x.requireCount(t, 0, "SELECT count(*) FROM messages WHERE room_id='dm:operator:service'")
	x.requireCount(t, 0, "SELECT count(*) FROM messages WHERE room_id=? AND text=?", groupPrefix+"alpha", "The planning correction was skipped because the task or its authority changed. No action was taken.")
	if strings.Contains(text, rejected.ID) || strings.Contains(text, rejected.Task) || strings.Contains(text, rejected.Source) {
		t.Fatal("operator notice carries an internal ID")
	}
	view, err := x.f.s.state()
	if err != nil {
		t.Fatal(err)
	}
	var visible []string
	for _, m := range view.Messages {
		if m.RoomID == "dm:operator:root" && m.Sender == "service" && m.Role == "system" && m.Recipient == operator && m.Text == text {
			visible = append(visible, m.ID)
		}
	}
	var keyed string
	if err := x.f.s.db.QueryRow("SELECT message_id FROM workflow_notices WHERE event_key=?", "retirement-grouping:"+rejected.ID).Scan(&keyed); err != nil {
		t.Fatal(err)
	}
	if len(visible) != 1 || visible[0] != keyed || keyed != notice {
		t.Fatalf("operator key %s does not bind the one visible Root-conversation notice %v", keyed, visible)
	}
	var diagnostic string
	if err := x.f.s.db.QueryRow("SELECT COALESCE(diagnostic,'') FROM jobs WHERE id=?", rejected.ID).Scan(&diagnostic); err != nil || diagnostic == "" {
		t.Fatalf("rejected job diagnostic %q: %v", diagnostic, err)
	}
	x.requireCount(t, 0, "SELECT count(*) FROM messages WHERE recipient='operator' AND text LIKE '%'||?||'%'", diagnostic)
	var instructions string
	var request []byte
	if err := x.f.s.db.QueryRow("SELECT request FROM jobs WHERE agent_id='root' AND kind='task_blocked'").Scan(&request); err != nil {
		t.Fatal(err)
	}
	instructions = string(request)
	if !strings.Contains(instructions, rejected.ID) || !strings.Contains(instructions, "assignment authority is no longer current") {
		t.Fatal("Root report turn lacks the pinned stale facts")
	}
	return instructions
}

func (x staleGroupingFixture) loadJob(t *testing.T, id string) job {
	t.Helper()
	raw, err := scanJob(x.f.s.db.QueryRow("SELECT "+jobColumns+" FROM jobs WHERE id=?", id))
	if err == nil {
		err = raw.decodeRequest()
	}
	if err != nil {
		t.Fatal(err)
	}
	return raw.job
}

// queueCorrection rejects the first turn while its origin is current, which
// queues the one-time grouping correction, and returns that pending job.
func (x staleGroupingFixture) queueCorrection(t *testing.T) job {
	t.Helper()
	completeBacklogStep(t, x.f.s, x.first, x.mixedHold())
	var id string
	if err := x.f.s.db.QueryRow(`SELECT j.id FROM jobs j JOIN po_retirement_group_corrections c ON c.source_id=j.source_id
		WHERE c.rejected_job_id=? AND j.status='pending'`, x.first.ID).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return x.loadJob(t, id)
}

// claimSkip runs the claim pass that drops a stale pending correction.
func (x staleGroupingFixture) claimSkip(t *testing.T) {
	t.Helper()
	got, err := x.f.s.claim(nil)
	if err != nil {
		t.Fatal(err)
	}
	if got != nil {
		t.Fatalf("stale correction claim selected %s %s", got.Kind, got.ID)
	}
}

func (x *staleGroupingFixture) replayAndRestart(t *testing.T, rejected job, result runtimeapi.Result) {
	t.Helper()
	if x.count(t, "SELECT count(*) FROM jobs WHERE id=? AND status='pending'", rejected.ID) == 0 {
		completeBacklogStep(t, x.f.s, rejected, result)
	}
	for i := 0; i < 2; i++ {
		if err := x.f.s.reconcileFencedParentOutcomes(); err != nil {
			t.Fatal(err)
		}
	}
	dir := x.f.s.dir
	if err := x.f.s.Close(); err != nil {
		t.Fatal(err)
	}
	x.f.s = openTest(t, dir)
	for i := 0; i < 2; i++ {
		if err := x.f.s.reconcileFencedParentOutcomes(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestStaleGroupingDisposition(t *testing.T) {
	t.Run("stale_goal_mixed_hold", func(t *testing.T) {
		x := newStaleGroupingFixture(t)
		defer func() { x.f.s.Close() }()
		x.changeGoal(t)
		completeBacklogStep(t, x.f.s, x.first, x.mixedHold())
		x.requireCount(t, 1, "SELECT count(*) FROM jobs WHERE id=? AND status='completed' AND diagnostic=?", x.first.ID, invalidParentHoldGrouping.Error())
		x.requireCount(t, 0, "SELECT count(*) FROM po_retirement_group_corrections")
		x.requireUntouched(t, x.first, "assigned")
		instructions := x.requireDisposition(t, x.first, staleGroupingNoticeText)
		if !strings.Contains(instructions, x.hold.Body) {
			t.Fatal("shareable PO blocker was not pinned for Root")
		}
		x.requireCount(t, 0, "SELECT count(*) FROM messages WHERE recipient='operator' AND text LIKE '%'||?||'%'", x.hold.Body)

		x.replayAndRestart(t, x.first, x.mixedHold())
		x.requireUntouched(t, x.first, "assigned")
		x.requireDisposition(t, x.first, staleGroupingNoticeText)

		report := claimBacklogStep(t, x.f.s, "task_blocked")
		if report.Task != "" || !report.Request.CorrectionPreapplyReport || len(report.Request.Context) != 0 {
			t.Fatal("Root report turn is not the bound taskless text-only report")
		}
		completeBacklogStep(t, x.f.s, report, runtimeapi.Result{Text: "The project owner's proposal was rejected; nothing was applied."})
		completeBacklogStep(t, x.f.s, report, runtimeapi.Result{Text: "The project owner's proposal was rejected; nothing was applied."})
		x.requireCount(t, 1, "SELECT count(*) FROM messages WHERE sender='root' AND recipient='operator'")
		x.requireCount(t, 1, "SELECT count(*) FROM workflow_notices WHERE event_key=?", correctionPreapplyReportKey(planRetirementGroupingRootClass+x.first.ID))
		x.requireUntouched(t, x.first, "assigned")
		x.requireCount(t, 0, "SELECT count(*) FROM jobs WHERE status IN ('pending','submitted','running')")
	})

	t.Run("stale_goal_private_blocker", func(t *testing.T) {
		x := newStaleGroupingFixture(t)
		defer func() { x.f.s.Close() }()
		if err := x.f.s.write(func(tx *sql.Tx) error {
			return addMessage(tx, newID(), operator, x.first.Agent, "operator", "A private task note.", x.first.Project, x.first.Task)
		}); err != nil {
			t.Fatal(err)
		}
		x.changeGoal(t)
		completeBacklogStep(t, x.f.s, x.first, x.mixedHold())
		x.requireUntouched(t, x.first, "assigned")
		instructions := x.requireDisposition(t, x.first, staleGroupingNoticeText)
		if strings.Contains(instructions, x.hold.Body) || strings.Contains(instructions, x.progress.Body) {
			t.Fatal("private-fenced PO content reached Root")
		}
		x.requireCount(t, 0, "SELECT count(*) FROM messages WHERE recipient IN ('root','operator') AND (text LIKE '%'||?||'%' OR text LIKE '%'||?||'%')", x.hold.Body, x.progress.Body)
	})

	t.Run("stale_goal_retirement_grouping", func(t *testing.T) {
		x := newStaleGroupingFixture(t)
		defer func() { x.f.s.Close() }()
		x.changeGoal(t)
		mixed := runtimeapi.Result{Actions: []runtimeapi.Action{
			{Type: "retire_plan_row", PlanPredecessor: x.first.Request.PlanRetirementRows[0].Reference, Body: "This dependency is obsolete."}, x.dispatch,
		}}
		completeBacklogStep(t, x.f.s, x.first, mixed)
		x.requireCount(t, 1, "SELECT count(*) FROM jobs WHERE id=? AND diagnostic=?", x.first.ID, invalidPlanRetirementGrouping.Error())
		x.requireUntouched(t, x.first, "assigned")
		x.requireDisposition(t, x.first, staleGroupingNoticeText)
		x.replayAndRestart(t, x.first, mixed)
		x.requireDisposition(t, x.first, staleGroupingNoticeText)
	})

	t.Run("stale_correction_report_only", func(t *testing.T) {
		x := newStaleGroupingFixture(t)
		defer func() { x.f.s.Close() }()
		completeBacklogStep(t, x.f.s, x.first, x.mixedHold())
		x.requireCount(t, 1, "SELECT count(*) FROM po_retirement_group_corrections WHERE rejected_job_id=?", x.first.ID)
		next := claimBacklogStep(t, x.f.s, "po_followup")
		x.changeGoal(t)
		report := runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "report", Body: "All done."}}}
		completeBacklogStep(t, x.f.s, next, report)
		x.requireUntouched(t, next, "assigned")
		x.requireCount(t, 0, "SELECT count(*) FROM jobs WHERE agent_id='root' AND kind='project_report'")
		instructions := x.requireDisposition(t, next, staleGroupingNoticeText)
		if !strings.Contains(instructions, x.hold.Body) {
			t.Fatal("the original rejected blocker receipt was not pinned for Root")
		}
		x.requireCount(t, 0, "SELECT count(*) FROM workflow_notices WHERE event_key IN (?,?)", planRetirementGroupingRootKey(x.first.ID), "retirement-grouping:"+x.first.ID)
		x.replayAndRestart(t, next, report)
		x.requireDisposition(t, next, staleGroupingNoticeText)
	})

	t.Run("stale_correction_mixed", func(t *testing.T) {
		x := newStaleGroupingFixture(t)
		defer func() { x.f.s.Close() }()
		completeBacklogStep(t, x.f.s, x.first, x.mixedHold())
		next := claimBacklogStep(t, x.f.s, "po_followup")
		x.changeGoal(t)
		completeBacklogStep(t, x.f.s, next, x.mixedHold())
		x.requireUntouched(t, next, "assigned")
		x.requireDisposition(t, next, staleGroupingNoticeText)
		x.requireCount(t, 1, "SELECT count(*) FROM po_retirement_group_corrections")
	})

	// A stale turn whose parent already has another owner stays silent and
	// leaves that owner in place.
	for _, scenario := range []string{"active_hold", "pending_approval", "newer_job", "uncertain_job", "blocked_task", "stopped_project", "retired_root_turn", "replaced_po"} {
		t.Run("owned_"+scenario, func(t *testing.T) {
			x := newStaleGroupingFixture(t)
			defer func() { x.f.s.Close() }()
			x.changeGoal(t)
			task := x.assignment.Task
			status := "assigned"
			var setup []string
			var args [][]any
			switch scenario {
			case "active_hold":
				setup = []string{"INSERT INTO task_holds(job_id,task_id,project_id,po_id,phase,assignment_id,root_source_id,status) VALUES(?,?,'alpha',?,'assigned',?,?,'active')"}
				args = [][]any{{x.assignment.ID, task, x.first.Agent, x.assignment.Source, x.rootTurn.Source}}
			case "pending_approval":
				setup = []string{"INSERT INTO approvals(id,project_id,task_id,requested_by,title,body,status) VALUES(?,'alpha',?,?,'Fixture approval','Fixture approval body.','pending')"}
				args = [][]any{{newID(), task, x.first.Agent}}
			case "newer_job":
				setup = []string{"INSERT INTO jobs(id,agent_id,project_id,task_id,source_id,kind,status,request,next_at) VALUES(?,?,'alpha',?,?,'po_continue','completed',X'7B7D',0)"}
				args = [][]any{{newID(), x.first.Agent, task, x.first.Source}}
			case "uncertain_job":
				setup = []string{"UPDATE jobs SET status='uncertain' WHERE id=?"}
				args = [][]any{{x.assignment.ID}}
			case "blocked_task":
				status = "blocked"
				setup = []string{"UPDATE tasks SET status='blocked' WHERE id=?"}
				args = [][]any{{task}}
			case "stopped_project":
				setup = []string{"UPDATE projects SET stopped=1 WHERE id='alpha'"}
				args = [][]any{nil}
			case "retired_root_turn":
				setup = []string{"INSERT INTO project_team_resets(request_id,project_id,old_po_id,new_po_id,operator_seq) VALUES(?,'alpha',?,?,0)",
					"INSERT INTO project_team_retired(reset_id,kind,id) VALUES(?,'job',?)"}
				args = [][]any{{x.rootTurn.Source, x.first.Agent, x.first.Agent}, {x.rootTurn.Source, x.rootTurn.ID}}
			case "replaced_po":
				replacement := newID()
				setup = []string{"INSERT INTO agents SELECT ?, 'Replacement PO', role, project_id, model, effort FROM agents WHERE id=?",
					"UPDATE projects SET po_id=? WHERE id='alpha'"}
				args = [][]any{{replacement, x.first.Agent}, {replacement}}
			}
			if err := x.f.s.write(func(tx *sql.Tx) error {
				for i, query := range setup {
					if _, err := tx.Exec(query, args[i]...); err != nil {
						return err
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			before := x.count(t, "SELECT count(*) FROM messages WHERE sender='service' AND recipient='operator'")
			completeBacklogStep(t, x.f.s, x.first, x.mixedHold())
			x.replayAndRestart(t, x.first, x.mixedHold())
			x.requireCount(t, 1, "SELECT count(*) FROM tasks WHERE id=? AND status=? AND owner_id=?", task, status, x.first.Agent)
			x.requireCount(t, 0, "SELECT count(*) FROM task_holds WHERE job_id=?", x.first.ID)
			x.requireCount(t, 0, "SELECT count(*) FROM tasks WHERE title='Independent archive check'")
			x.requireCount(t, 0, "SELECT count(*) FROM workflow_notices WHERE event_key IN (?,?)", planRetirementGroupingRootKey(x.first.ID), "retirement-grouping:"+x.first.ID)
			x.requireCount(t, 0, "SELECT count(*) FROM jobs WHERE agent_id='root' AND kind='task_blocked'")
			x.requireCount(t, before, "SELECT count(*) FROM messages WHERE sender='service' AND recipient='operator'")
		})
	}

	// Current origin keeps its one-time correction and gets no stale notice.
	t.Run("current_origin_control", func(t *testing.T) {
		x := newStaleGroupingFixture(t)
		defer func() { x.f.s.Close() }()
		completeBacklogStep(t, x.f.s, x.first, x.mixedHold())
		x.replayAndRestart(t, x.first, x.mixedHold())
		x.requireCount(t, 1, "SELECT count(*) FROM po_retirement_group_corrections WHERE rejected_job_id=?", x.first.ID)
		x.requireCount(t, 0, "SELECT count(*) FROM workflow_notices WHERE event_key IN (?,?)", planRetirementGroupingRootKey(x.first.ID), "retirement-grouping:"+x.first.ID)
		x.requireCount(t, 0, "SELECT count(*) FROM jobs WHERE agent_id='root' AND kind='task_blocked'")
		next := claimBacklogStep(t, x.f.s, "po_followup")
		if next.Task != x.assignment.Task || !strings.Contains(next.Request.Instructions, "No hold, progress note or dispatch from that result was applied") {
			t.Fatal("current-origin correction changed")
		}
	})

	// Retire-only and report-only turns are not grouping rejections, so a
	// stale ordinary origin never reaches the grouping disposition.
	for _, scenario := range []string{"retire_only", "report_only"} {
		t.Run("stale_goal_"+scenario, func(t *testing.T) {
			x := newStaleGroupingFixture(t)
			defer func() { x.f.s.Close() }()
			x.changeGoal(t)
			result := runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "retire_plan_row", PlanPredecessor: x.first.Request.PlanRetirementRows[0].Reference, Body: "This dependency is obsolete."}}}
			if scenario == "report_only" {
				result = runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "report", Body: "All done."}}}
			}
			completeBacklogStep(t, x.f.s, x.first, result)
			x.requireCount(t, 0, "SELECT count(*) FROM workflow_notices WHERE event_key IN (?,?)", planRetirementGroupingRootKey(x.first.ID), "retirement-grouping:"+x.first.ID)
		})
	}
}

func TestStaleGroupingClaimSkip(t *testing.T) {
	// The pending correction is dropped at claim. Its keys, not the original
	// rejected job's, carry the one Root report and the one operator notice.
	t.Run("unowned", func(t *testing.T) {
		x := newStaleGroupingFixture(t)
		defer func() { x.f.s.Close() }()
		correction := x.queueCorrection(t)
		x.changeGoal(t)
		x.claimSkip(t)
		x.requireCount(t, 1, "SELECT count(*) FROM jobs WHERE id=? AND status='completed' AND diagnostic=?", correction.ID, staleCorrectionSkipped)
		x.requireUntouched(t, correction, "assigned")
		instructions := x.requireDisposition(t, correction, staleCorrectionNoticeText)
		if !strings.Contains(instructions, "skipped pending PO planning correction") || !strings.Contains(instructions, x.hold.Body) {
			t.Fatal("Root report lacks the skip facts or the original shareable blocker")
		}
		x.requireCount(t, 0, "SELECT count(*) FROM workflow_notices WHERE event_key IN (?,?)", planRetirementGroupingRootKey(x.first.ID), "retirement-grouping:"+x.first.ID)

		// A late result for the skipped job, reconcile x2, restart and
		// reconcile x2 add nothing.
		x.replayAndRestart(t, correction, x.mixedHold())
		x.requireUntouched(t, correction, "assigned")
		x.requireDisposition(t, correction, staleCorrectionNoticeText)

		report := claimBacklogStep(t, x.f.s, "task_blocked")
		if report.Task != "" || !report.Request.CorrectionPreapplyReport || len(report.Request.Context) != 0 {
			t.Fatal("Root report turn is not the bound taskless text-only report")
		}
		completeBacklogStep(t, x.f.s, report, runtimeapi.Result{Text: "The planning correction did not run."})
		x.requireCount(t, 1, "SELECT count(*) FROM messages WHERE sender='root' AND recipient='operator' AND text='The planning correction did not run.'")
		x.requireUntouched(t, correction, "assigned")
		if got, err := x.f.s.claim(nil); err != nil || got != nil {
			t.Fatalf("unexpected follow-on claim: %+v %v", got, err)
		}
	})

	t.Run("private", func(t *testing.T) {
		x := newStaleGroupingFixture(t)
		defer func() { x.f.s.Close() }()
		correction := x.queueCorrection(t)
		if err := x.f.s.write(func(tx *sql.Tx) error {
			return addMessage(tx, newID(), operator, x.first.Agent, "operator", "A private task note.", x.first.Project, x.first.Task)
		}); err != nil {
			t.Fatal(err)
		}
		x.changeGoal(t)
		x.claimSkip(t)
		x.requireUntouched(t, correction, "assigned")
		instructions := x.requireDisposition(t, correction, staleCorrectionNoticeText)
		if strings.Contains(instructions, x.hold.Body) || strings.Contains(instructions, x.progress.Body) {
			t.Fatal("private-fenced PO content reached Root")
		}
	})

	// claim -> start -> apply: a correction that started before the goal
	// changed is disposed once at apply; later claims add nothing.
	t.Run("started_then_applied", func(t *testing.T) {
		x := newStaleGroupingFixture(t)
		defer func() { x.f.s.Close() }()
		x.queueCorrection(t)
		next := claimBacklogStep(t, x.f.s, "po_followup")
		x.changeGoal(t)
		if got, err := x.f.s.claim(map[string]bool{next.Agent: true}); err != nil || got != nil {
			t.Fatalf("started correction was claimed again: %+v %v", got, err)
		}
		completeBacklogStep(t, x.f.s, next, x.mixedHold())
		x.requireUntouched(t, next, "assigned")
		x.requireDisposition(t, next, staleGroupingNoticeText)
		x.replayAndRestart(t, next, x.mixedHold())
		x.requireDisposition(t, next, staleGroupingNoticeText)
		x.requireCount(t, 0, "SELECT count(*) FROM workflow_notices WHERE event_key IN (?,?)", planRetirementGroupingRootKey(x.first.ID), "retirement-grouping:"+x.first.ID)
	})

	// A protected or otherwise owned parent keeps the existing skip and its
	// project-room notice, with no Root report or operator message.
	for _, scenario := range []string{"active_hold", "pending_approval", "later_job", "uncertain_job", "blocked_task", "stopped_project", "retired_root_turn", "replaced_po"} {
		t.Run("owned_"+scenario, func(t *testing.T) {
			x := newStaleGroupingFixture(t)
			defer func() { x.f.s.Close() }()
			correction := x.queueCorrection(t)
			x.changeGoal(t)
			task := x.assignment.Task
			status := "assigned"
			var setup []string
			var args [][]any
			switch scenario {
			case "active_hold":
				setup = []string{"INSERT INTO task_holds(job_id,task_id,project_id,po_id,phase,assignment_id,root_source_id,status) VALUES(?,?,'alpha',?,'assigned',?,?,'active')"}
				args = [][]any{{x.assignment.ID, task, x.first.Agent, x.assignment.Source, x.rootTurn.Source}}
			case "pending_approval":
				setup = []string{"INSERT INTO approvals(id,project_id,task_id,requested_by,title,body,status) VALUES(?,'alpha',?,?,'Fixture approval','Fixture approval body.','pending')"}
				args = [][]any{{newID(), task, x.first.Agent}}
			case "later_job":
				setup = []string{"INSERT INTO jobs(id,agent_id,project_id,task_id,source_id,kind,status,request,next_at) VALUES(?,?,'alpha',?,?,'po_continue','completed',X'7B7D',0)"}
				args = [][]any{{newID(), x.first.Agent, task, x.first.Source}}
			case "uncertain_job":
				setup = []string{"UPDATE jobs SET status='uncertain' WHERE id=?"}
				args = [][]any{{x.assignment.ID}}
			case "blocked_task":
				status = "blocked"
				setup = []string{"UPDATE tasks SET status='blocked' WHERE id=?"}
				args = [][]any{{task}}
			case "stopped_project":
				setup = []string{"UPDATE projects SET stopped=1 WHERE id='alpha'"}
				args = [][]any{nil}
			case "retired_root_turn":
				setup = []string{"INSERT INTO project_team_resets(request_id,project_id,old_po_id,new_po_id,operator_seq) VALUES(?,'alpha',?,?,0)",
					"INSERT INTO project_team_retired(reset_id,kind,id) VALUES(?,'job',?)"}
				args = [][]any{{x.rootTurn.Source, x.first.Agent, x.first.Agent}, {x.rootTurn.Source, x.rootTurn.ID}}
			case "replaced_po":
				replacement := newID()
				setup = []string{"INSERT INTO agents SELECT ?, 'Replacement PO', role, project_id, model, effort FROM agents WHERE id=?",
					"UPDATE projects SET po_id=? WHERE id='alpha'"}
				args = [][]any{{replacement, x.first.Agent}, {replacement}}
			}
			if err := x.f.s.write(func(tx *sql.Tx) error {
				for i, query := range setup {
					if _, err := tx.Exec(query, args[i]...); err != nil {
						return err
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			before := x.count(t, "SELECT count(*) FROM messages WHERE sender='service' AND recipient='operator'")
			if got, err := x.f.s.claim(nil); err != nil || (got != nil && got.ID == correction.ID) {
				t.Fatalf("stale correction started: %+v %v", got, err)
			}
			x.replayAndRestart(t, correction, x.mixedHold())
			if scenario == "stopped_project" || scenario == "uncertain_job" {
				// A stopped project or an uncertainty fence is not claimed, so
				// nothing is skipped yet.
				x.requireCount(t, 1, "SELECT count(*) FROM jobs WHERE id=? AND status='pending'", correction.ID)
			} else {
				x.requireCount(t, 1, "SELECT count(*) FROM jobs WHERE id=? AND status='completed' AND diagnostic=?", correction.ID, staleCorrectionSkipped)
				x.requireCount(t, 1, `SELECT count(*) FROM workflow_notices n JOIN messages m ON m.id=n.message_id
					WHERE n.event_key=? AND m.room_id=?`, "retirement-grouping:"+correction.ID, groupPrefix+"alpha")
			}
			x.requireCount(t, 1, "SELECT count(*) FROM tasks WHERE id=? AND status=? AND owner_id=?", task, status, x.first.Agent)
			x.requireCount(t, 0, "SELECT count(*) FROM task_holds WHERE job_id IN (?,?)", x.first.ID, correction.ID)
			x.requireCount(t, 0, "SELECT count(*) FROM tasks WHERE title='Independent archive check'")
			x.requireCount(t, 0, "SELECT count(*) FROM workflow_notices WHERE event_key IN (?,?,?)", planRetirementGroupingRootKey(correction.ID), planRetirementGroupingRootKey(x.first.ID), "retirement-grouping:"+x.first.ID)
			x.requireCount(t, 0, "SELECT count(*) FROM jobs WHERE agent_id='root' AND kind='task_blocked'")
			x.requireCount(t, before, "SELECT count(*) FROM messages WHERE sender='service' AND recipient='operator'")
		})
	}
}
