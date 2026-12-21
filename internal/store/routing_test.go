package store

import (
	"path/filepath"
	"testing"
)

func TestRoutingSeparatesReceiptFromHandledInput(t *testing.T) {
	ctx := t.Context()
	st, err := Open(filepath.Join(t.TempDir(), "routing.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	project, ch, err := st.CreateProject(ctx, OperatorID, ProjectInput{Name: "Project", Folder: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	input, err := st.Send(ctx, OperatorID, SendInput{ChannelID: ch.ID, ClientID: "pending", Text: "Please update this"})
	if err != nil || input.Routing == nil || input.Routing.State != "pending" {
		t.Fatalf("missing pending input: %+v %v", input, err)
	}
	control, err := st.QueueControl(ctx, OperatorID, project.ID, "control", "resume")
	if err != nil || control.Routing != nil {
		t.Fatalf("control shows pending: %+v %v", control, err)
	}
	if err := st.MarkProjectInput(ctx, input.ID); err != nil {
		t.Fatal(err)
	}
	history, err := st.Messages(ctx, OperatorID, ch.ID, 0, 20)
	if err != nil || len(history) != 2 || history[0].Routing != nil {
		t.Fatalf("history claims an unproven receipt: %+v %v", history, err)
	}
	if _, err := st.SetMessageRouting(ctx, OperatorID, input.ID, MessageRouting{State: "received"}, &MessageSteering{Into: "Lead", During: "planning"}); err != nil {
		t.Fatal(err)
	}
	latest, err := st.SetMessageRouting(ctx, OperatorID, input.ID, MessageRouting{State: "handed_off", RecipientID: "worker"}, nil)
	if err != nil || latest.Routing == nil || latest.Routing.State != "handed_off" || latest.Steered == nil {
		t.Fatalf("receipt lost: %+v %v", latest, err)
	}
}
