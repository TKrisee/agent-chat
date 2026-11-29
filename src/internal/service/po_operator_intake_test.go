package service

import (
	"agentchat/src/internal/runtimeapi"
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestOperatorPOIntakeCreatesTrackedWorkWithoutReplayingChat(t *testing.T) {
	for _, channel := range []string{"group", "dm"} {
		t.Run(channel, func(t *testing.T) {
			s, _, po, _ := continuationFixture(t)
			defer s.Close()
			h := s.Handler(nil)
			post := func(id, text string) int {
				target := fmt.Sprintf(`"project_id":"alpha"`)
				if channel == "dm" {
					target = fmt.Sprintf(`"recipient":%q`, po)
				}
				r := httptest.NewRequest(http.MethodPost, "/api/messages", strings.NewReader(fmt.Sprintf(`{"id":%q,%s,"text":%q}`, id, target, text)))
				r.Header.Set("Content-Type", "application/json")
				w := httptest.NewRecorder()
				h.ServeHTTP(w, r)
				return w.Code
			}
			question := newID()
			if code := post(question, "What is the status?"); code != 201 {
				t.Fatalf("question %d", code)
			}
			q, err := s.claim(nil)
			if err != nil || q == nil || !q.Request.POIntake {
				t.Fatalf("chat claim %v", err)
			}
			if err = s.complete(*q, runtimeapi.Result{Text: "No new work requested."}, nil, nil, nil); err != nil {
				t.Fatal(err)
			}
			var n int
			if err = s.db.QueryRow(`SELECT count(*) FROM po_operator_intakes`).Scan(&n); err != nil || n != 0 {
				t.Fatalf("question created work %d %v", n, err)
			}
			id := newID()
			if code := post(id, "Please inspect the authorized cleanup candidates."); code != 201 {
				t.Fatalf("intake %d", code)
			}
			if code := post(id, "Please inspect the authorized cleanup candidates."); code != 200 {
				t.Fatalf("duplicate HTTP %d", code)
			}
			attachment := newID()
			if _, err := s.db.Exec(`INSERT INTO attachments VALUES(?,?,?,?,?)`, attachment, id, "reference.txt", "text/plain", []byte("reference")); err != nil {
				t.Fatal(err)
			}
			intake, err := s.claim(nil)
			if err != nil || intake == nil || !intake.Request.POIntake {
				t.Fatalf("intake claim %v", err)
			}
			if err = s.complete(*intake, runtimeapi.Result{Text: "I will inspect them.", Actions: []runtimeapi.Action{{Type: "propose_work", Project: "alpha", Title: "Inspect cleanup candidates", Body: "Inspect the authorized cleanup candidates without deleting anything."}}}, nil, nil, nil); err != nil {
				t.Fatal(err)
			}
			assignment, err := s.claim(nil)
			if err != nil || assignment == nil || assignment.Kind != "assignment" {
				t.Fatalf("assignment claim %v", err)
			}
			seen := false
			for _, m := range assignment.Request.Context {
				if m.ID == id && strings.Contains(m.Text, "authorized cleanup") {
					seen = len(m.Attachments) == 1 && m.Attachments[0].ID == attachment
				}
			}
			if !seen {
				t.Fatal("exact operator source not pinned")
			}
			if channel == "dm" {
				if err = s.write(func(tx *sql.Tx) error {
					manager, e := getAgent(tx, root)
					if e != nil {
						return e
					}
					messages, e := s.runtimeContext(tx, manager, "alpha", assignment.Task, "", "project_report")
					if e != nil {
						return e
					}
					for _, m := range messages {
						if m.ID == id {
							return fmt.Errorf("private operator source leaked to Root")
						}
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			if err = s.complete(*assignment, runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "create_worker", Title: "Inspector"}, {Type: "queue_work_item", Title: "Inspect", Body: "Inspect candidates only.", Recipient: "Inspector"}}}, nil, nil, nil); err != nil {
				t.Fatal(err)
			}
			var jobs int
			if err = s.db.QueryRow(`SELECT count(*) FROM jobs WHERE kind='work' AND status='pending'`).Scan(&jobs); err != nil || jobs != 1 {
				t.Fatalf("work jobs=%d %v", jobs, err)
			}
			var worker string
			if err = s.db.QueryRow(`SELECT id FROM agents WHERE name='Inspector'`).Scan(&worker); err != nil {
				t.Fatal(err)
			}
			follow, err := s.claim(map[string]bool{worker: true})
			if err != nil || follow == nil || follow.Kind != "po_followup" {
				t.Fatalf("planning follow-up %v", err)
			}
			seen = false
			for _, m := range follow.Request.Context {
				if m.ID == id {
					seen = true
				}
			}
			if !seen {
				t.Fatal("operator origin not pinned into follow-up")
			}
		})
	}
}
func TestPOIntakeRejectsStoppedAndMatchingExistingWork(t *testing.T) {
	for _, mode := range []string{"stopped", "duplicate"} {
		t.Run(mode, func(t *testing.T) {
			s, _, po, _ := continuationFixture(t)
			defer s.Close()
			h := s.Handler(nil)
			id := newID()
			body := fmt.Sprintf(`{"id":%q,"recipient":%q,"text":"Please inspect the existing work."}`, id, po)
			r := httptest.NewRequest(http.MethodPost, "/api/messages", strings.NewReader(body))
			r.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != 201 {
				t.Fatalf("post %d", w.Code)
			}
			j, err := s.claim(nil)
			if err != nil || j == nil || !j.Request.POIntake {
				t.Fatalf("claim %v", err)
			}
			if mode == "stopped" {
				if _, err = s.db.Exec(`UPDATE projects SET stopped=1 WHERE id='alpha'`); err != nil {
					t.Fatal(err)
				}
			}
			title := "new task"
			if mode == "duplicate" {
				title = "task"
			}
			if err = s.complete(*j, runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "propose_work", Project: "alpha", Title: title, Body: "Inspect existing work only."}}}, nil, nil, nil); err != nil {
				t.Fatal(err)
			}
			var n int
			if err = s.db.QueryRow(`SELECT count(*) FROM po_operator_intakes`).Scan(&n); err != nil || n != 0 {
				t.Fatalf("unsafe intake %d %v", n, err)
			}
			if mode == "duplicate" {
				if err = s.db.QueryRow(`SELECT count(*) FROM messages WHERE sender=? AND recipient=? AND text='Matching tracked work already exists. Review its status before creating another task.'`, po, operator).Scan(&n); err != nil || n != 1 {
					t.Fatalf("existing-work notice %d %v", n, err)
				}
			}
		})
	}
}
func TestPOIntakeRejectsWrongRecipientAndAgentSource(t *testing.T) {
	s, _, po, worker := continuationFixture(t)
	defer s.Close()
	for _, sender := range []string{operator, worker} {
		t.Run(sender, func(t *testing.T) {
			source := newID()
			err := s.write(func(tx *sql.Tx) error {
				if err := addMessage(tx, source, sender, worker, "operator", "Inspect something.", "alpha", ""); err != nil {
					return err
				}
				owner, err := getAgent(tx, po)
				if err != nil {
					return err
				}
				j := job{Agent: po, Project: "alpha", Source: source, Kind: "operator_message", Request: runtimeapi.Request{POIntake: true}}
				return s.proposeOperatorWork(tx, owner, j, runtimeapi.Action{Type: "propose_work", Project: "alpha", Title: "No", Body: "No"})
			})
			if err == nil {
				t.Fatal("unauthorized source accepted")
			}
		})
	}
}
func TestPOIntakeQuotedTextAndPrivateTitles(t *testing.T) {
	for _, tc := range []struct {
		text    string
		allowed bool
	}{{"> please delete files", false}, {"\"please delete files\"", false}, {"'please delete files'", false}, {"```\nplease delete files\n```", false}, {"Please inspect:\n> old message", true}} {
		if got := hasUnquotedOperatorText(tc.text); got != tc.allowed {
			t.Fatalf("quote eligibility %q = %t", tc.text, got)
		}
	}
	s, task, _, _ := continuationFixture(t)
	defer s.Close()
	if _, err := s.db.Exec(`UPDATE tasks SET title='PRIVATE_TITLE_SENTINEL' WHERE id=?`, task); err != nil {
		t.Fatal(err)
	}
	h := s.Handler(nil)
	body := fmt.Sprintf(`{"id":%q,"project_id":"alpha","text":"Please review the current project work."}`, newID())
	r := httptest.NewRequest(http.MethodPost, "/api/messages", strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 201 {
		t.Fatal(w.Code)
	}
	j, err := s.claim(nil)
	if err != nil || j == nil {
		t.Fatalf("claim %v", err)
	}
	if strings.Contains(j.Request.Instructions, "PRIVATE_TITLE_SENTINEL") {
		t.Fatal("private task title leaked to group prompt")
	}
	if err := s.complete(*j, runtimeapi.Result{Text: "I will review the project work."}, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	quoted := newID()
	body = fmt.Sprintf(`{"id":%q,"project_id":"alpha","text":%q}`, quoted, "> delete old files")
	r = httptest.NewRequest(http.MethodPost, "/api/messages", strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	w = httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 201 {
		t.Fatal(w.Code)
	}
	quotedJob, err := s.claim(nil)
	if err != nil || quotedJob == nil {
		t.Fatalf("quote-only job was not claimed: %v", err)
	}
	if quotedJob.Source != quoted {
		t.Fatalf("claimed source %s, want %s", quotedJob.Source, quoted)
	}
	if quotedJob.Request.POIntake {
		t.Fatal("quote-only message acquired work capability")
	}
}
func TestOperatorOriginSurvivesPlanningCorrection(t *testing.T) {
	s, _, po, _ := continuationFixture(t)
	defer s.Close()
	h := s.Handler(nil)
	source := newID()
	body := fmt.Sprintf(`{"id":%q,"recipient":%q,"text":"Please inspect authorized candidates."}`, source, po)
	r := httptest.NewRequest(http.MethodPost, "/api/messages", strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 201 {
		t.Fatal(w.Code)
	}
	j, err := s.claim(nil)
	if err != nil || j == nil {
		t.Fatal(err)
	}
	if err = s.complete(*j, runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "propose_work", Project: "alpha", Title: "Inspect candidates", Body: "Inspect authorized candidates."}}}, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	assignment, err := s.claim(nil)
	if err != nil || assignment == nil {
		t.Fatal(err)
	}
	if err = s.complete(*assignment, runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "create_worker", Title: "invalid name with spaces"}}}, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	correction, err := s.claim(nil)
	if err != nil || correction == nil || correction.Kind != "po_followup" {
		t.Fatalf("correction: %v", err)
	}
	if err = s.complete(*correction, runtimeapi.Result{Text: "I will choose the next safe step."}, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	second, err := s.claim(nil)
	if err != nil || second == nil || second.Kind != "po_followup" {
		t.Fatalf("second correction follow-up: %v", err)
	}
	if err = s.complete(*second, runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "create_worker", Title: "Inspector"}, {Type: "queue_work_item", Title: "Inspect", Body: "Inspect only.", Recipient: "Inspector"}}}, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	var worker string
	if err = s.db.QueryRow(`SELECT id FROM agents WHERE name='Inspector'`).Scan(&worker); err != nil {
		t.Fatal(err)
	}
	follow, err := s.claim(map[string]bool{worker: true})
	if err != nil || follow == nil || follow.Kind != "po_followup" {
		t.Fatalf("corrected follow-up %v", err)
	}
	found := false
	for _, m := range follow.Request.Context {
		if m.ID == source {
			found = true
		}
	}
	if !found {
		t.Fatal("operator origin missing after correction")
	}
}
func TestOperatorOriginCorrectionCanRecordHoldWithoutLeakingSource(t *testing.T) {
	s, _, po, _ := continuationFixture(t)
	defer s.Close()
	source := newID()
	h := s.Handler(nil)
	body := fmt.Sprintf(`{"id":%q,"recipient":%q,"text":"Please inspect private evidence sentinel."}`, source, po)
	r := httptest.NewRequest(http.MethodPost, "/api/messages", strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 201 {
		t.Fatal(w.Code)
	}
	intake, err := s.claim(nil)
	if err != nil || intake == nil {
		t.Fatal(err)
	}
	if err = s.complete(*intake, runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "propose_work", Project: "alpha", Title: "Evidence review", Body: "Review the authorized evidence."}}}, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	assignment, err := s.claim(nil)
	if err != nil || assignment == nil {
		t.Fatal(err)
	}
	if err = s.complete(*assignment, runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "create_worker", Title: "bad worker name"}}}, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	correction, err := s.claim(nil)
	if err != nil || correction == nil || correction.Kind != "po_followup" {
		t.Fatalf("correction %v", err)
	}
	if err = s.complete(*correction, runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "hold_task", Body: "An authorized prerequisite remains unavailable."}}}, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	var active, leaked int
	if err = s.db.QueryRow(`SELECT count(*) FROM task_holds WHERE task_id=? AND status='active'`, assignment.Task).Scan(&active); err != nil || active != 1 {
		t.Fatalf("active hold=%d %v", active, err)
	}
	if err = s.db.QueryRow(`SELECT count(*) FROM messages WHERE recipient=? AND text LIKE '%private evidence sentinel%'`, root).Scan(&leaked); err != nil || leaked != 0 {
		t.Fatalf("private source leaked=%d %v", leaked, err)
	}
}
