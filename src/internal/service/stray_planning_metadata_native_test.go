//go:build darwin || linux

package service

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"agentchat/src/internal/codexruntime"
	"agentchat/src/internal/runtimeapi"
)

func strayMetadataRow(kind string, over map[string]any) map[string]any {
	row := map[string]any{"type": kind, "project": "alpha", "title": "", "body": "", "recipient": "", "task": "", "reply_to": "",
		"depends_on": []string{}, "reuse_workspace_job": "", "reference_ids": []string{}, "model": "", "category": "", "model_reason": "",
		"provider": "", "effort": "", "external_issue_source": "", "external_issue_id": "", "external_issue_role": "", "plan_key": "",
		"plan_blocked_reason": "", "clean_workspace": false}
	for k, v := range over {
		row[k] = v
	}
	return row
}

// End to end through the native runtime: an ordinary direct-assignment PO
// plan with one worker, three tracked work rows, and a progress note that also
// carries the tracker identity.
func TestNativePlanAppliesRowsBesideStrayProgressTrackerFields(t *testing.T) {
	s := openTest(t, t.TempDir())
	defer s.Close()
	seedModelSelection(t, s)
	if _, err := s.userMessage(context.Background(), newID(), root, "", "Create a project for tracked evidence.", "", nil); err != nil {
		t.Fatal(err)
	}
	j, err := s.claim(nil)
	if err != nil || j == nil {
		t.Fatalf("root %v", err)
	}
	if err = s.complete(*j, runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "create_project", Project: "alpha", Title: "Evidence", Body: "Deliver the tracked evidence."}}}, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	j, err = s.claim(nil)
	if err != nil || j == nil || j.Kind != "assignment" || !j.Request.ModelSelection || !j.Request.InitialProjectPlan {
		t.Fatalf("plan-capable assignment unavailable: %+v %v", j, err)
	}
	actions := []map[string]any{strayMetadataRow("create_worker", map[string]any{"title": "Analyst"})}
	for i := range 3 {
		actions = append(actions, strayMetadataRow("queue_work_item", map[string]any{"title": fmt.Sprintf("Step %d", i), "body": "Collect the scoped evidence.",
			"recipient": "Analyst", "category": "implementation", "plan_key": fmt.Sprintf("step-%d", i),
			"external_issue_source": "linear", "external_issue_id": fmt.Sprintf("ENG-%d", 100+i), "external_issue_role": "implementation"}))
	}
	const progress = "Planned three tracked evidence steps."
	actions = append(actions, strayMetadataRow("report_progress", map[string]any{"body": progress,
		"external_issue_source": "linear", "external_issue_id": "ENG-100", "external_issue_role": "planning"}))
	raw, err := json.Marshal(map[string]any{"text": "", "actions": actions, "attachments": []any{}})
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("AGENTCHAT_STRAY_METADATA_RESULT", string(raw))
	dir := t.TempDir()
	script := filepath.Join(dir, "fake-codex")
	if err = os.WriteFile(script, []byte(`#!/bin/sh
while [ "$#" -gt 0 ]; do if [ "$1" = "--output-last-message" ]; then shift; output="$1"; fi; shift; done
cat >/dev/null
printf '%s' "$AGENTCHAT_STRAY_METADATA_RESULT" > "$output"
`), 0700); err != nil {
		t.Fatal(err)
	}
	jq, err := exec.LookPath("jq")
	if err != nil {
		t.Fatal(err)
	}
	native, err := codexruntime.New(codexruntime.Config{StateDir: filepath.Join(dir, "native"), CodexPath: script, JQPath: jq})
	if err != nil {
		t.Fatal(err)
	}
	runErr := s.runJob(context.Background(), native, *j)
	// A failed native validation leaves the job submitted; the next claim
	// recovers it through Recover, which settles the durable disposition.
	if _, e := s.db.Exec(`UPDATE jobs SET next_at=0 WHERE id=? AND status='submitted'`, j.ID); e != nil {
		t.Fatal(e)
	}
	if again, e := s.claim(nil); e == nil && again != nil && again.ID == j.ID {
		t.Logf("recovering submitted job %s (status %s)", again.ID, again.Status)
		if e = s.runJob(context.Background(), native, *again); e != nil && runErr == nil {
			runErr = e
		}
	}
	var status, diagnostic, taskStatus string
	var workers, planRows, applied, children, notes, tracked int
	err = s.db.QueryRow(`SELECT j.status,COALESCE(j.diagnostic,''),t.status,
		(SELECT count(*) FROM agents WHERE project_id='alpha' AND role='worker'),
		(SELECT count(*) FROM po_assignment_plan_rows WHERE plan_job_id=j.id),
		(SELECT count(*) FROM po_assignment_plan_rows WHERE plan_job_id=j.id AND status='applied'),
		(SELECT count(*) FROM po_work_items WHERE parent_task_id=j.task_id),
		(SELECT count(*) FROM po_explicit_progress p JOIN messages m ON m.id=p.message_id WHERE m.text=?),
		(SELECT count(*) FROM project_tracked_issues WHERE project_id='alpha')
		FROM jobs j JOIN tasks t ON t.id=j.task_id WHERE j.id=?`, progress, j.ID).Scan(&status, &diagnostic, &taskStatus, &workers, &planRows, &applied, &children, &notes, &tracked)
	t.Logf("runJob=%v job=%s diagnostic=%q task=%s workers=%d planRows=%d applied=%d children=%d progress=%d tracked=%d", runErr, status, diagnostic, taskStatus, workers, planRows, applied, children, notes, tracked)
	if err != nil || runErr != nil || status != "completed" || diagnostic != "" || workers != 1 || planRows != 4 || applied != 4 || children != 3 || notes != 1 || tracked != 3 {
		t.Fatal("valid rows did not apply beside the stray tracker metadata")
	}
}

