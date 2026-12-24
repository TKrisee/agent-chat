package store

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

// One access card: Allow turns the setting on at the press, Deny
// leaves it off, and turning it on in Project settings answers the card.
func TestProjectPermissionQuestions(t *testing.T) {
	ctx := t.Context()
	file := filepath.Join(t.TempDir(), "project.sqlite")
	s := openStore(t, file)
	p, ch := newProject(t, s, "Project")
	registry := func() MCPPermissionServer {
		t.Helper()
		servers, err := s.MCPPermissionServers(ctx, p.ID)
		if err != nil || len(servers) != 1 {
			t.Fatalf("registry: %+v %v", servers, err)
		}
		return servers[0]
	}
	if _, err := s.SaveMCPServers(ctx, "", map[string]MCPEdit{"fixture": {Command: "private-command"}}); err != nil {
		t.Fatal(err)
	}
	server := registry()
	if _, err := s.UpdateProjectSettings(ctx, p.ID, nil, map[string]MCPRoles{server.ID: {Lead: true}}, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	scope := PermissionRequest{Kind: "mcp", ProjectID: p.ID, ServerID: server.ID, ServerRevision: server.Revision, Role: "worker"}
	input := QuestionInput{ChannelID: ch.ID, Question: "Turn on fixture for workers?", Blocking: true,
		Options: []QuestionOption{{ID: allowPermission, Label: "Allow"}, {ID: "decline_permission", Label: "Deny"}}}
	ask := func(id string, req PermissionRequest) Message {
		t.Helper()
		card := input
		card.ClientID, card.Permission = id, &req
		q, err := s.SaveQuestion(ctx, card)
		if err != nil {
			t.Fatal(err)
		}
		return q
	}
	press := func(q Message, option string) Message {
		t.Helper()
		answer, err := s.QueueAnswer(ctx, q.ID, "answer-"+q.ID, "", option)
		if err != nil {
			t.Fatal(err)
		}
		return answer
	}
	resolve := func(q, answer Message, granted bool) Message {
		t.Helper()
		got, err := s.ResolveQuestion(ctx, q.ID, answer.ID)
		if err != nil || got.Card == nil || got.Card.Permission == nil || got.Card.PermissionGranted != granted || got.Card.AnswerMessageID != answer.ID {
			t.Fatalf("resolve: %+v %v", got.Card, err)
		}
		return got
	}

	q := ask("worker", scope)
	data, err := json.Marshal(q.Card)
	if err != nil || strings.Contains(string(data), "private-command") || !strings.Contains(string(data), `"serverRevision"`) {
		t.Fatal("unsafe or incomplete card")
	}
	if _, err := s.QueueAnswer(ctx, q.ID, "invalid", "yes", ""); err == nil {
		t.Fatal("a non-button answer was accepted")
	}
	a := press(q, allowPermission)
	if got := registry(); !got.Roles.Worker || !got.Roles.Lead {
		t.Fatalf("the press did not turn on the role at once, or lost the other role: %+v", got)
	}
	if again := press(q, allowPermission); again.ID != a.ID {
		t.Fatal("HTTP retry created a second decision")
	}
	if open, err := s.OpenQuestions(ctx, ch.ID); err != nil || len(open) != 0 {
		t.Fatal("the card stayed open after the press")
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = openStore(t, file)
	resolve(q, a, true)
	if _, err := s.SaveQuestion(ctx, QuestionInput{ChannelID: ch.ID, ClientID: "on-already",
		Question: "Turn on?", Permission: &scope, Options: input.Options}); !errors.Is(err, ErrNotFound) {
		t.Fatal("a card asked for a setting that is on")
	}

	if _, err := s.UpdateProjectSettings(ctx, p.ID, nil, map[string]MCPRoles{}, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	q = ask("stale-server", scope)
	if _, err := s.SaveMCPServers(ctx, server.ID, map[string]MCPEdit{"fixture": {Command: "new-command"}}); err != nil {
		t.Fatal(err)
	}
	if got := resolve(q, press(q, allowPermission), false); !strings.HasPrefix(got.Card.Answered, "Too late") || registry().Roles.Worker {
		t.Fatal("a removed server revision was turned on")
	}

	push := PermissionRequest{Kind: "push", ProjectID: p.ID}
	q = ask("decline", push)
	resolve(q, press(q, "decline_permission"), false)
	if allowed, err := s.ProjectPushAllowed(ctx, p.ID); err != nil || allowed {
		t.Fatal("Deny turned pushing on")
	}
	q = ask("push", push)
	resolve(q, press(q, allowPermission), true)
	if allowed, err := s.ProjectPushAllowed(ctx, p.ID); err != nil || !allowed {
		t.Fatal("project push not allowed")
	}
	if settings, err := s.Settings(ctx); err != nil || settings.AllowPush {
		t.Fatal("global push changed")
	}
	q = ask("outside", PermissionRequest{Kind: "workerCommandsOutsideSandbox", ProjectID: p.ID})
	resolve(q, press(q, allowPermission), true)
	if state, err := s.ProjectWorkspace(ctx, p.ID); err != nil || !state.ChecksOutsideSandbox || state.UseHomeFolder {
		t.Fatal("wrong workspace grant")
	}

	// Turning the setting on in Project settings answers the card.
	home := ask("home", PermissionRequest{Kind: "useHomeFolder", ProjectID: p.ID})
	on := true
	if _, err := s.UpdateProjectSettings(ctx, p.ID, nil, nil, &on, nil, nil); err != nil {
		t.Fatal(err)
	}
	if card, err := s.Message(ctx, home.ID); err != nil || !card.Card.PermissionGranted || card.Card.AnswerMessageID != "" {
		t.Fatal("the settings change did not answer the card")
	}
	if got := ask("home", PermissionRequest{Kind: "useHomeFolder", ProjectID: p.ID}); !got.Card.PermissionGranted ||
		got.Card.Answered != "Allow" {
		t.Fatalf("manual grant not reflected in the card: %+v", got.Card)
	}

	// Skill consent records the exact choice and changes no project setting.
	skill := PermissionRequest{Kind: "skillImport", ProjectID: p.ID, SkillName: "fixture"}
	q = ask("skill", skill)
	a = press(q, allowPermission)
	seq, err := s.Sequence(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got := resolve(q, a, true); *got.Card.Permission != skill {
		t.Fatal("approval lost its skill")
	}
	events, err := s.Events(ctx, seq, 20)
	if err != nil || len(events) != 2 || events[0].Type != "message.updated" {
		t.Fatal("skill approval changed project settings")
	}
}
