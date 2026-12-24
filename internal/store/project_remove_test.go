package store

import (
	"errors"
	"path/filepath"
	"testing"
)

// Remove deletes every row of the project, keeps the rest of the chat, and
// leaves its folders free for a new project.
func TestDeleteProjectRemovesItsRowsAndAllowsFreshIntake(t *testing.T) {
	ctx := t.Context()
	file := filepath.Join(t.TempDir(), "store.sqlite")
	s := openStore(t, file)
	input := ProjectInput{Name: "Example", Folder: t.TempDir()}
	origin, err := s.Send(ctx, SendInput{ChannelID: ShopID, ClientID: "request", Text: "Start a project"})
	if err != nil {
		t.Fatal(err)
	}
	extra := t.TempDir()
	input.CommonDir, input.Extra = filepath.Join(input.Folder, ".git"), []ProjectFolder{{Path: extra, CommonDir: filepath.Join(extra, ".git")}}
	p, ch, err := s.CreateProject(ctx, origin.ID, input)
	if err != nil || len(p.Folders) != 2 {
		t.Fatalf("the project doesn't have both folders: %+v %v", p.Folders, err)
	}
	if err := s.SaveProjectState(ctx, p.ID, nil, []byte(`{"Repository":{"CommonDir":"test-fixture"},"Control":"stop"}`), nil); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveProjectPlan(ctx, p.ID, ProjectPlan{Revision: 1, Milestone: 1,
		Milestones: []Milestone{{Index: 1, Title: "First", State: "current"}},
		Parts:      []Part{{ID: ProjectPartID(p.ID, 1, "part"), Title: "Part", Status: "queued"}}}); err != nil {
		t.Fatal(err)
	}
	attachment, err := s.SaveAttachment(ctx, ch.ID, "note.txt", "text/plain", "file", []byte("synthetic"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Send(ctx, SendInput{ChannelID: ch.ID, ClientID: "pending", Text: "pendingquartz", AttachmentIDs: []string{attachment.ID}}); err != nil {
		t.Fatal(err)
	}
	question, err := s.SaveQuestion(ctx, QuestionInput{ChannelID: ch.ID, ClientID: "ask", Question: "Continue?"})
	if err != nil {
		t.Fatal(err)
	}
	other, otherCh := newProject(t, s, "Other")
	untouched, err := s.Send(ctx, SendInput{ChannelID: otherCh.ID, ClientID: "other", Text: "Other project message"})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = openStore(t, file)
	if _, err := s.QueueControl(ctx, p.ID, "bad", "remove"); !errors.Is(err, ErrInvalid) {
		t.Fatal("remove available via generic control")
	}
	if pending, err := s.ProjectRemovalPending(ctx, p.ID); err != nil || pending {
		t.Fatal("ordinary queued message looked like a removal")
	}
	request, err := s.QueueProjectRemoval(ctx, p.ID, "remove")
	if err != nil || request.Action == nil || request.Action.Kind != "remove" || request.Action.SourceMessageID != p.ID {
		t.Fatalf("queue removal: %v", err)
	}
	if pending, err := s.ProjectRemovalPending(ctx, p.ID); err != nil || !pending {
		t.Fatal("pending removal did not block a new launch")
	}
	before, err := s.Sequence(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteProject(ctx, p.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteProject(ctx, p.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a second delete: %v", err)
	}
	if events, err := s.Events(ctx, before, 200); err != nil || len(events) != 1 || events[0].Type != "resync" {
		t.Fatalf("clients were not told to load a new snapshot: %d %v", len(events), err)
	}
	snap, err := s.Snapshot(ctx)
	if err != nil || len(snap.Projects) != 1 || snap.Projects[0].ID != other.ID || len(snap.Channels) != 2 || len(snap.Parts)+len(snap.Milestones)+len(snap.Inbox) != 0 {
		t.Fatalf("the removed project is still visible: %v", err)
	}
	for _, m := range snap.Messages[ShopID] {
		if m.ProjectChannelID == ch.ID {
			t.Fatal("stale Shop link")
		}
	}
	if len(snap.Messages[ShopID]) != 2 {
		t.Fatal("lost unrelated Shop history")
	}
	if _, err := s.FilterMessages(ctx, ch.ID, "", false, 0, 20); !errors.Is(err, ErrNotFound) {
		t.Fatal("the removed chat is still readable")
	}
	if hits, err := s.Search(ctx, "pendingquartz", "", 0, 20); err != nil || len(hits.Hits) != 0 {
		t.Fatal("the removed chat is still searchable")
	}
	if _, _, err := s.AttachmentContent(ctx, attachment.ID); !errors.Is(err, ErrNotFound) {
		t.Fatal("removed attachment still served")
	}
	if _, err := s.QueueAnswer(ctx, question.ID, "answer", "yes", ""); !errors.Is(err, ErrNotFound) {
		t.Fatal("removed question accepted an answer")
	}
	if pending, err := s.PendingProjectInputs(ctx); err != nil || len(pending) != 1 || pending[0].ID != untouched.ID {
		t.Fatalf("pending inputs: %d %v (the Shop request must stay handled)", len(pending), err)
	}
	if err := s.SaveProjectState(ctx, p.ID, nil, []byte("{}"), nil); !errors.Is(err, ErrNotFound) {
		t.Fatal("state write for the removed project succeeded")
	}
	if states, err := s.ProjectStates(ctx); err != nil || len(states) != 0 {
		t.Fatal("removed state scheduled")
	}
	for _, table := range []string{"messages", "attachments", "project_states", "project_folders", "project_parts", "events"} {
		var count int
		column := "project_id"
		switch table {
		case "messages", "attachments", "events":
			column = "channel_id"
		}
		query := "SELECT count(*) FROM " + table + " WHERE " + column + "=?"
		key := p.ID
		if column == "channel_id" {
			key = ch.ID
		}
		if err := s.db.QueryRowContext(ctx, query, key).Scan(&count); err != nil || count != 0 {
			t.Fatalf("%d rows of %s are left: %v", count, table, err)
		}
	}
	if fresh, _, err := s.CreateProject(ctx, "", input); err != nil || fresh.ID == p.ID {
		t.Fatalf("the removed project's folders are still reserved: %v", err)
	}
}
