//go:build darwin || linux

package service

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"agentchat/src/internal/codexruntime"
	"agentchat/src/internal/runtimeapi"
)

func TestIndependentOutcomeNativeResultKeepsIndependentRows(t *testing.T) {
	for _, recipient := range []string{"root", "foreign-recipient"} {
		t.Run(recipient, func(t *testing.T) {
			c := newOutcomeCycleWithReplan(t, true)
			defer c.f.s.Close()
			if err := c.f.s.write(func(tx *sql.Tx) error {
				rows, err := reconsiderationRows(tx, runtimeapi.Request{AgentID: c.f.po, ProjectID: "alpha", TaskID: c.f.task, InitialProjectPlan: true}, "")
				if err != nil {
					return err
				}
				if len(rows) != 1 || rows[0].ExternalIssueID != "waiting" {
					t.Errorf("the ordinary planning turn should offer one predecessor, got %d", len(rows))
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			wake, err := c.f.s.claim(nil)
			if err != nil || wake == nil || wake.ID != c.firstWake {
				t.Fatalf("claim independent parent wake: %v", err)
			}
			if !wake.Request.IndependentParentOutcome || wake.Request.InitialProjectPlan || len(wake.Request.ReplanPlanRows) != 0 {
				t.Fatal("isolated outcome retained ordinary replan fields")
			}
			const progress = "The independent evidence prerequisite is scoped."
			work := runtimeapi.Action{Type: "queue_work_item", Project: "alpha", Title: "Independent evidence", Body: "Collect the scoped evidence.", Recipient: c.worker,
				ExternalIssueSource: "tracker:fixture", ExternalIssueID: "new", ExternalIssueRole: "evidence"}
			invalid := work
			invalid.Model = "prohibited-fixture-model"
			invalid.ExternalIssueRole = "invalid-optional-scope"
			result, err := json.Marshal(runtimeapi.Result{Actions: []runtimeapi.Action{
				{Type: "report_progress", Project: "alpha", Body: progress, Recipient: recipient, ExternalIssueSource: "tracker:fixture", ExternalIssueID: "new", ExternalIssueRole: "planning"},
				invalid, work,
			}, Attachments: []runtimeapi.Attachment{}})
			if err != nil {
				t.Fatal(err)
			}
			t.Setenv("AGENTCHAT_OUTCOME_FIXTURE_RESULT", string(result))
			dir := t.TempDir()
			script := filepath.Join(dir, "fake-codex")
			if err = os.WriteFile(script, []byte(`#!/bin/sh
while [ "$#" -gt 0 ]; do if [ "$1" = "--output-last-message" ]; then shift; output="$1"; fi; shift; done
cat >/dev/null
printf '%s' "$AGENTCHAT_OUTCOME_FIXTURE_RESULT" > "$output"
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
			if err = c.f.s.runJob(context.Background(), native, *wake); err != nil {
				t.Fatal(err)
			}
			var status, diagnostic string
			var notes, rejected, queued int
			err = c.f.s.db.QueryRow(`SELECT j.status,COALESCE(j.diagnostic,''),
				(SELECT count(*) FROM po_explicit_progress p JOIN messages m ON m.id=p.message_id WHERE m.task_id=j.task_id AND m.recipient='root' AND m.text=?),
				(SELECT count(*) FROM po_independent_outcome_proposals WHERE job_id=j.id AND status='rejected'),
				(SELECT count(*) FROM po_independent_outcome_proposals WHERE job_id=j.id AND source_index=2 AND status='queued')
				FROM jobs j WHERE j.id=?`, progress, wake.ID).Scan(&status, &diagnostic, &notes, &rejected, &queued)
			wantNotes, wantRejected := 1, 1
			if recipient != "root" {
				wantNotes, wantRejected = 0, 2
			}
			if err != nil || status != "completed" || diagnostic != "" || notes != wantNotes || rejected != wantRejected || queued != 1 {
				t.Fatalf("parent result status=%s diagnostic=%q progress=%d rejected=%d queued=%d error=%v", status, diagnostic, notes, rejected, queued, err)
			}
			leaf, err := c.f.s.claim(nil)
			if err != nil || leaf == nil || leaf.Kind != "work" || leaf.Agent != c.worker {
				t.Fatalf("claim independent worker: %v", err)
			}
			started := false
			worker := fastHandoffTestRunner(func(ctx context.Context, _ runtimeapi.Request) (runtimeapi.Result, error) {
				if err := runtimeapi.StartThroughGate(ctx, func() error { started = true; return nil }); err != nil {
					return runtimeapi.Result{}, err
				}
				runtimeapi.NotifyStart(ctx)
				return runtimeapi.Result{Text: "Collected fixture evidence."}, nil
			})
			if err = c.f.s.runJob(context.Background(), worker, *leaf); err != nil || !started {
				t.Fatalf("independent worker start=%v error=%v", started, err)
			}
			c.fenceIntact(t)
		})
	}
}
