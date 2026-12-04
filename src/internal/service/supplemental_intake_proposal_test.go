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
	"time"

	"agentchat/src/internal/runtimeapi"
)

func supplementalProposalFixture(t *testing.T) (fastHandoffE2E, string) {
	t.Helper()
	f := newFastHandoffE2E(t)
	t.Cleanup(func() { _ = f.s.Close() })
	grant := newID()
	if got := postBacklogIntake(f.s, grant, "/backlog alpha --snapshot\nThe appointed PO may schedule scoped local work."); got != http.StatusCreated {
		t.Fatalf("backlog grant HTTP %d", got)
	}
	err := f.s.write(func(tx *sql.Tx) error {
		var old string
		if err := tx.QueryRow("SELECT id FROM jobs WHERE task_id=? AND kind='assignment'", f.task).Scan(&old); err != nil {
			return err
		}
		po, err := getAgent(tx, f.po)
		if err != nil {
			return err
		}
		if _, _, err = f.s.bindPersistentWorkspace(tx, po, "alpha", old); err != nil {
			return err
		}
		_, err = tx.Exec("UPDATE jobs SET status='uncertain',diagnostic='prior effects unknown' WHERE id=?", old)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return f, grant
}

const proposalFixtureRows = `"issue_rows":[
	{"tracker_source":"fixture","issue_id":"SAFE-1","issue_revision":"v1","title":"First local issue","brief":"Produce the first artifact locally."},
	{"tracker_source":"fixture","issue_id":"SAFE-2","issue_revision":"v2","title":"Second local issue","brief":"Produce the second artifact locally."}]`

func supplementalProposalRequest(id, grant, source string) string {
	return fmt.Sprintf(`{"id":%q,"grant_id":%q,"text":"Prepare the scoped artifacts without editor or publication.","local_candidate":{"project_id":"alpha",%s%s}}`,
		id, grant, proposalFixtureRows, source)
}

func supplementalProposalStatus(t *testing.T, s *Service, id string) supplementalIntakeProposal {
	t.Helper()
	p, err := scanSupplementalIntake(s.db.QueryRow("SELECT "+supplementalIntakeColumns+" FROM supplemental_intake_proposals WHERE approval_id=?", id))
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestSupplementalIntakeProposalQueuesOnlyFrozenApprovedRows(t *testing.T) {
	f, grant := supplementalProposalFixture(t)
	id := newID()
	const third = `,{"tracker_source":"fixture","issue_id":"SAFE-3","issue_revision":"v3","title":"Third local issue","brief":"Produce the third artifact locally."}]`
	request := strings.Replace(supplementalProposalRequest(id, grant, ""), "}]}}", "}"+third+"}}", 1)
	secondWorker := newID()
	if _, err := f.s.db.Exec("INSERT INTO agents SELECT ?,'Second worker','worker',project_id,model,effort FROM agents WHERE id=?", secondWorker, f.worker); err != nil {
		t.Fatal(err)
	}
	path := "/api/projects/alpha/supplemental-intake-proposals"
	for _, want := range []int{http.StatusCreated, http.StatusOK} {
		response := choiceRequest(f.s, http.MethodPost, path, request)
		if response.Code != want {
			t.Fatalf("prepared proposal returned %d: %s", response.Code, response.Body)
		}
	}
	response := choiceRequest(f.s, http.MethodPost, path, strings.Replace(request, id, newID(), 1))
	if response.Code != http.StatusConflict || !strings.Contains(response.Body.String(), "already awaits") {
		t.Fatalf("duplicate unanswered scope returned %d: %s", response.Code, response.Body)
	}
	response = choiceRequest(f.s, http.MethodPost, path, strings.Replace(request, "first artifact", "other artifact", 1))
	if response.Code != http.StatusConflict {
		t.Fatalf("scope re-key returned %d: %s", response.Code, response.Body)
	}
	p := supplementalProposalStatus(t, f.s, id)
	var body, room string
	if err := f.s.db.QueryRow(`SELECT a.body,m.room_id FROM approvals a JOIN approval_deliveries d ON d.approval_id=a.id JOIN messages m ON m.id=d.message_id
		WHERE a.id=? AND a.status='pending'`, id).Scan(&body, &room); err != nil {
		t.Fatal(err)
	}
	summary, details, hasDetails := strings.Cut(body, "### Exact scope and source")
	if room != directRoom(operator, root) || !hasDetails || strings.Contains(summary, "SAFE-1") ||
		!strings.Contains(summary, "- First local issue") || !strings.Contains(summary, "- Second local issue") ||
		!strings.Contains(summary, "- Third local issue") || !strings.Contains(details, "SAFE-1 · revision v1") ||
		!strings.Contains(details, "second artifact locally") {
		t.Fatalf("operator did not receive a plain summary and exact frozen details: %q, %q", room, body)
	}
	var queued bool
	if _, err := f.s.launchReadySupplementalIntakeAfter(t.Context(), ""); err != nil {
		t.Fatal(err)
	}
	if err := f.s.db.QueryRow("SELECT EXISTS(SELECT 1 FROM jobs WHERE source_id=?)", p.intake).Scan(&queued); err != nil || queued {
		t.Fatalf("pending proposal queued execution: %v / %v", queued, err)
	}
	direct := fmt.Sprintf(`{"id":%q,"recipient":"root","text":"Bypass the card","local_candidate":{"project_id":"alpha",%s}}`, p.intake, proposalFixtureRows)
	response = choiceRequest(f.s, http.MethodPost, "/api/messages", direct)
	if response.Code != http.StatusConflict {
		t.Fatalf("reserved intake ID could be bypassed: %d / %s", response.Code, response.Body)
	}

	// A reservation arriving while the card was pending blocks just that row.
	if _, err := f.s.db.Exec("INSERT INTO project_tracked_issues VALUES('alpha','fixture','SAFE-2')"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.db.Exec("INSERT INTO project_tracked_issue_work VALUES('alpha','fixture','SAFE-2','existing',?)", f.task); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		response = choiceRequest(f.s, http.MethodPost, "/api/approvals/"+id, `{"decision":"approved","note":"Use the frozen local scope."}`)
		if response.Code != http.StatusOK {
			t.Fatalf("approval returned %d: %s", response.Code, response.Body)
		}
	}
	if got := supplementalProposalStatus(t, f.s, id).status; got != "ready" {
		t.Fatalf("approved proposal status = %q", got)
	}
	for range 2 {
		if _, err := f.s.launchReadySupplementalIntakeAfter(t.Context(), ""); err != nil {
			t.Fatal(err)
		}
	}
	response = choiceRequest(f.s, http.MethodGet, path+"/"+id, "")
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"status":"launched"`) ||
		!strings.Contains(response.Body.String(), `"disposition":"conflict","issue_id":"SAFE-2"`) {
		t.Fatalf("intake status returned %d: %s", response.Code, response.Body)
	}
	var count int
	if err := f.s.db.QueryRow(`SELECT count(*) FROM jobs WHERE source_id=? AND agent_id='root' AND kind='operator_message'`, p.intake).Scan(&count); err != nil || count != 1 {
		t.Fatalf("approved proposal generated %d Root intakes: %v", count, err)
	}
	rootTurn := claimBacklogStep(t, f.s, "operator_message")
	if rootTurn.Source != p.intake || !rootTurn.Request.LocalCandidateIntake {
		t.Fatalf("proposal escaped normal local candidate intake: %+v", rootTurn)
	}
	completeBacklogStep(t, f.s, rootTurn, runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "delegate", Project: "alpha", Title: "One local artifact"}}})
	poTurn := claimBacklogStep(t, f.s, "assignment")
	if poTurn.Agent != f.po || len(poTurn.Request.LocalCandidateIssueKeys) != 3 {
		t.Fatalf("frozen rows did not reach the existing PO: %+v", poTurn)
	}
	completeBacklogStep(t, f.s, poTurn, runtimeapi.Result{Actions: []runtimeapi.Action{
		{Type: "queue_work_item", Project: "alpha", PlanKey: poTurn.Request.LocalCandidateIssueKeys[0], Recipient: f.worker},
		{Type: "queue_work_item", Project: "alpha", PlanKey: poTurn.Request.LocalCandidateIssueKeys[2], Recipient: secondWorker},
	}})
	first := claimBacklogStep(t, f.s, "work")
	second := claimBacklogStep(t, f.s, "work")
	if first.Agent == second.Agent || first.Request.Workspace == second.Request.Workspace {
		t.Fatal("two independent rows did not get separate worker workspaces")
	}
	started := make(chan struct{}, 2)
	release := make(chan struct{})
	done := make(chan error, 2)
	for _, turn := range []job{first, second} {
		go func() {
			runner := fastHandoffTestRunner(func(ctx context.Context, req runtimeapi.Request) (runtimeapi.Result, error) {
				want := "SAFE-1"
				if req.AgentID == secondWorker {
					want = "SAFE-3"
				}
				if !req.LocalCandidateWork || len(req.Context) != 1 ||
					!strings.Contains(req.Context[0].Text, want) || strings.Contains(req.Context[0].Text, "SAFE-2") {
					return runtimeapi.Result{}, fmt.Errorf("worker context did not match %s", want)
				}
				if err := runtimeapi.StartThroughGate(ctx, func() error { return nil }); err != nil {
					return runtimeapi.Result{}, err
				}
				runtimeapi.NotifyStart(ctx)
				started <- struct{}{}
				<-release
				file := filepath.Join(req.Workspace, "candidate.txt")
				if err := os.WriteFile(file, []byte(want+" local evidence"), 0600); err != nil {
					return runtimeapi.Result{}, err
				}
				return runtimeapi.Result{
					Text:        "Local evidence prepared for " + want,
					Attachments: []runtimeapi.Attachment{{Path: file, Name: "candidate.txt", MediaType: "text/plain"}},
				}, nil
			})
			done <- f.s.runJob(t.Context(), runner, turn)
		}()
	}
	for range 2 {
		select {
		case <-started:
		case err := <-done:
			close(release)
			t.Fatalf("worker stopped before both independent starts: %v", err)
		case <-time.After(5 * time.Second):
			close(release)
			t.Fatal("both independent workers did not overlap at the runtime start gate")
		}
	}
	close(release)
	for range 2 {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	for range 2 {
		review := claimBacklogStep(t, f.s, "review")
		var worker string
		if err := f.s.db.QueryRow("SELECT sender FROM messages WHERE id=?", review.Source).Scan(&worker); err != nil {
			t.Fatal(err)
		}
		completeBacklogStep(t, f.s, review, runtimeapi.Result{Actions: []runtimeapi.Action{
			{Type: "accept_result", Recipient: worker}, {Type: "report", Body: "Verified the local result."},
		}})
		relay, err := f.s.claim(map[string]bool{f.po: true})
		if err != nil || relay == nil || relay.Kind != "project_report" {
			t.Fatalf("no accepted result relay: %v, %v", relay, err)
		}
		completeBacklogStep(t, f.s, *relay, runtimeapi.Result{Text: "The local result is attached."})
	}
	downloads, err := querySlice(f.s.db, `SELECT item.issue_id, link.attachment_id
		FROM local_candidate_issue_rows item JOIN jobs relay ON relay.source_id=item.published_id
		JOIN project_report_deliveries delivery ON delivery.relay_job_id=relay.id AND relay.kind='project_report'
		JOIN message_attachments link ON link.message_id=delivery.message_id
		WHERE item.origin_id=? ORDER BY item.ordinal`, func(row *sql.Rows) ([2]string, error) {
		var d [2]string
		err := row.Scan(&d[0], &d[1])
		return d, err
	}, p.intake)
	if err != nil || len(downloads) != 2 || downloads[0][0] != "SAFE-1" || downloads[1][0] != "SAFE-3" {
		t.Fatalf("two accepted outputs were not delivered: %v, %v", downloads, err)
	}
	for _, download := range downloads {
		response := choiceRequest(f.s, http.MethodGet, "/api/attachments/"+download[1], "")
		if response.Code != http.StatusOK || response.Body.String() != download[0]+" local evidence" {
			t.Fatalf("attachment for %s returned %d: %s", download[0], response.Code, response.Body)
		}
	}
}

func TestSupplementalIntakeProposalDenialAndStalenessDoNotQueue(t *testing.T) {
	for _, scenario := range []string{"denied", "stale after approval", "changed workspace", "unavailable source"} {
		t.Run(scenario, func(t *testing.T) {
			f, grant := supplementalProposalFixture(t)
			id := newID()
			var source string
			if scenario == "unavailable source" {
				source = fmt.Sprintf(`,"source":{"source_root":%q,"source_revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","source_paths":["Assets"]}`, t.TempDir()+"/missing")
			}
			response := choiceRequest(f.s, http.MethodPost, "/api/projects/alpha/supplemental-intake-proposals", supplementalProposalRequest(id, grant, source))
			if response.Code != http.StatusCreated {
				t.Fatalf("pending proposal returned %d: %s", response.Code, response.Body)
			}
			want, decision, reason := "denied", "denied", ""
			if scenario != "denied" {
				want, decision = "blocked", "approved"
			}
			if scenario == "changed workspace" {
				reason = "pinned project-owner workspace fence changed"
				p := supplementalProposalStatus(t, f.s, id)
				if _, err := f.s.db.Exec("UPDATE persistent_workspace_jobs SET path=? WHERE job_id=?", p.fencePath+"-moved", p.fence); err != nil {
					t.Fatal(err)
				}
			}
			response = choiceRequest(f.s, http.MethodPost, "/api/approvals/"+id, fmt.Sprintf(`{"decision":%q}`, decision))
			if response.Code != http.StatusOK {
				t.Fatalf("decision returned %d: %s", response.Code, response.Body)
			}
			switch scenario {
			case "stale after approval":
				reason = "pinned project goal is no longer active at the proposed revision"
				_, err := f.s.db.Exec("UPDATE project_goal_revisions SET revision=? WHERE project_id='alpha'", newID())
				if err != nil {
					t.Fatal(err)
				}
			case "unavailable source":
				reason = "choose the real local checkout path"
			}
			if _, err := f.s.launchReadySupplementalIntakeAfter(t.Context(), ""); err != nil {
				t.Fatal(err)
			}
			p := supplementalProposalStatus(t, f.s, id)
			if p.status != want || !strings.Contains(p.reason, reason) {
				t.Fatalf("status %q (%q), want %q (%q)", p.status, p.reason, want, reason)
			}
			var count int
			if err := f.s.db.QueryRow("SELECT count(*) FROM jobs WHERE source_id=?", p.intake).Scan(&count); err != nil || count != 0 {
				t.Fatalf("unexpected intake after %s: %d / %v", scenario, count, err)
			}
		})
	}
}

func TestApprovedSupplementalIntakeRecoversAfterRestartOnce(t *testing.T) {
	f, grant := supplementalProposalFixture(t)
	id := newID()
	response := choiceRequest(f.s, http.MethodPost, "/api/projects/alpha/supplemental-intake-proposals", supplementalProposalRequest(id, "", ""))
	if response.Code != http.StatusCreated {
		t.Fatalf("pending proposal returned %d: %s", response.Code, response.Body)
	}
	response = choiceRequest(f.s, http.MethodPost, "/api/approvals/"+id, `{"decision":"approved"}`)
	if response.Code != http.StatusOK {
		t.Fatalf("decision returned %d: %s", response.Code, response.Body)
	}
	stored := supplementalProposalStatus(t, f.s, id)
	if stored.status != "ready" || stored.grant != grant {
		t.Fatal(stored.status)
	}
	opts := f.s.opts
	if err := f.s.Close(); err != nil {
		t.Fatal(err)
	}
	restored, err := Open(opts)
	if err != nil {
		t.Fatal(err)
	}
	defer restored.Close()
	done := make(chan error, 2)
	for range 2 {
		go func() { _, err := restored.launchReadySupplementalIntakeAfter(t.Context(), ""); done <- err }()
	}
	for range 2 {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	after := supplementalProposalStatus(t, restored, id)
	var jobs int
	if err := restored.db.QueryRow("SELECT count(*) FROM jobs WHERE source_id=?", stored.intake).Scan(&jobs); err != nil {
		t.Fatal(err)
	}
	if after.status != "launched" || stored.intake != after.intake || jobs != 1 {
		t.Fatalf("restart lost or repeated the approval: %+v, jobs %d", after, jobs)
	}
}

func TestSupplementalIntakeSourceFailureDoesNotGateOtherApproval(t *testing.T) {
	f, grant := supplementalProposalFixture(t)
	first := "11111111-1111-4111-8111-111111111111"
	second := "22222222-2222-4222-8222-222222222222"
	badSource := fmt.Sprintf(`,"source":{"source_root":%q,"source_revision":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","source_paths":["Assets"]}`, t.TempDir()+"/missing")
	requests := []struct{ id, packet string }{
		{first, supplementalProposalRequest(first, grant, badSource)},
		{second, strings.ReplaceAll(supplementalProposalRequest(second, grant, ""), "SAFE-", "OTHER-")},
	}
	for _, request := range requests {
		response := choiceRequest(f.s, http.MethodPost, "/api/projects/alpha/supplemental-intake-proposals", request.packet)
		if response.Code != http.StatusCreated {
			t.Fatalf("proposal returned %d: %s", response.Code, response.Body)
		}
		if response := choiceRequest(f.s, http.MethodPost, "/api/approvals/"+request.id, `{"decision":"approved"}`); response.Code != http.StatusOK {
			t.Fatalf("approval returned %d: %s", response.Code, response.Body)
		}
	}
	cursor, err := f.s.launchReadySupplementalIntakeAfter(t.Context(), "")
	if err != nil || cursor != first {
		t.Fatalf("first approved proposal: %s / %v", cursor, err)
	}
	cursor, err = f.s.launchReadySupplementalIntakeAfter(t.Context(), cursor)
	if err != nil || cursor != second {
		t.Fatalf("second approved proposal: %s / %v", cursor, err)
	}
	blocked := supplementalProposalStatus(t, f.s, first)
	launched := supplementalProposalStatus(t, f.s, second)
	if blocked.status != "blocked" || !strings.Contains(blocked.reason, "real local checkout") || launched.status != "launched" {
		t.Fatalf("source failure was hidden or blocked independent approval: %q %q %q", blocked.status, blocked.reason, launched.status)
	}
}
