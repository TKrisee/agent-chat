package service

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

func TestPersistentWorkspaceReservationAndIdentity(t *testing.T) {
	s, task, po, _ := continuationFixture(t)
	defer s.Close()
	a := agent{ID: po, Role: "po", Project: "alpha"}
	var path string
	rollback := errors.New("rollback")
	err := s.write(func(tx *sql.Tx) error {
		var e error
		path, e = s.provisionPersistentAgent(tx, "alpha", po)
		if e != nil {
			return e
		}
		return rollback
	})
	if !errors.Is(err, rollback) {
		t.Fatalf("reservation rollback: %v", err)
	}
	if _, err = os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("rollback created filesystem state: %v", err)
	}
	var source string
	if err = s.db.QueryRow(`SELECT source_id FROM jobs WHERE task_id=? LIMIT 1`, task).Scan(&source); err != nil {
		t.Fatal(err)
	}
	id := newID()
	j := job{ID: id, Agent: po, Project: "alpha", Task: task, Source: source, Kind: "operator_message"}
	err = s.write(func(tx *sql.Tx) error {
		if _, e := tx.Exec(`INSERT INTO jobs(id,agent_id,project_id,task_id,source_id,kind,status,request,next_at) VALUES(?,?,'alpha',?,?,'operator_message','pending',?,0)`, id, po, task, source, []byte("{}")); e != nil {
			return e
		}
		var bound bool
		var e error
		path, bound, e = s.bindPersistentWorkspace(tx, a, "alpha", id)
		if e != nil {
			return e
		}
		if !bound {
			return errors.New("missing binding")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	j.Request = runtimeapi.Request{ID: id, AgentID: po, Role: "po", ProjectID: "alpha", TaskID: task, Kind: j.Kind, Workspace: path}
	// Simulate interruption after the project directory is created but before
	// its durable reservation is updated with the filesystem identity.
	var rootPath, pending string
	if err = s.db.QueryRow(`SELECT path,identity FROM persistent_project_workspaces WHERE project_id='alpha'`).Scan(&rootPath, &pending); err != nil {
		t.Fatal(err)
	}
	if _, err = persistentReservedDirectory(rootPath, pending); err != nil {
		t.Fatal(err)
	}
	if bound, err := s.preparePersistentWorkspace(j); err != nil || !bound {
		t.Fatalf("prepare: %v, %v", bound, err)
	}
	if _, err = os.Stat(filepath.Join(filepath.Dir(filepath.Dir(path)), "shared")); err != nil {
		t.Fatalf("shared directory: %v", err)
	}
	started := false
	if err = s.startGate(context.Background(), j, func() error { started = true; return nil }); err != nil || !started {
		t.Fatalf("first gate: %v started=%v", err, started)
	}
	if _, err = s.db.Exec(`DELETE FROM persistent_workspace_jobs WHERE job_id=?`, id); err != nil {
		t.Fatal(err)
	}
	if bound, err := s.preparePersistentWorkspace(j); !bound || err == nil {
		t.Fatalf("missing binding did not fail closed: %v %v", bound, err)
	}
	if _, err = s.db.Exec(`INSERT INTO persistent_workspace_jobs(job_id,project_id,agent_id,path) VALUES(?,'alpha',?,?)`, id, po, path); err != nil {
		t.Fatal(err)
	}
	if err = os.Rename(path, path+"-retained"); err != nil {
		t.Fatal(err)
	}
	if err = os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	started = false
	if err = s.startGate(context.Background(), j, func() error { started = true; return nil }); !errors.Is(err, runtimeapi.ErrStartWithheld) || started {
		t.Fatalf("replaced workspace started=%v err=%v", started, err)
	}
	var faults int
	if err = s.db.QueryRow(`SELECT count(*) FROM persistent_workspace_faults WHERE project_id='alpha' AND agent_id=?`, po).Scan(&faults); err != nil || faults != 1 {
		t.Fatalf("fault=%d err=%v", faults, err)
	}
}

func TestPersistentWorkspaceNormalAgentTurnsReuseFiles(t *testing.T) {
	s, _, _, worker := continuationFixture(t)
	defer s.Close()
	var first string
	for n := 0; n < 2; n++ {
		if _, err := s.userMessage(context.Background(), newID(), worker, "", "Inspect the assigned scope.", "", nil); err != nil {
			t.Fatal(err)
		}
		j, err := s.claim(nil)
		if err != nil || j == nil || j.Agent != worker {
			t.Fatalf("claim: %+v %v", j, err)
		}
		runner := runnerFuncs{execute: func(ctx context.Context, req runtimeapi.Request) (runtimeapi.Result, error) {
			if err := runtimeapi.StartThroughGate(ctx, func() error { return nil }); err != nil {
				return runtimeapi.Result{}, err
			}
			runtimeapi.NotifyStart(ctx)
			if n == 0 {
				first = req.Workspace
				if err := os.WriteFile(filepath.Join(first, "retained.txt"), []byte("retained"), 0600); err != nil {
					return runtimeapi.Result{}, err
				}
			} else {
				if req.Workspace != first {
					return runtimeapi.Result{}, errors.New("workspace changed")
				}
				b, err := os.ReadFile(filepath.Join(first, "retained.txt"))
				if err != nil || string(b) != "retained" {
					return runtimeapi.Result{}, errors.New("retained work unavailable")
				}
			}
			return runtimeapi.Result{Text: "Done."}, nil
		}}
		if err = s.runJob(context.Background(), runner, *j); err != nil {
			t.Fatal(err)
		}
		var status, diagnostic string
		if err = s.db.QueryRow(`SELECT status,coalesce(diagnostic,'') FROM jobs WHERE id=?`, j.ID).Scan(&status, &diagnostic); err != nil || status != "completed" {
			t.Fatalf("turn %d: %s %s %v", n, status, diagnostic, err)
		}
	}
}

func TestPersistentWorkspaceUnknownWriterFencesOnlyItsAgent(t *testing.T) {
	s, _, po, worker := continuationFixture(t)
	defer s.Close()
	if _, err := s.userMessage(context.Background(), newID(), worker, "", "First work.", "", nil); err != nil {
		t.Fatal(err)
	}
	first, err := s.claim(nil)
	if err != nil || first == nil || first.Agent != worker {
		t.Fatalf("first claim: %+v %v", first, err)
	}
	if _, err = s.db.Exec(`UPDATE jobs SET status='uncertain' WHERE id=?`, first.ID); err != nil {
		t.Fatal(err)
	}
	workerSource := newID()
	if _, err = s.userMessage(context.Background(), workerSource, worker, "", "Next work.", "", nil); err != nil {
		t.Fatal(err)
	}
	if _, err = s.userMessage(context.Background(), newID(), po, "", "Independent planning.", "", nil); err != nil {
		t.Fatal(err)
	}
	next, err := s.claim(nil)
	if err != nil || next == nil || next.Agent != po {
		t.Fatalf("independent agent did not proceed: %+v %v", next, err)
	}
	// The scheduler keeps a claimed PO turn active even after its recovery poll is due.
	if _, err = s.db.Exec(`UPDATE jobs SET next_at=0 WHERE id=?`, next.ID); err != nil {
		t.Fatal(err)
	}
	if next, err = s.claim(map[string]bool{po: true}); err != nil || next != nil {
		t.Fatalf("uncertain workspace admitted another turn: %+v %v", next, err)
	}
	var status string
	if err = s.db.QueryRow(`SELECT status FROM jobs WHERE source_id=? AND agent_id=?`, workerSource, worker).Scan(&status); err != nil || status != "pending" {
		t.Fatalf("next worker turn is not parked: status=%q err=%v", status, err)
	}
}

func TestPersistentWorkspaceIndependentWorkersClaimTogether(t *testing.T) {
	s, _, po, worker := continuationFixture(t)
	defer s.Close()
	second := newID()
	err := s.write(func(tx *sql.Tx) error {
		if _, err := tx.Exec(`INSERT INTO agents VALUES(?,?,'worker','alpha','model','medium')`, second, "Second"); err != nil {
			return err
		}
		for _, id := range []string{worker, second} {
			task, source := newID(), newID()
			if _, err := tx.Exec(`INSERT INTO tasks VALUES(?,'alpha','Independent','queued',?)`, task, id); err != nil {
				return err
			}
			if err := addMessage(tx, source, po, id, "po", "Independent work", "alpha", task); err != nil {
				return err
			}
			a, err := getAgent(tx, id)
			if err != nil {
				return err
			}
			if err = s.enqueue(tx, a, "alpha", task, source, "work", "Independent work"); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	first, err := s.claim(nil)
	if err != nil || first == nil {
		t.Fatalf("first claim: %+v %v", first, err)
	}
	secondJob, err := s.claim(map[string]bool{first.Agent: true})
	if err != nil || secondJob == nil || secondJob.Agent == first.Agent {
		t.Fatalf("second claim: %+v %v", secondJob, err)
	}
	if first.Request.Workspace == secondJob.Request.Workspace {
		t.Fatal("agents share a workspace")
	}
	for _, j := range []*job{first, secondJob} {
		started := false
		runner := runnerFuncs{execute: func(ctx context.Context, req runtimeapi.Request) (runtimeapi.Result, error) {
			if e := runtimeapi.StartThroughGate(ctx, func() error { started = true; return nil }); e != nil {
				return runtimeapi.Result{}, e
			}
			runtimeapi.NotifyStart(ctx)
			return runtimeapi.Result{Text: "Done."}, nil
		}}
		if err = s.runJob(context.Background(), runner, *j); err != nil || !started {
			t.Fatalf("start %s: %v started=%v", j.Agent, err, started)
		}
	}
}

func TestExplicitCleanWorkspaceIsEmptyAndJobScoped(t *testing.T) {
	s, _, po, worker := continuationFixture(t)
	defer s.Close()
	var child, source string
	err := s.write(func(tx *sql.Tx) error {
		child, source = newID(), newID()
		if _, e := tx.Exec(`INSERT INTO tasks VALUES(?,'alpha','Clean baseline','queued',?)`, child, worker); e != nil {
			return e
		}
		if e := addMessage(tx, source, po, worker, "po", "Clean baseline", "alpha", child); e != nil {
			return e
		}
		a, e := getAgent(tx, worker)
		if e != nil {
			return e
		}
		if e = s.enqueue(tx, a, "alpha", child, source, "work", "Clean baseline"); e != nil {
			return e
		}
		return s.bindCleanWorkspace(tx, "alpha", worker, source)
	})
	if err != nil {
		t.Fatal(err)
	}
	j, err := s.claim(nil)
	if err != nil || j == nil || j.Task != child {
		t.Fatalf("claim %+v %v", j, err)
	}
	var got string
	runner := runnerFuncs{execute: func(ctx context.Context, req runtimeapi.Request) (runtimeapi.Result, error) {
		if e := runtimeapi.StartThroughGate(ctx, func() error { return nil }); e != nil {
			return runtimeapi.Result{}, e
		}
		runtimeapi.NotifyStart(ctx)
		got = req.Workspace
		if filepath.Base(got) != j.ID || filepath.Base(filepath.Dir(got)) != "clean" {
			return runtimeapi.Result{}, errors.New("not job-scoped clean workspace")
		}
		entries, e := os.ReadDir(got)
		if e != nil || len(entries) != 0 {
			return runtimeapi.Result{}, errors.New("clean workspace not empty")
		}
		return runtimeapi.Result{Text: "Done."}, nil
	}}
	if err = s.runJob(context.Background(), runner, *j); err != nil || got == "" {
		t.Fatalf("clean start: %v workspace=%q", err, got)
	}
	var status string
	if err = s.db.QueryRow(`SELECT status FROM jobs WHERE id=?`, j.ID).Scan(&status); err != nil || status != "completed" {
		t.Fatalf("status=%s err=%v", status, err)
	}
}

func TestPersistentWorkspaceNeverAdoptsUnregisteredDirectory(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "unowned")
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(path, "keep"), []byte("original"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := persistentReservedDirectory(path, "pending:"+newID()); err == nil {
		t.Fatal("adopted unregistered directory")
	}
	if b, err := os.ReadFile(filepath.Join(path, "keep")); err != nil || string(b) != "original" {
		t.Fatalf("original changed: %q %v", b, err)
	}
}
