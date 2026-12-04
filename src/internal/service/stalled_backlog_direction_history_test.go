package service

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

func TestStandingBacklogDirectionSurvivesUnrelatedWaves(t *testing.T) {
	f := newStalledBackboneFixture(t)
	initial := pauseStandingDirectionFixturePlan(t, f)
	const older = "For all relevant future release assets, use the historical field guide."
	const current = "For future release assets, use the verified field guide instead."
	const quality = "Review relevant assets before calling them ready."
	route := func(text string, guidance *runtimeapi.StandingGuidanceSelection, project string) string {
		t.Helper()
		origin := newID()
		if code := postBacklogIntake(f.s, origin, text); code != http.StatusCreated {
			t.Fatalf("ordinary Root ingress: %d", code)
		}
		claimed, err := f.s.claim(map[string]bool{f.po: true, f.worker: true})
		if err != nil || claimed == nil || claimed.Source != origin || claimed.Request.StandingGuidanceSource != origin {
			t.Fatalf("ordinary Root source unavailable: %+v, %v", claimed, err)
		}
		action := runtimeapi.Action{Type: "delegate", Project: project, Title: "Operator direction", Body: "Handle this exact project direction.", StandingGuidance: guidance}
		if guidance != nil && len(guidance.Texts) == 0 {
			action = runtimeapi.Action{Type: runtimeapi.RecordStandingGuidanceAction, Project: project, StandingGuidance: guidance}
		}
		completeBacklogStep(t, f.s, *claimed, runtimeapi.Result{Actions: []runtimeapi.Action{action}})
		return origin
	}
	oldSource := route(older, &runtimeapi.StandingGuidanceSelection{Texts: []string{older}}, "alpha")
	var oldID string
	if err := f.s.db.QueryRow("SELECT id FROM backlog_standing_directions WHERE origin_id=?", oldSource).Scan(&oldID); err != nil {
		t.Fatal(err)
	}
	directionSource := route(current+"\n"+quality, &runtimeapi.StandingGuidanceSelection{Texts: []string{current, quality}, Supersedes: []string{oldID}}, "alpha")
	waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM backlog_standing_directions WHERE origin_id=? AND supersedes_id=?", directionSource, oldID)
	for range 6 {
		route("Please read the unrelated delivery label once.", nil, "alpha")
	}
	waitProjectPlanCount(t, f.s, 3, "SELECT count(*) FROM backlog_standing_directions WHERE snapshot_id=?", f.snapshot)
	waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM backlog_stall_preparation_turns WHERE snapshot_id=?", f.snapshot)
	completeBacklogStep(t, f.s, initial, runtimeapi.Result{Text: "No independent work was proposed in the earlier check."})
	if err := f.s.write(func(tx *sql.Tx) error {
		// Isolate the fixture's completed one-time coordination; no work gained from it.
		if _, err := tx.Exec(`UPDATE jobs SET status='completed' WHERE kind='assignment'
			AND source_id IN (SELECT assignment_id FROM direct_root_assignments WHERE project_id='alpha') AND status='pending'`); err != nil {
			return err
		}
		if _, err := tx.Exec("INSERT INTO agents(id,name,role,project_id,model,effort) VALUES(?,'Available independent worker','worker','alpha','fixture','medium')", newID()); err != nil {
			return err
		}
		return f.s.reconcileProjectWakes(tx, "alpha")
	}); err != nil {
		t.Fatal(err)
	}
	plan := claimStandingDirectionFixtureStep(t, f.s, runtimeapi.BacklogPlanKind)
	if !strings.Contains(plan.Request.BacklogPlan.StandingGuidance, current) || !strings.Contains(plan.Request.BacklogPlan.StandingGuidance, quality) || strings.Contains(plan.Request.BacklogPlan.StandingGuidance, older) ||
		strings.Contains(plan.Request.BacklogPlan.StandingGuidance, "unrelated delivery label") {
		t.Fatal("later planning missed the current direction or included superseded and one-time instructions")
	}
	const workerBrief = "Produce the private dependency manifest and base it on the verified field guide."
	completeBacklogStep(t, f.s, plan, runtimeapi.Result{Actions: []runtimeapi.Action{{
		Type: runtimeapi.BacklogPlanPreparationAction, Project: "alpha", BacklogIssueID: stalledFirstIssue,
		BacklogIssueRevision: "r1", BacklogDisposition: "ready", Recipient: f.first,
		Title: "Implement the independent dependency manifest", Body: workerBrief,
	}}})
	worker := claimStandingDirectionFixtureStep(t, f.s, "work")
	entered := false
	if err := f.s.runJob(t.Context(), fastHandoffTestRunner(func(ctx context.Context, req runtimeapi.Request) (runtimeapi.Result, error) {
		err := runtimeapi.StartThroughGate(ctx, func() error {
			entered = true
			if !strings.Contains(req.Instructions, workerBrief) || strings.Contains(req.Instructions, current) || strings.Contains(req.Instructions, older) {
				return fmt.Errorf("worker did not receive just its scoped PO brief")
			}
			return nil
		})
		if err == nil {
			runtimeapi.NotifyStart(ctx)
		}
		return runtimeapi.Result{Text: "The private dependency manifest is prepared."}, err
	}), worker); err != nil {
		t.Fatal(err)
	}
	if !entered {
		t.Fatal("scoped worker did not reach the provider start path")
	}
	waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM job_attempt_timing WHERE job_id=? AND invoked_at IS NOT NULL", worker.ID)
	review := claimStandingDirectionFixtureStep(t, f.s, "review")
	completeBacklogStep(t, f.s, review, runtimeapi.Result{Actions: []runtimeapi.Action{
		{Type: "accept_result", Project: "alpha", Recipient: f.first},
		{Type: "report", Project: "alpha", Body: "Accepted the independent manifest."},
	}})
	next := claimStandingDirectionFixtureStep(t, f.s, runtimeapi.BacklogPlanKind)
	if !strings.Contains(next.Request.BacklogPlan.StandingGuidance, current) || !strings.Contains(next.Request.BacklogPlan.StandingGuidance, quality) {
		t.Fatal("following independent plan lost either standing excerpt")
	}
	var currentID string
	if err := f.s.db.QueryRow("SELECT id FROM backlog_standing_directions WHERE origin_id=? AND text=?", directionSource, current).Scan(&currentID); err != nil {
		t.Fatal(err)
	}
	withdrawSource := route("Withdraw the verified field guide instruction.", &runtimeapi.StandingGuidanceSelection{Supersedes: []string{currentID}}, "alpha")
	waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM backlog_standing_directions WHERE origin_id=? AND supersedes_id=? AND text=''", withdrawSource, currentID)
	if err := f.s.write(func(tx *sql.Tx) error {
		context, err := standingBacklogDirectionContext(tx, f.snapshot)
		if err != nil {
			return err
		}
		if strings.Contains(context, current) || !strings.Contains(context, quality) {
			return fmt.Errorf("withdrawal must remove only the indicated excerpt")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestStandingBacklogRecoveryRequiresExactDeliveredOrigin(t *testing.T) {
	f := newStalledBackboneFixture(t)
	initial := pauseStandingDirectionFixturePlan(t, f)
	source := newID()
	const text = "Keep the approved field guide for future relevant assets."
	if code := postBacklogIntake(f.s, source, text); code != http.StatusCreated {
		t.Fatalf("ordinary Root ingress: %d", code)
	}
	claimed, err := f.s.claim(map[string]bool{f.po: true, f.worker: true})
	if err != nil || claimed == nil || claimed.Source != source {
		t.Fatalf("ordinary Root ingress not claimed: %+v, %v", claimed, err)
	}
	completeBacklogStep(t, f.s, *claimed, runtimeapi.Result{Actions: []runtimeapi.Action{{
		Type: "delegate", Project: "alpha", Title: "Record the operator direction", Body: "Share the field guide direction.",
	}}})
	post := func(id, parent, origin, quote, prior string) int {
		t.Helper()
		body := fmt.Sprintf(`{"id":%q,"origin":%q,"text":%q,"supersedes":%q}`, id, origin, quote, prior)
		req := httptest.NewRequest(http.MethodPost, "/api/tasks/"+parent+"/standing-guidance", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		f.s.Handler(nil).ServeHTTP(w, req)
		return w.Code
	}
	if got := post(newID(), f.parent, source, "Invented guidance.", ""); got != http.StatusBadRequest {
		t.Fatalf("unverifiable excerpt returned %d", got)
	}
	if got := post(newID(), f.parent, newID(), text, ""); got != http.StatusConflict {
		t.Fatalf("unrelated origin returned %d", got)
	}
	foreignOrigin := newID()
	if code := postBacklogIntake(f.s, foreignOrigin, text); code != http.StatusCreated {
		t.Fatalf("different project ingress: %d", code)
	}
	foreign, err := f.s.claim(map[string]bool{f.po: true, f.worker: true})
	if err != nil || foreign == nil || foreign.Source != foreignOrigin {
		t.Fatalf("different project origin not claimed: %+v, %v", foreign, err)
	}
	completeBacklogStep(t, f.s, *foreign, runtimeapi.Result{Actions: []runtimeapi.Action{{
		Type: "create_project", Project: "beta", Recipient: "po", Title: "Separate project", Body: text,
	}}})
	if got := post(newID(), f.parent, foreignOrigin, text, ""); got != http.StatusConflict {
		t.Fatalf("different project origin returned %d", got)
	}

	id := newID()
	for range 2 {
		if got := post(id, f.parent, source, text, ""); got != http.StatusAccepted {
			t.Fatalf("exact recovery or retry returned %d", got)
		}
	}
	waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM backlog_standing_directions WHERE snapshot_id=?", f.snapshot)
	if got := post(newID(), f.parent, source, "approved field guide", ""); got != http.StatusAccepted {
		t.Fatalf("second exact excerpt from the same origin returned %d", got)
	}
	waitProjectPlanCount(t, f.s, 2, "SELECT count(*) FROM backlog_standing_directions WHERE snapshot_id=?", f.snapshot)
	waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM backlog_stall_preparation_turns WHERE snapshot_id=?", f.snapshot)
	completeBacklogStep(t, f.s, initial, runtimeapi.Result{Text: "The earlier plan did not propose any work."})
}

func pauseStandingDirectionFixturePlan(t *testing.T, f stalledBackboneFixture) job {
	t.Helper()
	var job rawJob
	if err := f.s.write(func(tx *sql.Tx) error {
		var err error
		job, err = scanJob(tx.QueryRow(`SELECT `+jobColumns+` FROM jobs
			WHERE id IN (SELECT job_id FROM backlog_stall_preparation_turns WHERE snapshot_id=?) AND status='pending'`, f.snapshot))
		if err != nil {
			return err
		}
		if err = job.decodeRequest(); err != nil {
			return err
		}
		_, err = tx.Exec("UPDATE jobs SET status='running' WHERE id=?", job.ID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return job.job
}

func claimStandingDirectionFixtureStep(t *testing.T, s *Service, kind string) job {
	t.Helper()
	for range 12 {
		next, err := s.claim(nil)
		if err != nil {
			t.Fatal(err)
		}
		if next == nil {
			if err := s.write(func(tx *sql.Tx) error { return s.reconcileProjectWakes(tx, "alpha") }); err != nil {
				t.Fatal(err)
			}
			continue
		}
		if next.Kind == kind {
			return *next
		}
		if next.Kind != "po_followup" && next.Kind != "assignment" {
			t.Fatalf("want %s, unexpected kind %s", kind, next.Kind)
		}
		completeBacklogStep(t, s, *next, runtimeapi.Result{Text: "No further action on this separate item."})
	}
	t.Fatalf("did not claim %s", kind)
	return job{}
}

func TestStandingBacklogDirectionRefreshesSamePlanningOpportunity(t *testing.T) {
	f := newStalledBackboneFixture(t)
	initial := pauseStandingDirectionFixturePlan(t, f)
	completeBacklogStep(t, f.s, initial, runtimeapi.Result{Text: "No work in this old check."})
	if err := f.s.write(func(tx *sql.Tx) error {
		if _, err := tx.Exec("INSERT INTO agents(id,name,role,project_id,model,effort) VALUES(?,'Available independent worker','worker','alpha','fixture','medium')", newID()); err != nil {
			return err
		}
		return f.s.reconcileProjectWakes(tx, "alpha")
	}); err != nil {
		t.Fatal(err)
	}
	seed := claimStandingDirectionFixtureStep(t, f.s, runtimeapi.BacklogPlanKind)
	// Return a claimed but never attempted request to the queue. The original
	// fixture may first settle a plan whose other saved facts are obsolete.
	if err := f.s.write(func(tx *sql.Tx) error {
		if _, err := tx.Exec("UPDATE jobs SET status='pending',next_at=0 WHERE id=?", seed.ID); err != nil {
			return err
		}
		_, err := tx.Exec("DELETE FROM job_attempt_timing WHERE job_id=? AND invoked_at IS NULL", seed.ID)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	var pending, key string
	if err := f.s.db.QueryRow(`SELECT turn.job_id,turn.state_key FROM backlog_stall_preparation_turns turn
		JOIN jobs j ON j.id=turn.job_id WHERE j.status='pending' AND turn.snapshot_id=?`, f.snapshot).Scan(&pending, &key); err != nil {
		t.Fatal(err)
	}
	record := func(text string, guidance runtimeapi.StandingGuidanceSelection) string {
		t.Helper()
		origin := newID()
		if code := postBacklogIntake(f.s, origin, text); code != http.StatusCreated {
			t.Fatalf("ordinary Root ingress: %d", code)
		}
		rootJob, err := f.s.claim(map[string]bool{f.po: true, f.worker: true})
		if err != nil || rootJob == nil || rootJob.Source != origin {
			t.Fatalf("Root correction not claimed: %+v, %v", rootJob, err)
		}
		completeBacklogStep(t, f.s, *rootJob, runtimeapi.Result{Actions: []runtimeapi.Action{{
			Type: runtimeapi.RecordStandingGuidanceAction, Project: "alpha", StandingGuidance: &guidance,
		}}})
		return origin
	}
	const first = "Use field guide A for future relevant deliverables."
	const second = "Use designated accents for future relevant deliverables."
	origin := record(first+"\n"+second, runtimeapi.StandingGuidanceSelection{Texts: []string{first, second}})
	waitProjectPlanCount(t, f.s, 0, "SELECT count(*) FROM direct_root_assignments WHERE origin_id=?", origin)
	var firstID, secondID string
	for text, id := range map[string]*string{first: &firstID, second: &secondID} {
		if err := f.s.db.QueryRow("SELECT id FROM backlog_standing_directions WHERE origin_id=? AND text=?", origin, text).Scan(id); err != nil {
			t.Fatal(err)
		}
	}
	plan := claimStandingDirectionFixtureStep(t, f.s, runtimeapi.BacklogPlanKind)
	if plan.ID != pending || !strings.Contains(plan.Request.BacklogPlan.StandingGuidance, first) || !strings.Contains(plan.Request.BacklogPlan.StandingGuidance, second) {
		t.Fatalf("already queued plan %s did not adopt both directions before claim %s: %q", pending, plan.ID, plan.Request.BacklogPlan.StandingGuidance)
	}

	origin = record("Withdraw both old standing directions.", runtimeapi.StandingGuidanceSelection{Supersedes: []string{firstID, secondID}})
	waitProjectPlanCount(t, f.s, 2, "SELECT count(*) FROM backlog_standing_directions WHERE origin_id=? AND text=''", origin)
	waitProjectPlanCount(t, f.s, 0, "SELECT count(*) FROM direct_root_assignments WHERE origin_id=?", origin)
	called := false
	err := f.s.startGate(t.Context(), plan, func() error { called = true; return nil })
	var changed *standingDirectionChanged
	if called || !errors.As(err, &changed) {
		t.Fatalf("provider invocation under stale guidance: called=%v, error=%v", called, err)
	}
	makeResult := func(title string) runtimeapi.Result {
		return runtimeapi.Result{Actions: []runtimeapi.Action{{
			Type: runtimeapi.BacklogPlanPreparationAction, Project: "alpha", BacklogIssueID: stalledFirstIssue,
			BacklogIssueRevision: "r1", BacklogDisposition: "ready", Recipient: f.first,
			Title: title, Body: "Produce a new independent dependency manifest.",
		}}}
	}
	// The same change can also arrive after a provider's successful start. Its
	// stale result cannot assign work and only the old planning slot is retried.
	completeBacklogStep(t, f.s, plan, makeResult("Stale opportunity"))
	waitProjectPlanCount(t, f.s, 0, "SELECT count(*) FROM backlog_stall_preparation_rows WHERE snapshot_id=?", f.snapshot)
	waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM backlog_standing_direction_plan_refreshes WHERE old_job_id=?", plan.ID)
	fresh := claimStandingDirectionFixtureStep(t, f.s, runtimeapi.BacklogPlanKind)
	if fresh.ID == plan.ID || !strings.Contains(fresh.Request.BacklogPlan.StandingGuidance, "No current standing guidance remains") {
		t.Fatal("refreshed opportunity retained withdrawn directions")
	}
	waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM backlog_stall_preparation_turns WHERE job_id=? AND snapshot_id=? AND state_key=?", fresh.ID, f.snapshot, key)
	completeBacklogStep(t, f.s, fresh, makeResult("Implement current independent dependency manifest"))
	worker := claimStandingDirectionFixtureStep(t, f.s, "work")
	entered := false
	if err := f.s.runJob(t.Context(), fastHandoffTestRunner(func(ctx context.Context, req runtimeapi.Request) (runtimeapi.Result, error) {
		if err := runtimeapi.StartThroughGate(ctx, func() error {
			entered = req.AgentID == f.first && strings.Contains(req.Instructions, "Produce a new independent dependency manifest.")
			return nil
		}); err != nil {
			return runtimeapi.Result{}, err
		}
		runtimeapi.NotifyStart(ctx)
		return runtimeapi.Result{Text: "Independent manifest completed."}, nil
	}), worker); err != nil {
		t.Fatal(err)
	}
	if !entered {
		t.Fatal("fresh planning slot never started its eligible worker")
	}
	waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM backlog_stall_preparation_rows WHERE snapshot_id=?", f.snapshot)
}
