package store

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"
)

func openStore(t *testing.T, path string) *Store {
	t.Helper()
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func TestChatPersistsAndReplaysFromSnapshot(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "chat space.sqlite3")
	st := openStore(t, path)
	t.Cleanup(func() { _ = st.Close() })

	snapshot, err := st.Snapshot(ctx, OperatorID)
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.Seq != 0 || len(snapshot.Channels) != 1 || snapshot.Channels[0].ID != ShopID ||
		snapshot.Messages[ShopID] == nil || snapshot.Settings.WorkerLimit != 4 {
		t.Fatalf("unexpected initial snapshot: %+v", snapshot)
	}

	project, channel, err := st.CreateProject(ctx, OperatorID, ProjectInput{Name: "Week Grid", Folder: filepath.Join(t.TempDir(), "week-grid")})
	if err != nil {
		t.Fatal(err)
	}
	first, err := st.Send(ctx, OperatorID, SendInput{
		ClientID: "one", ChannelID: channel.ID, Text: "Build a weekly grid",
	})
	if err != nil {
		t.Fatal(err)
	}
	app, err := st.SendAppMessage(ctx, OperatorID, AppMessageInput{
		ChannelID: channel.ID, RequesterID: OperatorID, Text: "Saved that request", MentionOperator: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	last, err := st.Send(ctx, OperatorID, SendInput{
		ClientID: "two", ChannelID: channel.ID, Text: "Thanks", ReplyTo: app.ID, Ping: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if last.ReplyTo == nil || last.ReplyTo.Excerpt != app.Text || last.ReplyTo.MessageID != app.ID {
		t.Fatalf("reply was not bound to its source: %+v", last.ReplyTo)
	}
	events, err := st.Events(ctx, OperatorID, snapshot.Seq, 20)
	if err != nil {
		t.Fatal(err)
	}
	wantKinds := []string{"project.updated", "channel.updated", "message.created", "message.created", "channel.updated", "inbox.updated", "message.created"}
	if len(events) != len(wantKinds) {
		t.Fatalf("got %d events, want %d", len(events), len(wantKinds))
	}
	for i, kind := range wantKinds {
		if events[i].Type != kind || events[i].Seq != int64(i+1) || len(events[i].Data) == 0 {
			t.Fatalf("unexpected event at %d: %+v", i, events[i])
		}
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	st = openStore(t, path)
	recovered, err := st.Snapshot(ctx, OperatorID)
	if err != nil {
		t.Fatal(err)
	}
	if recovered.Seq != events[len(events)-1].Seq || len(recovered.Projects) != 1 ||
		recovered.Projects[0].ID != project.ID || len(recovered.Channels) != 2 || recovered.Channels[1].Unread != 1 ||
		recovered.Channels[1].Mentions != 1 || len(recovered.Messages[channel.ID]) != 3 {
		t.Fatalf("unexpected recovered snapshot: %+v", recovered)
	}
	if recovered.Messages[channel.ID][2].ReplyTo.MessageID != app.ID {
		t.Fatal("restart lost reply linkage")
	}
	history, err := st.Messages(ctx, OperatorID, channel.ID, last.Seq, 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(history) != 2 || history[0].ID != first.ID || history[1].ID != app.ID {
		t.Fatalf("unexpected history page: %+v", history)
	}
	marked, err := st.MarkRead(ctx, OperatorID, channel.ID, recovered.Seq)
	if err != nil || marked.Unread != 0 || marked.Mentions != 0 || marked.LastReadSeq != recovered.Seq {
		t.Fatalf("mark read: %+v, %v", marked, err)
	}
	tail, err := st.Events(ctx, OperatorID, recovered.Seq, 20)
	if err != nil || len(tail) != 2 || tail[0].Type != "channel.updated" || tail[1].Type != "inbox.updated" {
		t.Fatalf("events after snapshot: %+v, %v", tail, err)
	}
}

func TestSendIdempotencyUnderConcurrencyAndScopes(t *testing.T) {
	ctx := context.Background()
	st := openStore(t, filepath.Join(t.TempDir(), "chat.sqlite3"))
	t.Cleanup(func() { _ = st.Close() })
	input := SendInput{ClientID: "retry", ChannelID: ShopID, Text: "Original"}

	const callers = 8
	type result struct {
		message Message
		err     error
	}
	var workers sync.WaitGroup
	results := make(chan result, callers)
	for range callers {
		workers.Add(1)
		go func() {
			defer workers.Done()
			message, err := st.Send(ctx, OperatorID, input)
			results <- result{message, err}
		}()
	}
	workers.Wait()
	close(results)
	var savedID string
	for row := range results {
		if row.err != nil {
			t.Fatal(row.err)
		}
		if savedID == "" {
			savedID = row.message.ID
		}
		if row.message.ID != savedID {
			t.Fatalf("retry created a second message: %s vs %s", row.message.ID, savedID)
		}
	}
	before, err := st.Sequence(ctx, OperatorID)
	if err != nil || before != 1 {
		t.Fatalf("duplicate sends changed sequence: %d, %v", before, err)
	}
	input.Text = "Changed input on retry"
	retry, err := st.Send(ctx, OperatorID, input)
	if err != nil || retry.ID != savedID || retry.Text != "Original" {
		t.Fatalf("retry failed to return original: %+v, %v", retry, err)
	}
	other, err := st.Send(ctx, "another-principal", input)
	if err != nil || other.ID == savedID {
		t.Fatalf("different principals deduplicated incorrectly: %+v, %v", other, err)
	}
	_, channel, err := st.CreateProject(ctx, OperatorID, ProjectInput{Name: "Second", Folder: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	input.ChannelID = channel.ID
	if _, err := st.Send(ctx, "another-principal", input); !errors.Is(err, ErrNotFound) {
		t.Fatalf("another principal sent to a private project: %v", err)
	}
	input.ReplyTo = savedID
	before, err = st.Sequence(ctx, OperatorID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.Send(ctx, OperatorID, input); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-channel reply was accepted: %v", err)
	}
	after, err := st.Sequence(ctx, OperatorID)
	if err != nil || after != before {
		t.Fatalf("failed send leaked an event: %d → %d, %v", before, after, err)
	}
	input.ReplyTo = ""
	separate, err := st.Send(ctx, OperatorID, input)
	if err != nil || separate.ID == savedID {
		t.Fatalf("different conversations deduplicated incorrectly: %+v, %v", separate, err)
	}
}
