package project

import (
	"testing"

	"github.com/TKrisee/agent-chat/internal/store"
)

func TestOutsideCheckAuthorizationFollowsCurrentProjectSetting(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	e, s, _ := checkedDelivery(t)
	other, _, err := e.cfg.Store.CreateProject(ctx, "", store.ProjectInput{Name: "Other", Folder: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	authorize := e.outsideCheckAuthorization(s.ProjectID, false)
	if authorize(ctx) == nil {
		t.Fatal("outside check approved by default")
	}
	on := true
	if _, err = e.cfg.Store.UpdateProjectSettings(ctx, s.ProjectID, nil, nil, nil, &on, nil); err != nil {
		t.Fatal(err)
	}
	if authorize(ctx) != nil {
		t.Fatal("explicit operator approval not honored")
	}
	if e.outsideCheckAuthorization(other.ID, false)(ctx) == nil {
		t.Fatal("approval escaped its project")
	}
	off := false
	withHome := e.outsideCheckAuthorization(s.ProjectID, true)
	if withHome(ctx) == nil {
		t.Fatal("outside approval granted home access")
	}
	if _, err = e.cfg.Store.UpdateProjectSettings(ctx, s.ProjectID, nil, nil, &on, nil, nil); err != nil {
		t.Fatal(err)
	}
	if withHome(ctx) != nil {
		t.Fatal("explicit home access not honored")
	}
	if _, err = e.cfg.Store.UpdateProjectSettings(ctx, s.ProjectID, nil, nil, &off, nil, nil); err != nil {
		t.Fatal(err)
	}
	if withHome(ctx) == nil || authorize(ctx) != nil {
		t.Fatal("revoking home did not enforce private home for outside checks")
	}
	if _, err = e.cfg.Store.UpdateProjectSettings(ctx, s.ProjectID, nil, nil, nil, &off, nil); err != nil {
		t.Fatal(err)
	}
	if authorize(ctx) == nil {
		t.Fatal("existing callback retained revoked approval")
	}
}
