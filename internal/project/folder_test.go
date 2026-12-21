package project

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/TKrisee/agent-chat/internal/store"
)

func TestIntakeExplicitDefaultUsesConfiguredFolder(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	database, err := store.Open(filepath.Join(root, "shop.sqlite3"))
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	parent := filepath.Join(root, "configured")
	if _, err := database.UpdateSettings(t.Context(), store.OperatorID, store.SettingsPatch{ProjectsDir: &parent}); err != nil {
		t.Fatal(err)
	}
	e := &Engine{cfg: Config{Store: database}}
	name, named := "Brew Ratio", filepath.Join(root, "existing")
	var legacy intake
	if err := json.Unmarshal([]byte(`{"route":"new","name":"Brew Ratio","folder":null}`), &legacy); err != nil {
		t.Fatal(err)
	}
	for _, request := range []intake{legacy, {Route: "new", Name: &name, Folder: &named}} {
		staged := provisioning{Intake: request}
		if err := e.chooseIntakeDefault(t.Context(), store.OperatorID, &staged); err != nil || staged.Folder != "" || staged.DefaultFolder != "" {
			t.Fatalf("no explicit default choice provisioned a folder: %+v %v", staged, err)
		}
	}
	if _, err := os.Stat(parent); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unselected default location was touched: %v", err)
	}
	choice := provisioning{Intake: intake{Route: "new", Name: &name, UseDefaultFolder: true}}
	if err := e.chooseIntakeDefault(t.Context(), store.OperatorID, &choice); err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(parent, "brew-ratio")
	if choice.Folder != want || choice.DefaultFolder != want || choice.FolderAnswer != "" {
		t.Fatalf("explicit choice gave wrong staging destination: %+v", choice)
	}
	if _, err := os.Stat(want); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("safety checks created a project before provisioning: %v", err)
	}
	if err := os.Mkdir(want, 0700); err != nil {
		t.Fatal(err)
	}
	if err := e.chooseIntakeDefault(t.Context(), store.OperatorID, &choice); err == nil {
		t.Fatal("explicit default overwrote an occupied target")
	}
	if err := validateIntake(intake{Route: "new", Folder: &named, UseDefaultFolder: true}, nil); err == nil {
		t.Fatal("conflicting destination choice accepted")
	}
}
