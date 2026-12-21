package store

import (
	"errors"
	"path/filepath"
	"testing"
)

func TestChatterPreferenceAndMemberThreadLink(t *testing.T) {
	ctx := t.Context()
	s, err := Open(filepath.Join(t.TempDir(), "chatter.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	settings, err := s.Settings(ctx, OperatorID)
	if err != nil || settings.Chatter != "chatty" {
		t.Fatalf("default chatter: %q %v", settings.Chatter, err)
	}
	for _, value := range []string{"handoffs", "templated", "chatty"} {
		settings, err = s.UpdateSettings(ctx, OperatorID, SettingsPatch{Chatter: []byte(`"` + value + `"`)})
		if err != nil || settings.Chatter != value {
			t.Fatalf("chatter %q: %v", value, err)
		}
	}
	for _, invalid := range []string{"null", "true", `"normal"`} {
		if _, err := s.UpdateSettings(ctx, OperatorID, SettingsPatch{Chatter: []byte(invalid)}); !errors.Is(err, ErrInvalid) {
			t.Fatalf("invalid chatter accepted: %s %v", invalid, err)
		}
	}
	project, channel, err := s.CreateProject(ctx, OperatorID, ProjectInput{Name: "Chatter fixture", Folder: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	part := Part{ID: ProjectPartID(project.ID, 1, "part"), ProjectID: project.ID, Title: "Part", Status: "queued", Milestone: 1}
	if err := s.SaveProjectPlan(ctx, OperatorID, project.ID, ProjectPlan{Revision: 1, Milestone: 1, Parts: []Part{part}}); err != nil {
		t.Fatal(err)
	}
	author := Author{Kind: "lead", Name: "Lead", ID: "lead:" + project.ID}
	input := PartMessageInput{ProjectID: project.ID, PartID: part.ID, ClientID: "chatter", Text: "Take the list.", Author: author}
	for i := 0; i < 2; i++ {
		if err := s.SendChatter(ctx, OperatorID, input); err != nil {
			t.Fatal(err)
		}
	}
	thread := "thread:" + part.ID
	if _, err := s.SendAppMessage(ctx, OperatorID, AppMessageInput{ChannelID: channel.ID, ProjectChannelID: thread, Text: "Check passed."}); err != nil {
		t.Fatal(err)
	}
	messages, err := s.Messages(ctx, OperatorID, channel.ID, 0, 20)
	if err != nil || len(messages) != 3 {
		t.Fatalf("unexpected messages: %v %+v", err, messages)
	}
	chatter, technical := messages[1], messages[2]
	if chatter.Author.ID != author.ID || chatter.ThreadOf != "" || chatter.ProjectChannelID != thread || technical.Author.Kind != "app" || technical.ProjectChannelID != thread {
		t.Fatalf("chatter or technical link misplaced: %+v %+v", chatter, technical)
	}
}
