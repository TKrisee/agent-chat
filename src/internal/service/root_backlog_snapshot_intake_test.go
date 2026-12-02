package service

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"agentchat/src/internal/runtimeapi"
)

func recordRootBacklogGrant(tx *sql.Tx, source, text string) error {
	intake, err := parseRootBacklogIntake(text)
	if err != nil {
		return err
	}
	return intake.recordGrant(tx, source)
}

func TestSnapshotIntakeWakesOnlyPinnedPO(t *testing.T) {
	s, original, po, _ := continuationFixture(t)
	defer s.Close()
	const scope = "Plan the verified issue snapshot."
	const command = "/backlog alpha --snapshot\n" + scope
	origin := newID()
	handler := s.Handler(nil)
	post := func(path, contentType, body, originHeader string) int {
		t.Helper()
		r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		r.Header.Set("Content-Type", contentType)
		if originHeader != "" {
			r.Header.Set("Origin", originHeader)
		}
		reply := httptest.NewRecorder()
		handler.ServeHTTP(reply, r)
		return reply.Code
	}
	form := url.Values{
		"id": {newID()}, "source_project": {"fixture"}, "pagination_complete": {"true"},
		"issue_id": {"INL-123"}, "revision": {"r1"}, "title": {"Inspect"}, "status": {"Backlog"},
		"state_type": {"backlog"}, "description": {"Check only."},
	}
	const endpoint = "/api/projects/alpha/backlog-snapshot"
	upload := func() int { return post(endpoint, "application/x-www-form-urlencoded", form.Encode(), "") }
	if got := upload(); got != http.StatusConflict {
		t.Fatalf("snapshot without a grant: %d", got)
	}
	if got := postBacklogIntake(s, origin, command); got != http.StatusConflict {
		t.Fatalf("grant without active goal: %d", got)
	}
	setBacklogGoal(t, s)
	if got := post("/api/messages", "application/json", fmt.Sprintf(`{"id":%q,"recipient":"root","text":%q}`, origin, command), "https://other.invalid"); got != http.StatusForbidden {
		t.Fatalf("cross-origin grant: %d", got)
	}
	if got := post("/api/messages", "application/json", fmt.Sprintf(`{"id":%q,"recipient":%q,"text":%q}`, origin, po, command), ""); got != http.StatusBadRequest {
		t.Fatalf("snapshot grant outside Root chat: %d", got)
	}
	for _, invalid := range []string{
		"/backlog alpha --snapshot",
		"/backlog alpha --snapshot typo\n" + scope,
		"/backlog alpha --snapsho\n" + scope,
	} {
		if got := postBacklogIntake(s, origin, invalid); got != http.StatusBadRequest {
			t.Fatalf("malformed grant receipt: %d", got)
		}
	}
	if got := postBacklogIntake(s, origin, command); got != http.StatusCreated {
		t.Fatalf("grant receipt: %d", got)
	}
	if got := postBacklogIntake(s, origin, command); got != http.StatusOK {
		t.Fatalf("idempotent grant retry: %d", got)
	}
	if got := postBacklogIntake(s, newID(), command); got != http.StatusConflict {
		t.Fatalf("new grant ID for same goal: %d", got)
	}
	var grants, acknowledgments, jobs, parents int
	if err := s.db.QueryRow(`SELECT
		(SELECT count(*) FROM authorized_root_backlog_intakes WHERE origin_id=? AND po_id=? AND scope=?),
		(SELECT count(*) FROM messages WHERE sender='service' AND room_id='dm:operator:root' AND text LIKE 'Backlog snapshot authorized.%'),
		(SELECT count(*) FROM jobs WHERE source_id=?),
		(SELECT count(*) FROM tasks)`, origin, po, scope, origin).Scan(&grants, &acknowledgments, &jobs, &parents); err != nil ||
		grants != 1 || acknowledgments != 1 || jobs != 0 || parents != 1 {
		t.Fatalf("grant=%d acknowledgment=%d jobs=%d parents=%d err=%v", grants, acknowledgments, jobs, parents, err)
	}

	started := make(chan runtimeapi.Request, 1)
	stop := runTest(t, s, fastHandoffTestRunner(func(_ context.Context, req runtimeapi.Request) (runtimeapi.Result, error) {
		started <- req
		return runtimeapi.Result{Actions: []runtimeapi.Action{{
			Type: "plan_backlog_issue", BacklogIssueID: "INL-123", BacklogIssueRevision: "r1",
			BacklogDisposition: "blocked", Body: "Needs an operator input.",
		}}}, nil
	}))
	defer stop()
	for range 2 {
		if got := upload(); got != http.StatusAccepted {
			t.Fatalf("upload or exact retry: %d", got)
		}
	}
	select {
	case req := <-started:
		if req.Kind != runtimeapi.BacklogPlanKind || req.AgentID != po ||
			req.BacklogPlan == nil || len(req.BacklogPlan.Issues) != 1 {
			t.Fatalf("wrong planning target: %s %s", req.Kind, req.AgentID)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("snapshot did not wake PO planning")
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		var plans, attempts, rootJobs, assignments, originalTasks, totalTasks int
		var planStatus string
		err := s.db.QueryRow(`SELECT
			(SELECT count(*) FROM jobs WHERE kind='po_backlog_plan'),
			(SELECT count(*) FROM job_attempt_timing a JOIN jobs j ON j.id=a.job_id WHERE j.kind='po_backlog_plan' AND a.settled_at IS NOT NULL),
			(SELECT count(*) FROM jobs WHERE agent_id='root'),
			(SELECT count(*) FROM jobs WHERE kind='assignment'),
			(SELECT count(*) FROM tasks WHERE id=? AND status='assigned'),
			(SELECT count(*) FROM tasks),
			COALESCE((SELECT status FROM jobs WHERE kind='po_backlog_plan'),'')`, original).Scan(&plans, &attempts, &rootJobs, &assignments, &originalTasks, &totalTasks, &planStatus)
		if err != nil {
			t.Fatal(err)
		}
		if attempts == 1 || time.Now().After(deadline) {
			if plans != 1 || attempts != 1 || rootJobs != 0 || assignments != 1 || originalTasks != 1 || totalTasks != 2 || planStatus != "completed" {
				t.Fatalf("plans=%d attempts=%d root jobs=%d assignments=%d original=%d tasks=%d plan status=%q", plans, attempts, rootJobs, assignments, originalTasks, totalTasks, planStatus)
			}
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
}
