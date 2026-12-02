//go:build darwin || linux

package service

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"agentchat/src/internal/codexruntime"
	"agentchat/src/internal/runtimeapi"
)

const correctionPreapplyRoleReason = "Native output contained an action outside the recorded role; inspect the result before any new run."
const correctionPreapplyShapeReason = "Native output did not match the required structured response; inspect the result before any new run."

// preapplyRoute sends matching requests to a runner and exposes its bounded
// diagnostic, as the production native runner does.
type preapplyRoute struct {
	match  func(runtimeapi.Request) bool
	runner runtimeapi.Runner
	reader runtimeapi.DiagnosticReader
}

type preapplyRouter struct {
	fake   runnerFuncs
	routes []preapplyRoute
}

func (r preapplyRouter) pick(q runtimeapi.Request) (preapplyRoute, bool) {
	for _, route := range r.routes {
		if route.match(q) {
			return route, true
		}
	}
	return preapplyRoute{}, false
}

func (r preapplyRouter) Execute(ctx context.Context, q runtimeapi.Request) (runtimeapi.Result, error) {
	if route, ok := r.pick(q); ok {
		return route.runner.Execute(ctx, q)
	}
	return r.fake.Execute(ctx, q)
}

func (r preapplyRouter) Recover(ctx context.Context, q runtimeapi.Request) (runtimeapi.Result, runtimeapi.State, error) {
	if route, ok := r.pick(q); ok {
		return route.runner.Recover(ctx, q)
	}
	return r.fake.Recover(ctx, q)
}

func (r preapplyRouter) Diagnostic(q runtimeapi.Request) (string, error) {
	if route, ok := r.pick(q); ok && route.reader != nil {
		return route.reader.Diagnostic(q)
	}
	return "", errors.New("no diagnostic")
}

// preapplyFailure rejects a run before apply with a fixed native reason.
type preapplyFailure struct{ reason string }

func (f preapplyFailure) Execute(context.Context, runtimeapi.Request) (runtimeapi.Result, error) {
	return runtimeapi.Result{}, errors.New("native validation failed")
}
func (f preapplyFailure) Recover(context.Context, runtimeapi.Request) (runtimeapi.Result, runtimeapi.State, error) {
	return runtimeapi.Result{}, runtimeapi.Unknown, nil
}
func (f preapplyFailure) Diagnostic(runtimeapi.Request) (string, error) { return f.reason, nil }

// nativeFixtureRunner is the real native runner over a script CLI that
// prints the contents of output as its final message.
func nativeFixtureRunner(t *testing.T, dir, output string) *codexruntime.Runner {
	t.Helper()
	jq, err := exec.LookPath("jq")
	if err != nil {
		t.Fatal(err)
	}
	if err = os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(dir, "fake-codex")
	if err = os.WriteFile(script, []byte(`#!/bin/sh
while [ "$#" -gt 0 ]; do if [ "$1" = "--output-last-message" ]; then shift; out="$1"; fi; shift; done
cat >/dev/null
cat "`+output+`" > "$out"
`), 0700); err != nil {
		t.Fatal(err)
	}
	native, err := codexruntime.New(codexruntime.Config{StateDir: filepath.Join(dir, "state"), CodexPath: script, JQPath: jq})
	if err != nil {
		t.Fatal(err)
	}
	return native
}

func writeRootFixture(t *testing.T, path, text string) {
	t.Helper()
	body, err := json.Marshal(map[string]any{"text": text, "actions": []any{}, "attachments": []any{}})
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path, body, 0600); err != nil {
		t.Fatal(err)
	}
}

func isRootTaskBlocked(q runtimeapi.Request) bool {
	return q.Role == "root" && q.Kind == "task_blocked"
}

type preapplyCounts struct {
	status, diagnostic                        string
	rootJobs, rootWakes, operatorDMs, notices int
	markers, correctionJobs, bindings         int
}

