//go:build darwin || linux

package service

import (
	"agentchat/src/internal/runtimeapi"
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestOperatorReferenceContinuationThroughScheduler(t *testing.T) {
	f := newFastHandoffE2E(t)
	defer f.s.Close()
	rootPath, e := filepath.EvalSymlinks(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	ids := []string{newID(), newID()}
	bodies := [][]byte{[]byte("first authorized"), []byte("second authorized")}
	if e = f.s.write(func(tx *sql.Tx) error {
		if _, e := tx.Exec(`INSERT INTO project_workspace_roots VALUES('alpha',?)`, rootPath); e != nil {
			return e
		}
		if _, e := tx.Exec(`DELETE FROM jobs WHERE source_id=? AND kind='assignment'`, f.priorAssignment); e != nil {
			return e
		}
		origin := newID()
		if e := addMessage(tx, origin, operator, root, "operator", "private evidence", "", ""); e != nil {
			return e
		}
		for i := range ids {
			if _, e := tx.Exec(`INSERT INTO attachments VALUES(?,?,?,'text/plain',?)`, ids[i], origin, fmt.Sprintf("fixture-%d", i), bodies[i]); e != nil {
				return e
			}
		}
		return nil
	}); e != nil {
		t.Fatal(e)
	}
	for _, id := range ids {
		form := url.Values{"id": {newID()}, "attachment": {id}}
		r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(form.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.SetPathValue("id", f.task)
		w := httptest.NewRecorder()
		f.s.shareOperatorTaskReference(w, r)
		if w.Code != http.StatusAccepted {
			t.Fatalf("share: %d %s", w.Code, w.Body.String())
		}
	}
	if e = f.s.write(func(tx *sql.Tx) error {
		po, e := getAgent(tx, f.po)
		if e != nil {
			return e
		}
		return f.s.enqueue(tx, po, "alpha", f.task, f.priorAssignment, "assignment", "Review fixture")
	}); e != nil {
		t.Fatal(e)
	}
	var started atomic.Int32
	var secondQueued, thirdQueued atomic.Bool
	var firstJob, secondJob string
	reviewed := func(workID string) bool {
		if workID == "" {
			return false
		}
		var n int
		err := f.s.db.QueryRow(`SELECT count(*) FROM jobs w JOIN tasks child ON child.id=w.task_id AND child.status='completed' JOIN jobs r ON r.task_id=child.id AND r.kind='review' AND r.status='completed' AND COALESCE(r.diagnostic,'')='' JOIN messages receipt ON receipt.id=r.source_id AND receipt.task_id=child.id AND receipt.sender=w.agent_id AND receipt.role='worker' WHERE w.id=? AND w.kind='work' AND w.status='completed'`, workID).Scan(&n)
		return err == nil && n == 1
	}
	runner := fastHandoffTestRunner(func(ctx context.Context, req runtimeapi.Request) (runtimeapi.Result, error) {
		switch req.Kind {
		case "assignment":
			return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "queue_work_item", Project: "alpha", Recipient: f.worker, Title: "first selected reference", Body: "Inspect first", ReferenceIDs: []string{ids[0]}}}}, nil
		case "work":
			if err := runtimeapi.StartThroughGate(ctx, func() error { return nil }); err != nil {
				return runtimeapi.Result{}, err
			}
			runtimeapi.NotifyStart(ctx)
			n := started.Load() + 1
			if n == 1 {
				firstJob = req.ID
			}
			if n == 2 {
				secondJob = req.ID
			}
			want := 1
			if n >= 2 {
				want = 2
			}
			if n > 3 {
				return runtimeapi.Result{}, fmt.Errorf("unexpected worker replay")
			}
			found := map[string]bool{}
			for _, m := range req.Context {
				for _, a := range m.Attachments {
					for i, id := range ids {
						if a.ID == id {
							b, e := os.ReadFile(a.Path)
							if e != nil || string(b) != string(bodies[i]) {
								return runtimeapi.Result{}, fmt.Errorf("bad staged reference %d: %v", i, e)
							}
							found[id] = true
						}
					}
				}
			}
			if len(found) != want {
				return runtimeapi.Result{}, fmt.Errorf("start %d refs=%d", n, len(found))
			}
			started.Store(n)
			return runtimeapi.Result{Text: "completed fixture"}, nil
		case "review":
			return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "accept_result", Recipient: f.worker}, {Type: "report", Body: "Reviewed fixture."}}}, nil
		case "po_followup":
			if started.Load() == 1 && reviewed(firstJob) && secondQueued.CompareAndSwap(false, true) {
				return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "queue_work_item", Project: "alpha", Recipient: f.worker, Title: "reused continuation", Body: "Inspect both", ReferenceIDs: []string{ids[1]}, ReuseWorkspaceJob: firstJob}}}, nil
			}
			if started.Load() == 2 && reviewed(secondJob) && thirdQueued.CompareAndSwap(false, true) {
				return runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "queue_work_item", Project: "alpha", Recipient: f.worker, Title: "third retained continuation", Body: "Inspect both again", ReuseWorkspaceJob: secondJob}}}, nil
			}
			return runtimeapi.Result{Text: "done"}, nil
		default:
			return runtimeapi.Result{Text: "done"}, nil
		}
	})
	stop := runTest(t, f.s, runner)
	defer stop()
	until := time.Now().Add(15 * time.Second)
	for started.Load() < 3 {
		if time.Now().After(until) {
			rows, _ := f.s.db.Query(`SELECT kind,status,COALESCE(diagnostic,'') FROM jobs ORDER BY rowid`)
			if rows != nil {
				for rows.Next() {
					var k, s, d string
					_ = rows.Scan(&k, &s, &d)
					t.Log(k, s, d)
				}
				rows.Close()
			}
			t.Fatal("continuation did not start")
		}
		time.Sleep(20 * time.Millisecond)
	}
}
