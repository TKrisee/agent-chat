package service

import (
	"database/sql"
	"strings"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

func TestPOApprovalDeliveryIsDurableAndPrivate(t *testing.T) {
	s, task, po, _ := continuationFixture(t)
	defer s.Close()
	if err := s.write(func(tx *sql.Tx) error {
		return addMessage(tx, newID(), operator, po, "operator", "private sentinel", "alpha", task)
	}); err != nil {
		t.Fatal(err)
	}
	j := activeAssignment(t, s, task, po)
	if err := s.complete(j, runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "request_approval", Project: "alpha", Title: "Choose roster", Body: "Choose A or B."}}}, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	var id, message, text string
	if err := s.db.QueryRow(`SELECT a.id,d.message_id,m.text FROM approvals a JOIN approval_deliveries d ON d.approval_id=a.id JOIN messages m ON m.id=d.message_id WHERE a.task_id=? AND m.sender='root' AND m.recipient='operator'`, task).Scan(&id, &message, &text); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(text, "Choose roster") || !strings.Contains(text, "Choose A or B.") || strings.Contains(text, "private sentinel") {
		t.Fatalf("incorrect delivery %q", text)
	}
	state, err := s.state()
	if err != nil {
		t.Fatal(err)
	}
	linked := false
	for _, m := range state.Messages {
		if m.ID == message && m.ApprovalID == id {
			linked = true
		}
		if m.Sender == root && strings.Contains(m.Text, "private sentinel") {
			t.Fatal("private message exposed")
		}
	}
	if !linked {
		t.Fatal("approval ID absent from visible delivery")
	}
	for _, approval := range state.Approvals {
		if approval.ID == id && (approval.MessageID != message || approval.RoomID != "dm:operator:root") {
			t.Fatalf("approval did not retain its visible delivery: %+v", approval)
		}
	}
	if err := s.write(deliverPendingApprovals); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := s.db.QueryRow(`SELECT count(*) FROM approval_deliveries WHERE approval_id=? AND message_id=?`, id, message).Scan(&n); err != nil || n != 1 {
		t.Fatalf("duplicates=%d %v", n, err)
	}
}

