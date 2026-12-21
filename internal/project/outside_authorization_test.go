package project

import (
	"testing"

	"github.com/TKrisee/agent-chat/internal/store"
)

func TestOutsideCheckAuthorizationFollowsCurrentProjectSetting(t *testing.T) {
	ctx := t.Context()
	e, s, _ := checkedDelivery(t)
	other, _, err := e.cfg.Store.CreateProject(ctx, store.OperatorID, store.ProjectInput{Name: "Other", Folder: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	authorize := e.outsideCheckAuthorization(store.OperatorID, s.ProjectID)
	if authorize(ctx) == nil {
		t.Fatal("outside check approved by default")
	}
	on := true
	if _, err = e.cfg.Store.UpdateProjectWorkspaceSettings(ctx, store.OperatorID, s.ProjectID, nil, nil, nil, &on); err != nil {
		t.Fatal(err)
	}
	if authorize(ctx) != nil {
		t.Fatal("explicit operator approval not honored")
	}
	if e.outsideCheckAuthorization(store.OperatorID, other.ID)(ctx) == nil || e.outsideCheckAuthorization("player", s.ProjectID)(ctx) == nil {
		t.Fatal("approval escaped its project or principal")
	}
	off := false
	if _, err = e.cfg.Store.UpdateProjectWorkspaceSettings(ctx, store.OperatorID, s.ProjectID, nil, nil, nil, &off); err != nil {
		t.Fatal(err)
	}
	if authorize(ctx) == nil {
		t.Fatal("existing callback retained revoked approval")
	}
}
