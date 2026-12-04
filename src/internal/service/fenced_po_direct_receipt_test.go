package service

import (
	"context"
	"database/sql"
	"slices"
	"strings"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

func TestFencedPODirectReceiptKeepsOrdinaryWorkAndPrivateLink(t *testing.T) {
	for _, caseName := range []string{"historical", "new", "foreign channel", "attachment", "stale after claim", "foreign task", "fence cleared", "retired after claim"} {
		t.Run(caseName, func(t *testing.T) {
			ctx := context.Background()
			s, task, po, worker := continuationFixture(t)
			defer s.Close()
			const originText = "Keep the exact named recording with the existing assignment and tell me when work can progress."
			source := newID()
			post := func() {
				t.Helper()
				if caseName == "attachment" {
					_, err := s.userMessageWithFiles(ctx, source, po, "", originText, "", nil, []operatorFile{{Name: "note.txt", MediaType: "text/plain", Content: []byte("hello")}})
					if err != nil {
						t.Fatal(err)
					}
					return
				}
				if _, err := s.userMessage(ctx, source, po, "", originText, "", nil); err != nil {
					t.Fatal(err)
				}
			}
			if caseName == "historical" || caseName == "foreign channel" {
				post()
			}
			var fence, prior string
			if err := s.write(func(tx *sql.Tx) error {
				if err := tx.QueryRow("SELECT id FROM jobs WHERE task_id=? AND kind='assignment'", task).Scan(&fence); err != nil {
					return err
				}
				a, err := getAgent(tx, po)
				if err != nil {
					return err
				}
				prior, _, err = s.bindPersistentWorkspace(tx, a, "alpha", fence)
				if err != nil {
					return err
				}
				if _, err = tx.Exec("UPDATE jobs SET status='uncertain',diagnostic='prior effects unknown' WHERE id=?", fence); err != nil {
					return err
				}
				if caseName == "foreign channel" {
					_, err = tx.Exec("UPDATE messages SET room_id='dm:foreign:operator' WHERE id=?", source)
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if caseName != "historical" && caseName != "foreign channel" {
				post()
			}
			for range 2 {
				if err := s.reconcileFencedParentOutcomes(); err != nil {
					t.Fatal(err)
				}
			}
			if caseName == "attachment" || caseName == "foreign channel" {
				var n int
				if err := s.db.QueryRow("SELECT count(*) FROM fenced_po_direct_receipts WHERE source_id=?", source).Scan(&n); err != nil || n != 0 {
					t.Fatalf("unscoped receipts=%d %v", n, err)
				}
				return
			}
			if caseName == "fence cleared" {
				if _, err := s.db.Exec("UPDATE jobs SET status='completed' WHERE id=?", fence); err != nil {
					t.Fatal(err)
				}
				j := claimBacklogStep(t, s, "operator_message")
				if j.Source != source || strings.Contains(j.Request.Instructions, "already received") {
					t.Fatalf("ordinary route no longer prioritized: %+v", j.Request)
				}
				return
			}
			j := claimBacklogStep(t, s, runtimeapi.FencedPODirectReceiptKind)
			if j.Source != source || j.Request.Workspace == prior || len(j.Request.Context) != 1 || j.Request.Context[0].Text != originText {
				t.Fatalf("wrong receipt context: %+v", j.Request)
			}
			if caseName == "stale after claim" {
				if _, err := s.db.Exec("UPDATE messages SET text='replaced' WHERE id=?", source); err != nil {
					t.Fatal(err)
				}
			}
			if caseName == "retired after claim" {
				if err := s.write(func(tx *sql.Tx) error {
					id := newID()
					if _, err := tx.Exec("INSERT INTO operator_task_retirements VALUES(?,?,?,?,?)", id, task, fence, "fixture retirement", now()); err != nil {
						return err
					}
					_, err := tx.Exec("INSERT INTO project_team_retired(kind,id,task_retirement_id) VALUES('task',?,?)", task, id)
					return err
				}); err != nil {
					t.Fatal(err)
				}
			}
			started := false
			const replyText = "I received the recording choice. The existing assignment still needs the file."
			run := fastHandoffTestRunner(func(ctx context.Context, req runtimeapi.Request) (runtimeapi.Result, error) {
				if err := runtimeapi.StartThroughGate(ctx, func() error { started = true; return nil }); err != nil {
					return runtimeapi.Result{}, err
				}
				runtimeapi.NotifyStart(ctx)
				target := task
				if caseName == "foreign task" {
					target = newID()
				}
				return runtimeapi.Result{Text: replyText, Actions: []runtimeapi.Action{{Type: runtimeapi.FencedPODirectReceiptLinkAction, Project: "alpha", Task: target}}}, nil
			})
			if err := s.runJob(ctx, run, j); err != nil {
				t.Fatal(err)
			}
			if started == (caseName == "stale after claim") {
				t.Fatalf("unexpected start: %v", started)
			}
			if caseName == "stale after claim" || caseName == "foreign task" {
				var n int
				if err := s.db.QueryRow(`SELECT count(*) FROM fenced_po_direct_receipts WHERE source_id=? AND (reply_id IS NOT NULL OR linked_task_id IS NOT NULL)`, source).Scan(&n); err != nil || n != 0 {
					t.Fatalf("invalid receipt applied: %d %v", n, err)
				}
				return
			}
			if caseName == "retired after claim" {
				var n int
				err := s.db.QueryRow(`SELECT count(*) FROM fenced_po_direct_receipts d JOIN messages m ON m.id=d.reply_id
	 WHERE d.source_id=? AND d.linked_task_id IS NULL AND m.text LIKE '%assignment became unavailable%'`, source).Scan(&n)
				if n != 1 || err != nil {
					t.Fatalf("acknowledgement lost after retirement, count=%d err=%v", n, err)
				}
				return
			}
			if err := s.reconcileFencedParentOutcomes(); err != nil {
				t.Fatal(err)
			}
			var n int
			err := s.db.QueryRow(`SELECT count(*) FROM fenced_po_direct_receipts d JOIN jobs original ON original.id=d.original_job_id AND original.status='pending'
			 JOIN jobs old ON old.id=d.fence_job_id AND old.status='uncertain' JOIN messages reply ON reply.id=d.reply_id
			 JOIN message_replies r ON r.message_id=reply.id AND r.parent_id=d.source_id
			 WHERE d.source_id=? AND d.linked_task_id=? AND reply.recipient='operator' AND reply.text=?`, source, task, replyText).Scan(&n)
			if n != 1 || err != nil {
				t.Fatalf("missing private response / original queue: %d %v", n, err)
			}
			if err := s.write(func(tx *sql.Tx) error {
				for _, id := range []string{po, worker} {
					a, err := getAgent(tx, id)
					if err != nil {
						return err
					}
					items, err := s.runtimeContext(tx, a, "alpha", task, "", "assignment")
					if err != nil {
						return err
					}
					found := false
					for _, m := range items {
						found = found || m.ID == source
					}
					if found != (id == po) {
						t.Fatalf("private source visible=%v for %s", found, id)
					}
				}
				_, err := tx.Exec("UPDATE jobs SET status='completed' WHERE id=?", fence)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			ordinary := claimBacklogStep(t, s, "operator_message")
			if ordinary.Source != source || !strings.Contains(ordinary.Request.Instructions, "already received") || !slices.ContainsFunc(ordinary.Request.Context, func(m runtimeapi.Message) bool { return m.Sender == po && m.Text == replyText }) {
				t.Fatalf("ordinary receipt %+v", ordinary)
			}
			if _, err := s.db.Exec("UPDATE jobs SET status='pending',next_at=0 WHERE id=?", ordinary.ID); err != nil {
				t.Fatal(err)
			}
			retry := claimBacklogStep(t, s, "operator_message")
			if retry.ID != ordinary.ID || retry.Request.Instructions != ordinary.Request.Instructions ||
				!slices.EqualFunc(retry.Request.Context, ordinary.Request.Context, func(a, b runtimeapi.Message) bool { return a.ID == b.ID && a.Text == b.Text }) {
				t.Fatal("retry changed the durable ordinary request")
			}
			completeBacklogStep(t, s, retry, runtimeapi.Result{Text: replyText})

			if err := s.db.QueryRow("SELECT count(*) FROM messages WHERE text=? AND recipient='operator'", replyText).Scan(&n); err != nil || n != 1 {
				t.Fatalf("duplicate reply: %d %v", n, err)
			}
		})
	}
}

func TestFencedPODirectReceiptProjectsOnlyPinnedSavedIssue(t *testing.T) {
	f := newStalledBackboneFixture(t)
	source := newID()
	const sourceText = "Retain the exact source lookup details with the existing movement assignment."
	if err := f.s.write(func(tx *sql.Tx) error {
		po, err := getAgent(tx, f.po)
		if err != nil {
			return err
		}
		var previous string
		if err = tx.QueryRow("SELECT id FROM jobs WHERE agent_id=? AND kind='assignment' ORDER BY rowid LIMIT 1", f.po).Scan(&previous); err != nil {
			return err
		}
		if _, _, err = f.s.bindPersistentWorkspace(tx, po, "alpha", previous); err != nil {
			return err
		}
		_, err = tx.Exec("UPDATE jobs SET status='uncertain' WHERE id=?", previous)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.userMessage(context.Background(), source, f.po, "", sourceText, "", nil); err != nil {
		t.Fatal(err)
	}
	if err := f.s.write(func(tx *sql.Tx) error {
		before, err := f.s.stalledBacklogOffer(tx, f.snapshot)
		if err != nil {
			return err
		}
		raw, err := scanJob(tx.QueryRow("SELECT "+jobColumns+" FROM jobs j WHERE kind=? AND source_id=?", runtimeapi.FencedPODirectReceiptKind, source))
		if err != nil {
			return err
		}
		if err = raw.decodeRequest(); err != nil {
			return err
		}
		po, err := getAgent(tx, f.po)
		if err != nil {
			return err
		}
		reply := runtimeapi.Result{Text: "I have the details.", Actions: []runtimeapi.Action{{Type: runtimeapi.FencedPODirectReceiptLinkAction, Project: "alpha", Task: f.parent, BacklogIssueID: stalledFirstIssue}}}
		if err = f.s.applyFencedPODirectReceipt(tx, po, raw.job, reply, nil); err != nil {
			return err
		}
		after, err := f.s.stalledBacklogOffer(tx, f.snapshot)
		if err != nil {
			return err
		}
		if after.key == "" || after.key == before.key {
			t.Fatal("private issue evidence did not change the offered plan identity")
		}
		if !slices.ContainsFunc(after.issues, func(i runtimeapi.BacklogIssue) bool {
			return i.ID == stalledFirstIssue && strings.Contains(i.Description, sourceText)
		}) {
			t.Fatal("selected issue omitted exact private source")
		}
		if !slices.ContainsFunc(after.issues, func(i runtimeapi.BacklogIssue) bool {
			return i.ID == stalledSecondIssue && !strings.Contains(i.Description, sourceText)
		}) {
			t.Fatal("independent peer issue missing or saw exact private source")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
