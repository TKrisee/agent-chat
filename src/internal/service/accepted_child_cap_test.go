package service

import (
	"database/sql"
	"fmt"
	"testing"
)

func TestAcceptedChildEvidenceCapCountsReportsNotAliases(t *testing.T) {
	s := openTest(t, t.TempDir())
	defer s.Close()
	err := s.write(func(tx *sql.Tx) error {
		for _, q := range []string{`INSERT INTO projects(id,name,po_id,workspace) VALUES('p','project','po','/tmp/p')`, `INSERT INTO agents(id,name,role,project_id,model,effort) VALUES('po','PO','po','p','m','low'),('worker','Worker','worker','p','m','low')`, `INSERT INTO tasks(id,project_id,title,status,owner_id) VALUES('parent','p','parent','assigned','po')`} {
			if _, err := tx.Exec(q); err != nil {
				return err
			}
		}
		for i := 0; i < 15; i++ {
			child := fmt.Sprintf("child-%d", i)
			assignment := newID()
			receipt := newID()
			report := newID()
			artifact := newID()
			if _, err := tx.Exec(`INSERT INTO tasks(id,project_id,title,status,owner_id) VALUES(?,'p',?,'completed','po')`, child, child); err != nil {
				return err
			}
			if _, err := tx.Exec(`INSERT INTO po_work_items(parent_task_id,child_task_id) VALUES('parent',?)`, child); err != nil {
				return err
			}
			if err := addMessage(tx, assignment, "po", "worker", "po", "work", "p", child); err != nil {
				return err
			}
			if err := addMessage(tx, receipt, "worker", "po", "worker", "receipt", "p", child); err != nil {
				return err
			}
			if err := addMessage(tx, report, "po", "po", "po", "report", "p", child); err != nil {
				return err
			}
			if _, err := tx.Exec(`INSERT INTO jobs(id,agent_id,project_id,task_id,source_id,kind,status,request,next_at) VALUES(?,'worker','p',?,?,'work','completed','{}',0),(?,'po','p',?,?,'review','completed','{}',0)`, newID(), child, assignment, report, child, receipt); err != nil {
				return err
			}
			if _, err := tx.Exec(`INSERT INTO accepted_task_reports(task_id,message_id,job_id) VALUES(?,?,?)`, child, report, report); err != nil {
				return err
			}
			if _, err := tx.Exec(`INSERT INTO attachments(id,message_id,name,media_type,content) VALUES(?,?,'artifact','text/plain',X'31')`, artifact, receipt); err != nil {
				return err
			}
			if i != 0 {
				if _, err := tx.Exec(`INSERT INTO attachment_shares(message_id,attachment_id) VALUES(?,?)`, report, artifact); err != nil {
					return err
				}
			}
			if i == 1 {
				if _, err := tx.Exec(`INSERT INTO attachments(id,message_id,name,media_type,content) VALUES(?,?,'report-only','text/plain',X'32')`, newID(), report); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	query := `SELECT id,sender,role,text,seq,group_recipient,recipient,room_id FROM (SELECT '' AS id,'' AS sender,'' AS role,'' AS text,0 AS seq,'' AS group_recipient,'' AS recipient,'' AS room_id WHERE 0` + acceptedChildReportContextQuery + `)`
	rows, err := s.db.Query(query, "po", directRoom("po", "po"), "parent", "p", "")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	n, workers, reports := 0, 0, 0
	for rows.Next() {
		var id, sender, role, text, group, recipient, room string
		var seq int64
		if err := rows.Scan(&id, &sender, &role, &text, &seq, &group, &recipient, &room); err != nil {
			t.Fatal(err)
		}
		if role == "worker" && text == "receipt" {
			workers++
		} else if role == "po" && text == "report" {
			reports++
		} else {
			t.Fatalf("unexpected context role %q text %q", role, text)
		}
		n++
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if n != 16 || workers != 15 || reports != 1 {
		t.Fatalf("got %d messages (%d workers, %d reports), want 15 worker receipts and one report with unique evidence", n, workers, reports)
	}
}
