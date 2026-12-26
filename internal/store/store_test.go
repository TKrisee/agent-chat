package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// openStore opens the database at path and closes it when the test ends.
func openStore(t *testing.T, path string) *Store {
	t.Helper()
	st, err := Open(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

// newStore opens a fresh database in a temporary folder.
func newStore(t *testing.T) *Store {
	t.Helper()
	return openStore(t, filepath.Join(t.TempDir(), "store.sqlite"))
}

// newProject creates a project in a fresh folder.
func newProject(t *testing.T, st *Store, name string) (Project, Channel) {
	t.Helper()
	project, channel, err := st.CreateProject(t.Context(), "", ProjectInput{Name: name, Folder: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	return project, channel
}

func TestChatPersistsAndReplaysFromSnapshot(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "chat space.sqlite3")
	st := openStore(t, path)

	snapshot, err := st.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.Seq != 0 || len(snapshot.Channels) != 1 || snapshot.Channels[0].ID != ShopID ||
		snapshot.Messages[ShopID] == nil || snapshot.Settings.WorkerLimit != 4 {
		t.Fatalf("unexpected initial snapshot: %+v", snapshot)
	}

	project, channel := newProject(t, st, "Week Grid")
	first, err := st.Send(ctx, SendInput{
		ClientID: "one", ChannelID: channel.ID, Text: "Build a weekly grid",
	})
	if err != nil {
		t.Fatal(err)
	}
	app, err := st.SendAppMessage(ctx, AppMessageInput{
		ChannelID: channel.ID, Text: "Saved that request", MentionOperator: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	last, err := st.Send(ctx, SendInput{
		ClientID: "two", ChannelID: channel.ID, Text: "Thanks", ReplyTo: app.ID, Ping: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if last.ReplyTo == nil || last.ReplyTo.Excerpt != app.Text || last.ReplyTo.MessageID != app.ID {
		t.Fatalf("reply was not bound to its source: %+v", last.ReplyTo)
	}
	events, err := st.Events(ctx, snapshot.Seq, 20)
	if err != nil {
		t.Fatal(err)
	}
	wantKinds := []string{"project.updated", "channel.updated", "member.updated", "message.created", "message.created", "channel.updated", "inbox.updated", "message.created"}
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
	recovered, err := st.Snapshot(ctx)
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
	history, err := st.FilterMessages(ctx, channel.ID, "", false, last.Seq, 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(history) != 2 || history[0].ID != first.ID || history[1].ID != app.ID {
		t.Fatalf("unexpected history page: %+v", history)
	}
	marked, err := st.MarkRead(ctx, channel.ID, recovered.Seq)
	if err != nil || marked.Unread != 0 || marked.Mentions != 0 || marked.LastReadSeq != recovered.Seq {
		t.Fatalf("mark read: %+v, %v", marked, err)
	}
	tail, err := st.Events(ctx, recovered.Seq, 20)
	if err != nil || len(tail) != 2 || tail[0].Type != "channel.updated" || tail[1].Type != "inbox.updated" {
		t.Fatalf("events after snapshot: %+v, %v", tail, err)
	}
}

func TestSendIdempotencyUnderConcurrencyAndScopes(t *testing.T) {
	ctx := context.Background()
	st := newStore(t)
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
			message, err := st.Send(ctx, input)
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
	before, err := st.Sequence(ctx)
	if err != nil || before != 1 {
		t.Fatalf("duplicate sends changed sequence: %d, %v", before, err)
	}
	input.Text = "Changed input on retry"
	retry, err := st.Send(ctx, input)
	if err != nil || retry.ID != savedID || retry.Text != "Original" {
		t.Fatalf("retry failed to return original: %+v, %v", retry, err)
	}
	_, channel := newProject(t, st, "Second")
	input.ChannelID = channel.ID
	input.ReplyTo = savedID
	before, err = st.Sequence(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.Send(ctx, input); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-channel reply was accepted: %v", err)
	}
	after, err := st.Sequence(ctx)
	if err != nil || after != before {
		t.Fatalf("failed send leaked an event: %d → %d, %v", before, after, err)
	}
	input.ReplyTo = ""
	separate, err := st.Send(ctx, input)
	if err != nil || separate.ID == savedID {
		t.Fatalf("different conversations deduplicated incorrectly: %+v, %v", separate, err)
	}
}

func TestSearchPagesNewestFirst(t *testing.T) {
	ctx := context.Background()
	st := newStore(t)
	var sent []Message
	for _, text := range []string{"apple one", "pear", "apple two", "apple three"} {
		message, err := st.Send(ctx, SendInput{ClientID: text, ChannelID: ShopID, Text: text})
		if err != nil {
			t.Fatal(err)
		}
		sent = append(sent, message)
	}
	first, err := st.Search(ctx, "APPLE", "", 0, 2)
	if err != nil || len(first.Hits) != 2 || first.Hits[0].MessageID != sent[3].ID || first.Hits[1].MessageID != sent[2].ID ||
		first.NextBefore != sent[2].Seq {
		t.Fatalf("first page: %+v %v", first, err)
	}
	rest, err := st.Search(ctx, "apple", "", first.NextBefore, 2)
	if err != nil || len(rest.Hits) != 1 || rest.Hits[0].MessageID != sent[0].ID || rest.NextBefore != 0 {
		t.Fatalf("next page: %+v %v", rest, err)
	}
	number := fmt.Sprintf("#%d", sent[1].Seq)
	mention, err := st.Send(ctx, SendInput{ClientID: "mention", ChannelID: ShopID, Text: "As I said in " + number})
	if err != nil {
		t.Fatal(err)
	}
	found, err := st.Search(ctx, number, "", 0, 50)
	if err != nil || len(found.Hits) != 2 || found.Hits[0].MessageID != sent[1].ID || !found.Hits[0].Named || found.Hits[1].Named || found.Hits[1].MessageID != mention.ID {
		t.Fatalf("by number: %+v %v", found, err)
	}
	card, err := st.SaveQuestion(ctx, QuestionInput{ChannelID: ShopID, ClientID: "ask", Question: "Go on?", Options: []QuestionOption{{ID: "start", Label: "Start"}}})
	if err != nil {
		t.Fatal(err)
	}
	pressed, err := st.QueueAnswer(ctx, card.ID, "press", "", "start")
	if err != nil {
		t.Fatal(err)
	}
	found, err = st.Search(ctx, fmt.Sprintf("#%d", pressed.Seq), "", 0, 50)
	if err != nil || len(found.Hits) != 1 || found.Hits[0].MessageID != card.ID || !found.Hits[0].Named {
		t.Fatalf("by the number of a pressed answer: %+v %v", found, err)
	}
}

// A database another version made is refused, by name, and left as it is.
func TestDatabaseOfAnotherVersionIsRefused(t *testing.T) {
	path := filepath.Join(t.TempDir(), "agentchat.sqlite3")
	raw, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec("CREATE TABLE projects (id TEXT); PRAGMA user_version = 23"); err != nil {
		t.Fatal(err)
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}
	if st, err := Open(path, nil); err == nil || !strings.Contains(err.Error(), path) {
		if st != nil {
			st.Close()
		}
		t.Fatalf("Open = %v, want a refusal naming %s", err, path)
	}
	raw, err = sql.Open("sqlite3", path)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	var version int
	if err := raw.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != 23 {
		t.Fatalf("the refused database changed: version %d, %v", version, err)
	}
}
