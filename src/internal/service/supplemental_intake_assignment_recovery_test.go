package service

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

func TestSupplementalIntakeRecoversUnappliedLegacyAssessment(t *testing.T) {
	testSupplementalIntakeRecoversUnappliedAssessment(t, "", false)
}

func TestSupplementalIntakeCorrectsOnlyProvenActionRejection(t *testing.T) {
	t.Run("authoritative rejection", func(t *testing.T) {
		testSupplementalIntakeRecoversUnappliedAssessment(t, supplementalWrongProject, false)
	})
	t.Run("unoffered worker", func(t *testing.T) {
		testSupplementalIntakeRecoversUnappliedAssessment(t, supplementalUnknownWorker, false)
	})
	t.Run("completion receipt forbids correction", func(t *testing.T) {
		testSupplementalIntakeRecoversUnappliedAssessment(t, supplementalWrongProject, true)
	})
}

func testSupplementalIntakeRecoversUnappliedAssessment(t *testing.T, rejection supplementalPreapplyRejection, completed bool) {
	t.Helper()
	f, grant := supplementalProposalFixture(t)
	proposal := newID()
	const third = `,{"tracker_source":"fixture","issue_id":"SAFE-3","issue_revision":"v3","title":"Third local issue","brief":"Produce the third artifact locally."}]`
	packet := strings.Replace(supplementalProposalRequest(proposal, grant, ""), "}]}}", "}"+third+"}}", 1)
	path := "/api/projects/alpha/supplemental-intake-proposals"
	for _, worker := range []string{"Second", "Third"} {
		if _, err := f.s.db.Exec("INSERT INTO agents SELECT ?,?,'worker',project_id,model,effort FROM agents WHERE id=?", newID(), worker, f.worker); err != nil {
			t.Fatal(err)
		}
	}
	if got := choiceRequest(f.s, http.MethodPost, path, packet); got.Code != 201 {
		t.Fatalf("proposal: %d %s", got.Code, got.Body)
	}
	if got := choiceRequest(f.s, http.MethodPost, "/api/approvals/"+proposal, `{"decision":"approved"}`); got.Code != 200 {
		t.Fatalf("approve: %d %s", got.Code, got.Body)
	}
	if _, err := f.s.launchReadySupplementalIntakeAfter(t.Context(), ""); err != nil {
		t.Fatal(err)
	}
	p := supplementalProposalStatus(t, f.s, proposal)
	rootTurn := claimBacklogStep(t, f.s, "operator_message")
	completeBacklogStep(t, f.s, rootTurn, runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "delegate", Project: "alpha", Title: "Frozen local tasks"}}})
	old := claimBacklogStep(t, f.s, "assignment")
	keys := old.Request.LocalCandidateIssueKeys
	if len(keys) != 3 {
		t.Fatalf("frozen keys %v", keys)
	}
	schema, err := os.ReadFile("testdata/supplemental_intake_046_schema.json")
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256([]byte(old.ID))
	journal := filepath.Join(f.s.dir, "codex", hex.EncodeToString(digest[:]))
	if err := os.MkdirAll(journal, 0700); err != nil {
		t.Fatal(err)
	}
	rejected := fmt.Sprintf(`{"text":"This retained proposal is not an input.","actions":[{"type":"queue_work_item","project":"","plan_key":%q,"recipient":%q}],"attachments":[]}`, keys[1], f.worker)
	marker := "role_action_not_allowed"
	if rejection != "" {
		contract, ok := runtimeapi.NativeActionContract(old.Request)
		if !ok {
			t.Fatal("missing supplemental action contract")
		}
		schema = []byte(contract.OutputSchema())
		marker = string(rejection)
		switch rejection {
		case supplementalWrongProject:
			rejected = strings.Replace(rejected, `"project":""`, `"project":"foreign"`, 1)
		case supplementalUnknownWorker:
			rejected = strings.Replace(rejected, f.worker, "foreign-worker", 1)
		}
	}
	for name, bytes := range map[string][]byte{"intent": []byte(strings.Repeat("a", 64)), "schema.json": schema, "validation": []byte(marker), "result.json": []byte(rejected)} {
		if err := os.WriteFile(filepath.Join(journal, name), bytes, 0600); err != nil {
			t.Fatal(err)
		}
	}
	if rejection != "" {
		if completed {
			if err := os.WriteFile(filepath.Join(journal, "complete"), []byte("receipt"), 0600); err != nil {
				t.Fatal(err)
			}
		}
		if err := f.s.write(func(tx *sql.Tx) error {
			_, err := tx.Exec(`UPDATE job_attempt_timing SET invoked_at=claimed_at,returned_at=claimed_at WHERE job_id=? AND ordinal=1`, old.ID)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if err := f.s.disposition(old.ID, "uncertain", rejection.diagnostic(), 0); err != nil {
			t.Fatal(err)
		}
		if completed {
			waitProjectPlanCount(t, f.s, 0, "SELECT count(*) FROM supplemental_intake_assignment_recoveries WHERE approval_id=?", proposal)
			return
		}
	} else {
		if err := f.s.write(func(tx *sql.Tx) error {
			if _, err := tx.Exec(`UPDATE job_attempt_timing SET invoked_at=claimed_at+1,returned_at=claimed_at+2,settled_at=claimed_at+3,outcome='uncertain' WHERE job_id=? AND ordinal=1`, old.ID); err != nil {
				return err
			}
			if _, err := tx.Exec(`UPDATE jobs SET status='uncertain',diagnostic='Native output contained an action outside the recorded role; inspect the result before any new run.' WHERE id=?`, old.ID); err != nil {
				return err
			}
			_, err := tx.Exec("UPDATE tasks SET status='blocked' WHERE id=?", old.Task)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	recovery := path + "/" + proposal + "/recover-assignment"
	input := fmt.Sprintf(`{"assignment_job_id":%q}`, old.ID)
	if rejection == "" {
		if got := choiceRequest(f.s, http.MethodPost, recovery, fmt.Sprintf(`{"assignment_job_id":%q}`, newID())); got.Code != 409 {
			t.Fatalf("wrong job: %d %s", got.Code, got.Body)
		}
		if err := os.WriteFile(filepath.Join(journal, "complete"), []byte("existing receipt"), 0600); err != nil {
			t.Fatal(err)
		}
		if got := choiceRequest(f.s, http.MethodPost, recovery, input); got.Code != 409 {
			t.Fatalf("completed native receipt: %d %s", got.Code, got.Body)
		}
		if err := os.Remove(filepath.Join(journal, "complete")); err != nil {
			t.Fatal(err)
		}
		for _, code := range []int{202, 200} {
			if got := choiceRequest(f.s, http.MethodPost, recovery, input); got.Code != code {
				t.Fatalf("approved recovery: expected %d got %d %s", code, got.Code, got.Body)
			}
		}
	}
	waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM supplemental_intake_assignment_recoveries WHERE approval_id=? AND old_job_id=?", proposal, old.ID)
	waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM jobs j JOIN tasks t ON t.id=j.task_id WHERE j.id=? AND j.status='uncertain' AND result IS NULL AND t.status='blocked'", old.ID)
	waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM jobs WHERE id=? AND status='uncertain'", p.fence)
	waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM approvals WHERE id=? AND status='approved'", proposal)
	waitProjectPlanCount(t, f.s, 0, "SELECT count(*) FROM jobs WHERE kind='work'")
	next := claimBacklogStep(t, f.s, "assignment")
	if next.ID == old.ID || next.Source == old.Source || next.Task == old.Task || next.Request.Workspace == old.Request.Workspace ||
		!slices.Equal(next.Request.LocalCandidateIssueKeys, keys) || next.Request.Context[1].ID != p.intake ||
		next.Request.Context[0].Text != old.Request.Context[0].Text || strings.Contains(next.Request.Instructions, rejected) {
		t.Fatal("fresh assessment did not retain the exact approved three rows and separate workspace")
	}
	actions := make([]runtimeapi.Action, 0, 3)
	for i, key := range keys {
		actions = append(actions, runtimeapi.Action{Type: "queue_work_item", Project: "alpha", PlanKey: key, Recipient: next.Request.Context[3+i].ID})
	}
	completeBacklogStep(t, f.s, next, runtimeapi.Result{Actions: actions})
	waitProjectPlanCount(t, f.s, 3, "SELECT count(*) FROM local_candidate_issue_rows WHERE origin_id=? AND disposition='assigned' AND worker_job_id IS NOT NULL", p.intake)
	waitProjectPlanCount(t, f.s, 3, "SELECT count(*) FROM jobs j JOIN po_work_items child ON child.child_task_id=j.task_id AND child.parent_task_id=? WHERE j.kind='work' AND j.status='pending'", next.Task)
	waitProjectPlanCount(t, f.s, 0, "SELECT count(*) FROM po_work_items WHERE parent_task_id=?", old.Task)
	if got := choiceRequest(f.s, http.MethodPost, recovery, input); got.Code != 200 {
		t.Fatalf("after admission same recovery: %d %s", got.Code, got.Body)
	}
}