func TestRejectedMixedApprovalDoesNotDeliver(t *testing.T) {
	s, task, po, _ := continuationFixture(t)
	defer s.Close()
	j := activeAssignment(t, s, task, po)
	result := runtimeapi.Result{Actions: []runtimeapi.Action{{Type: "queue_worker", Project: "alpha", Body: "work"}, {Type: "request_approval", Project: "alpha", Title: "Decision", Body: "Choose."}}}
	if err := s.complete(j, result, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := s.db.QueryRow(`SELECT count(*) FROM approval_deliveries`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("deliveries=%d %v", n, err)
	}
}

func TestPendingApprovalBackfillAndPriorDelivery(t *testing.T) {
	for _, prior := range []bool{false, true} {
		t.Run(map[bool]string{false: "new", true: "existing"}[prior], func(t *testing.T) {
			s, task, po, _ := continuationFixture(t)
			defer s.Close()
			id := newID()
			if err := s.write(func(tx *sql.Tx) error {
				if _, err := tx.Exec(`INSERT INTO approvals VALUES(?,'alpha',?,?,'Decision','Exact choices','pending')`, id, task, po); err != nil {
					return err
				}
				if prior {
					return addMessage(tx, newID(), root, operator, "root", "Decision: Exact choices", "alpha", task)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			for i := 0; i < 2; i++ {
				if err := s.write(deliverPendingApprovals); err != nil {
					t.Fatal(err)
				}
			}
			var n int
			want := 1
			if prior {
				want = 2
			}
			if err := s.db.QueryRow(`SELECT count(*) FROM messages WHERE sender='root' AND recipient='operator' AND task_id=? AND instr(text,'Exact choices')>0`, task).Scan(&n); err != nil || n != want {
				t.Fatalf("deliveries=%d %v", n, err)
			}
			if prior {
				var linked string
				if err := s.db.QueryRow(`SELECT m.text FROM approval_deliveries d JOIN messages m ON m.id=d.message_id WHERE d.approval_id=?`, id).Scan(&linked); err != nil || linked == "Decision: Exact choices" {
					t.Fatalf("unrelated message linked: %q %v", linked, err)
				}
			}
		})
	}
}

func TestPendingApprovalMediaDoesNotBorrowPrivateDelivery(t *testing.T) {
	s, task, po, _ := continuationFixture(t)
	defer s.Close()
	unlinked, privateApproval, privateMessage := newID(), newID(), newID()
	if err := s.write(func(tx *sql.Tx) error {
		for _, id := range []string{unlinked, privateApproval} {
			if _, err := tx.Exec(`INSERT INTO approvals VALUES(?,'alpha',?,'root','Decision','Exact choices','pending')`, id, task); err != nil {
				return err
			}
		}
		if err := addMessage(tx, privateMessage, po, root, "agent", "Internal only", "alpha", task); err != nil {
			return err
		}
		_, err := tx.Exec("INSERT INTO approval_deliveries(approval_id,message_id) VALUES(?,?)", privateApproval, privateMessage)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	state, err := s.state()
	if err != nil {
		t.Fatal(err)
	}
	got := make(map[string]Approval)
	for _, approval := range state.Approvals {
		got[approval.ID] = approval
	}
	if a := got[unlinked]; a.ID != unlinked || a.RoomID != "dm:operator:root" || a.MessageID != "" || len(a.Attachments) != 0 {
		t.Fatalf("wrong Root legacy fallback: %+v", a)
	}
	if a := got[privateApproval]; a.ID != privateApproval || a.RoomID != "" || a.MessageID != "" || len(a.Attachments) != 0 {
		t.Fatalf("private delivery exposed or incorrectly replaced: %+v", a)
	}
}

func TestRootApprovalDeliveryAnchorsNewAndPreviouslyUnlinkedApprovals(t *testing.T) {
	f := newFastHandoffE2E(t)
	defer f.s.Close()
	if code := postBacklogIntake(f.s, newID(), "Compare the two fixture options."); code != 201 {
		t.Fatal(code)
	}
	j := claimBacklogStep(t, f.s, "operator_message")
	completeBacklogStep(t, f.s, j, runtimeapi.Result{Actions: []runtimeapi.Action{{
		Type: "request_approval", Title: "Choose a launch day", Body: "Choose Tuesday or Friday.",
	}}})
	var newApproval, newMessage string
	if err := f.s.db.QueryRow(`SELECT a.id,d.message_id FROM approvals a JOIN approval_deliveries d ON d.approval_id=a.id
		WHERE a.requested_by='root' AND a.title='Choose a launch day'`).Scan(&newApproval, &newMessage); err != nil {
		t.Fatal(err)
	}
	legacy, historical, decided := newID(), newID(), newID()
	if err := f.s.write(func(tx *sql.Tx) error {
		if _, err := tx.Exec(`INSERT INTO approvals(id,requested_by,title,body,status) VALUES
			(?,'root','Choose archive size','Choose short or full.','pending'),
			(?,'root','Past choice','Previously answered.','approved')`, legacy, decided); err != nil {
			return err
		}
		return addMessage(tx, historical, root, operator, "root", "Choose archive size", "", "")
	}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := f.s.write(deliverPendingApprovals); err != nil {
			t.Fatal(err)
		}
	}
	view, err := f.s.state()
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{newApproval: "Choose Tuesday or Friday.", legacy: "Choose short or full."}
	anchors := map[string]string{}
	for _, a := range view.Approvals {
		if a.ID == decided && a.MessageID != "" {
			t.Fatal("already decided historical approval was backfilled")
		}
		if _, ok := want[a.ID]; !ok {
			continue
		}
		if a.RoomID != directRoom(root, operator) || a.MessageID == "" || a.MessageID == historical {
			t.Fatalf("incorrect approval anchor: %+v", a)
		}
		anchors[a.ID] = a.MessageID
	}
	if len(anchors) != 2 || anchors[newApproval] != newMessage {
		t.Fatalf("anchors changed or missing: %v", anchors)
	}
	for _, m := range view.Messages {
		if anchors[m.ApprovalID] != m.ID {
			continue
		}
		if !strings.HasPrefix(m.Text, "Root requests your decision:") || !strings.Contains(m.Text, want[m.ApprovalID]) {
			t.Fatalf("incorrect canonical delivery: %q", m.Text)
		}
		delete(want, m.ApprovalID)
	}
	if len(want) != 0 {
		t.Fatalf("canonical messages missing: %v", want)
	}
}
