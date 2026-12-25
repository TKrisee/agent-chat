package workspace

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/TKrisee/slop-machine/internal/gittest"
)

func TestCommitTakesOrdinaryNamesAndRefusesSecrets(t *testing.T) {
	t.Parallel()
	m, root := testManager(t)
	project, err := m.Create(t.Context(), filepath.Join(root, "project"))
	if err != nil {
		t.Fatal(err)
	}
	tree := prepare(t, m, project, "")
	ordinary := []string{"id_generator.py", "id_rsa.pub", "environment.ts", "dotenv.go", ".env.example",
		".env.local.example", ".env.sample", ".env.template", ".env.dist", ".env.defaults"}
	for _, file := range ordinary {
		gittest.Write(t, tree.Path, file, "API_URL=\n")
	}
	gittest.Write(t, tree.Path, "ca.pem", "-----BEGIN CERTIFICATE-----\nsynthetic only\n-----END CERTIFICATE-----\n")
	capture(t, m, tree, append(ordinary, "ca.pem")...)
	for file, body := range map[string]string{
		".env":            "API_KEY=synthetic\n",
		"app/.ENV":        "API_KEY=synthetic\n",
		".env.local":      "API_KEY=synthetic\n",
		".env.production": "API_KEY=synthetic\n",
		".envrc":          "export API_KEY=synthetic\n",
		"keys/id_rsa":     "synthetic only\n",
		"id_ed25519":      "synthetic only\n",
		"id_ecdsa_sk":     "synthetic only\n",
		"server.pem":      "-----BEGIN PRIVATE KEY-----\nsynthetic only\n",
	} {
		fresh := prepare(t, m, project, "")
		gittest.Write(t, fresh.Path, file, body)
		if _, err := m.Commit(t.Context(), fresh, "Reject"); !errors.Is(err, ErrUnsafe) {
			t.Errorf("%s was committed: %v", file, err)
		}
		if head := gittest.Git(t, fresh.Path, "rev-parse", "HEAD"); head != fresh.Base {
			t.Errorf("refusing %s left a commit", file)
		}
	}
}

func TestCommitRefusesLFSConfigChanges(t *testing.T) {
	t.Parallel()
	m, root := testManager(t)
	project, err := m.Create(t.Context(), filepath.Join(root, "project"))
	if err != nil {
		t.Fatal(err)
	}
	tree := prepare(t, m, project, "")
	gittest.Write(t, tree.Path, ".lfsconfig", "[lfs]\n\turl = https://example.invalid/lfs\n")
	gittest.Write(t, tree.Path, "notes.txt", "ordinary\n")
	if _, err := m.Commit(t.Context(), tree, "Redirect LFS"); !errors.Is(err, ErrUnsafe) || !strings.Contains(err.Error(), ".lfsconfig") {
		t.Fatalf("an agent's .lfsconfig change was not refused in plain words: %v", err)
	}
	fresh := prepare(t, m, project, "")
	gittest.Write(t, fresh.Path, "lfs-setup.md", "how LFS is set up\n")
	capture(t, m, fresh, "lfs-setup.md")
}
