package store

import (
	"testing"
)

func TestIntakeCreatesAnAddressableLeadWithoutStartingIt(t *testing.T) {
	s := newStore(t)
	ctx := t.Context()
	origin, err := s.Send(ctx, SendInput{ChannelID: ShopID, ClientID: "origin", Text: "Start a fixture project"})
	if err != nil {
		t.Fatal(err)
	}
	project, channel, err := s.CreateProject(ctx, origin.ID, ProjectInput{Name: "Intake fixture", Folder: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	lead := idleLead(project.ID)
	msg, err := s.Send(ctx, SendInput{
		ChannelID: channel.ID, ClientID: "mention", Text: "Can you explain the plan?", TargetMemberID: lead.ID,
	})
	if err != nil || msg.TargetMemberID != lead.ID {
		t.Fatalf("mention did not route to the persisted lead: %v", err)
	}
	snapshot, err := s.Snapshot(ctx)
	if err != nil || len(snapshot.Members) != 1 || snapshot.Members[0] != lead {
		t.Fatalf("intake did not expose one lead: %v", err)
	}
}
