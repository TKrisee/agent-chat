package service

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

func TestPOReplyForwardsExactOperatorEvidenceWithoutNewFiles(t *testing.T) {
	s, _, po, _ := continuationFixture(t)
	defer s.Close()
	ctx := context.Background()
	origin := newID()
	const evidence = "Previously supplied reference bytes."
	if created, err := s.userMessageWithFiles(ctx, origin, po, "", "Return my existing evidence in this conversation.", "", nil,
		[]operatorFile{{Name: "evidence.txt", MediaType: "text/plain", Content: []byte(evidence)}}); err != nil || !created {
		t.Fatalf("operator input created=%v: %v", created, err)
	}
	j, err := s.claim(nil)
	if err != nil || j == nil || j.Kind != "operator_message" || j.Agent != po {
		t.Fatalf("operator reply claim: %+v %v", j, err)
	}
	var id string
	if err := s.db.QueryRow("SELECT id FROM attachments WHERE message_id=?", origin).Scan(&id); err != nil {
		t.Fatal(err)
	}
	canonical := runtimeapi.Attachment{Path: filepath.Join(s.dir, "attachments", id), Name: "evidence.txt", MediaType: "text/plain"}
	for _, bad := range []runtimeapi.Attachment{
		{Path: filepath.Join(j.Request.Workspace, "new.png"), Name: "new.png", MediaType: "image/png"},
		{Path: canonical.Path, Name: "rewritten.txt", MediaType: "text/plain"},
	} {
		if _, err := s.uploadAttachments(s.db, *j, runtimeapi.Result{Attachments: []runtimeapi.Attachment{bad}}); err != errPOWorkspaceAttachment {
			t.Fatalf("unoffered PO output accepted: %+v %v", bad, err)
		}
	}
	runner := fastHandoffTestRunner(func(ctx context.Context, req runtimeapi.Request) (runtimeapi.Result, error) {
		if err := runtimeapi.StartThroughGate(ctx, func() error { return nil }); err != nil {
			return runtimeapi.Result{}, err
		}
		runtimeapi.NotifyStart(ctx)
		return runtimeapi.Result{Text: "Here is the existing evidence.", Attachments: []runtimeapi.Attachment{canonical}}, nil
	})
	if err := s.runJob(ctx, runner, *j); err != nil {
		t.Fatal(err)
	}
	var content string
	var fileCount int
	if err := s.db.QueryRow(`SELECT CAST(a.content AS TEXT),(SELECT count(*) FROM attachments)
		FROM attachments a JOIN attachment_shares link ON link.attachment_id=a.id JOIN messages reply ON reply.id=link.message_id
		WHERE a.id=? AND reply.sender=? AND reply.recipient='operator' AND reply.text='Here is the existing evidence.'`,
		id, po).Scan(&content, &fileCount); err != nil || content != evidence || fileCount != 1 {
		t.Fatalf("forwarded file %q, original count %d: %v", content, fileCount, err)
	}
}

func TestPOReadbackPinsOnlyBoundedStoredText(t *testing.T) {
	s, task, po, worker := continuationFixture(t)
	defer s.Close()
	receipt, other := newID(), newID()
	inputs := []struct {
		id, message, media string
		bytes              []byte
	}{
		{newID(), receipt, "text/plain", []byte("Exact tracker revision 5.")},
		{newID(), receipt, "text/plain", []byte{0xff}},
		{newID(), receipt, "text/plain", make([]byte, poAttachmentTextFileLimit+1)},
		{newID(), receipt, "image/png", []byte("not text evidence")},
		{newID(), other, "text/plain", []byte("unrelated private bytes")},
	}
	if err := s.write(func(tx *sql.Tx) error {
		if err := addMessage(tx, receipt, worker, po, "worker", "Scoped receipt", "alpha", task); err != nil {
			return err
		}
		if err := addMessage(tx, other, worker, worker, "worker", "Private note", "alpha", task); err != nil {
			return err
		}
		message := runtimeapi.Message{ID: receipt, Role: "worker"}
		for _, fixture := range inputs {
			if _, err := tx.Exec(`INSERT INTO attachments VALUES(?,?,?,?,?)`, fixture.id, fixture.message, "evidence", fixture.media, fixture.bytes); err != nil {
				return err
			}
			message.Attachments = append(message.Attachments, runtimeapi.AttachmentRef{ID: fixture.id, MediaType: fixture.media})
		}
		if err := pinPOAttachmentText(tx, []runtimeapi.Message{message}); err != nil {
			return err
		}
		for i, ref := range message.Attachments {
			if i == 0 {
				if ref.InlineText == nil || ref.InlineText.Text != string(inputs[i].bytes) || len(ref.InlineText.SHA256) != 64 {
					t.Errorf("missing exact readback evidence: %+v", ref.InlineText)
				}
			} else if ref.InlineText != nil {
				t.Errorf("unsupported or unrelated attachment was exposed at position %d", i)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
