package store

import (
	"errors"
	"path/filepath"
	"testing"
)

func TestProjectHomePermissionRequiresCurrentFailureAndExplicitAnswer(t *testing.T) {
	ctx := t.Context()
	s, err := Open(filepath.Join(t.TempDir(), "store.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	p, ch, err := s.CreateProject(ctx, OperatorID, ProjectInput{Name: "Project", Folder: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if err = s.SetProjectProgress(ctx, OperatorID, p.ID, ProjectProgress{Status: "running", StatusText: "Checking", Rev: 1}); err != nil {
		t.Fatal(err)
	}
	makeCard := func() Message {
		t.Helper()
		ticket, err := s.RecordHomeCheckFailure(ctx, p.ID, 1, "part", "checked-tree")
		if err != nil {
			t.Fatal(err)
		}
		card, err := s.SaveQuestion(ctx, OperatorID, QuestionInput{ChannelID: ch.ID, RequesterID: OperatorID, ClientID: ticket, Question: "Allow home access?", Blocking: true,
			HomePermissionTicket: ticket, Options: []QuestionOption{{ID: "allow_project_home", Label: "Allow home access"}}})
		if err != nil {
			t.Fatal(err)
		}
		return card
	}
	initial, err := s.ProjectWorkspace(ctx, OperatorID, p.ID)
	if err != nil || initial.UseHomeFolder {
		t.Fatalf("unexpected default home access: %+v %v", initial, err)
	}
	on := true
	if _, err = s.UpdateProjectPreferencesWithWorkspace(ctx, "not-operator", p.ID, nil, nil, &on); !errors.Is(err, ErrInvalid) {
		t.Fatalf("nonoperator change accepted: %v", err)
	}
	card := makeCard()
	if _, err = s.QueueAnswer(ctx, OperatorID, card.ID, "typed", "Allow home access", ""); !errors.Is(err, ErrInvalid) {
		t.Fatalf("free text was not rejected: %v", err)
	}
	answer := func(card Message, id string) {
		t.Helper()
		msg, err := s.QueueAnswer(ctx, OperatorID, card.ID, id, "", "allow_project_home")
		if err != nil {
			t.Fatal(err)
		}
		if _, err = s.ResolveQuestion(ctx, OperatorID, card.ID, msg.ID); err != nil {
			t.Fatal(err)
		}
	}
	newer := makeCard()
	answer(card, "old")
	state, err := s.ProjectWorkspace(ctx, OperatorID, p.ID)
	if err != nil || state.UseHomeFolder {
		t.Fatalf("stale question granted access: %+v %v", state, err)
	}
	answer(newer, "current")
	state, err = s.ProjectWorkspace(ctx, OperatorID, p.ID)
	if err != nil || !state.UseHomeFolder {
		t.Fatalf("current explicit approval was not persisted: %+v %v", state, err)
	}
	manual := makeCard()
	off := false
	if _, err := s.UpdateProjectPreferencesWithWorkspace(ctx, OperatorID, p.ID, nil, nil, &off); err != nil {
		t.Fatal(err)
	}
	answer(manual, "after-manual-change")
	state, err = s.ProjectWorkspace(ctx, OperatorID, p.ID)
	if err != nil || state.UseHomeFolder {
		t.Fatalf("stale answer undid manual disable: %+v %v", state, err)
	}

}
