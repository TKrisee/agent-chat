package project

import (
	"encoding/json"
	"fmt"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"

	"github.com/TKrisee/agent-chat/internal/store"
)

func TestMultiFolderProjectAttachesIdleMemberAndValidatesPlanTargets(t *testing.T) {
	ctx := t.Context()
	e, s, _ := checkedDelivery(t)
	s.Delivery = nil
	s.Done = true
	if err := e.save(ctx, s, ""); err != nil {
		t.Fatal(err)
	}
	if err := e.cfg.Store.SetProjectProgress(ctx, store.OperatorID, s.ProjectID, store.ProjectProgress{Status: "done", StatusText: "Delivered"}); err != nil {
		t.Fatal(err)
	}

	extra, err := e.cfg.Workspaces.Create(ctx, filepath.Join(filepath.Dir(s.Repository.Folder), "billing"))
	if err != nil {
		t.Fatal(err)
	}
	// The second folder already belongs to a Git owner. Clone it into an
	// ordinary checkout to exercise app attachment without a private ref.
	checkout := filepath.Join(filepath.Dir(s.Repository.Folder), "billing-checkout")
	run := exec.CommandContext(ctx, "git", "clone", "--quiet", extra.Folder, checkout)
	if out, err := run.CombinedOutput(); err != nil {
		t.Fatalf("fixture clone: %v %s", err, out)
	}
	inspected, err := e.cfg.Workspaces.InspectExisting(ctx, checkout)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = e.cfg.Store.AddProjectFolder(ctx, store.OperatorID, s.ProjectID, inspected.Folder, inspected.CommonDir, s.Repository.CommonDir); err != nil {
		t.Fatal(err)
	}
	if err = e.syncMembers(ctx, s); err != nil {
		t.Fatal(err)
	}
	if len(s.Members) != 2 || !s.Members[1].Attached {
		t.Fatalf("member missing: %+v", s.Members)
	}
	good := plan{Parts: []partSpec{{ID: "refund", Folder: s.Members[1].Name}}, CheckFolder: store.MainFolderID}
	if err = s.validateMemberPlan(&good); err != nil {
		t.Fatal(err)
	}
	good.Parts[0].Folder = ""
	if err = s.validateMemberPlan(&good); err == nil {
		t.Fatal("multi-repo part accepted no target")
	}
	reloaded, err := e.load(ctx)
	if err != nil || len(reloaded[s.ChannelID].Members) != 2 {
		t.Fatalf("member lost on restart: %v", err)
	}
	paths := namedPaths(`Work across "/tmp/shop web" and /tmp/billing`)
	if !slices.Equal(paths, []string{"/tmp/shop web", "/tmp/billing"}) {
		t.Fatalf("explicit multipart request parsed as %v", paths)
	}
}

func TestMultiFolderNamedIntakeCreatesProjectWithTwoMembers(t *testing.T) {
	ctx := t.Context()
	e, original, _ := checkedDelivery(t)
	root := filepath.Dir(original.Repository.Folder)
	shop, billing := filepath.Join(root, "new-shop"), filepath.Join(root, "new-billing")
	for _, folder := range []string{shop, billing} {
		command := exec.CommandContext(ctx, "git", "clone", "--quiet", original.Repository.Folder, folder)
		if out, err := command.CombinedOutput(); err != nil {
			t.Fatalf("fixture clone: %v %s", err, out)
		}
	}
	p, m := initialPlan()
	p.Parts[0].Folder = "new-shop"
	p.Parts[1].Folder = "new-billing"
	p.CheckFolder = "new-shop"
	name, brief := "Two repositories", "Changes span two explicit member folders."
	raw, err := json.Marshal(intake{Route: "new", Name: &name, Folder: &shop, Brief: &brief, Requirements: []requirement{{ID: "r1", Text: "Add a command"}, {ID: "r2", Text: "Test errors"}}, Milestones: []milestone{m}, Plan: &p})
	if err != nil {
		t.Fatal(err)
	}
	e.schemas = map[string][]byte{"Intake": []byte("{}")}
	e.cfg.Runner = &policyFixtureRunner{response: string(raw)}
	msg, err := e.cfg.Store.Send(ctx, store.OperatorID, store.SendInput{ClientID: "multi-intake", ChannelID: store.ShopID, Text: fmt.Sprintf("Work across %q and %q\nBuild the command.", shop, billing)})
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
	}
}
