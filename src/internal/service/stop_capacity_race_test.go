package service

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"agentchat/src/internal/fixture"
	"agentchat/src/internal/runtimeapi"
)

func TestProjectStopPreservesCapacityRejectionProof(t *testing.T) {
	for _, tc := range []struct {
		name, status string
		executeErr   error
	}{
		{"proved prelaunch rejection", "pending", &runtimeapi.CapacityError{RetryAfter: time.Millisecond, Reason: "prelaunch capacity"}},
		{"ambiguous execution", "uncertain", errors.New("connection lost")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			s := openTest(t, dir)
			f := fixture.Runner{Dir: filepath.Join(dir, "fixture")}
			attempts := make(chan string, 2)
			var count atomic.Int32
			runner := runnerFuncs{recover: f.Recover, execute: func(ctx context.Context, req runtimeapi.Request) (runtimeapi.Result, error) {
				if req.Role == "worker" && req.ProjectID == "hold" {
					n := count.Add(1)
					if n <= 2 {
						attempts <- req.ID
					}
					if n == 1 {
						// No provider effect has been admitted in this fixture.
						// Return its disposition only after the actual stop.
						<-ctx.Done()
						if !errors.Is(context.Cause(ctx), runtimeapi.ErrProjectStop) {
							t.Errorf("worker context cause = %v", context.Cause(ctx))
						}
						return runtimeapi.Result{}, tc.executeErr
					}
				}
				return f.Execute(ctx, req)
			}}
			defer runTest(t, s, runner)()
			sendProjectPlanRequest(t, s, "Start project hold: wait for provider")

			var id string
			select {
			case id = <-attempts:
			case <-time.After(5 * time.Second):
				t.Fatal("held worker did not enter the provider")
			}
			waitProjectPlanCount(t, s, 1, `SELECT count(*) FROM jobs WHERE project_id='hold' AND kind='po_followup' AND status='completed' AND COALESCE(diagnostic,'')=''`)
			setProject := func(action string) {
				w := httptest.NewRecorder()
				s.Handler(nil).ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/projects/hold/"+action, nil))
				if w.Code != http.StatusOK {
					t.Fatalf("project %s returned %d: %s", action, w.Code, w.Body.String())
				}
			}
			setProject("stop")
			waitProjectPlanCount(t, s, 1, `SELECT count(*) FROM jobs WHERE id=? AND status IN ('pending','uncertain')`, id)
			var status, diagnostic string
			if err := s.db.QueryRow(`SELECT status,diagnostic FROM jobs WHERE id=?`, id).Scan(&status, &diagnostic); err != nil || status != tc.status {
				t.Fatalf("after stop: status=%q diagnostic=%q err=%v, want %q", status, diagnostic, err, tc.status)
			}
			if tc.status == "pending" && diagnostic != tc.executeErr.Error() {
				t.Fatalf("prelaunch evidence lost: %q", diagnostic)
			}

			sendProjectPlanRequest(t, s, "Start project other: keep moving")
			waitProjectPlanCount(t, s, 1, `SELECT count(*) FROM jobs WHERE project_id='other' AND kind='project_report' AND status='completed'`)
			if n := count.Load(); n != 1 {
				t.Fatalf("stopped project entered provider %d times", n)
			}
			setProject("resume")
			if tc.status == "uncertain" {
				if err := s.db.QueryRow(`SELECT status FROM jobs WHERE id=?`, id).Scan(&status); err != nil || status != "uncertain" || count.Load() != 1 {
					t.Fatalf("resumed ambiguous effect: status=%q attempts=%d err=%v", status, count.Load(), err)
				}
				return
			}
			waitProjectPlanCount(t, s, 1, `SELECT count(*) FROM jobs WHERE project_id='hold' AND kind='project_report' AND status='completed'`)
			select {
			case second := <-attempts:
				if second != id || count.Load() != 2 {
					t.Fatalf("expected one retry of %s, got %s with %d attempts", id, second, count.Load())
				}
			default:
				t.Fatal("held project completed without retrying its unadmitted effect")
			}
		})
	}
}
