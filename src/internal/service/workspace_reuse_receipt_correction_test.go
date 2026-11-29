package service

import (
	"database/sql"
	"testing"
)

func TestWorkspaceSourceProvenReceiptOnlyCorrection(t *testing.T) {
	for _, variant := range []string{"correction", "recovery", "unmarked", "wrong_receipt", "failed_correction", "second_work", "uncertain_work"} {
		t.Run(variant, func(t *testing.T) {
			s, parent, po, worker := continuationFixture(t)
			defer s.Close()
			child, input, receipt, source, work, review, follow := newID(), newID(), newID(), newID(), newID(), newID(), newID()
			err := s.write(func(tx *sql.Tx) error {
				if _, e := tx.Exec(`INSERT INTO tasks VALUES(?,'alpha','child','completed',?)`, child, po); e != nil {
					return e
				}
				if _, e := tx.Exec(`INSERT INTO po_work_items VALUES(?,?)`, parent, child); e != nil {
					return e
				}
				if e := addMessage(tx, input, po, worker, "po", "assignment", "alpha", child); e != nil {
					return e
				}
				if e := addMessage(tx, receipt, worker, po, "worker", "receipt", "alpha", child); e != nil {
					return e
				}
				if e := addMessage(tx, source, po, po, "po", "correction", "alpha", child); e != nil {
					return e
				}
				if _, e := tx.Exec(`INSERT INTO jobs(id,agent_id,project_id,task_id,source_id,kind,status,request,next_at) VALUES(?,?,?,?,?,'work','completed',?,0)`, work, worker, "alpha", child, input, []byte("{}")); e != nil {
					return e
				}
				if _, e := tx.Exec(`INSERT INTO jobs(id,agent_id,project_id,task_id,source_id,kind,status,request,diagnostic,next_at) VALUES(?,?,?,?,?,'review','completed',?,'invalid runtime result',0)`, review, po, "alpha", child, receipt, []byte("{}")); e != nil {
					return e
				}
				r := receipt
				if variant == "wrong_receipt" {
					r = input
				}
				if _, e := tx.Exec(`INSERT INTO po_followups(source_id,trigger_id,ordinal,phase,assignment_id,review_id) VALUES(?,?,1,'review',?,?)`, source, review, input, r); e != nil {
					return e
				}
				if _, e := tx.Exec(`INSERT INTO jobs(id,agent_id,project_id,task_id,source_id,kind,status,request,result,diagnostic,next_at) VALUES(?,?,?,?,?,'po_followup','completed',?,?,?,0)`, follow, po, "alpha", child, source, []byte("{}"), []byte("{}"), func() string {
					if variant == "failed_correction" {
						return "invalid"
					}
					return ""
				}()); e != nil {
					return e
				}
				if variant == "correction" || variant == "recovery" || variant == "wrong_receipt" || variant == "failed_correction" || variant == "second_work" || variant == "uncertain_work" {
					table := "po_child_receipt_corrections"
					if variant == "recovery" {
						table = "po_child_receipt_recoveries"
					}
					if _, e := tx.Exec(`INSERT INTO `+table+`(source_id,task_id,review_job_id,parent_task_id) VALUES(?,?,?,?)`, source, child, review, parent); e != nil {
						return e
					}
				}
				if variant == "second_work" {
					_, e := tx.Exec(`INSERT INTO jobs(id,agent_id,project_id,task_id,source_id,kind,status,request,next_at) VALUES(?,?,?,?,?,'work','completed',?,0)`, newID(), worker, "alpha", child, receipt, []byte("{}"))
					return e
				}
				if variant == "uncertain_work" {
					_, e := tx.Exec(`UPDATE jobs SET status='uncertain' WHERE id=?`, work)
					return e
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			ok, err := workspaceSourceProven(s.db, work)
			if err != nil {
				t.Fatal(err)
			}
			want := variant == "correction" || variant == "recovery"
			if ok != want {
				t.Fatalf("proven=%v want=%v", ok, want)
			}
		})
	}
}
