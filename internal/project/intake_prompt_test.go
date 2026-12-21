package project

import (
	"strings"
	"testing"

	"github.com/TKrisee/agent-chat/internal/store"
	"github.com/TKrisee/agent-chat/internal/workspace"
)

func TestVerifiedNamedIntakeKeepsExplicitContext(t *testing.T) {
	e := &Engine{prompts: map[string]string{"intake-named": "focused intake"}}
	message := store.Message{Text: "Make the output quieter", Author: store.Author{ID: "operator"}}
	target := namedRepository{path: "/fixture/named", repo: workspace.Project{CommonDir: "/fixture/git", CommonIdentity: "test-identity"}}
	states := map[string]*projectState{
		"matching": {ProjectID: "matching", RequesterID: "operator", Repository: target.repo},
		"foreign":  {ProjectID: "foreign", RequesterID: "other", Repository: target.repo},
	}
	catalog := []string{"unrelated /fixture/other"}
	role, query, prompt := e.intakePrompt(message, message.Text, []namedRepository{target}, states, catalog)
	if role != "intake-named" || query != "" || !strings.Contains(prompt, target.path) ||
		!strings.Contains(prompt, message.Text) || !strings.Contains(prompt, "Matching managed project ID: matching") ||
		strings.Contains(prompt, "foreign") || strings.Contains(prompt, "unrelated") {
		t.Fatalf("unexpected named intake context: %q %q %q", role, query, prompt)
	}
	role, _, prompt = e.intakePrompt(message, message.Text, []namedRepository{target}, nil, catalog)
	if role != "intake-named" || !strings.Contains(prompt, "No verified matching managed project.") {
		t.Fatal("an unattached verified repository did not keep its exact named target")
	}
	withSkill := message
	withSkill.Skill = "tdd"
	withAttachment := message
	withAttachment.Attachments = []any{"fixture"}
	for _, operatorInput := range []store.Message{withSkill, withAttachment} {
		role, query, prompt := e.intakePrompt(operatorInput, operatorInput.Text, []namedRepository{target}, states, catalog)
		if role != "intake" || query != operatorInput.Text || !strings.Contains(prompt, "unrelated") {
			t.Fatal("explicit skill or attachment lost normal intake context")
		}
	}
	role, _, _ = e.intakePrompt(message, message.Text, nil, states, catalog)
	if role != "intake" {
		t.Fatal("unspecified repository bypassed general intake")
	}
}
