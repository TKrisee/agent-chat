package service

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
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
	post := func(id, parent, origin, quote, prior string, projectWide ...bool) int {
		t.Helper()
		body := fmt.Sprintf(`{"id":%q,"origin":%q,"text":%q,"supersedes":%q,"project_wide":%t}`, id, origin, quote, prior, len(projectWide) > 0 && projectWide[0])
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
	if got := post(newID(), f.parent, foreignOrigin, text, "", true); got != http.StatusConflict {
		t.Fatalf("foreign project historical origin returned %d for project-wide guidance", got)
	}
	wide := newID()
	for range 2 {
		if got := post(wide, f.parent, source, text, "", true); got != http.StatusAccepted {
			t.Fatalf("project-wide historical guidance or retry returned %d", got)
		}
	}
	waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM backlog_standing_directions WHERE id=? AND project_id='alpha' AND snapshot_id IS NULL", wide)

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

func TestStandingBacklogProjectScopeSurvivesNewGoalAndOwner(t *testing.T) {
	f := newStalledBackboneFixture(t)
	_ = pauseStandingDirectionFixturePlan(t, f)
	active := map[string]bool{f.po: true, f.worker: true}
	post := func(text string, action runtimeapi.Action) string {
		t.Helper()
		id := newID()
		if code := postBacklogIntake(f.s, id, text); code != http.StatusCreated {
			t.Fatalf("ordinary Root ingress: %d", code)
		}
		job, err := f.s.claim(active)
		if err != nil || job == nil || job.Source != id || job.Request.StandingGuidanceSource != id {
			t.Fatalf("ordinary Root handoff: %+v, %v", job, err)
		}
		completeBacklogStep(t, f.s, *job, runtimeapi.Result{Actions: []runtimeapi.Action{action}})
		return id
	}

	const alphaText = "In alpha, keep provenance with future creative work."
	alphaOrigin := post(alphaText, runtimeapi.Action{Type: runtimeapi.RecordStandingGuidanceAction, Project: "alpha",
		StandingGuidance: &runtimeapi.StandingGuidanceSelection{Texts: []string{alphaText}, ProjectWide: true}})
	waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM backlog_standing_directions WHERE project_id='alpha' AND origin_id=?", alphaOrigin)
	waitProjectPlanCount(t, f.s, 0, "SELECT count(*) FROM direct_root_assignments WHERE origin_id=?", alphaOrigin)

	const betaText = "Keep the original design dimensions with future bravo work."
	betaOrigin := post("Create bravo and delegate its first design. "+betaText, runtimeapi.Action{Type: "create_project", Project: "bravo", Title: "First design", Body: "Prepare the first design.",
		StandingGuidance: &runtimeapi.StandingGuidanceSelection{Texts: []string{betaText}, ProjectWide: true}})
	waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM backlog_standing_directions WHERE project_id='bravo' AND origin_id=?", betaOrigin)
	waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM direct_root_assignments WHERE project_id='bravo' AND origin_id=?", betaOrigin)
	waitProjectPlanCount(t, f.s, 0, "SELECT count(*) FROM backlog_snapshots WHERE project_id='bravo'")
	first, err := f.s.claim(active)
	if err != nil || first == nil || first.Kind != "assignment" || first.Project != "bravo" ||
		!strings.Contains(first.Request.Instructions, betaText) || strings.Contains(first.Request.Instructions, alphaText) {
		t.Fatalf("first PO assignment missing its own scope or leaking a sibling: %+v, %v", first, err)
	}
	completeBacklogStep(t, f.s, *first, runtimeapi.Result{})
	active[first.Agent] = true

	const goalOnly = "Keep a review note during the current design goal."
	optionalOrigin := post("Delegate more bravo design work. "+goalOnly, runtimeapi.Action{Type: "delegate", Project: "bravo", Title: "Next design", Body: "Prepare the next design.",
		StandingGuidance: &runtimeapi.StandingGuidanceSelection{Texts: []string{goalOnly}}})
	waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM direct_root_assignments WHERE project_id='bravo' AND origin_id=?", optionalOrigin)
	waitProjectPlanCount(t, f.s, 0, "SELECT count(*) FROM backlog_standing_directions WHERE origin_id=?", optionalOrigin)

	const alphaNarrow = "Keep the old alpha goal's temporary placement guide."
	narrowOrigin := post(alphaNarrow, runtimeapi.Action{Type: runtimeapi.RecordStandingGuidanceAction, Project: "alpha",
		StandingGuidance: &runtimeapi.StandingGuidanceSelection{Texts: []string{alphaNarrow}}})
	waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM backlog_standing_directions WHERE snapshot_id=? AND origin_id=?", f.snapshot, narrowOrigin)
	// A replacement PO and saved goal never inherit an old goal-only clause,
	// but both still receive the same stable project guidance.
	newPO, newGoal := newID(), newID()
	if err := f.s.write(func(tx *sql.Tx) error {
		settings := []struct {
			query string
			args  []any
		}{
			{"INSERT INTO agents VALUES(?,'Replacement owner','po','alpha','fixture','medium')", []any{newPO}},
			{"UPDATE projects SET po_id=? WHERE id='alpha'", []any{newPO}},
			{"UPDATE project_goal_revisions SET revision=? WHERE project_id='alpha'", []any{newGoal}},
			{"UPDATE backlog_snapshots SET status='completed' WHERE id=?", []any{f.snapshot}},
		}
		for _, setting := range settings {
			if _, err := tx.Exec(setting.query, setting.args...); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	post("Delegate the next alpha deliverable.", runtimeapi.Action{Type: "delegate", Project: "alpha", Title: "New goal task", Body: "Prepare the new deliverable."})
	next, err := f.s.claim(active)
	if err != nil || next == nil || next.Kind != "assignment" || next.Agent != newPO ||
		!strings.Contains(next.Request.Instructions, alphaText) || strings.Contains(next.Request.Instructions, betaText) || strings.Contains(next.Request.Instructions, alphaNarrow) {
		t.Fatalf("new PO did not inherit exact project-only guidance: %+v, %v", next, err)
	}
	completeBacklogStep(t, f.s, *next, runtimeapi.Result{})
	newGrant, newSnapshot := newID(), newID()
	if code := postBacklogIntake(f.s, newGrant, "/backlog alpha --snapshot\nPlan the new goal using the saved issue source."); code != http.StatusCreated {
		t.Fatalf("replacement backlog grant: %d", code)
	}
	form := url.Values{
		"id": {newSnapshot}, "source_project": {"fixture-data"}, "pagination_complete": {"true"},
		"issue_id": {"FX-991"}, "revision": {"r1"}, "title": {"Replacement goal issue"},
		"status": {"Open"}, "state_type": {"unstarted"}, "description": {"Prepare one independent delivery for the replacement goal."},
	}
	request := httptest.NewRequest(http.MethodPost, "/api/projects/alpha/backlog-snapshot", strings.NewReader(form.Encode()))
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	reply := httptest.NewRecorder()
	f.s.Handler(nil).ServeHTTP(reply, request)
	if reply.Code != http.StatusAccepted {
		t.Fatalf("replacement snapshot: %d %s", reply.Code, reply.Body.String())
	}
	var newPlan *job
	for range 8 {
		candidate, err := f.s.claim(active)
		if err != nil {
			t.Fatal(err)
		}
		if candidate == nil {
			break
		}
		if candidate.Kind == runtimeapi.BacklogPlanKind {
			newPlan = candidate
			break
		}
		if candidate.Kind != "po_followup" && candidate.Kind != "assignment" {
			t.Fatalf("unexpected replacement-goal turn: %s", candidate.Kind)
		}
		completeBacklogStep(t, f.s, *candidate, runtimeapi.Result{Text: "No added action on this separate task."})
	}
	if newPlan == nil {
		t.Fatal("replacement backlog plan was not claimed")
	}
	guide := newPlan.Request.BacklogPlan.StandingGuidance
	if newPlan.Agent != newPO || newPlan.Request.BacklogPlan.SnapshotID != newSnapshot ||
		!strings.Contains(guide, alphaText) || strings.Contains(guide, betaText) || strings.Contains(guide, alphaNarrow) {
		t.Fatalf("replacement saved plan got project=%q po=%q snapshot=%q want %q guidance=%q", newPlan.Project, newPlan.Agent, newPlan.Request.BacklogPlan.SnapshotID, newSnapshot, guide)
	}

}

func TestStandingBacklogProjectOfferRejectsUnknownStandaloneTarget(t *testing.T) {
	f := newFastHandoffE2E(t)
	defer f.s.Close()
	const preference = "Throughout the new project, record provenance with every delivery."
	if err := f.s.write(func(tx *sql.Tx) error {
		_, err := tx.Exec("UPDATE projects SET stopped=1 WHERE id='alpha'")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	post := func() job {
		t.Helper()
		origin := newID()
		if code := postBacklogIntake(f.s, origin, "Create the first project and delegate a sample. "+preference); code != http.StatusCreated {
			t.Fatalf("ordinary Root ingress: %d", code)
		}
		job := claimBacklogStep(t, f.s, "operator_message")
		if job.Source != origin || job.Request.StandingGuidanceSource != origin || job.Request.StandingGuidanceProjectIDs == nil ||
			len(*job.Request.StandingGuidanceProjectIDs) != 0 {
			t.Fatal("ordinary intake without eligible existing projects must carry an explicit empty offer")
		}
		return job
	}
	bad := post()
	if err := f.s.write(func(tx *sql.Tx) error {
		_, err := tx.Exec("UPDATE projects SET stopped=0 WHERE id='alpha'")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	selection := &runtimeapi.StandingGuidanceSelection{Texts: []string{preference}, ProjectWide: true}
	completeBacklogStep(t, f.s, bad, runtimeapi.Result{Actions: []runtimeapi.Action{{
		Type: runtimeapi.RecordStandingGuidanceAction, Project: "alpha", StandingGuidance: selection,
	}}})
	waitProjectPlanCount(t, f.s, 0, "SELECT count(*) FROM backlog_standing_directions WHERE origin_id=?", bad.Source)
	waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM jobs WHERE id=? AND status='completed' AND diagnostic IS NOT NULL", bad.ID)
	if err := f.s.write(func(tx *sql.Tx) error {
		_, err := tx.Exec("UPDATE projects SET stopped=1 WHERE id='alpha'")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	startup := post()
	completeBacklogStep(t, f.s, startup, runtimeapi.Result{Actions: []runtimeapi.Action{{
		Type: "create_project", Project: "first", Title: "One sample", Body: "Prepare one sample.", StandingGuidance: selection,
	}}})
	waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM backlog_standing_directions WHERE project_id='first' AND origin_id=?", startup.Source)
	waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM direct_root_assignments WHERE project_id='first' AND origin_id=?", startup.Source)
}
