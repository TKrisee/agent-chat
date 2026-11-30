package service

import (
	"database/sql"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestBacklogSnapshotHTTPIdempotencyAndStaleAuthority(t *testing.T) {
	for _, stale := range []string{"none", "goal", "po", "parent_status", "retired_po"} {
		t.Run(stale, func(t *testing.T) {
			f := newFastHandoffE2E(t)
			defer f.s.Close()
			if err := f.s.write(func(tx *sql.Tx) error {
				if _, e := tx.Exec(`UPDATE messages SET text=? WHERE id=?`, testBacklogIntake, f.priorOrigin); e != nil {
					return e
				}
				return recordRootBacklogGrant(tx, f.priorOrigin, testBacklogIntake)
			}); err != nil {
				t.Fatal(err)
			}
			id := newID()
			form := url.Values{"id": {id}, "source_project": {"fixture-project"}, "pagination_complete": {"true"}, "issue_id": {"INL-9001"}, "revision": {"r1"}, "title": {"Fixture"}, "status": {"Backlog"}, "state_type": {"unstarted"}, "description": {"Exact scope."}}
			post := func(values url.Values) int {
				r := httptest.NewRequest(http.MethodPost, "/api/projects/alpha/backlog-snapshot", strings.NewReader(values.Encode()))
				r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
				w := httptest.NewRecorder()
				f.s.Handler(nil).ServeHTTP(w, r)
				return w.Code
			}
			if got := post(form); got != http.StatusAccepted {
				t.Fatalf("initial status %d", got)
			}
			if got := post(form); got != http.StatusAccepted {
				t.Fatalf("retry status %d", got)
			}
			form.Set("description", "Different scope.")
			if got := post(form); got != http.StatusConflict {
				t.Fatalf("changed retry status %d", got)
			}
			var turns int
			if err := f.s.db.QueryRow(`SELECT count(*) FROM backlog_plan_turns WHERE snapshot_id=?`, id).Scan(&turns); err != nil || turns != 1 {
				t.Fatalf("turns=%d err=%v", turns, err)
			}
			if stale == "goal" {
				if _, err := f.s.db.Exec(`UPDATE project_goal_revisions SET revision=? WHERE project_id='alpha'`, newID()); err != nil {
					t.Fatal(err)
				}
			}
			if stale == "po" {
				if _, err := f.s.db.Exec(`UPDATE projects SET po_id='root' WHERE id='alpha'`); err != nil {
					t.Fatal(err)
				}
			}
			if stale == "parent_status" {
				if _, err := f.s.db.Exec(`UPDATE tasks SET status='blocked' WHERE id=(SELECT parent_id FROM backlog_snapshots WHERE id=?)`, id); err != nil {
					t.Fatal(err)
				}
			}
			if stale == "retired_po" {
				if _, err := f.s.db.Exec(`INSERT INTO project_team_resets(request_id,project_id,old_po_id,new_po_id,operator_seq) VALUES(?,'alpha',?,?,0)`, f.priorOrigin, f.po, f.po); err != nil {
					t.Fatal(err)
				}
				if _, err := f.s.db.Exec(`INSERT INTO project_team_retired(reset_id,kind,id) VALUES(?,'agent',?)`, f.priorOrigin, f.po); err != nil {
					t.Fatal(err)
				}
			}

			if err := f.s.write(func(tx *sql.Tx) error {
				ok, e := backlogSnapshotCurrent(tx, id)
				if e != nil {
					return e
				}
				if ok != (stale == "none") {
					t.Fatalf("stale=%s current=%v", stale, ok)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if err := f.s.reconcileFencedParentOutcomes(); err != nil {
				t.Fatal(err)
			}
			if err := f.s.db.QueryRow(`SELECT count(*) FROM backlog_plan_turns WHERE snapshot_id=?`, id).Scan(&turns); err != nil || turns != 1 {
				t.Fatalf("restart duplicated plan: %d %v", turns, err)
			}
		})
	}
}

func TestBacklogAdmissionIsolatesUncertainWorkerAndReleasesDependency(t *testing.T) {
	f := newFastHandoffE2E(t)
	defer f.s.Close()
	second, third := newID(), newID()
	if err := f.s.write(func(tx *sql.Tx) error {
		for _, a := range []struct{ id, name string }{{second, "Second"}, {third, "Third"}} {
			if _, e := tx.Exec(`INSERT INTO agents VALUES(?,?,'worker','alpha','model','medium')`, a.id, a.name); e != nil {
				return e
			}
		}
		if _, e := tx.Exec(`UPDATE messages SET text=? WHERE id=?`, testBacklogIntake, f.priorOrigin); e != nil {
			return e
		}
		return recordRootBacklogGrant(tx, f.priorOrigin, testBacklogIntake)
	}); err != nil {
		t.Fatal(err)
	}
	id := newID()
	form := url.Values{"id": {id}, "source_project": {"fixture"}, "pagination_complete": {"true"}}
	for _, issue := range []string{"INL-9001", "INL-9002", "INL-9003"} {
		for k, v := range map[string]string{"issue_id": issue, "revision": "r1", "title": "Fixture", "status": "Backlog", "state_type": "unstarted", "description": "Scoped"} {
			form.Add(k, v)
		}
	}
	r := httptest.NewRequest(http.MethodPost, "/api/projects/alpha/backlog-snapshot", strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	f.s.Handler(nil).ServeHTTP(w, r)
	if w.Code != 202 {
		t.Fatalf("snapshot %d %s", w.Code, w.Body.String())
	}
	err := f.s.write(func(tx *sql.Tx) error {
		if _, e := tx.Exec(`UPDATE jobs SET status='completed' WHERE source_id IN (SELECT source_id FROM backlog_plan_turns WHERE snapshot_id=?)`, id); e != nil {
			return e
		}
		source, child := newID(), newID()
		if _, e := tx.Exec(`INSERT INTO tasks VALUES(?,'alpha','uncertain work','queued',?)`, child, f.worker); e != nil {
			return e
		}
		if e := addMessage(tx, source, f.po, f.worker, "po", "prior", "alpha", child); e != nil {
			return e
		}
		if _, e := tx.Exec(`INSERT INTO jobs(id,agent_id,project_id,task_id,source_id,kind,status,request,next_at) VALUES(?,?,'alpha',?,?,'work','uncertain','{}',0)`, newID(), f.worker, child, source); e != nil {
			return e
		}
		for i, worker := range []string{f.worker, second, third} {
			if _, e := tx.Exec(`UPDATE backlog_snapshot_issues SET disposition='ready',worker_id=?,work_title=?,brief='Scoped fixture' WHERE snapshot_id=? AND issue_id=?`, worker, []string{"INL-9001 blocked worker", "INL-9002 first", "INL-9003 dependent"}[i], id, []string{"INL-9001", "INL-9002", "INL-9003"}[i]); e != nil {
				return e
			}
		}
		if _, e := tx.Exec(`INSERT INTO backlog_issue_dependencies(snapshot_id,issue_id,prerequisite_id) VALUES(?,'INL-9003','INL-9002')`, id); e != nil {
			return e
		}
		return f.s.admitBacklogReady(tx, id)
	})
	if err != nil {
		t.Fatal(err)
	}
	var one, two, three sql.NullString
	if err = f.s.db.QueryRow(`SELECT (SELECT child_id FROM backlog_snapshot_issues WHERE snapshot_id=? AND issue_id='INL-9001'),(SELECT child_id FROM backlog_snapshot_issues WHERE snapshot_id=? AND issue_id='INL-9002'),(SELECT child_id FROM backlog_snapshot_issues WHERE snapshot_id=? AND issue_id='INL-9003')`, id, id, id).Scan(&one, &two, &three); err != nil {
		t.Fatal(err)
	}
	if one.Valid || !two.Valid || three.Valid {
		t.Fatalf("initial children: %v %v %v", one, two, three)
	}
	if _, err = f.s.db.Exec(`UPDATE tasks SET status='completed' WHERE id=?`, two.String); err != nil {
		t.Fatal(err)
	}
	if err = f.s.reconcileFencedParentOutcomes(); err != nil {
		t.Fatal(err)
	}
	if err = f.s.db.QueryRow(`SELECT child_id FROM backlog_snapshot_issues WHERE snapshot_id=? AND issue_id='INL-9003'`, id).Scan(&three); err != nil || !three.Valid {
		var reason string
		_ = f.s.db.QueryRow(`SELECT reason FROM backlog_snapshot_issues WHERE snapshot_id=? AND issue_id='INL-9003'`, id).Scan(&reason)
		t.Fatalf("dependency not released: %v %v reason=%s", three, err, reason)
	}
}
