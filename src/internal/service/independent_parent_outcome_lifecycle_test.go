package service

import (
	"database/sql"
	"fmt"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

func TestIndependentParentOutcomeDeliverySettlement(t *testing.T) {
	for _, tc := range []struct {
		name, transition, status, notice string
		release                          bool
	}{
		{name: "unclaimed stale authority", transition: "claim", status: "completed", release: true},
		{name: "already attempted", transition: "claimed", status: "completed", notice: "independent-outcome-stale:"},
		{name: "deterministic result rejection", transition: "rejected", status: "completed", notice: "independent-outcome-rejected:"},
		{name: "uncertain result", transition: "uncertain", status: "uncertain", notice: "independent-outcome-uncertain:"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, parent, po, _ := continuationFixture(t)
			defer s.Close()
			wake := job{ID: newID(), Source: newID(), Project: "alpha", Task: parent, Agent: po, Kind: "po_followup", Request: runtimeapi.Request{Role: "po", IndependentParentOutcome: true}}
			old, fenced, oldSource := newID(), newID(), newID()
			var event string
			if err := s.write(func(tx *sql.Tx) error {
				var assignment string
				if err := tx.QueryRow(`SELECT source_id FROM jobs WHERE task_id=? AND kind='assignment'`, parent).Scan(&assignment); err != nil {
					return err
				}
				for _, source := range []string{oldSource, wake.Source} {
					if err := addMessage(tx, source, "service", po, "system", "Scoped outcome", wake.Project, wake.Task); err != nil {
						return err
					}
				}
				for _, entry := range []struct{ id, kind, source, status string }{{old, "review", oldSource, "uncertain"}, {fenced, "po_followup", oldSource, "completed"}, {wake.ID, wake.Kind, wake.Source, "pending"}} {
					if _, err := tx.Exec(`INSERT INTO jobs(id,agent_id,project_id,task_id,source_id,kind,status,request,next_at) VALUES(?,?,?,?,?,?,?,'{}',0)`,
						entry.id, po, wake.Project, wake.Task, entry.source, entry.kind, entry.status); err != nil {
						return err
					}
				}
				if _, err := tx.Exec(`INSERT INTO po_independent_outcome_wakes VALUES(?,?,?,?,?,?)`, wake.Source, parent, assignment, fenced, old, "fixture-revision"); err != nil {
					return err
				}
				child, source := newID(), newID()
				if _, err := tx.Exec(`INSERT INTO tasks VALUES(?,?,'Completed child','completed',?)`, child, wake.Project, po); err != nil {
					return err
				}
				if err := addMessage(tx, source, po, po, "po", "Child settled", wake.Project, child); err != nil {
					return err
				}
				event = newID()
				if _, err := tx.Exec(`INSERT INTO jobs(id,agent_id,project_id,task_id,source_id,kind,status,request,next_at) VALUES(?,?,?,?,?,'review','completed','{}',0)`, event, po, wake.Project, child, source); err != nil {
					return err
				}
				if _, err := tx.Exec(`INSERT INTO po_parent_outcome_events VALUES(?,?,?,?),(?,?,?,?)`, old, parent, parent, oldSource, event, parent, child, wake.Source); err != nil {
					return err
				}
				if tc.transition == "claimed" {
					return timingClaim(tx, wake.ID)
				}
				if tc.transition == "rejected" || tc.transition == "uncertain" {
					_, err := tx.Exec(`UPDATE jobs SET status='submitted' WHERE id=?`, wake.ID)
					return err
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			switch tc.transition {
			case "uncertain":
				if err := s.disposition(wake.ID, "uncertain", "Fixture runner outcome requires review", 0); err != nil {
					t.Fatal(err)
				}
			case "rejected":
				if err := s.complete(wake, runtimeapi.Result{}, nil, nil, fmt.Errorf("%w: rejected fixture proposal", errWorkflow)); err != nil {
					t.Fatal(err)
				}
				if err := s.disposition(wake.ID, "uncertain", "Late fixture response", 0); err != nil {
					t.Fatal(err)
				}
				var notices int
				if err := s.db.QueryRow(`SELECT count(*) FROM workflow_notices WHERE event_key=?`, "independent-outcome-uncertain:"+wake.ID).Scan(&notices); err != nil || notices != 0 {
					t.Fatalf("completed wake received a false uncertainty notice: count=%d error=%v", notices, err)
				}
			default:
				if claim, err := s.claim(nil); err != nil || claim != nil {
					t.Fatalf("stale outcome was claimed: %v %v", claim, err)
				}
			}
			var delivered sql.NullString
			var currentStatus, oldStatus, oldDelivery, parentStatus string
			if err := s.db.QueryRow(`SELECT e.delivered_source_id,w.status,old.status,previous.delivered_source_id,t.status
				FROM po_parent_outcome_events e JOIN jobs w ON w.id=? JOIN jobs old ON old.id=?
				JOIN po_parent_outcome_events previous ON previous.job_id=old.id JOIN tasks t ON t.id=w.task_id WHERE e.job_id=?`, wake.ID, old, event).
				Scan(&delivered, &currentStatus, &oldStatus, &oldDelivery, &parentStatus); err != nil {
				t.Fatal(err)
			}
			if delivered.Valid == tc.release || (delivered.Valid && delivered.String != wake.Source) || currentStatus != tc.status || oldStatus != "uncertain" || oldDelivery != oldSource || parentStatus != "assigned" {
				t.Fatalf("delivery=%v wake=%s previous=%s old delivery=%s parent=%s", delivered, currentStatus, oldStatus, oldDelivery, parentStatus)
			}
			if tc.notice != "" {
				var visible int
				if err := s.db.QueryRow(`SELECT count(*) FROM workflow_notices n JOIN messages m ON m.id=n.message_id
					WHERE n.event_key=? AND instr(m.text,?)>0`, tc.notice+wake.ID, wake.ID).Scan(&visible); err != nil || visible != 1 {
					t.Fatalf("visible notices=%d error=%v", visible, err)
				}
			}
			if tc.transition == "claimed" {
				var exactCount int
				if err := s.db.QueryRow(`SELECT count(*) FROM workflow_notices n JOIN messages m ON m.id=n.message_id
					WHERE n.event_key=? AND instr(m.text,'1 delivered child events remain reserved')>0`, tc.notice+wake.ID).Scan(&exactCount); err != nil || exactCount != 1 {
					t.Fatalf("exact retained-event count was not reported: count=%d error=%v", exactCount, err)
				}
			}
		})
	}
}
