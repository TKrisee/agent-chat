package store

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
)

func TestAppStartupNoticeIsNotDuplicatedAcrossRestart(t *testing.T) {
	ctx := context.Background()
	database := filepath.Join(t.TempDir(), "notice.sqlite3")
	st := openStore(t, database)
	input := AppMessageInput{
		ChannelID: ShopID, ClientID: "agent-startup-unavailable",
		Title: "Codex could not start", Text: "Agent work is paused", MentionOperator: true,
	}
	first, err := st.SendAppMessage(ctx, input)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	st = openStore(t, database)
	duplicate, err := st.SendAppMessage(ctx, input)
	if err != nil || duplicate.ID != first.ID {
		t.Fatalf("repeated startup notice was not deduplicated: %+v %v", duplicate, err)
	}
	snapshot, err := st.Snapshot(ctx)
	if err != nil || len(snapshot.Inbox) != 1 || snapshot.Inbox[0].Title != input.Title || len(snapshot.Messages[ShopID]) != 1 {
		t.Fatalf("unexpected startup Inbox or Shop state: %+v %v", snapshot, err)
	}
}

func TestProjectInputAndDeliverySurviveRestart(t *testing.T) {
	ctx := context.Background()
	database := filepath.Join(t.TempDir(), "project.sqlite3")
	st := openStore(t, database)

	source, err := st.Send(ctx, SendInput{
		ClientID: "shop-request", ChannelID: ShopID, Text: "Build a weekly recipe grid",
	})
	if err != nil {
		t.Fatal(err)
	}
	input := ProjectInput{Name: "Recipe planner", Folder: filepath.Join(t.TempDir(), "recipes")}
	input.State = func(Project, Channel) ([]byte, error) { return nil, errors.New("stopped halfway") }
	if _, _, err := st.CreateProject(ctx, source.ID, input); err == nil {
		t.Fatal("a project was saved without its state")
	}
	pending, err := st.PendingProjectInputs(ctx)
	if err != nil || len(pending) != 1 || pending[0].ID != source.ID {
		t.Fatalf("the Shop request of a project that wasn't made is lost: %+v %v", pending, err)
	}
	input.State = func(Project, Channel) ([]byte, error) { return []byte(`{"revision":0}`), nil }
	project, channel, err := st.CreateProject(ctx, source.ID, input)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	st = openStore(t, database)
	if pending, err := st.PendingProjectInputs(ctx); err != nil || len(pending) != 0 {
		t.Fatalf("the Shop request would make the project again: %+v %v", pending, err)
	}
	if _, _, err := st.CreateProject(ctx, source.ID, ProjectInput{Name: "Again", Folder: t.TempDir()}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("one request made two projects: %v", err)
	}
	first, err := st.Send(ctx, SendInput{ClientID: "first", ChannelID: channel.ID, Text: "Seven days"})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SaveProjectState(ctx, project.ID, []string{first.ID}, []byte(`{"revision":1}`), nil); err != nil {
		t.Fatal(err)
	}

	followUp, err := st.Send(ctx, SendInput{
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
		ProjectID: project.ID, Commit: "1a1b1c", Name: "Grid", Title: "Weekly grid", Text: "The week starts on Monday",
		Milestone: 1, Total: 1, TryIt: []string{"go test ./..."}, Done: true,
	}
	wake := st.EventsChanged()
	delivered, err := st.SaveDelivery(ctx, delivery)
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

	retry, err := st.SaveDelivery(ctx, delivery)
	if err != nil || retry.ID != delivered.ID || retry.Card == nil || retry.Card.Title != "Weekly grid" || retry.Card.Folder != input.Folder ||
		len(retry.Card.TryIt) != 1 || retry.Card.TryIt[0] != "go test ./..." {
		t.Fatalf("delivery retry did not reuse the original receipt: %+v %v", retry, err)
	}
	snapshot, err := st.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(snapshot.Projects) != 1 || snapshot.Projects[0].Status != "done" || len(snapshot.Inbox) != 1 ||
		snapshot.Inbox[0].MessageID != delivered.ID || !snapshot.Inbox[0].Unread {
		t.Fatalf("mistaken delivery recovery: %+v", snapshot)
	}
	if len(snapshot.Milestones) != 1 || snapshot.Milestones[0].Name != "Grid" {
		t.Fatalf("the delivery lost the milestone's name: %+v", snapshot.Milestones)
	}
	if messages := snapshot.Messages[ShopID]; len(messages) != 2 || messages[1].ProjectChannelID != channel.ID {
		t.Fatalf("Shop did not keep its project link: %+v", messages)
	}
	if messages := snapshot.Messages[channel.ID]; len(messages) != 3 || messages[2].ID != delivered.ID {
		t.Fatalf("project chat did not keep exactly one delivery: %+v", messages)
	}
	if _, err := st.MarkRead(ctx, channel.ID, snapshot.Seq); err != nil {
		t.Fatal(err)
	}
	read, err := st.Snapshot(ctx)
	if err != nil || len(read.Inbox) != 1 || read.Inbox[0].Unread || read.Inbox[0].Resolved {
		t.Fatalf("read cursor incorrectly handled the Inbox: %+v %v", read.Inbox, err)
	}
}
