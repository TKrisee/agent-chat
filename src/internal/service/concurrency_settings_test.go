package service

import (
	"agentchat/src/internal/runtimeapi"
	"context"
	"database/sql"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestConcurrencySettingAndReservedControl(t *testing.T) {
	s, parent, po, worker := continuationFixture(t)
	defer s.Close()
	s.opts.Concurrency = 2
	req := httptest.NewRequest("POST", "/api/concurrency/settings", strings.NewReader(url.Values{"capacity": {"3"}}.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	s.Handler(nil).ServeHTTP(w, req)
	if w.Code != 200 {
		t.Fatalf("setting: %d %s", w.Code, w.Body.String())
	}
	var workers []string
	if err := s.write(func(tx *sql.Tx) error {
		workspace, e := filepath.EvalSymlinks(t.TempDir())
		if e != nil {
			return e
		}
		if _, e := tx.Exec(`INSERT INTO project_workspace_roots(project_id,path) VALUES('alpha',?)`, workspace); e != nil {
			return e
		}
		workers = append(workers, worker)
		for i := 0; i < 2; i++ {
			id := newID()
			workers = append(workers, id)
			if _, e := tx.Exec(`INSERT INTO agents VALUES(?,?,'worker','alpha','model','medium')`, id, id); e != nil {
				return e
			}
		}
		for _, id := range workers {
			task, source := newID(), newID()
			if _, e := tx.Exec(`INSERT INTO tasks VALUES(?,'alpha','lane','queued',?)`, task, id); e != nil {
				return e
			}
			if e := addMessage(tx, source, po, id, "po", "work", "alpha", task); e != nil {
				return e
			}
			if e := s.enqueue(tx, agent{ID: id, Role: "worker", Project: "alpha", Model: "model", Effort: "medium"}, "alpha", task, source, "work", "work"); e != nil {
				return e
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	_ = parent
	started := make(chan runtimeapi.Request, 4)
	finish := make(chan struct{})
	runner := runnerFuncs{execute: func(ctx context.Context, r runtimeapi.Request) (runtimeapi.Result, error) {
		started <- r
		<-finish
		return runtimeapi.Result{Text: "done"}, nil
	}, recover: func(context.Context, runtimeapi.Request) (runtimeapi.Result, runtimeapi.State, error) {
		return runtimeapi.Result{}, runtimeapi.Unknown, nil
	}}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx, runner) }()
	defer func() { close(finish); cancel(); <-done }()
	var roles []string
	for i := 0; i < 2; i++ {
		select {
		case r := <-started:
			roles = append(roles, r.Role)
		case <-time.After(5 * time.Second):
			var status, diag string
			_ = s.db.QueryRow(`SELECT status,COALESCE(diagnostic,'') FROM jobs WHERE kind='work' LIMIT 1`).Scan(&status, &diag)
			t.Fatalf("attempt not admitted, roles=%v status=%s diagnostic=%s", roles, status, diag)
		}
	}
	select {
	case r := <-started:
		t.Fatalf("worker consumed reserved slot: %s", r.Role)
	case <-time.After(200 * time.Millisecond):
	}
	if err := s.write(func(tx *sql.Tx) error {
		source := newID()
		if e := addMessage(tx, source, operator, root, "operator", "status", "", ""); e != nil {
			return e
		}
		return s.enqueue(tx, agent{ID: root, Role: "root", Model: "model", Effort: "medium"}, "", "", source, "operator_message", "status")
	}); err != nil {
		t.Fatal(err)
	}
	s.signal()
	select {
	case r := <-started:
		roles = append(roles, r.Role)
	case <-time.After(5 * time.Second):
		t.Fatal("control not admitted")
	}
	if roles[0] != "worker" || roles[1] != "worker" || roles[2] != "root" {
		t.Fatalf("reserved slot roles %v", roles)
	}
	req = httptest.NewRequest("POST", "/api/concurrency/settings", strings.NewReader("capacity=1"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w = httptest.NewRecorder()
	s.Handler(nil).ServeHTTP(w, req)
	if w.Code != 200 {
		t.Fatal(w.Code)
	}
	select {
	case r := <-started:
		t.Fatalf("lowering started extra attempt: %v", r.Role)
	case <-time.After(200 * time.Millisecond):
	}
	var n int
	if err := s.db.QueryRow(`SELECT count(*) FROM jobs WHERE agent_id IN (?,?,?) AND status IN ('submitted','running')`, workers[0], workers[1], workers[2]).Scan(&n); err != nil || n != 2 {
		t.Fatalf("active workers changed: %d %v", n, err)
	}
}

func TestConcurrencySettingsCompatibilityAndValidation(t *testing.T) {
	s := openTest(t, t.TempDir())
	defer s.Close()
	s.opts.Concurrency = 5
	get := func() string {
		w := httptest.NewRecorder()
		s.Handler(nil).ServeHTTP(w, httptest.NewRequest("GET", "/api/concurrency/settings", nil))
		if w.Code != 200 {
			t.Fatal(w.Code)
		}
		return w.Body.String()
	}
	post := func(value string) int {
		w := httptest.NewRecorder()
		r := httptest.NewRequest("POST", "/api/concurrency/settings", strings.NewReader(value))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		s.Handler(nil).ServeHTTP(w, r)
		return w.Code
	}
	if !strings.Contains(get(), `"capacity":5`) || !strings.Contains(get(), `"configured":false`) {
		t.Fatal("legacy startup default lost")
	}
	for _, bad := range []string{"capacity=33", "capacity=-1", "capacity=oops", "capacity=3&capacity=4"} {
		if post(bad) != 400 {
			t.Fatalf("accepted %q", bad)
		}
	}
	if post("capacity=9") != 200 || !strings.Contains(get(), `"capacity":9`) {
		t.Fatal("capacity not saved")
	}
	if post("capacity=0") != 200 || !strings.Contains(get(), `"configured":false`) {
		t.Fatal("default not restored")
	}
}
