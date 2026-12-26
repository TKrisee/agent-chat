package project

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/TKrisee/slop-machine/internal/gittest"
	"github.com/TKrisee/slop-machine/internal/store"
)

func TestMultiFolderProjectAttachesIdleMemberAndValidatesPlanTargets(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	e, s, _ := checkedDelivery(t)
	s.Delivery = nil
	s.Done = true
	if err := e.save(ctx, s); err != nil {
		t.Fatal(err)
	}
	if err := e.cfg.Store.SetProjectProgress(ctx, s.ProjectID, store.ProjectProgress{Status: "done", StatusText: "Delivered"}); err != nil {
		t.Fatal(err)
	}

	extra, err := e.cfg.Workspaces.Create(ctx, filepath.Join(filepath.Dir(s.Repository.Folder), "billing"))
	if err != nil {
		t.Fatal(err)
	}
	// The second folder already belongs to a Git owner. Clone it into an
	// ordinary checkout to exercise app attachment without a private ref.
	checkout := filepath.Join(filepath.Dir(s.Repository.Folder), "billing-checkout")
	gittest.Git(t, filepath.Dir(checkout), "clone", "--quiet", extra.Folder, checkout)
	inspected, err := e.cfg.Workspaces.InspectExisting(ctx, checkout)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = e.cfg.Store.AddProjectFolder(ctx, s.ProjectID, inspected.Folder, inspected.CommonDir, s.Repository.CommonDir); err != nil {
		t.Fatal(err)
	}
	if err = e.syncMembers(ctx, s); err != nil {
		t.Fatal(err)
	}
	if len(s.Members) != 2 {
		t.Fatalf("member missing: %+v", s.Members)
	}
	good := plan{Parts: []partSpec{{ID: "refund", Folder: s.Members[1].Name}}}
	if err = s.validateMemberPlan(&good); err != nil {
		t.Fatal(err)
	}
	member := s.Members[1]
	alias := member.Repository.Folder + string(filepath.Separator) + "."
	good.Parts[0].Folder = alias
	if err = s.validateMemberPlan(&good); err != nil || good.Parts[0].Folder != member.ID {
		t.Fatalf("verified path did not normalize to existing member: %+v, %v", good, err)
	}
	child := filepath.Join(member.Repository.Folder, "child")
	if err := os.Mkdir(child, 0700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(filepath.Dir(member.Repository.Folder), "member-alias")
	if err := os.Symlink(member.Repository.Folder, link); err != nil {
		t.Fatal(err)
	}
	for _, invalid := range []string{
		child, extra.Folder, link,
	} {
		bad := plan{Parts: []partSpec{{ID: "refund", Folder: invalid}}}
		if err := s.validateMemberPlan(&bad); err == nil {
			t.Fatalf("unbound path accepted: %q", invalid)
		}
	}
	good.Parts[0].Folder = ""
	if err = s.validateMemberPlan(&good); err == nil {
		t.Fatal("multi-repo part accepted no target")
	}
	if members := loadState(t, e, s.ChannelID).Members; len(members) != 2 {
		t.Fatalf("member lost on restart: %+v", members)
	}
}

func TestMultiFolderNamedIntakeCreatesProjectWithTwoMembers(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	e, original, _ := checkedDelivery(t)
	root := filepath.Dir(original.Repository.Folder)
	shop, billing := filepath.Join(root, "new-shop"), filepath.Join(root, "new-billing")
	for _, folder := range []string{shop, billing} {
		gittest.Git(t, root, "clone", "--quiet", original.Repository.Folder, folder)
	}
	raw, err := json.Marshal(newProject("Two repositories", shop, billing))
	if err != nil {
		t.Fatal(err)
	}
	e.schemas = map[string][]byte{"Intake": []byte("{}")}
	e.cfg.Runner = &policyFixtureRunner{response: string(raw)}
	msg, err := e.cfg.Store.Send(ctx, store.SendInput{ClientID: "multi-intake", ChannelID: store.ShopID, Text: fmt.Sprintf("Work across %s and %s\nBuild the command.", shop, billing)})
	if err != nil {
		t.Fatal(err)
	}
	states := map[string]*projectState{original.ChannelID: original}
	if err = e.intake(ctx, msg, states); err != nil {
		t.Fatal(err)
	}
	states, err = e.load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(states) != 2 {
		t.Fatalf("intake did not create one combined project")
	}
	for _, state := range states {
		if state.ProjectID == original.ProjectID {
			continue
		}
		if len(state.Members) != 2 || state.Members[0].Repository.Folder != shop || state.Members[1].Repository.Folder != billing {
			t.Fatalf("bad intake membership %+v", state.Members)
		}
		for _, member := range state.Members {
			if tip, err := e.cfg.Workspaces.InternalTip(ctx, member.Repository); err != nil || tip != member.Anchor {
				t.Fatalf("%s isn't attached: %v", member.Name, err)
			}
		}
	}
}

// In a multi-folder project each part says which folder it changes, on the
// part line and in the status the Lead reads.
func TestMultiFolderPartsNameTheirFolder(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	e, s, _ := checkedDelivery(t)
	second, err := e.cfg.Workspaces.Create(ctx, filepath.Join(filepath.Dir(s.Repository.Folder), "package"))
	if err != nil {
		t.Fatal(err)
	}
	s.Members = []memberState{
		{ID: store.MainFolderID, Name: "app", Repository: s.Repository, Anchor: s.Members[0].Anchor},
		{ID: "package", Name: "package", Repository: second, Anchor: second.InitialTip},
	}
	s.Plan.Parts[0].Folder, s.Plan.Parts[1].Folder = store.MainFolderID, "package"
	if err := e.projectPlan(ctx, s); err != nil {
		t.Fatal(err)
	}
	snapshot, err := e.cfg.Store.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	folders := map[string]string{}
	for _, part := range snapshot.Parts {
		folders[part.Title] = part.Folder
	}
	if folders[s.Plan.Parts[0].Title] != "app" || folders[s.Plan.Parts[1].Title] != "package" {
		t.Fatalf("part folders = %v", folders)
	}
}
