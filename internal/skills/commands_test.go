package skills

import (
	"bytes"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/TKrisee/agent-chat/seed"

	"github.com/TKrisee/agent-chat/internal/store"
)

func TestSuggestedSkillCommandsRequireExplicitOptIn(t *testing.T) {
	for _, test := range []struct {
		name, desc, front, body string
		seed, want              bool
	}{
		{name: "bro", seed: true, want: true},
		{name: "not-bro", seed: true},
		{name: "bro"},
		{name: "local", desc: "Use for /local", want: true},
		{name: "local", desc: "Use for /local-extra"},
		{name: "local", front: "user-invocable: true\n", want: true},
		{name: "local", front: "user-invocable: true\nuser-invocable: true\n"},
		{name: "local", front: "user-invocable: \"true\"\n"},
		{name: "local", body: "user-invocable: true"},
		{name: "resume", front: "user-invocable: true\n"},
	} {
		item := store.SkillStatus{Name: test.name, Description: test.desc}
		if test.seed {
			item.ID = stableID("seed", test.name)
		}
		data := []byte("---\nname: " + test.name + "\n" + test.front + "---\n" + test.body)
		if got := suggestSkillCommand(item, data); got != test.want {
			t.Errorf("%+v: got %t", test, got)
		}
	}
}

func TestStatusSeedFreshAndUpgradeDoesNotReplaceCustomVersion(t *testing.T) {
	embedded, err := fs.Sub(seed.Files, "skills")
	if err != nil {
		t.Fatal(err)
	}
	for _, upgrade := range []bool{false, true} {
		t.Run(fmt.Sprint("upgrade=", upgrade), func(t *testing.T) {
			ctx := t.Context()
			var manager *Manager
			var custom store.SkillStatus
			own := []byte("---\nname: status\ndescription: A custom status skill\n---\n\nPrivate fixture.\n")
			if upgrade {
				manager = testLibrary(t, nil)
				custom, err = manager.UploadFolder(ctx, map[string][]byte{"SKILL.md": own})
				if err != nil {
					t.Fatal(err)
				}
				if _, err := manager.SetState(ctx, custom.ID, "active"); err != nil {
					t.Fatal(err)
				}
				manager, err = Open(ctx, filepath.Dir(manager.root), manager.db, embedded)
				if err != nil {
					t.Fatal(err)
				}
			} else {
				manager = testLibrary(t, embedded)
			}
			msg, err := manager.db.Send(ctx, store.OperatorID, store.SendInput{ClientID: "status", ChannelID: store.ShopID, Skill: "status"})
			if err != nil || msg.SkillID != stableID("seed", "status") {
				t.Fatalf("status invocation missing: %+v %v", msg, err)
			}
			resolved, err := manager.ResolveInvocation(ctx, msg.SkillID, msg.SkillVersion)
			if err != nil {
				t.Fatal(err)
			}
			content, err := os.ReadFile(resolved.Path)
			expected, expectedErr := fs.ReadFile(embedded, "status/SKILL.md")
			if err != nil || expectedErr != nil || !bytes.Equal(content, expected) {
				t.Fatal("house status did not materialize from seed")
			}
			item, _, err := manager.db.ExportSkill(ctx, msg.SkillID)
			if err != nil || item.Command == nil || !*item.Command {
				t.Fatalf("status command not offered: %+v %v", item, err)
			}
			if upgrade {
				files, err := manager.Files(ctx, custom.ID)
				if err != nil || !bytes.Equal(files["SKILL.md"], own) {
					t.Fatal("custom status was replaced during upgrade")
				}
			}
		})
	}
}
