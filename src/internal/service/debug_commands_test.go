package service

import (
	"database/sql"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"agentchat/src/internal/runtimeapi"
)

func TestDebugCommandJobsIsScopedPagedAndReadOnly(t *testing.T) {
	s, task, po, worker := continuationFixture(t)
	defer s.Close()
	assignment := activeAssignment(t, s, task, po)
	otherPO := newID()
	if err := s.write(func(tx *sql.Tx) error {
		if _, err := tx.Exec("INSERT INTO projects(id,name,po_id,workspace) VALUES('beta','Beta',?,'')", otherPO); err != nil {
			return err
		}
		_, err := tx.Exec("INSERT INTO agents(id,name,role,project_id,model,effort) VALUES(?,'Beta PO','po','beta','','')", otherPO)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	writeJob := func(agent, project, command string) string {
		t.Helper()
		id, source := newID(), newID()
		if err := s.write(func(tx *sql.Tx) error {
			if err := addMessage(tx, source, root, agent, "root", "Fixture work", project, ""); err != nil {
				return err
			}
			if _, err := tx.Exec("INSERT INTO jobs(id,agent_id,project_id,source_id,kind,status,request,next_at) VALUES(?,?,?,?,'operator_message','pending','{}',0)",
				id, agent, nullIfEmpty(project), source); err != nil {
				return err
			}
			if err := timingClaim(tx, id); err != nil {
				return err
			}
			_, err := tx.Exec("UPDATE jobs SET status='running' WHERE id=?", id)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if command != "" {
			attempt := s.timingInvoke(id)
			if err := s.recordJobCommand(id, attempt, runtimeapi.CommandEvent{ID: "item_1", Command: command, At: time.Now(), Status: "completed"}); err != nil {
				t.Fatal(err)
			}
		}
		if err := s.disposition(id, "completed", "", 0); err != nil {
			t.Fatal(err)
		}
		return id
	}
	oldest := writeJob(po, "alpha", "historical [command details withheld]")
	for range debugCommandJobLimit {
		writeJob(po, "alpha", "newer")
	}
	noCommands := writeJob(po, "alpha", "")
	peer := writeJob(worker, "alpha", "worker command")
	overlap := writeJob(po, "beta", "same agent, different recorded project")
	global := writeJob(root, "", "global command")
	rootAlpha := writeJob(root, "alpha", "Root project command")
	writeJob(otherPO, "beta", "other project PO")
	get := func(url string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		s.Handler(nil).ServeHTTP(w, httptest.NewRequest("GET", url, nil))
		return w
	}
	alpha := "/api/debug/command-jobs?project_id=alpha&agent_id=" + po
	first := get(alpha)
	if first.Code != 200 || !strings.Contains(first.Body.String(), "next_before") ||
		strings.Contains(first.Body.String(), oldest) || strings.Contains(first.Body.String(), overlap) ||
		strings.Contains(first.Body.String(), peer) || strings.Contains(first.Body.String(), noCommands) ||
		strings.Contains(first.Body.String(), assignment.ID) || strings.Contains(first.Body.String(), "newer") {
		t.Fatalf("first page scope or lazy detail: %d %s", first.Code, first.Body)
	}
	var cursor string
	if err := s.db.QueryRow("SELECT min(rowid) FROM (SELECT rowid FROM jobs WHERE agent_id=? AND project_id='alpha' AND EXISTS(SELECT 1 FROM job_commands c WHERE c.job_id=jobs.id) ORDER BY rowid DESC LIMIT ?)", po, debugCommandJobLimit).Scan(&cursor); err != nil {
		t.Fatal(err)
	}
	if older := get(alpha + "&before=" + cursor); older.Code != 200 || !strings.Contains(older.Body.String(), oldest) || strings.Contains(older.Body.String(), "next_before") {
		t.Fatalf("old history missing: %d %s", older.Code, older.Body)
	}
	for _, tc := range []struct{ path, want, other string }{
		{"/api/debug/command-jobs?project_id=beta&agent_id=" + po, overlap, oldest},
		{"/api/debug/command-jobs?project_id=alpha&agent_id=root", rootAlpha, global},
		{"/api/debug/command-jobs?project_id=&agent_id=root", global, rootAlpha},
		{"/api/debug/command-jobs?project_id=beta", po, worker},
		{"/api/jobs/" + oldest + "/timing", "historical [command details withheld]", "worker command"},
	} {
		w := get(tc.path)
		if w.Code != 200 || !strings.Contains(w.Body.String(), tc.want) || strings.Contains(w.Body.String(), tc.other) {
			t.Fatalf("scope %s: %d %s", tc.path, w.Code, w.Body)
		}
	}
	if invalid := get(alpha + "&before=invalid"); invalid.Code != 400 {
		t.Fatalf("invalid cursor: %d", invalid.Code)
	}
}
