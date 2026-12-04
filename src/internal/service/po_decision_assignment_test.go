//go:build codexruntime

package service

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"agentchat/src/internal/codexruntime"
	"agentchat/src/internal/runtimeapi"
)

func TestDecisionOnlyAssignment(t *testing.T) {
	for _, scenario := range []string{"decision", "direct", "denied", "production", "dispatch", "hold", "stale_goal", "pending_approval", "attachments", "mixed"} {
		t.Run(scenario, func(t *testing.T) {
			f := newFastHandoffE2E(t)
			defer f.s.Close()
			intake := "Ask the operator which coordination choice they prefer."
			if scenario == "direct" {
				intake = "Ask the project owner which coordination option they recommend and why."
			}
			if code := postBacklogIntake(f.s, newID(), intake); code != 201 {
				t.Fatal(code)
			}
			rootTurn := claimBacklogStep(t, f.s, "operator_message")
			delegation, mode := "delegate_decision", "decision"
			if scenario == "production" {
				delegation, mode = "delegate", "production"
			}
			inspectDecisionNative(t, f.s, rootTurn, "root", runtimeapi.Result{Attachments: []runtimeapi.Attachment{}, Actions: []runtimeapi.Action{{
				Type: delegation, Project: "alpha", Title: "Coordination decision", Body: "Find out the preferred choice and tell Root.",
			}}})
			assignment := claimBacklogStep(t, f.s, "assignment")
			decided := assignment
			if scenario != "direct" {
				inspectDecisionNative(t, f.s, assignment, mode, runtimeapi.Result{Attachments: []runtimeapi.Attachment{}, Actions: []runtimeapi.Action{{
					Type: "request_approval", Project: "alpha", Title: "Choose the coordination route", Body: "Choose A or B.",
				}}})
				var approval string
				if err := f.s.db.QueryRow("SELECT id FROM approvals WHERE task_id=? AND status='pending'", assignment.Task).Scan(&approval); err != nil {
					t.Fatal(err)
				}
				answer := "approved"
				if scenario == "denied" {
					answer = "denied"
				}
				request := httptest.NewRequest("POST", "/api/approvals/"+approval, strings.NewReader(`{"decision":"`+answer+`","note":"B"}`))
				request.Header.Set("Content-Type", "application/json")
				response := httptest.NewRecorder()
				f.s.Handler(nil).ServeHTTP(response, request)
				if response.Code != 200 {
					t.Fatalf("approve %d %v", response.Code, response.Body)
				}
				decided = claimBacklogStep(t, f.s, "approval_"+answer)
				if scenario == "decision" {
					if err := f.s.write(func(tx *sql.Tx) error {
						return pinPODecisionRequest(tx, &decided.Request, assignment.Source)
					}); err == nil || !strings.Contains(err.Error(), "does not match the recorded operator choice") {
						t.Fatalf("mismatched callback was accepted: %v", err)
					}
				}
			}
			if scenario == "denied" {
				const acknowledgment = "The operator denied the requested direction."
				inspectDecisionNative(t, f.s, decided, "denied", runtimeapi.Result{Text: acknowledgment, Actions: []runtimeapi.Action{}, Attachments: []runtimeapi.Attachment{}})
				if diagnostic := jobDiagnostic(t, stallFixture{fastHandoffE2E: f}, decided.ID); diagnostic != "" {
					t.Fatal(diagnostic)
				}
				waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM messages WHERE task_id=? AND sender=? AND recipient=? AND text=?", assignment.Task, f.po, f.po, acknowledgment)
				waitProjectPlanCount(t, f.s, 0, "SELECT count(*) FROM messages WHERE task_id=? AND sender=? AND recipient='root' AND text=?", assignment.Task, f.po, acknowledgment)
				follow := claimBacklogStep(t, f.s, "po_followup")
				pinned := false
				for _, note := range follow.Request.Context {
					pinned = pinned || note.ID == decided.Source
				}
				if !follow.Request.PODecisionAssignment || !pinned {
					t.Fatal("typed continuation lost the authenticated denial")
				}
				waitProjectPlanCount(t, f.s, 0, "SELECT count(*) FROM accepted_task_reports WHERE task_id=?", assignment.Task)
				return
			}

			report := "The operator chose B."
			if scenario == "direct" {
				report = "I recommend B because it fits the recorded constraints."
			}
			action := runtimeapi.Action{Type: "report", Recipient: root, Body: report}
			if scenario == "dispatch" {
				action = runtimeapi.Action{Type: "queue_work_item", Recipient: f.worker, Title: "Unexpected output", Body: "Produce project work."}
			}
			if scenario == "stale_goal" {
				if _, err := f.s.db.Exec("UPDATE project_goal_revisions SET revision=? WHERE project_id='alpha'", newID()); err != nil {
					t.Fatal(err)
				}
			}
			if scenario == "hold" {
				if err := f.s.write(func(tx *sql.Tx) error {
					_, err := tx.Exec(`INSERT INTO task_holds(job_id,task_id,project_id,po_id,phase,assignment_id,root_source_id,status)
                     VALUES(?,?,'alpha',?,'assigned',?,?,'active')`, decided.ID, assignment.Task, f.po, assignment.Source, decided.Source)
					return err
				}); err != nil {
					t.Fatal(err)
				}
			}
			if scenario == "pending_approval" {
				if _, err := f.s.db.Exec("INSERT INTO approvals VALUES (?,'alpha',?,?, 'Other decision', 'Await input', 'pending')", newID(), assignment.Task, f.po); err != nil {
					t.Fatal(err)
				}
			}
			result := runtimeapi.Result{Actions: []runtimeapi.Action{action}, Attachments: []runtimeapi.Attachment{}}
			if scenario == "mixed" {
				result.Actions = append(result.Actions, runtimeapi.Action{Type: "report_progress", Recipient: root, Body: "Additional action."})
			}
			if scenario == "attachments" {
				result.Attachments = []runtimeapi.Attachment{{Path: "fictional.txt", Name: "fictional.txt", MediaType: "text/plain"}}
				completeBacklogStep(t, f.s, decided, result)
			} else if scenario == "dispatch" || scenario == "mixed" {
				completeBacklogStep(t, f.s, decided, result)
			} else {
				inspectDecisionNative(t, f.s, decided, mode, result)
			}

			diagnostic := jobDiagnostic(t, stallFixture{fastHandoffE2E: f}, decided.ID)
			waitProjectPlanCount(t, f.s, 0, "SELECT count(*) FROM po_work_items WHERE parent_task_id=?", assignment.Task)
			if scenario != "decision" && scenario != "direct" {
				if diagnostic == "" || (scenario == "production" && diagnostic != invalidEmptyProductionReport.Error()) {
					t.Fatal(diagnostic)
				}
				if scenario == "production" {
					waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM po_empty_production_corrections WHERE rejected_job_id=?", decided.ID)
				}
				waitProjectPlanCount(t, f.s, 0, "SELECT count(*) FROM accepted_task_reports WHERE task_id=?", assignment.Task)
				return
			}
			if diagnostic != "" {
				t.Fatal(diagnostic)
			}
			waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM tasks WHERE id=? AND status='completed'", assignment.Task)
			waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM accepted_task_reports r JOIN messages m ON m.id=r.message_id WHERE r.task_id=? AND m.sender=? AND m.recipient='root' AND m.text=?", assignment.Task, f.po, report)
			next := claimBacklogStep(t, f.s, "project_report")
			if next.Agent != root || next.Task != assignment.Task {
				t.Fatal("Root report lost task provenance")
			}
			relay := "Root relayed the project owner's recommendation."
			if scenario == "decision" {
				relay = "Root relayed the operator's recorded choice."
			}
			runDecisionAssignmentFixture(t, f, next, runtimeapi.Result{Text: relay, Actions: []runtimeapi.Action{}, Attachments: []runtimeapi.Attachment{}})
			waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM messages WHERE sender='root' AND recipient='operator' AND text=?", relay)
		})
	}
}

