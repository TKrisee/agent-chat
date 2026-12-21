package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
)

func TestProjectMigrationKeepsExistingShopHistory(t *testing.T) {
	path := filepath.Join(t.TempDir(), "step-one.sqlite3")
	database, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := database.Exec(initialMigration + `
INSERT INTO events(seq,channel_id,type,data) VALUES(1,'shop','message.created','{}');
INSERT INTO messages(id,seq,channel_id,client_id,author_kind,author_id,author_name,requester_id,created_at,kind,body,ping,mention_id)
VALUES('previous-input',1,'shop','previous-client','operator','operator','You','operator','2026-12-20T14:00:00Z','text','Existing Shop message',0,'');
`); err != nil {
		_ = database.Close()
		t.Fatal(err)
	}
	if err := database.Close(); err != nil {
		t.Fatal(err)
	}
	st := openStore(t, path)
	defer st.Close()
	snapshot, err := st.Snapshot(context.Background(), OperatorID)
	if err != nil {
		t.Fatal(err)
	}
	messages := snapshot.Messages[ShopID]
	if snapshot.Seq != 1 || len(messages) != 1 || messages[0].ID != "previous-input" || messages[0].Card != nil {
		t.Fatalf("migration changed existing Shop history: %+v", snapshot)
	}
}

func TestAppStartupNoticeIsNotDuplicatedAcrossRestart(t *testing.T) {
	ctx := context.Background()
	database := filepath.Join(t.TempDir(), "notice.sqlite3")
	st := openStore(t, database)
	defer func() { _ = st.Close() }()
	input := AppMessageInput{
		ChannelID: ShopID, ClientID: "agent-startup-unavailable",
		Title: "Codex could not start", Text: "Agent work is paused", MentionOperator: true,
	}
	first, err := st.SendAppMessage(ctx, OperatorID, input)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	st = openStore(t, database)
	duplicate, err := st.SendAppMessage(ctx, OperatorID, input)
	if err != nil || duplicate.ID != first.ID {
		t.Fatalf("repeated startup notice was not deduplicated: %+v %v", duplicate, err)
	}
	snapshot, err := st.Snapshot(ctx, OperatorID)
	if err != nil || len(snapshot.Inbox) != 1 || snapshot.Inbox[0].Title != input.Title || len(snapshot.Messages[ShopID]) != 1 {
		t.Fatalf("unexpected startup Inbox or Shop state: %+v %v", snapshot, err)
	}
}

func TestProjectInputAndDeliverySurviveRestart(t *testing.T) {
	ctx := context.Background()
	database := filepath.Join(t.TempDir(), "project.sqlite3")
	st := openStore(t, database)
	defer func() { _ = st.Close() }()

	source, err := st.Send(ctx, OperatorID, SendInput{
		ClientID: "shop-request", ChannelID: ShopID, Text: "Build a weekly recipe grid",
	})
	if err != nil {
		t.Fatal(err)
	}
	input := ProjectInput{Name: "Recipe planner", Folder: filepath.Join(t.TempDir(), "recipes")}
	project, channel, err := st.CreateProjectForInput(ctx, OperatorID, source.ID, input)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	st = openStore(t, database)

	sameProject, sameChannel, err := st.CreateProjectForInput(ctx, OperatorID, source.ID, input)
	if err != nil || sameProject.ID != project.ID || sameChannel.ID != channel.ID {
		t.Fatalf("replayed input created a second project: %+v %+v %v", sameProject, sameChannel, err)
	}
	pending, err := st.PendingProjectInputs(ctx)
	if err != nil || len(pending) != 1 || pending[0].ID != source.ID {
		t.Fatalf("untaken Shop request was not recoverable: %+v %v", pending, err)
	}
	if err := st.SaveProjectStateForInput(ctx, project.ID, source.ID, []byte(`{"revision":1}`)); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveProjectStateForInput(ctx, project.ID, source.ID, []byte(`{"revision":0}`)); err != nil {
		t.Fatal(err)
	}
	states, err := st.ProjectStates(ctx)
	if err != nil || string(states[project.ID]) != `{"revision":1}` {
		t.Fatalf("replaying a marked input overwrote the project: %s %v", states[project.ID], err)
	}

	followUp, err := st.Send(ctx, OperatorID, SendInput{
		ClientID: "project-request", ChannelID: channel.ID, Text: "Start the week on Monday",
	})
	if err != nil {
		t.Fatal(err)
	}
	pending, err = st.PendingProjectInputs(ctx)
	if err != nil || len(pending) != 1 || pending[0].ID != followUp.ID {
		t.Fatalf("wrong pending project input: %+v %v", pending, err)
	}

	delivery := DeliveryInput{
		ProjectID: project.ID, ChannelID: channel.ID, RequesterID: OperatorID, Folder: project.Folder,
		Commit: "1a1b1c", Title: "Weekly grid", Text: "The week starts on Monday",
		Milestone: 1, Total: 1, HowToRun: []string{"go test ./..."}, Done: true,
	}
	wake := st.EventsChanged()
	delivered, err := st.SaveDelivery(ctx, OperatorID, delivery)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-wake:
	default:
		t.Fatal("delivery did not wake the live event stream")
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	st = openStore(t, database)

	retry, err := st.SaveDelivery(ctx, OperatorID, delivery)
	if err != nil || retry.ID != delivered.ID || retry.Card == nil || retry.Card.Folder != input.Folder ||
		len(retry.Card.HowToRun) != 1 || retry.Card.HowToRun[0] != "go test ./..." {
		t.Fatalf("delivery retry did not reuse the original receipt: %+v %v", retry, err)
	}
	snapshot, err := st.Snapshot(ctx, OperatorID)
	if err != nil {
		t.Fatal(err)
	}
	if len(snapshot.Projects) != 1 || snapshot.Projects[0].Status != "done" || len(snapshot.Inbox) != 1 ||
		snapshot.Inbox[0].MessageID != delivered.ID || !snapshot.Inbox[0].Unread {
		t.Fatalf("mistaken delivery recovery: %+v", snapshot)
	}
	if messages := snapshot.Messages[ShopID]; len(messages) != 2 || messages[1].ProjectChannelID != channel.ID {
		t.Fatalf("Shop did not keep its project link: %+v", messages)
	}
	if messages := snapshot.Messages[channel.ID]; len(messages) != 2 || messages[1].ID != delivered.ID {
		t.Fatalf("project chat did not keep exactly one delivery: %+v", messages)
	}
	if _, err := st.MarkRead(ctx, OperatorID, channel.ID, snapshot.Seq); err != nil {
		t.Fatal(err)
	}
	read, err := st.Snapshot(ctx, OperatorID)
	if err != nil || len(read.Inbox) != 1 || read.Inbox[0].Unread || read.Inbox[0].Resolved {
		t.Fatalf("read cursor incorrectly handled the Inbox: %+v %v", read.Inbox, err)
	}
}
