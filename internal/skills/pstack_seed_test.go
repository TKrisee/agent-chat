package skills

import (
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/TKrisee/agent-chat/internal/store"
	"github.com/TKrisee/agent-chat/seed"
)

func TestPstackSeedUpgradeKeepsCustomSkillAndPinsCommands(t *testing.T) {
	ctx := t.Context()
	library := testLibrary(t, nil)
	customBody := []byte("---\nname: teach\ndescription: My local instructions\n---\n\nPrivate material.\n")
	custom, err := library.UploadFolder(ctx, map[string][]byte{"SKILL.md": customBody})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := library.SetState(ctx, custom.ID, "active"); err != nil {
		t.Fatal(err)
	}
	embedded, err := fs.Sub(seed.Files, "skills")
	if err != nil {
		t.Fatal(err)
	}
	library, err = Open(ctx, filepath.Dir(library.root), library.db, embedded)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"how", "why", "teach", "correct"} {
		message, err := library.db.Send(ctx, store.OperatorID, store.SendInput{
			ClientID: "invoke:" + name, ChannelID: store.ShopID, Skill: name,
		})
		if err != nil || !store.IsSeedSkill(message, name) {
			t.Fatalf("canonical /%s unavailable after upgrade: %v", name, err)
		}
		pin, err := library.ResolveInvocation(ctx, message.SkillID, message.SkillVersion)
		if err != nil || !pin.Immutable {
			t.Fatalf("canonical /%s is not pinned and immutable: %v", name, err)
		}
	}
	status, archive, err := library.db.ExportSkill(ctx, custom.ID)
	if err != nil || status.Version != custom.Version {
		t.Fatalf("existing custom version changed: %v", err)
	}
	files, err := decodeArchive(archive)
	if err != nil || string(files["SKILL.md"]) != string(customBody) {
		t.Fatalf("existing custom contents changed: %v", err)
	}
	pins, err := library.Resolve(ctx, []string{"typescript-best-practices"})
	if err != nil || len(pins) != 1 {
		t.Fatalf("missing TypeScript skill after upgrade: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(filepath.Dir(pins[0].Path), "references", "patterns.md"))
	expected, seedErr := fs.ReadFile(embedded, "typescript-best-practices/references/patterns.md")
	if err != nil || seedErr != nil || string(data) != string(expected) {
		t.Fatalf("pinned reference was not preserved: %v %v", err, seedErr)
	}
}
