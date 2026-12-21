package store

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func TestProjectPublicationOrdersConcurrentSend(t *testing.T) {
	ctx := context.Background()
	st := openStore(t, filepath.Join(t.TempDir(), "fence.sqlite3"))
	defer st.Close()
	_, channel, err := st.CreateProject(ctx, OperatorID, ProjectInput{
		Name: "Publication test", Folder: filepath.Join(t.TempDir(), "project"),
	})
	if err != nil {
		t.Fatal(err)
	}
	input := SendInput{ClientID: "concurrent", ChannelID: channel.ID, Text: "Change the current plan"}
	started := make(chan struct{})
	resume := make(chan struct{})
	publication := make(chan error, 1)
	go func() {
		publication <- st.WithProjectInputFence(ctx, channel.ID, func() error {
			close(started)
			<-resume
			// Publication can inspect the database while sends are fenced.
			_, err := st.PendingProjectInputs(ctx)
			return err
		})
	}()
	<-started
	sendContext, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	_, sendErr := st.Send(sendContext, OperatorID, input)
	cancel()
	close(resume)
	if !errors.Is(sendErr, context.DeadlineExceeded) {
		t.Fatalf("concurrent send committed during publication: %v", sendErr)
	}
	if err := <-publication; err != nil {
		t.Fatal(err)
	}
	message, err := st.Send(ctx, OperatorID, input)
	if err != nil {
		t.Fatal(err)
	}
	pending, err := st.PendingProjectInputs(ctx)
	if err != nil || len(pending) != 1 || pending[0].ID != message.ID {
		t.Fatalf("send after publication was not durably queued: %+v %v", pending, err)
	}
}
