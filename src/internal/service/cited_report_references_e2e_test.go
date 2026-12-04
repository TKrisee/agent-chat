package service

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

func TestCitedAcceptedReportOffersOnlyEligibleMetadataAndStagesSelection(t *testing.T) {
	exerciseCitedAcceptedReport(t, "")
}

func TestLocalCandidateStartsAndDeliversWhileOldPOWorkspaceRemainsFenced(t *testing.T) {
	exerciseCitedAcceptedReport(t, "files")
}

func TestLocalCandidateWithoutFilesPreservesBlockedOutcome(t *testing.T) {
	exerciseCitedAcceptedReport(t, "no-files")
}

func TestAcceptedFeedbackFreshAndRecovered(t *testing.T) {
	for _, mode := range []string{"feedback-fresh", "feedback-recovery", "feedback-already-settled", "feedback-foreign-file", "feedback-reference-correction", "feedback-reference-after-upgrade", "feedback-local-provider", "feedback-schema-recovery"} {
		t.Run(mode, func(t *testing.T) { exerciseCitedAcceptedReport(t, mode) })
	}
}

func exerciseCitedAcceptedReport(t *testing.T, localCandidate string) {
	t.Helper()
	f := newFastHandoffE2E(t)
	defer f.s.Close()

	assign := func(title, body string) job {
		t.Helper()
		if got := postBacklogIntake(f.s, newID(), body); got != http.StatusCreated {
			t.Fatalf("assignment ingress: HTTP %d", got)
		}
		rootTurn, err := f.s.claim(map[string]bool{f.po: true, f.worker: true})
		if err != nil || rootTurn == nil || rootTurn.Kind != "operator_message" {
			t.Fatalf("Root assignment turn unavailable: %v", err)
		}
		completeBacklogStep(t, f.s, *rootTurn, runtimeapi.Result{Actions: []runtimeapi.Action{
			{Type: "delegate", Project: "alpha", Title: title, Body: body},
		}})
		for range 6 {
			next, err := f.s.claim(map[string]bool{root: true, f.worker: true})
			if err != nil || next == nil {
				t.Fatalf("PO assignment turn unavailable: %v", err)
			}
			if next.Kind == "assignment" {
				return *next
			}
			if next.Kind != "po_followup" {
				t.Fatalf("unexpected PO job before assignment: %s", next.Kind)
			}
			completeBacklogStep(t, f.s, *next, runtimeapi.Result{Text: "Keep existing receipts available."})
		}
		t.Fatal("PO assignment did not arrive")
		return job{}
	}

	old := assign("Historical work", "Produce two isolated evidence files for prior work.")
	actions := []runtimeapi.Action{
		{Type: "queue_work_item", Project: "alpha", Recipient: f.worker, Title: "Earlier measurement", Body: "Return one measured evidence file."},
		{Type: "queue_work_item", Project: "alpha", Recipient: f.worker, Title: "Unrelated measurement", Body: "Return another independently measured file."},
	}
	if localCandidate == "feedback-fresh" {
		actions = append(actions, runtimeapi.Action{Type: "queue_work_item", Project: "alpha", Recipient: f.worker, Title: "Follow-on evidence",
			Body: "Prepare a follow-on evidence file.", DependsOn: []string{"Unrelated measurement"}})
	}
	completeBacklogStep(t, f.s, old, runtimeapi.Result{Actions: actions})

	accepted := func(fileName, content, summary, title string) (string, string, string, string) {
		t.Helper()
		work, err := f.s.claim(map[string]bool{f.po: true, root: true})
		if err != nil || work == nil || work.Kind != "work" || work.Agent != f.worker {
			t.Fatalf("worker claim unavailable: %v", err)
		}
		runner := fastHandoffTestRunner(func(ctx context.Context, req runtimeapi.Request) (runtimeapi.Result, error) {
			if err := runtimeapi.StartThroughGate(ctx, func() error { return nil }); err != nil {
				return runtimeapi.Result{}, err
			}
			runtimeapi.NotifyStart(ctx)
			path := filepath.Join(req.Workspace, fileName)
			if err := os.WriteFile(path, []byte(content), 0600); err != nil {
				return runtimeapi.Result{}, err
			}
			mediaType := "text/plain"
			if filepath.Ext(fileName) == ".png" {
				mediaType = "image/png"
			}
			return runtimeapi.Result{Text: "Measured the fixture.", Attachments: []runtimeapi.Attachment{
				{Path: path, Name: fileName, MediaType: mediaType},
			}}, nil
		})
		if err := f.s.runJob(context.Background(), runner, *work); err != nil {
			t.Fatal(err)
		}
		for range 6 {
			review, err := f.s.claim(map[string]bool{f.worker: true, root: true})
			if err != nil || review == nil {
				t.Fatalf("worker review unavailable: %v", err)
			}
			if review.Kind == "po_followup" {
				completeBacklogStep(t, f.s, *review, runtimeapi.Result{Text: "Wait for exact worker review."})
				continue
			}
			if review.Kind != "review" || review.Task != work.Task {
				t.Fatalf("unexpected review: %s for %s", review.Kind, review.Task)
			}
			completeBacklogStep(t, f.s, *review, runtimeapi.Result{Actions: []runtimeapi.Action{
				{Type: "accept_result", Recipient: f.worker},
				{Type: "report", Body: summary, Title: title},
			}})
			var report, file string
			if err := f.s.db.QueryRow(`SELECT a.message_id,link.attachment_id
				FROM accepted_task_reports a JOIN message_attachments link ON link.message_id=a.message_id
				WHERE a.task_id=? AND a.job_id=?`, work.Task, review.ID).Scan(&report, &file); err != nil {
				t.Fatal(err)
			}
			return report, file, review.Source, work.Task
		}
		t.Fatal("PO review did not arrive")
		return "", "", "", ""
	}

	if strings.HasPrefix(localCandidate, "feedback-") {
		exerciseAcceptedFeedback(t, f, localCandidate, old, accepted)
		return
	}

	const proof = "byte-identical fixture evidence from reviewed worker"
	const historicalSummary = "private historical acceptance prose outside the new assignment"
	selectedReport, file, receipt, oldChild := accepted("evidence.txt", proof, historicalSummary, "")
	unmentioned, unrelatedFile, _, _ := accepted("unrelated.txt", "unrelated file bytes", "Unrelated acceptance.", "")
	if localCandidate != "" {
		exerciseLocalCandidateLifecycle(t, f, selectedReport, file, proof, localCandidate == "files")
		return
	}
	reportOnlyFile := newID()
	if err := f.s.write(func(tx *sql.Tx) error {
		// A file linked only to the PO report is outside the reviewed-worker ACL.
		if _, err := tx.Exec("INSERT INTO attachments(id,message_id,name,media_type,content) VALUES(?,?,'report-only.txt','text/plain',?)",
			reportOnlyFile, selectedReport, []byte("not shared by the reviewed worker")); err != nil {
			return err
		}
		// A project-group citation is visible but is not the pinned assignment.
		return addMessage(tx, newID(), f.po, groupPrefix+"alpha", "po", "Unrelated receipt "+unmentioned, "alpha", "")
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.s.write(func(tx *sql.Tx) error {
		pinned, offer, err := candidateReportEvidence(tx, "alpha", f.po, []string{selectedReport})
		if err != nil {
			return err
		}
		if len(pinned) != 1 || pinned[0] != file || !strings.Contains(offer, historicalSummary) ||
			strings.Contains(offer, unrelatedFile) || strings.Contains(offer, reportOnlyFile) || strings.Contains(offer, proof) {
			return fmt.Errorf("incorrect exact evidence scope: refs=%v offer=%q", pinned, offer)
		}
		for _, invalid := range [][]string{{receipt}, {selectedReport, selectedReport}} {
			if _, err := candidateReportReferences(tx, "alpha", f.po, invalid); err == nil {
				return fmt.Errorf("invalid report selection accepted: %v", invalid)
			}
		}
		if _, err := candidateReportReferences(tx, "another-project", f.po, []string{selectedReport}); err == nil {
			return fmt.Errorf("cross-project evidence offered")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// Operator briefs commonly cite jobs, tasks, and workers before a report.
	otherIDs := make([]string, 10)
	for i := range otherIDs {
		otherIDs[i] = newID()
	}
	assignment := assign("New work using an exact historical receipt",
		"Existing jobs and owners: "+strings.Join(otherIDs, ", ")+
			". Use accepted project report "+selectedReport+" if useful. Also check nonexistent report "+newID()+".")
	if assignment.Task == old.Task || assignment.Task == oldChild {
		t.Fatal("new assignment did not establish cross-parent evidence discovery")
	}
	for _, want := range []string{selectedReport, receipt, file, `name="evidence.txt"`, fmt.Sprintf("bytes=%d", len(proof))} {
		if !strings.Contains(assignment.Request.Instructions, want) {
			t.Fatalf("eligible metadata lacks %q", want)
		}
	}
	for _, absent := range []string{proof, historicalSummary, reportOnlyFile, unrelatedFile} {
		if strings.Contains(assignment.Request.Instructions, absent) {
			t.Fatalf("unexpected unauthorized guidance: %q", absent)
		}
	}
	for _, m := range assignment.Request.Context {
		if m.ID == selectedReport || m.ID == receipt {
			t.Fatal("historical private report or receipt was automatically placed in the PO context")
		}
	}
	waitProjectPlanCount(t, f.s, 0, "SELECT count(*) FROM worker_reference_inputs WHERE attachment_id=?", file)
	completeBacklogStep(t, f.s, assignment, runtimeapi.Result{Actions: []runtimeapi.Action{
		{Type: "queue_work_item", Project: "alpha", Recipient: f.worker, Title: "Use selected evidence", Body: "Read the authorized file.", ReferenceIDs: []string{file}},
	}})
	work, err := f.s.claim(map[string]bool{f.po: true, root: true})
	if err != nil || work == nil || work.Kind != "work" || work.Task == oldChild {
		t.Fatalf("selected reference did not dispatch to a new child: %v", err)
	}
	verified := false
	runner := fastHandoffTestRunner(func(ctx context.Context, req runtimeapi.Request) (runtimeapi.Result, error) {
		if err := runtimeapi.StartThroughGate(ctx, func() error { return nil }); err != nil {
			return runtimeapi.Result{}, err
		}
		runtimeapi.NotifyStart(ctx)
		for _, m := range req.Context {
			for _, ref := range m.Attachments {
				if ref.ID == unrelatedFile || ref.ID == reportOnlyFile {
					return runtimeapi.Result{}, fmt.Errorf("unselected attachment exposed")
				}
				if m.ID == work.Source && ref.ID == file {
					bytes, err := os.ReadFile(ref.Path)
					if err != nil || string(bytes) != proof || !validWorkerReferencePath(ref.Path, f.s.dir, req.ID, file) {
						return runtimeapi.Result{}, fmt.Errorf("selected file was not staged exactly: %v", err)
					}
					verified = true
				}
			}
		}
		return runtimeapi.Result{Text: "Read the exact selected attachment."}, nil
	})
	if err := f.s.runJob(context.Background(), runner, *work); err != nil || !verified {
		t.Fatalf("worker did not read selected bytes: %v", err)
	}
	waitProjectPlanCount(t, f.s, 1, "SELECT count(*) FROM worker_reference_inputs WHERE source_id=? AND attachment_id=?", work.Source, file)
}