// End to end through the native runtime: a request_artifact that carries
// copies of its companion work row's fields is recorded for that blocked row
// instead of being rejected for fields it never reads.
func TestNativeArtifactRequestIgnoresCopiedWorkRowFields(t *testing.T) {
	s := openTest(t, t.TempDir())
	defer s.Close()
	seedModelSelection(t, s)
	if _, err := s.userMessage(context.Background(), newID(), root, "", "Create a project for tracked evidence.", "", nil); err != nil {
		t.Fatal(err)
	}
	j, err := s.claim(nil)
	if err != nil || j == nil {
		t.Fatalf("root %v", err)
	}
	if err = s.complete(*j, runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "create_project", Project: "alpha", Title: "Evidence", Body: "Deliver the tracked evidence."}, {Type: "set_project_goal", Project: "alpha", Body: "Deliver the tracked evidence."}}}, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	j, err = s.claim(nil)
	if err != nil || j == nil || j.Kind != "assignment" || !j.Request.ModelSelection || !j.Request.ArtifactRecovery {
		t.Fatalf("artifact-capable assignment unavailable: %+v %v", j, err)
	}
	var source string
	for _, m := range j.Request.Context {
		if m.Sender == root {
			source = m.ID
		}
	}
	if source == "" {
		t.Fatalf("assignment source not visible: %+v", j.Request.Context)
	}
	copied := map[string]any{"depends_on": []string{"prep"}, "category": "implementation", "model_reason": "Needs edits.",
		"external_issue_source": "linear", "external_issue_id": "ENG-1", "external_issue_role": "implementation",
		"plan_key": "item", "plan_blocked_reason": "Waiting for the original evidence."}
	work := strayMetadataRow("queue_work_item", map[string]any{"title": "Use original evidence", "body": "Use the supplied evidence.", "recipient": "Analyst"})
	artifact := strayMetadataRow("request_artifact", map[string]any{"title": "Missing evidence", "body": "Please attach the original evidence.", "reply_to": source})
	for k, v := range copied {
		work[k], artifact[k] = v, v
	}
	work["depends_on"] = []string{}
	actions := []map[string]any{strayMetadataRow("create_worker", map[string]any{"title": "Analyst"}), work, artifact}
	raw, err := json.Marshal(map[string]any{"text": "", "actions": actions, "attachments": []any{}})
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("AGENTCHAT_STRAY_METADATA_RESULT", string(raw))
	dir := t.TempDir()
	script := filepath.Join(dir, "fake-codex")
	if err = os.WriteFile(script, []byte(`#!/bin/sh
while [ "$#" -gt 0 ]; do if [ "$1" = "--output-last-message" ]; then shift; output="$1"; fi; shift; done
cat >/dev/null
printf '%s' "$AGENTCHAT_STRAY_METADATA_RESULT" > "$output"
`), 0700); err != nil {
		t.Fatal(err)
	}
	jq, err := exec.LookPath("jq")
	if err != nil {
		t.Fatal(err)
	}
	native, err := codexruntime.New(codexruntime.Config{StateDir: filepath.Join(dir, "native"), CodexPath: script, JQPath: jq})
	if err != nil {
		t.Fatal(err)
	}
	runErr := s.runJob(context.Background(), native, *j)
	var status, diagnostic, commStatus, commReason string
	var blocked, requests, tracked int
	err = s.db.QueryRow(`SELECT j.status,COALESCE(j.diagnostic,''),
		(SELECT count(*) FROM po_assignment_plan_rows WHERE plan_job_id=j.id AND item_key='item' AND status='blocked'),
		COALESCE((SELECT status FROM po_assignment_plan_communications WHERE plan_job_id=j.id AND action_type='request_artifact'),''),
		COALESCE((SELECT reason FROM po_assignment_plan_communications WHERE plan_job_id=j.id AND action_type='request_artifact'),''),
		(SELECT count(*) FROM po_artifact_requests WHERE plan_job_id=j.id AND item_key='item' AND original_message_id=?),
		(SELECT count(*) FROM project_tracked_issues WHERE project_id='alpha' AND issue_id='ENG-1')
		FROM jobs j WHERE j.id=?`, source, j.ID).Scan(&status, &diagnostic, &blocked, &commStatus, &commReason, &requests, &tracked)
	t.Logf("runJob=%v job=%s diagnostic=%q blocked=%d communication=%s %q requests=%d tracked=%d", runErr, status, diagnostic, blocked, commStatus, commReason, requests, tracked)
	if err != nil || runErr != nil || status != "completed" || diagnostic != "" || blocked != 1 || commStatus != "applied" || requests != 1 || tracked != 1 {
		t.Fatal("artifact request was rejected for copied work row fields")
	}
}