func readPreapplyCounts(t *testing.T, s *Service, jobID, table string) preapplyCounts {
	t.Helper()
	var c preapplyCounts
	var source string
	if err := s.db.QueryRow(`SELECT status,COALESCE(diagnostic,''),source_id FROM jobs WHERE id=?`, jobID).Scan(&c.status, &c.diagnostic, &source); err != nil {
		t.Fatal(err)
	}
	pattern := "A one-time PO correction for this task (job " + jobID + ") was rejected by the app before apply%"
	err := s.db.QueryRow(`SELECT
		(SELECT count(*) FROM jobs j JOIN messages m ON m.id=j.source_id WHERE j.kind='task_blocked' AND j.agent_id='root' AND m.sender='service' AND m.role='system' AND m.recipient='root' AND m.text LIKE ?),
		(SELECT count(*) FROM task_internal_wakes w JOIN messages m ON m.id=w.source_id WHERE m.sender='service' AND m.recipient='root' AND m.text LIKE ?),
		(SELECT count(*) FROM messages WHERE sender='service' AND role='system' AND recipient='operator' AND text LIKE ?),
		(SELECT count(*) FROM workflow_notices n JOIN messages m ON m.id=n.message_id WHERE n.event_key=? AND m.recipient='group:'||n.project_id),
		(SELECT count(*) FROM `+table+` WHERE source_id=?),
		(SELECT count(*) FROM jobs WHERE source_id=?),
		(SELECT count(*) FROM workflow_notices WHERE event_key=?)`,
		pattern, pattern, "The app rejected the native result of a one-time PO % (job "+jobID+") for this task before apply%", correctionPreapplyKey(jobID), source, source, correctionPreapplyRootKey(jobID)).
		Scan(&c.rootJobs, &c.rootWakes, &c.operatorDMs, &c.notices, &c.markers, &c.correctionJobs, &c.bindings)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func requireOneEscalation(t *testing.T, c preapplyCounts, reason string) {
	t.Helper()
	if c.status != "uncertain" || c.diagnostic != reason || c.rootJobs != 1 || c.rootWakes != 1 || c.operatorDMs != 1 || c.notices != 1 || c.markers != 1 || c.correctionJobs != 1 || c.bindings != 1 {
		t.Fatalf("escalation state %+v", c)
	}
}

// requirePinnedTexts checks the project-room notice, the short operator DM
// and the Root instruction carry the escalation-time facts and no question.
func requirePinnedTexts(t *testing.T, s *Service, jobID, class string, reviewAvailable bool) {
	t.Helper()
	var notice, dm string
	var payload []byte
	var fenced bool
	err := s.db.QueryRow(`SELECT
		(SELECT m.text FROM workflow_notices n JOIN messages m ON m.id=n.message_id WHERE n.event_key=?),
		(SELECT text FROM messages WHERE sender='service' AND role='system' AND recipient='operator' AND text LIKE ?),
		(SELECT j.request FROM jobs j JOIN messages m ON m.id=j.source_id JOIN task_internal_wakes w ON w.source_id=m.id WHERE j.kind='task_blocked' AND j.agent_id='root' AND m.sender='service' AND m.text LIKE ?),
		EXISTS(SELECT 1 FROM persistent_workspace_jobs WHERE job_id=?)`,
		correctionPreapplyKey(jobID), "The app rejected the native result of a one-time PO % (job "+jobID+")%", "A one-time PO correction for this task (job "+jobID+")%", jobID).Scan(&notice, &dm, &payload, &fenced)
	if err != nil {
		t.Fatal(err)
	}
	var req runtimeapi.Request
	if err = json.Unmarshal(payload, &req); err != nil {
		t.Fatal(err)
	}
	if !req.CorrectionPreapplyReport || len(req.Context) != 0 {
		t.Fatal("correction report request is not confined to pinned facts")
	}
	option := "An uncertain-work review is available for this item."
	none := "No uncertain-work review is available for this item yet."
	answer := "Uncertain-work review available now: no."
	if reviewAvailable {
		answer = "Uncertain-work review available now: yes."
	}
	fence := "This job does not fence a PO workspace."
	rootFence := "PO workspace fenced by this job: no."
	if fenced {
		fence, rootFence = "The fence on this PO workspace remains in place;", "PO workspace fenced by this job: yes ("
	}
	for _, want := range []string{"(class " + class + ")", "Nothing was applied or replayed, and the correction will not run again automatically.", "The native effects remain uncertain.", fence} {
		if !strings.Contains(notice, want) {
			t.Fatalf("project notice lacks %q: %q", want, notice)
		}
	}
	if strings.Contains(notice, option) != reviewAvailable || strings.Contains(notice, none) == reviewAvailable {
		t.Fatalf("project notice review=%v: %q", reviewAvailable, notice)
	}
	for _, text := range []string{notice, dm} {
		if strings.Contains(text, "Question:") || strings.Contains(text, "?") {
			t.Fatalf("generic question in %q", text)
		}
	}
	if !strings.HasSuffix(dm, "Root was asked to assess this in your Root conversation.") || strings.Contains(dm, option) || strings.Contains(dm, none) {
		t.Fatalf("operator DM duplicates the report: %q", dm)
	}
	for _, want := range []string{answer, rootFence, "class " + class, "Write a short operator-facing report", "Ask no question and leave review availability and options to the service facts at delivery.", "You have no authority to replay the rejected result or to release or deny the uncertain item.", "which disjoint work outside this uncertain item can continue"} {
		if !strings.Contains(req.Instructions, want) {
			t.Fatalf("Root instruction lacks %q", want)
		}
	}
	if strings.Contains(req.Instructions, "Take no action") || strings.Contains(req.Instructions, "recorded internally") {
		t.Fatal("Root instruction still asks for an internal note")
	}
}

// requireDelivered checks Root's report arrived once in the Root–operator
// conversation as Root's message with the recomputed service facts line.
func requireDelivered(t *testing.T, s *Service, jobID, rootText string, want int, reviewAtDelivery bool) {
	t.Helper()
	var delivered, keys, internal int
	var text string
	err := s.db.QueryRow(`SELECT count(*),COALESCE(max(text),''),(SELECT count(*) FROM workflow_notices WHERE event_key=?),
		(SELECT count(*) FROM messages WHERE sender='root' AND recipient='root' AND text=?)
		FROM messages WHERE sender='root' AND role='root' AND recipient='operator' AND room_id=? AND text LIKE ?`,
		correctionPreapplyReportKey(jobID), rootText, directRoom(root, operator), rootText+"%").Scan(&delivered, &text, &keys, &internal)
	if err != nil {
		t.Fatal(err)
	}
	if delivered != want || keys != want || internal != 0 {
		t.Fatalf("delivered=%d keys=%d internal=%d want %d", delivered, keys, internal, want)
	}
	if want == 0 {
		return
	}
	facts := fmt.Sprintf("\n\nService facts at delivery (recorded by the app, not by Root): correction job %s is uncertain; uncertain-work review available now: %s;", jobID, yesNo(reviewAtDelivery))
	option := "Option: you can release or deny it in the uncertain-work review."
	if !strings.HasPrefix(text, rootText+facts) || strings.HasSuffix(text, option) != reviewAtDelivery {
		t.Fatalf("delivered text %q", text)
	}
}

// postUncertainReview asks the real operator review route about the job.
func postUncertainReview(t *testing.T, s *Service, jobID string) int {
	t.Helper()
	var task string
	if err := s.db.QueryRow(`SELECT task_id FROM jobs WHERE id=?`, jobID).Scan(&task); err != nil {
		t.Fatal(err)
	}
	form := url.Values{"id": {newID()}, "job": {jobID}, "audit": {"I inspected the situation; external effects remain unknown."}}
	r := httptest.NewRequest("POST", "/api/tasks/"+task+"/review-uncertain-evidence", strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.SetPathValue("id", task)
	w := httptest.NewRecorder()
	s.Handler(nil).ServeHTTP(w, r)
	return w.Code
}

// A repeated disposition, delivery or reconcile pass must add nothing.
func repeatPreapplyPasses(t *testing.T, s *Service, jobID, reason string) {
	t.Helper()
	if err := s.disposition(jobID, "uncertain", reason, 0); err != nil {
		t.Fatal(err)
	}
	if err := s.write(func(tx *sql.Tx) error {
		if err := s.escalatePreapplyPORejection(tx, jobID); err != nil {
			return err
		}
		var rootJob string
		err := tx.QueryRow(`SELECT j.id FROM workflow_notices n JOIN jobs j ON j.source_id=n.message_id AND j.kind='task_blocked' WHERE n.event_key=?`, correctionPreapplyRootKey(jobID)).Scan(&rootJob)
		if err == nil {
			raw, e := scanJob(tx.QueryRow(`SELECT `+jobColumns+` FROM jobs WHERE id=?`, rootJob))
			if e != nil {
				return e
			}
			if e = raw.decodeRequest(); e != nil {
				return e
			}
			a, e := getAgent(tx, root)
			if e != nil {
				return e
			}
			if bound, e := s.deliverPreapplyCorrectionReport(tx, a, raw.job, runtimeapi.Result{
				Text: "An out-of-scope report.", Actions: []runtimeapi.Action{{Type: "request_approval"}},
			}, nil); !bound || !errors.Is(e, errWorkflow) {
				return fmt.Errorf("correction report accepted an action: bound=%v: %w", bound, e)
			}
			if bound, e := s.deliverPreapplyCorrectionReport(tx, a, raw.job, runtimeapi.Result{
				Text: "An out-of-scope report.",
			}, []attachmentData{{Name: "unapproved.txt"}}); !bound || !errors.Is(e, errWorkflow) {
				return fmt.Errorf("correction report accepted an attachment: bound=%v: %w", bound, e)
			}
			if bound, e := s.deliverPreapplyCorrectionReport(tx, a, raw.job, runtimeapi.Result{Text: "A repeated report."}, nil); e != nil || !bound {
				return fmt.Errorf("repeat delivery bound=%v: %w", bound, e)
			}
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		return s.reconcileProjectWakes(tx, "")
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.reconcileFencedParentOutcomes(); err != nil {
		t.Fatal(err)
	}
	var repeated int
	if err := s.db.QueryRow(`SELECT count(*) FROM messages WHERE text LIKE 'A repeated report.%'`).Scan(&repeated); err != nil || repeated != 0 {
		t.Fatalf("repeated delivery=%d err=%v", repeated, err)
	}
}

func planRetirementFixtureRunner() runnerFuncs {
	return fastHandoffTestRunner(func(ctx context.Context, req runtimeapi.Request) (runtimeapi.Result, error) {
		switch req.Kind {
		case "operator_message":
			return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "create_project", Project: "preapply", Title: "Original", Body: "Perform the fixture."}}}, nil
		case "assignment":
			return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "create_worker", Title: "Evidence-Worker"}, {Type: "queue_work_item", Recipient: "Evidence-Worker", Title: "Evidence", Body: "Produce evidence.", PlanKey: "evidence"}, {Type: "queue_work_item", Title: "Old", Body: "Old scope.", PlanKey: "old", PlanBlockedReason: "Need a prerequisite."}}}, nil
		case "work":
			return runtimeapi.Result{Text: "Evidence."}, nil
		case "review":
			return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "accept_result"}, {Type: "report", Body: "Accepted."}}}, nil
		case "po_followup":
			return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "report", Body: "Complete."}}}, nil
		}
		return runtimeapi.Result{Text: "Recorded."}, nil
	})
}