func inspectDecisionNative(t *testing.T, s *Service, j job, mode string, result runtimeapi.Result) {
	t.Helper()
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		runDecisionAssignmentFixture(t, fastHandoffE2E{s: s}, j, result)
		return
	}
	d := t.TempDir()
	t.Setenv("DECISION_NATIVE_PROOF", d)
	jq, err := exec.LookPath("jq")
	if err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	payload = providerFixtureWire(t, j, payload)
	if err = os.WriteFile(filepath.Join(d, "reply"), payload, 0600); err != nil {
		t.Fatal(err)
	}
	stub := filepath.Join(d, "codex")
	if err = os.WriteFile(stub, []byte(`#!/bin/sh
set -eu
d="$DECISION_NATIVE_PROOF"
printf '%s\n' "$@" > "$d/args"
while [ "$#" -gt 0 ]; do
 case "$1" in
  --output-last-message) shift; out=$1;;
  --output-schema) shift; cp "$1" "$d/schema";;
 esac
 shift
done
cat > "$d/prompt"
cat "$d/reply" > "$out"
`), 0700); err != nil {
		t.Fatal(err)
	}
	runner, err := codexruntime.New(codexruntime.Config{StateDir: filepath.Join(d, "native"), CodexPath: stub, JQPath: jq})
	if err != nil {
		t.Fatal(err)
	}
	if err = s.runJob(context.Background(), runner, j); err != nil {
		t.Fatal(err)
	}
	read := func(name string) string {
		b, e := os.ReadFile(filepath.Join(d, name))
		if e != nil {
			t.Fatal(e)
		}
		return string(b)
	}
	prompt, args := read("prompt"), read("args")
	enum := ".properties.actions.items.properties.type.enum"
	predicate := enum + ` | index("queue_work_item") != null`
	switch mode {
	case "root":
		predicate = `[.properties.actions | (.anyOf // [.])[] | .items | (.anyOf // [.])[] |
            .properties.type.enum | select(index("delegate_decision") != null and index("delegate") != null)] | length == 1`
		for _, cue := range []string{"one standalone delegate_decision", "Leave recipient, task, reply_to, depends_on and attachments empty", "Use ordinary delegate for implementation"} {
			if !strings.Contains(prompt, cue) {
				t.Fatalf("missing Root guidance %q", cue)
			}
		}
	case "production":
		if strings.Contains(prompt, "This Root assignment requests only your decision") {
			t.Fatal("ordinary production inherited typed decision mode")
		}
	case "denied":
		predicate = `.properties.attachments.maxItems==0 and .properties.actions.maxItems==0`
		if !strings.Contains(prompt, "Operator denied") || !strings.Contains(prompt, "return no actions") || !strings.Contains(args, "--disable\nshell_tool") {
			t.Fatal("native denial lacks exact acknowledgment boundaries")
		}
	case "decision":
		predicate = `.properties.attachments.maxItems==0 and .properties.actions.maxItems==1 and (` + enum + ` | index("report") != null and index("queue_work_item") == null and index("create_worker") == null)`
		if !strings.Contains(prompt, "This Root assignment requests only your decision") || strings.Contains(prompt, "Plan the whole authorized scope") ||
			!strings.Contains(args, "--sandbox\nread-only") || !strings.Contains(args, "--disable\nshell_tool") || !strings.Contains(args, `web_search="disabled"`) {
			t.Fatal("missing decision-only instructions or native tool boundaries")
		}
		if j.Kind == "approval_approved" {
			predicate += " and (" + enum + ` | index("request_approval")==null)`
			if !strings.Contains(prompt, "Operator decision note: B") {
				t.Fatal("exact operator note missing")
			}
		}
	}
	if out, e := exec.Command(jq, "-e", predicate, filepath.Join(d, "schema")).CombinedOutput(); e != nil {
		t.Fatalf("native schema for %s: %v %s", mode, e, out)
	}
}
