package service

import (
	"context"
	"database/sql"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"agentchat/src/internal/runtimeapi"
)

func TestJobCommandHistoryScopeAndRetry(t *testing.T) {
	s, task, po, _ := continuationFixture(t)
	defer s.Close()
	j := activeAssignment(t, s, task, po)
	claim := func(id string) int64 {
		t.Helper()
		if err := s.write(func(tx *sql.Tx) error { return timingClaim(tx, id) }); err != nil {
			t.Fatal(err)
		}
		return s.timingInvoke(id)
	}
	write := func(ctx context.Context, id, command, cwd, status string, exit *int) {
		t.Helper()
		if err := runtimeapi.ObserveCommand(ctx, runtimeapi.CommandEvent{
			ID: id, Command: command, CWD: cwd, Status: status, At: time.Now(), ExitCode: exit,
		}); err != nil {
			t.Fatal(err)
		}
	}
	get := func(id string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		s.Handler(nil).ServeHTTP(w, httptest.NewRequest("GET", "/api/jobs/"+id+"/timing", nil))
		return w
	}
	first := claim(j.ID)
	ctx := s.observeJobCommands(context.Background(), j.ID, first)
	zero := 0
	write(ctx, "item_0", "go test ./internal/service", "src", "running", &zero)
	if w := get(j.ID); w.Code != 200 || !strings.Contains(w.Body.String(), `"status":"running"`) || !strings.Contains(w.Body.String(), `"exit_code":null`) {
		t.Fatalf("running observation: %d %s", w.Code, w.Body)
	}
	write(ctx, "item_0", "go test ./internal/service", "src", "completed", &zero)
	write(ctx, "item_0", "duplicate running", "src", "running", nil)
	write(ctx, "item_0", "duplicate ended", "src", "failed", nil)
	write(ctx, "item_1", "go version", "../unsafe-directory", "running", nil)
	write(ctx, "item_2", "unsafe\ncommand", ".", "running", nil)
	s.timingReturn(j.ID, first)

	other := newID()
	if _, err := s.db.Exec(`INSERT INTO jobs(id,agent_id,project_id,task_id,source_id,kind,status,request,next_at)
		SELECT ?,agent_id,project_id,task_id,source_id,'other','submitted',request,0 FROM jobs WHERE id=?`, other, j.ID); err != nil {
		t.Fatal(err)
	}
	write(s.observeJobCommands(context.Background(), other, claim(other)), "item_0", "other job", "", "completed", nil)

	if _, err := s.db.Exec(`UPDATE jobs SET status='pending' WHERE id=?`, j.ID); err != nil {
		t.Fatal(err)
	}
	second := claim(j.ID)
	if second == first {
		t.Fatal("retry reused attempt")
	}
	write(ctx, "late_callback", "late callback", ".", "completed", nil)
	write(s.observeJobCommands(context.Background(), j.ID, second), "item_0", "go env GOOS", ".", "completed", nil)
	w := get(j.ID)
	body := w.Body.String()
	for _, want := range []string{
		`"attempt":1,"command":"go test ./internal/service","cwd":"src","status":"completed"`,
		`"exit_code":0`,
		`"command":"go version","status":"unknown"`,
		`"attempt":2,"command":"go env GOOS","cwd":".","status":"completed","started_at":null`,
	} {
		if w.Code != 200 || !strings.Contains(body, want) {
			t.Fatalf("missing %s: %d %s", want, w.Code, body)
		}
	}
	for _, unwanted := range []string{"duplicate", "unsafe", "other job", "late callback"} {
		if strings.Contains(body, unwanted) {
			t.Fatalf("unexpected %s in %s", unwanted, body)
		}
	}
	if w := get(other); w.Code != 200 || !strings.Contains(w.Body.String(), "other job") || strings.Contains(w.Body.String(), "go test") {
		t.Fatalf("other job mixed histories: %d %s", w.Code, w.Body)
	}
}