const rootReportText = "Root assessment: the appointed PO can collect missing evidence; unrelated tasks may continue."

// The plan-retirement correction turn returns a report whose bound task field
// is non-empty. At 51cf44f the native decoder still rejects that pre-apply as
// role_action_not_allowed (codexruntime/result.go values[5] check). Root's
// text-only task_blocked turn also runs through the real native decoder.
func TestPlanRetirementCorrectionNativePreapplyEscalatesOnce(t *testing.T) {
	dir := t.TempDir()
	s := openTest(t, filepath.Join(dir, "app"))
	poOutput, rootOutput := filepath.Join(dir, "po-result.json"), filepath.Join(dir, "root-result.json")
	writeRootFixture(t, rootOutput, rootReportText)
	poNative := nativeFixtureRunner(t, filepath.Join(dir, "po-native"), poOutput)
	rootNative := nativeFixtureRunner(t, filepath.Join(dir, "root-native"), rootOutput)
	var nativeRuns atomic.Int32
	poRunner := runnerFuncs{
		execute: func(ctx context.Context, q runtimeapi.Request) (runtimeapi.Result, error) {
			nativeRuns.Add(1)
			if len(q.PlanRetirementRows) != 1 {
				return runtimeapi.Result{}, fmt.Errorf("offered rows=%d", len(q.PlanRetirementRows))
			}
			body := fmt.Sprintf(`{"text":"","actions":[{"type":"retire_plan_row","project":%q,"title":"","body":"Obsolete row.","recipient":"","task":"","reply_to":"","depends_on":[],"plan_predecessor":%q},{"type":"report","project":%q,"title":"Closeout","body":"Done.","recipient":"root","task":%q,"reply_to":"","depends_on":[],"plan_predecessor":""}],"attachments":[]}`,
				q.ProjectID, q.PlanRetirementRows[0].Reference, q.ProjectID, q.TaskID)
			if e := os.WriteFile(poOutput, []byte(body), 0600); e != nil {
				return runtimeapi.Result{}, e
			}
			return poNative.Execute(ctx, q)
		},
		recover: poNative.Recover,
	}
	router := preapplyRouter{fake: planRetirementFixtureRunner(), routes: []preapplyRoute{
		{match: func(q runtimeapi.Request) bool { return q.PlanRetirementOnly }, runner: poRunner, reader: poNative},
		{match: isRootTaskBlocked, runner: rootNative, reader: rootNative},
	}}
	stop := runTest(t, s, router)
	defer stop()
	sendProjectPlanRequest(t, s, "Create the fixture and perform its scope.")
	waitProjectPlanCount(t, s, 1, `SELECT count(*) FROM po_plan_retirement_corrections c JOIN jobs j ON j.source_id=c.source_id WHERE j.status='uncertain'`)
	var jobID string
	if err := s.db.QueryRow(`SELECT j.id FROM po_plan_retirement_corrections c JOIN jobs j ON j.source_id=c.source_id`).Scan(&jobID); err != nil {
		t.Fatal(err)
	}
	waitProjectPlanCount(t, s, 1, `SELECT count(*) FROM jobs j JOIN messages m ON m.id=j.source_id WHERE j.kind='task_blocked' AND j.agent_id='root' AND j.status='completed' AND COALESCE(j.diagnostic,'')='' AND m.sender='service' AND m.text LIKE ?`, "A one-time PO correction for this task (job "+jobID+")%")
	requireOneEscalation(t, readPreapplyCounts(t, s, jobID, "po_plan_retirement_corrections"), correctionPreapplyRoleReason)
	requirePinnedTexts(t, s, jobID, "role_action_not_allowed", false)
	requireDelivered(t, s, jobID, rootReportText, 1, false)
	repeatPreapplyPasses(t, s, jobID, correctionPreapplyRoleReason)
	requireOneEscalation(t, readPreapplyCounts(t, s, jobID, "po_plan_retirement_corrections"), correctionPreapplyRoleReason)
	requireDelivered(t, s, jobID, rootReportText, 1, false)
	if n := nativeRuns.Load(); n != 1 {
		t.Fatalf("native correction runs=%d", n)
	}
	if code := postUncertainReview(t, s, jobID); code != 409 {
		t.Fatalf("review route disagrees with reviewAvailable=false: %d", code)
	}

	// An unrelated internal Root task_blocked turn on the same task keeps
	// today's behavior: the same text stays a Root internal note.
	var project, task string
	if err := s.db.QueryRow(`SELECT project_id,task_id FROM jobs WHERE id=?`, jobID).Scan(&project, &task); err != nil {
		t.Fatal(err)
	}
	source := newID()
	if err := s.write(func(tx *sql.Tx) error {
		if err := addMessage(tx, source, "service", root, "system", "An unrelated internal wake.", project, task); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO task_internal_wakes(source_id) VALUES(?)`, source); err != nil {
			return err
		}
		a, err := getAgent(tx, root)
		if err != nil {
			return err
		}
		return s.enqueue(tx, a, project, task, source, "task_blocked", "Review the unrelated blocker.")
	}); err != nil {
		t.Fatal(err)
	}
	s.signal()
	waitProjectPlanCount(t, s, 1, `SELECT count(*) FROM jobs WHERE source_id=? AND status='completed'`, source)
	var notes, delivered int
	if err := s.db.QueryRow(`SELECT (SELECT count(*) FROM messages WHERE sender='root' AND recipient='root' AND text=?),(SELECT count(*) FROM messages WHERE sender='root' AND recipient='operator' AND text LIKE ?)`, rootReportText, rootReportText+"%").Scan(&notes, &delivered); err != nil || notes != 1 || delivered != 1 {
		t.Fatalf("unrelated turn notes=%d delivered=%d err=%v", notes, delivered, err)
	}
	var operatorRootText int
	if err := s.db.QueryRow(`SELECT count(*) FROM messages WHERE recipient='operator' AND sender='operator' AND text LIKE '%before apply%'`).Scan(&operatorRootText); err != nil || operatorRootText != 0 {
		t.Fatalf("misattributed operator notice=%d err=%v", operatorRootText, err)
	}
}

// The artifact-rejection correction is a sibling one-shot marker.
func TestArtifactRejectionCorrectionPreapplyEscalatesOnce(t *testing.T) {
	s := openTest(t, t.TempDir())
	fake := fastHandoffTestRunner(func(ctx context.Context, req runtimeapi.Request) (runtimeapi.Result, error) {
		switch req.Kind {
		case "operator_message":
			return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "create_project", Project: "feedback", Title: "Evidence", Body: "Complete the authorized work."}}}, nil
		case "assignment":
			return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "queue_work_item", Project: "feedback", Recipient: "Worker", Title: "Waiting work", Body: "Use the evidence.", PlanKey: "waiting", PlanBlockedReason: "Evidence is missing."}, {Type: "request_artifact", Project: "feedback", PlanKey: "wrong", ReplyTo: newID(), Body: "Provide evidence."}}}, nil
		case "task_blocked":
			return runtimeapi.Result{Text: rootReportText}, nil
		}
		return runtimeapi.Result{Text: "No action."}, nil
	})
	failure := preapplyFailure{correctionPreapplyShapeReason}
	router := preapplyRouter{fake: fake, routes: []preapplyRoute{{match: func(q runtimeapi.Request) bool { return q.Kind == "po_followup" }, runner: failure, reader: failure}}}
	stop := runTest(t, s, router)
	defer stop()
	sendProjectPlanRequest(t, s, "Create the project and complete the scoped work.")
	waitProjectPlanCount(t, s, 1, `SELECT count(*) FROM po_artifact_rejection_corrections c JOIN jobs j ON j.source_id=c.source_id WHERE j.status='uncertain'`)
	var jobID string
	if err := s.db.QueryRow(`SELECT j.id FROM po_artifact_rejection_corrections c JOIN jobs j ON j.source_id=c.source_id`).Scan(&jobID); err != nil {
		t.Fatal(err)
	}
	waitProjectPlanCount(t, s, 1, `SELECT count(*) FROM jobs j JOIN messages m ON m.id=j.source_id WHERE j.kind='task_blocked' AND j.agent_id='root' AND j.status='completed' AND m.sender='service' AND m.text LIKE ?`, "A one-time PO correction for this task (job "+jobID+")%")
	requireOneEscalation(t, readPreapplyCounts(t, s, jobID, "po_artifact_rejection_corrections"), correctionPreapplyShapeReason)
	requirePinnedTexts(t, s, jobID, "invalid_result_shape", false)
	requireDelivered(t, s, jobID, rootReportText, 1, false)
	repeatPreapplyPasses(t, s, jobID, correctionPreapplyShapeReason)
	requireOneEscalation(t, readPreapplyCounts(t, s, jobID, "po_artifact_rejection_corrections"), correctionPreapplyShapeReason)
	requireDelivered(t, s, jobID, rootReportText, 1, false)
	var dm string
	if err := s.db.QueryRow(`SELECT text FROM messages WHERE sender='service' AND recipient='operator' AND text LIKE 'The app rejected the native result of a one-time PO artifact-rejection correction%'`).Scan(&dm); err != nil {
		t.Fatal(err)
	}
	if want := "The app rejected the native result of a one-time PO artifact-rejection correction (job " + jobID + ") for this task before apply;"; !strings.HasPrefix(dm, want) {
		t.Fatalf("operator text %q", dm)
	}
	if code := postUncertainReview(t, s, jobID); code != 409 {
		t.Fatalf("review route disagrees with reviewAvailable=false: %d", code)
	}
}

// The review fixture leaves exactly one untouched successor in the PO's
// workspace, so the operator review route accepts the job unless another
// same-workspace job appears. Root's turn runs through the real native decoder
// and the delivered facts are recomputed when its result is applied.
func TestCorrectionPreapplyPinsReviewAvailability(t *testing.T) {
	for _, c := range []struct {
		name                           string
		atEscalation, cleared, expired bool
		rootText                       string
	}{
		{"available", true, false, false, rootReportText},
		{"recomputed-at-delivery", false, true, false, rootReportText},
		{"unavailable-at-delivery", true, false, true, rootReportText},
		{"empty-root-text", true, false, false, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newUncertainPOFixture(t, independentPreapplyRoleDiagnostic)
			defer f.s.Close()
			if _, err := f.s.db.Exec(`INSERT INTO po_assignment_corrections(source_id) SELECT source_id FROM jobs WHERE id=?`, f.uncertain); err != nil {
				t.Fatal(err)
			}
			if c.atEscalation {
				// Keep the fixture's evidence handoff from waking a project-level
				// PO evidence job in the same workspace.
				if _, err := f.s.db.Exec(`INSERT INTO po_evidence_rejections(message_id,job_id) SELECT ?,id FROM jobs WHERE kind='assignment' LIMIT 1`, f.evidence); err != nil {
					t.Fatal(err)
				}
			}
			if err := f.s.disposition(f.uncertain, "uncertain", independentPreapplyRoleDiagnostic, 0); err != nil {
				t.Fatal(err)
			}
			requireOneEscalation(t, readPreapplyCounts(t, f.s, f.uncertain, "po_assignment_corrections"), independentPreapplyRoleDiagnostic)
			requirePinnedTexts(t, f.s, f.uncertain, "role_action_not_allowed", c.atEscalation)
			held := map[bool]int{true: 1, false: 2}[c.atEscalation]
			var pinned int
			if err := f.s.db.QueryRow(`SELECT count(*) FROM jobs j JOIN messages m ON m.id=j.source_id WHERE j.kind='task_blocked' AND m.sender='service' AND instr(CAST(j.request AS TEXT),?)>0`, fmt.Sprintf("PO workspace fenced by this job: yes (%d queued PO job(s) held)", held)).Scan(&pinned); err != nil || pinned != 1 {
				t.Fatalf("fence fact=%d err=%v", pinned, err)
			}
			if c.cleared {
				// The extra same-workspace job settles before Root's result is
				// applied, so the review becomes available at delivery.
				if _, err := f.s.db.Exec(`UPDATE jobs SET status='completed' WHERE kind='po_evidence' AND agent_id=?`, f.po); err != nil {
					t.Fatal(err)
				}
			}
			if c.expired {
				if _, err := f.s.db.Exec(`UPDATE jobs SET status='completed' WHERE kind='po_followup' AND agent_id=? AND status='pending'`, f.po); err != nil {
					t.Fatal(err)
				}
			}
			dir := t.TempDir()
			output := filepath.Join(dir, "root-result.json")
			writeRootFixture(t, output, c.rootText)
			native := nativeFixtureRunner(t, dir, output)
			j, err := f.s.claim(map[string]bool{f.po: true})
			if err != nil || j == nil || j.Agent != root || j.Kind != "task_blocked" {
				t.Fatalf("claim Root: %+v %v", j, err)
			}
			if err = f.s.runJob(context.Background(), native, *j); err != nil {
				t.Fatal(err)
			}
			var status, diagnostic string
			if err = f.s.db.QueryRow(`SELECT status,COALESCE(diagnostic,'') FROM jobs WHERE id=?`, j.ID).Scan(&status, &diagnostic); err != nil || status != "completed" || diagnostic != "" {
				t.Fatalf("Root turn %s %q %v", status, diagnostic, err)
			}
			available := (c.atEscalation || c.cleared) && !c.expired
			if c.rootText == "" {
				requireDelivered(t, f.s, f.uncertain, rootReportText, 0, available)
				var any int
				if err = f.s.db.QueryRow(`SELECT count(*) FROM messages WHERE sender='root' AND recipient IN ('operator','root') AND task_id=?`, f.parentA).Scan(&any); err != nil || any != 0 {
					t.Fatalf("empty Root text produced %d messages err=%v", any, err)
				}
			} else {
				requireDelivered(t, f.s, f.uncertain, c.rootText, 1, available)
			}
			repeatPreapplyPasses(t, f.s, f.uncertain, independentPreapplyRoleDiagnostic)
			requireOneEscalation(t, readPreapplyCounts(t, f.s, f.uncertain, "po_assignment_corrections"), independentPreapplyRoleDiagnostic)
			if c.rootText != "" {
				requireDelivered(t, f.s, f.uncertain, c.rootText, 1, available)
			}
			if code := postUncertainReview(t, f.s, f.uncertain); (code == 202) != available {
				t.Fatalf("review route=%d disagrees with reviewAvailable=%v", code, available)
			}
		})
	}
}

// An ordinary follow-up that fails pre-apply keeps the existing handling.
func TestNonCorrectionFollowupPreapplyKeepsExistingHandling(t *testing.T) {
	s := openTest(t, t.TempDir())
	failure := preapplyFailure{correctionPreapplyRoleReason}
	router := preapplyRouter{fake: planRetirementFixtureRunner(), routes: []preapplyRoute{{match: func(q runtimeapi.Request) bool { return q.Kind == "po_followup" }, runner: failure, reader: failure}}}
	stop := runTest(t, s, router)
	defer stop()
	sendProjectPlanRequest(t, s, "Create the fixture and perform its scope.")
	waitProjectPlanCount(t, s, 1, `SELECT count(*) FROM jobs WHERE kind='po_followup' AND status='uncertain'`)
	var jobID string
	if err := s.db.QueryRow(`SELECT id FROM jobs WHERE kind='po_followup' AND status='uncertain'`).Scan(&jobID); err != nil {
		t.Fatal(err)
	}
	if err := s.write(func(tx *sql.Tx) error {
		raw, err := scanJob(tx.QueryRow(`SELECT `+jobColumns+` FROM jobs WHERE id=?`, jobID))
		if err != nil {
			return err
		}
		if table, ok, err := oneShotCorrectionSource(tx, raw.job); err != nil || ok {
			t.Fatalf("ordinary follow-up matched %q err=%v", table, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	repeatPreapplyPasses(t, s, jobID, correctionPreapplyRoleReason)
	var diagnostic string
	var blocked, notices, escalations, operatorDMs, rootWakes int
	if err := s.db.QueryRow(`SELECT COALESCE((SELECT diagnostic FROM jobs WHERE id=?),''),
		(SELECT count(*) FROM tasks t JOIN jobs j ON j.task_id=t.id WHERE j.id=? AND t.status='blocked'),
		(SELECT count(*) FROM workflow_notices WHERE event_key=?),
		(SELECT count(*) FROM workflow_notices WHERE event_key LIKE 'correction-preapply%'),
		(SELECT count(*) FROM messages WHERE recipient='operator' AND sender='service' AND text LIKE '%one-time PO%before apply%'),
		(SELECT count(*) FROM jobs j JOIN messages m ON m.id=j.source_id WHERE j.kind='task_blocked' AND j.agent_id='root' AND m.sender='service')`,
		jobID, jobID, "blocked:"+jobID).Scan(&diagnostic, &blocked, &notices, &escalations, &operatorDMs, &rootWakes); err != nil {
		t.Fatal(err)
	}
	if diagnostic != correctionPreapplyRoleReason || blocked != 1 || notices != 1 || escalations != 0 || operatorDMs != 0 || rootWakes != 0 {
		t.Fatalf("diagnostic=%q blocked=%d notices=%d escalations=%d operator=%d root=%d", diagnostic, blocked, notices, escalations, operatorDMs, rootWakes)
	}
}

func TestApprovalDenialPreapplyReportsOnlyWhenSeparateWorkIsFenced(t *testing.T) {
	for _, withPeer := range []bool{false, true} {
		t.Run(map[bool]string{false: "no-waiting-work", true: "separate-waiting-assignment"}[withPeer], func(t *testing.T) {
			s, task, po, _ := continuationFixture(t)
			defer s.Close()
			approval := newID()
			if _, err := s.db.Exec(`INSERT INTO approvals VALUES(?,'alpha',?,?,'Choose a direction','Review the scoped options.','pending')`, approval, task, po); err != nil {
				t.Fatal(err)
			}
			req := httptest.NewRequest("POST", "/api/approvals/"+approval, strings.NewReader(`{"decision":"denied","note":"Use independently reviewable evidence first."}`))
			req.Header.Set("Content-Type", "application/json")
			resp := httptest.NewRecorder()
			s.Handler(nil).ServeHTTP(resp, req)
			if resp.Code != 200 {
				t.Fatalf("approval status %d %s", resp.Code, resp.Body.String())
			}
			callback, err := s.claim(nil)
			if err != nil || callback == nil || callback.Kind != "approval_denied" || callback.Task != task {
				t.Fatalf("denial callback claim=%+v err=%v", callback, err)
			}
			var waiting string
			if withPeer {
				peer, source := newID(), newID()
				if err = s.write(func(tx *sql.Tx) error {
					if _, err := tx.Exec(`INSERT INTO tasks VALUES(?,'alpha','Distinct assignment','assigned',?)`, peer, po); err != nil {
						return err
					}
					if err := addMessage(tx, source, root, po, "root", "Work on the distinct assignment.", "alpha", peer); err != nil {
						return err
					}
					owner, err := getAgent(tx, po)
					if err != nil {
						return err
					}
					if err = s.enqueue(tx, owner, "alpha", peer, source, "assignment", "Use this existing authorization."); err != nil {
						return err
					}
					return tx.QueryRow(`SELECT id FROM jobs WHERE source_id=? AND kind='assignment'`, source).Scan(&waiting)
				}); err != nil {
					t.Fatal(err)
				}
			}
			dir := t.TempDir()
			output := filepath.Join(dir, "result-fixture.json")
			if err = os.WriteFile(output, []byte(`{"text":"An unfinished assessment.","actions":[],"attachments":[{"path":"missing.png","name":"missing.png","media_type":"image/png"}]}`), 0600); err != nil {
				t.Fatal(err)
			}
			native := nativeFixtureRunner(t, dir, output)
			if err = s.runJob(context.Background(), native, *callback); err != nil {
				t.Fatal(err)
			}
			if _, err = s.db.Exec(`UPDATE jobs SET next_at=0 WHERE id=?`, callback.ID); err != nil {
				t.Fatal(err)
			}
			recovered, err := s.claim(nil)
			if err != nil || recovered == nil || recovered.ID != callback.ID {
				t.Fatalf("recover callback=%+v err=%v", recovered, err)
			}
			if err = s.runJob(context.Background(), native, *recovered); err != nil {
				t.Fatal(err)
			}
			var status, diagnostic string
			var hasResult bool
			var notices int
			if err = s.db.QueryRow(`SELECT status,diagnostic,result IS NOT NULL,
                (SELECT count(*) FROM workflow_notices WHERE event_key=?)
                FROM jobs WHERE id=?`, correctionPreapplyKey(callback.ID), callback.ID).Scan(&status, &diagnostic, &hasResult, &notices); err != nil {
				t.Fatal(err)
			}
			if status != "uncertain" || preApplyRejections[diagnostic] != "invalid_attachment" || hasResult ||
				(notices == 1) != withPeer {
				t.Fatalf("callback status=%s diagnostic=%q result=%t notices=%d", status, diagnostic, hasResult, notices)
			}
			if !withPeer {
				return
			}
			wake, err := s.claim(nil)
			if err != nil || wake == nil || !wake.Request.CorrectionPreapplyReport {
				t.Fatalf("Root correction report claim=%+v err=%v", wake, err)
			}
			writeRootFixture(t, output, rootReportText)
			if err = s.runJob(context.Background(), native, *wake); err != nil {
				t.Fatal(err)
			}
			repeatPreapplyPasses(t, s, callback.ID, diagnostic)
			var operatorNotice, delivered string
			var waitingAttempts, receiptCount int
			if err = s.db.QueryRow(`SELECT
                (SELECT text FROM messages WHERE sender='service' AND recipient='operator' AND text LIKE ?),
                (SELECT m.text FROM workflow_notices n JOIN messages m ON m.id=n.message_id WHERE n.event_key=? AND m.sender='root' AND m.recipient='operator'),
                (SELECT count(*) FROM job_attempt_timing WHERE job_id=?),
                (SELECT count(*) FROM workflow_notices WHERE event_key=?)`,
				"%approval denial callback (job "+callback.ID+")%", correctionPreapplyReportKey(callback.ID), waiting, correctionPreapplyKey(callback.ID)).
				Scan(&operatorNotice, &delivered, &waitingAttempts, &receiptCount); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(operatorNotice, "unavailable or out-of-workspace attachment") ||
				!strings.Contains(delivered, "approval denial callback job "+callback.ID+" is uncertain; uncertain-work review available now: no;") ||
				strings.Contains(delivered, "Option:") || waitingAttempts != 0 || receiptCount != 1 {
				t.Fatalf("notice=%q report=%q waiting attempts=%d receipts=%d", operatorNotice, delivered, waitingAttempts, receiptCount)
			}
		})
	}
}
