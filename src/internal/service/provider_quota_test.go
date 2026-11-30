package service

import (
	"agentchat/src/internal/runtimeapi"
	"context"
	"database/sql"
	"testing"
	"time"
)

func TestCodexQuotaDoesNotStarvePersistedLocalJobs(t *testing.T) {
	for _, mode := range []string{"unknown", "stale", "exhausted"} {
		t.Run(mode, func(t *testing.T) {
			s, _, _, worker := continuationFixture(t)
			defer func() { s.Close() }()
			provider := "local:" + newID()
			err := s.write(func(tx *sql.Tx) error {
				if _, err := tx.Exec(`INSERT INTO local_model_providers(id,name,enabled,port) VALUES(?,'Local',1,8000)`, provider); err != nil {
					return err
				}
				if _, err := tx.Exec(`INSERT INTO agent_model_providers(agent_id,provider,port) VALUES(?,?,8000)`, worker, provider); err != nil {
					return err
				}
				for _, id := range []string{root, worker} {
					a, err := getAgent(tx, id)
					if err != nil {
						return err
					}
					source := newID()
					if err = addMessage(tx, source, operator, id, "operator", "Request", a.Project, ""); err != nil {
						return err
					}
					if err = s.enqueue(tx, a, a.Project, "", source, "operator_message", "Request"); err != nil {
						return err
					}
				}
				_, err := tx.Exec(`UPDATE usage_settings SET enabled=1,warn=40,reserve=30 WHERE id=1`)
				return err
			})
			if err != nil {
				t.Fatal(err)
			}
			// Simulate jobs persisted by an earlier app version: no new route
			// marker or migration is needed; the immutable binding already exists.
			dir := s.dir
			if err = s.Close(); err != nil {
				t.Fatal(err)
			}
			s = openTest(t, dir)
			s.usageMu.Lock()
			if mode == "stale" {
				s.usage = weeklySample{known: true, observed: time.Now().Add(-2 * time.Minute), value: runtimeapi.WeeklyUsage{Remaining: 80}}
			}
			if mode == "exhausted" {
				s.usage = weeklySample{known: true, observed: time.Now(), value: runtimeapi.WeeklyUsage{Remaining: 30}}
			}
			s.usageMu.Unlock()
			ready, release, err := s.BeginUpdateDrain()
			if err != nil {
				t.Fatal(err)
			}
			<-ready
			if blocked, err := s.claim(nil); err != nil || blocked != nil {
				t.Fatalf("update drain bypassed: %+v %v", blocked, err)
			}
			release()
			local, err := s.claim(nil)
			if err != nil || local == nil || local.Agent != worker || local.Request.Provider != "agentchat-local" {
				t.Fatalf("local behind blocked cloud: %+v %v", local, err)
			}
			hold, err := s.shouldHoldUsageFor(*local)
			if err != nil || hold {
				t.Fatalf("local prelaunch held: %t %v", hold, err)
			}
			if bound, err := s.preparePersistentWorkspace(*local); err != nil || !bound {
				t.Fatalf("prepare local workspace: bound=%t err=%v", bound, err)
			}
			launched := false
			if err = s.startGate(context.Background(), *local, func() error { launched = true; return nil }); err != nil || !launched {
				t.Fatalf("local gate: %v", err)
			}
			bad := *local
			bad.Request.ProviderPort++
			launched = false
			if err = s.startGate(context.Background(), bad, func() error { launched = true; return nil }); err == nil || launched {
				t.Fatal("mismatched immutable route launched")
			}
			launched = false
			if err = s.startGate(context.Background(), job{Agent: root}, func() error { launched = true; return nil }); err == nil || launched {
				t.Fatal("cloud start gate bypassed quota")
			}
			if _, err = s.db.Exec(`UPDATE projects SET stopped=1 WHERE id='alpha'`); err != nil {
				t.Fatal(err)
			}
			launched = false
			if err = s.startGate(context.Background(), *local, func() error { launched = true; return nil }); err == nil || launched {
				t.Fatal("local start gate bypassed project stop")
			}
			if _, err = s.db.Exec(`UPDATE projects SET stopped=0 WHERE id='alpha'`); err != nil {
				t.Fatal(err)
			}
			if cloud, err := s.claim(map[string]bool{worker: true}); err != nil || cloud != nil {
				t.Fatalf("cloud quota bypassed: %+v %v", cloud, err)
			}
			s.usageMu.Lock()
			s.usage = weeklySample{known: true, observed: time.Now(), value: runtimeapi.WeeklyUsage{Remaining: 31}}
			s.usageMu.Unlock()
			cloud, err := s.claim(map[string]bool{worker: true})
			if err != nil || cloud == nil || cloud.Agent != root || cloud.Request.Provider != "" {
				t.Fatalf("cloud did not resume: %+v %v", cloud, err)
			}
		})
	}
}
func TestLocalCompletionKeepsCloudReviewQueuedUntilAllowance(t *testing.T) {
	s, task, po, _ := continuationFixture(t)
	defer s.Close()
	provider := "local:" + newID()
	if _, err := s.db.Exec(`INSERT INTO local_model_providers(id,name,enabled,port) VALUES(?,'Local',1,8000)`, provider); err != nil {
		t.Fatal(err)
	}
	s.setupMu.Lock()
	s.models = []string{qualifiedModelID(provider, "model")}
	s.modelsSource = "fixture"
	s.modelsAt = time.Now()
	s.setupMu.Unlock()
	assignment := activeAssignment(t, s, task, po)
	result := runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "create_worker", Title: "LocalWorker", Provider: provider, Model: "model"}, {Type: "queue_work_item", Title: "Inspect", Body: "Inspect authorized inputs.", Recipient: "LocalWorker"}}}
	if err := s.complete(assignment, result, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`UPDATE usage_settings SET enabled=1,warn=40,reserve=30 WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	work, err := s.claim(nil)
	if err != nil || work == nil || work.Kind != "work" {
		t.Fatalf("local work: %+v %v", work, err)
	}
	if err = s.complete(*work, runtimeapi.Result{Text: "Result delivered."}, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	var reviewCount int
	if err = s.db.QueryRow(`SELECT count(*) FROM jobs WHERE agent_id=? AND kind='review' AND status='pending'`, po).Scan(&reviewCount); err != nil || reviewCount != 1 {
		t.Fatalf("review receipt queued=%d: %v", reviewCount, err)
	}
	if next, err := s.claim(nil); err != nil || next != nil {
		t.Fatalf("cloud review unexpectedly claimed %+v %v", next, err)
	}
	// Keep the unrelated parent planning turn pending while selecting the
	// independently queued review in this focused scheduling assertion.
	if _, err := s.db.Exec(`UPDATE jobs SET next_at=? WHERE kind='po_followup' AND status='pending'`, now()+60000); err != nil {
		t.Fatal(err)
	}
	s.usageMu.Lock()
	s.usage = weeklySample{known: true, observed: time.Now(), value: runtimeapi.WeeklyUsage{Remaining: 31}}
	s.usageMu.Unlock()
	review, err := s.claim(nil)
	if err != nil || review == nil || review.Kind != "review" {
		t.Fatalf("review not resumed %+v %v", review, err)
	}
}
