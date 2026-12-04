package service

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/gob"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

func TestSupplementalReofferUsesExactLaterEvidenceAndKeepsReviewedSibling(t *testing.T) {
	for _, scenario := range []struct {
		name    string
		legacy  bool
		outcome string
	}{
		{name: "typed worker share"}, {name: "historical share", legacy: true},
		{name: "malformed readiness preserves pending sibling", outcome: "invalid"},
		{name: "uncertain readiness preserves pending sibling", outcome: "uncertain"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			legacy := scenario.legacy
			f, grant := supplementalProposalFixture(t)
			s := f.s
			technical := newID()
			report := newID()
			if err := s.write(func(tx *sql.Tx) error {
				if _, e := tx.Exec("INSERT INTO agents SELECT ?,'Technical owner','worker',project_id,model,effort FROM agents WHERE id=?", technical, f.worker); e != nil {
					return e
				}
				child, input, receipt, review, exhibit := newID(), newID(), newID(), newID(), newID()
				if _, e := tx.Exec("INSERT INTO tasks VALUES(?,'alpha','Accepted technical scope','completed',?)", child, f.po); e != nil {
					return e
				}
				if _, e := tx.Exec("INSERT INTO po_work_items VALUES(?,?)", f.task, child); e != nil {
					return e
				}
				if e := addMessage(tx, input, f.po, technical, "po", "Prepare the existing technical reference.", "alpha", child); e != nil {
					return e
				}
				if _, e := tx.Exec(`INSERT INTO jobs(id,agent_id,project_id,task_id,source_id,kind,status,request,result,next_at)
				 VALUES(?,?,'alpha',?,?,'work','completed','{}','{}',0)`, newID(), technical, child, input); e != nil {
					return e
				}
				if e := addMessage(tx, receipt, technical, f.po, "worker", "Reviewed technical baseline.", "alpha", child); e != nil {
					return e
				}
				if e := addMessage(tx, report, f.po, f.po, "po", "Accepted technical baseline.", "alpha", child); e != nil {
					return e
				}
				if _, e := tx.Exec("INSERT INTO attachments VALUES(?,?,'baseline.txt','text/plain',?)", exhibit, receipt, []byte("technical baseline")); e != nil {
					return e
				}
				if _, e := tx.Exec("INSERT INTO attachment_shares VALUES(?,?)", report, exhibit); e != nil {
					return e
				}
				if _, e := tx.Exec(`INSERT INTO jobs(id,agent_id,project_id,task_id,source_id,kind,status,request,next_at)
				 VALUES(?,?,'alpha',?,?,'review','completed','{}',0)`, review, f.po, child, receipt); e != nil {
					return e
				}

				_, e := tx.Exec("INSERT INTO accepted_task_reports VALUES(?,?,?)", child, report, review)
				return e
			}); err != nil {
				t.Fatal(err)
			}
			proposal := newID()
			const path = "/api/projects/alpha/supplemental-intake-proposals"
			input := supplementalProposalRequest(proposal, grant, fmt.Sprintf(`,"report_ids":[%q]`, report))
			resp := choiceRequest(s, http.MethodPost, path, input)
			if resp.Code != http.StatusCreated {
				t.Fatalf("proposal %d: %s", resp.Code, resp.Body)
			}
			body := `{"decision":"approved","note":"Use only the original local scope."}`
			resp = choiceRequest(s, http.MethodPost, "/api/approvals/"+proposal, body)
			if resp.Code != http.StatusOK {
				t.Fatalf("approval %d: %s", resp.Code, resp.Body)
			}
			if _, err := s.launchReadySupplementalIntakeAfter(t.Context(), ""); err != nil {
				t.Fatal(err)
			}
			// Stand in for the app's original bounded raw source export. The current
			// workflow never creates or reopens the operator's original repository.
			base, e := filepath.EvalSymlinks(s.dir)
			if e != nil {
				t.Fatal(e)
			}
			retained := filepath.Join(base, "local-candidate-source-fixture", "source")
			if e = os.MkdirAll(retained, 0700); e != nil {
				t.Fatal(e)
			}
			if e = os.WriteFile(filepath.Join(retained, "source.txt"), []byte("original pinned source"), 0400); e != nil {
				t.Fatal(e)
			}
			saved := supplementalProposalStatus(t, s, proposal)
			frozen, err := saved.input()
			if err != nil {
				t.Fatal(err)
			}
			frozen.LocalCandidate.Source = localCandidateSource{Root: filepath.Join(base, "original-source"), Revision: strings.Repeat("a", 40), Paths: []string{"source.txt"}}
			binding, err := frozen.LocalCandidate.Source.binding()
			if err != nil {
				t.Fatal(err)
			}
			var payload bytes.Buffer
			if err = gob.NewEncoder(&payload).Encode(frozen); err != nil {
				t.Fatal(err)
			}
			// Restore the archived source metadata as it would have been saved
			// before the current service was installed.
			if e = s.write(func(tx *sql.Tx) error {
				if _, err := tx.Exec("UPDATE supplemental_intake_proposals SET payload=? WHERE approval_id=?", payload.Bytes(), proposal); err != nil {
					return err
				}
				if _, err := tx.Exec("UPDATE local_candidate_intents SET source_export=?,source_revision=?,source_binding=? WHERE origin_id=?", retained, frozen.LocalCandidate.Source.Revision, binding, saved.intake); err != nil {
					return err
				}
				return nil
			}); e != nil {
				t.Fatal(e)
			}

			rootTurn := claimBacklogStep(t, s, "operator_message")
			completeBacklogStep(t, s, rootTurn, runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "delegate", Project: "alpha", Title: "Review two isolated issues"}}})
			initial := claimBacklogStep(t, s, "assignment")
			keys := initial.Request.LocalCandidateIssueKeys
			completeBacklogStep(t, s, initial, runtimeapi.Result{Text: "The first row depends on a technical answer.", Actions: []runtimeapi.Action{
				{Type: "queue_work_item", Project: "alpha", PlanKey: keys[1], Recipient: f.worker},
			}})
			var siblingID, siblingReceipt string
			if err := s.db.QueryRow("SELECT worker_job_id FROM local_candidate_issue_rows WHERE row_key=?", keys[1]).Scan(&siblingID); err != nil {
				t.Fatal(err)
			}
			keepSibling := scenario.outcome != ""
			if !keepSibling {
				sibling := claimBacklogStep(t, s, "work")
				completeBacklogStep(t, s, sibling, runtimeapi.Result{Text: "Completed the independent second issue."})
				review := claimBacklogStep(t, s, "review")
				completeBacklogStep(t, s, review, runtimeapi.Result{Actions: []runtimeapi.Action{
					{Type: "accept_result", Project: "alpha"}, {Type: "report", Project: "alpha", Body: "Accepted the distinct second issue."},
				}})
				siblingRelay := claimBacklogStep(t, s, "project_report")
				completeBacklogStep(t, s, siblingRelay, runtimeapi.Result{Text: "Delivered the accepted sibling review."})
				if err := s.db.QueryRow("SELECT published_id FROM local_candidate_issue_rows WHERE row_key=? AND disposition='reviewed'", keys[1]).Scan(&siblingReceipt); err != nil {
					t.Fatal(err)
				}
			}

			// A current worker's actual typed share, not the text of an unrelated
			// sibling result, can produce the single new planning opportunity.
			message := newID()
			inquiry := fmt.Sprintf(`{"id":%q,"recipient":%q,"text":"Does the first issue depend on the older implementation?"}`, message, technical)
			resp = choiceRequest(s, http.MethodPost, "/api/messages", inquiry)
			if resp.Code != http.StatusCreated {
				t.Fatalf("technical question %d: %s", resp.Code, resp.Body)
			}
			workerClaim, err := s.claim(map[string]bool{f.worker: keepSibling})
			if err != nil || workerClaim == nil || workerClaim.Kind != "operator_message" {
				t.Fatalf("technical direct turn missing: %+v, %v", workerClaim, err)
			}
			workerTurn := *workerClaim
			if workerTurn.Agent != technical || len(workerTurn.Request.SupplementalEvidenceOffers) != 1 || workerTurn.Request.SupplementalEvidenceOffers[0].Key != keys[0] {
				t.Fatalf("unexpected evidence offer: %+v", workerTurn.Request)
			}
			action := runtimeapi.Action{Type: "share_with_po", Body: "A generic test fixture can run independently without touching the old workspace."}
			if !legacy {
				action.PlanKey = keys[0]
			}
			completeBacklogStep(t, s, workerTurn, runtimeapi.Result{Text: "The old workspace is not an input.", Actions: []runtimeapi.Action{action}})
			var evidence string
			if err := s.db.QueryRow("SELECT message_id FROM worker_po_handoffs WHERE source_id=?", message).Scan(&evidence); err != nil {
				t.Fatal(err)
			}
			if !legacy {
				var automatic int
				if err := s.db.QueryRow("SELECT count(*) FROM supplemental_reoffers WHERE row_key=? AND evidence_id=?", keys[0], evidence).Scan(&automatic); err != nil || automatic != 1 {
					t.Fatalf("typed share did not automatically queue one PO decision: %d %v", automatic, err)
				}
			}

			wrongID := siblingReceipt
			if wrongID == "" {
				wrongID = siblingID
			}
			wrong := fmt.Sprintf(`{"evidence_id":%q}`, wrongID)
			resp = choiceRequest(s, http.MethodPost, "/api/projects/alpha/supplemental-reoffers/"+keys[0], wrong)
			if resp.Code != http.StatusConflict {
				t.Fatalf("unrelated sibling report yielded %d", resp.Code)
			}

			associate := fmt.Sprintf(`{"evidence_id":%q}`, evidence)
			for range 2 {
				resp = choiceRequest(s, http.MethodPost, "/api/projects/alpha/supplemental-reoffers/"+keys[0], associate)
				if resp.Code != http.StatusAccepted {
					t.Fatalf("evidence correlation %d: %s", resp.Code, resp.Body)
				}
			}
			var id string
			if err := s.db.QueryRow("SELECT assignment_job_id FROM supplemental_reoffers WHERE row_key=?", keys[0]).Scan(&id); err != nil {
				t.Fatal(err)
			}
			raw, err := scanJob(s.db.QueryRow("SELECT "+jobColumns+" FROM jobs WHERE id=?", id))
			if err != nil {
				t.Fatal(err)
			}
			if err = raw.decodeRequest(); err != nil {
				t.Fatal(err)
			}
			if raw.Agent != f.po || len(raw.Request.LocalCandidateIssueKeys) != 1 || raw.Request.Context[2].ID != evidence {
				t.Fatalf("owner received wrong scope or evidence: %+v", raw.Request)
			}
			// Ordinary evidence delivery is a separate read-only turn. It can be
			// observed independently of the reoffer's readiness decision.
			queued, err := s.claim(map[string]bool{f.worker: keepSibling})
			if err != nil || queued == nil {
				t.Fatalf("missing reoffer or ordinary evidence job: %+v, %v", queued, err)
			}
			reoffer := *queued
			if queued.Kind == "po_evidence" {
				completeBacklogStep(t, s, *queued, runtimeapi.Result{Text: "The exact worker share is useful technical evidence."})
				reoffer = claimBacklogStep(t, s, "assignment")
			}

			if reoffer.ID != id {
				t.Fatalf("wrong scheduling opportunity %s", reoffer.ID)
			}
			contract, found := runtimeapi.NativeActionContract(reoffer.Request)
			if !found || !reoffer.Request.ActionOffersPinned || len(reoffer.Request.ActionPlanKeys) != 1 ||
				reoffer.Request.ActionPlanKeys[0] != keys[0] {
				t.Fatal("fresh reoffer did not pin the one row in the native contract")
			}
			action, accepted := contract.Normalize(runtimeapi.Action{Type: "queue_work_item", PlanKey: keys[0], Recipient: technical})
			if !accepted || action.Project != initial.Project || !contract.ValidateResult(runtimeapi.Result{Actions: []runtimeapi.Action{action}}) {
				t.Fatal("wire action without redundant project does not bind to the exact approved row")
			}
			if keepSibling {
				if scenario.outcome == "invalid" {
					completeBacklogStep(t, s, reoffer, runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "queue_work_item", Project: "alpha", PlanKey: keys[1], Recipient: technical}}})
				} else if err = s.disposition(reoffer.ID, "uncertain", "unknown outcome for this isolated PO turn", 0); err != nil {
					t.Fatal(err)
				}
				var state, rowStatus string
				if err = s.db.QueryRow("SELECT status FROM tasks WHERE id=?", initial.Task).Scan(&state); err != nil || state != "assigned" {
					t.Fatalf("original parent changed: %q, %v", state, err)
				}
				if err = s.db.QueryRow("SELECT disposition FROM local_candidate_issue_rows WHERE row_key=?", keys[0]).Scan(&rowStatus); err != nil || rowStatus != "deferred" {
					t.Fatalf("defer changed: %q, %v", rowStatus, err)
				}
				sibling := claimBacklogStep(t, s, "work")
				if sibling.ID != siblingID {
					t.Fatalf("expected unchanged sibling work, got %s", sibling.ID)
				}
				started := false
				if err = s.runJob(t.Context(), fastHandoffTestRunner(func(_ context.Context, _ runtimeapi.Request) (runtimeapi.Result, error) {
					started = true
					return runtimeapi.Result{Text: "Completed independent sibling."}, nil
				}), sibling); err != nil || !started {
					t.Fatalf("independent worker did not actually start: %t, %v", started, err)
				}
				return
			}

			completeBacklogStep(t, s, reoffer, runtimeapi.Result{Text: "The exact first row is ready.", Actions: []runtimeapi.Action{
				{Type: "queue_work_item", Project: "alpha", PlanKey: keys[0], Recipient: technical},
			}})
			work := claimBacklogStep(t, s, "work")
			started := false
			if err = s.runJob(t.Context(), fastHandoffTestRunner(func(_ context.Context, req runtimeapi.Request) (runtimeapi.Result, error) {
				started = true
				if req.AgentID != technical || req.LocalCandidateSourceRoot != retained || req.Workspace == initial.Request.Workspace {
					t.Fatalf("new worker lost the exact source or clean workspace: %+v", req)
				}
				return runtimeapi.Result{Text: "Produced the first local review candidate."}, nil
			}), work); err != nil {
				t.Fatal(err)
			}
			if !started {
				t.Fatal("the independently reoffered worker never started")
			}
			var disposition, published, workID string
			if err = s.db.QueryRow("SELECT disposition,published_id,worker_job_id FROM local_candidate_issue_rows WHERE row_key=?", keys[1]).Scan(&disposition, &published, &workID); err != nil ||
				disposition != "reviewed" || published != siblingReceipt || workID != siblingID {
				t.Fatalf("reviewed sibling changed: %q, %q, %q, %v", disposition, published, workID, err)
			}
			var proposals int
			if err = s.db.QueryRow("SELECT count(*) FROM supplemental_intake_proposals").Scan(&proposals); err != nil || proposals != 1 {
				t.Fatalf("new vote was introduced: %d %v", proposals, err)
			}
		})
	}
}
