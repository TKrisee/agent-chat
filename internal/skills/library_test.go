package skills

import (
	"context"
	"crypto/sha256"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/TKrisee/agent-chat/internal/store"
	"github.com/TKrisee/agent-chat/seed"
)

func testLibrary(t *testing.T, embedded fs.FS) *Manager {
	t.Helper()
	data := t.TempDir()
	database, err := store.Open(filepath.Join(data, "skills.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	manager, err := Open(t.Context(), data, database, embedded)
	if err != nil {
		t.Fatal(err)
	}
	return manager
}

func TestSeedLocalImportAndLearning(t *testing.T) {
	embedded, err := fs.Sub(seed.Files, "skills")
	if err != nil {
		t.Fatal(err)
	}
	manager := testLibrary(t, embedded)
	roots := t.TempDir()
	folder := filepath.Join(roots, "my-skill")
	if err := os.Mkdir(folder, 0700); err != nil {
		t.Fatal(err)
	}
	initial := []byte("---\nname: browser-csv\ndescription: Check browser uploads of CSV\n---\n\nRead the CSV fixture.\n")
	if err := os.WriteFile(filepath.Join(folder, "SKILL.md"), initial, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(roots, "credential-canary"), []byte("do not import"), 0600); err != nil {
		t.Fatal(err)
	}
	discoveries := 0
	manager.SetLocalDiscovery(func() []LocalRoot {
		discoveries++
		return []LocalRoot{{Path: roots, Label: "Synthetic local"}}
	})
	index, err := manager.db.Skills(t.Context())
	if err != nil || discoveries != 0 || len(index.Skills) < 8 {
		t.Fatalf("startup seed or explicit-scan boundary failed: %d %d %v", len(index.Skills), discoveries, err)
	}
	candidates, err := manager.LocalImports(t.Context())
	if err != nil || discoveries != 1 || len(candidates) != 1 || candidates[0].Name != "browser-csv" {
		t.Fatalf("wrong local candidates: %+v %v", candidates, err)
	}
	if err := manager.Import(t.Context(), []string{"unknown-local-id"}); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("unscanned path was accepted: %v", err)
	}
	if err := manager.Import(t.Context(), []string{candidates[0].ID}); err != nil {
		t.Fatal(err)
	}
	hits, err := manager.Select(t.Context(), "browser CSV upload", 1)
	if err != nil || len(hits) != 1 || hits[0].ID != candidates[0].ID {
		t.Fatalf("wrong ranked result: %+v %v", hits, err)
	}
	item := hits[0]
	if !strings.HasPrefix(item.Path, manager.root+string(filepath.Separator)) {
		t.Fatal("retrieved source path instead of app copy")
	}
	for i := 0; i < 2; i++ {
		if err := manager.RecordUse(t.Context(), Use{ID: item.ID, Version: item.Version, AttemptID: "one", FirstTryPass: true, ObservedFiles: []string{"SKILL.md", "../../credential-canary"}}); err != nil {
			t.Fatal(err)
		}
	}
	status, _, err := manager.db.ExportSkill(t.Context(), item.ID)
	if err != nil || status.State != "active" || status.Uses != 1 || len(status.ObservedFiles) != 1 {
		t.Fatalf("bad promotion/evidence: %+v %v", status, err)
	}
	change := Learning{ID: item.ID, BaseVersion: item.Version, Body: "Use the real CSV upload."}
	newVersion, err := manager.ApplyLearning(t.Context(), change)
	if err != nil || newVersion.Version == item.Version {
		t.Fatalf("learning did not make a new version: %+v %v", newVersion, err)
	}
	replayed, err := manager.ApplyLearning(t.Context(), change)
	if err != nil || replayed.Version != newVersion.Version {
		t.Fatalf("same edit was not idempotent: %+v %v", replayed, err)
	}
	change.Body = "Different stale edit"
	if _, err := manager.ApplyLearning(t.Context(), change); !errors.Is(err, store.ErrInvalid) {
		t.Fatalf("stale edit accepted: %v", err)
	}
	archive, err := manager.Export(t.Context(), item.ID)
	if err != nil {
		t.Fatal(err)
	}
	files, err := decodeArchive(archive)
	if err != nil || !strings.Contains(string(files["SKILL.md"]), "Use the real CSV") || files["agentchat-skill.json"] == nil || files["credential-canary"] != nil {
		t.Fatalf("bad portable export: %v", err)
	}
	skill, err := manager.SetState(t.Context(), item.ID, "archived")
	if err != nil || skill.State != "archived" {
		t.Fatalf("archive failed: %v", err)
	}
	if _, err := manager.Resolve(t.Context(), []string{item.Name}); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("archived skill resolved: %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(folder, "SKILL.md"))
	if err != nil || string(raw) != string(initial) {
		t.Fatal("local original changed")
	}
}

func TestRejectArchiveTraversalAndReadPinnedGitObjects(t *testing.T) {
	m := testLibrary(t, nil)
	raw, err := zipFiles(skillFiles{"../secret": []byte("bad"), "SKILL.md": []byte("---\nname: valid\ndescription: valid\n---\n")})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Upload(t.Context(), raw); !errors.Is(err, store.ErrInvalid) {
		t.Fatalf("unsafe archive accepted: %v", err)
	}
	repo := t.TempDir()
	run := func(args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(context.Background(), "/usr/bin/git", append([]string{"-C", repo, "-c", "core.hooksPath=/dev/null", "-c", "user.name=Skill Test", "-c", "user.email=skills@example.invalid"}, args...)...)
		cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + t.TempDir(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null"}
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("local git fixture: %v: %s", err, out)
		}
		return strings.TrimSpace(string(out))
	}
	run("init", "--quiet", "--template=")
	if err := os.Mkdir(filepath.Join(repo, "code"), 0700); err != nil {
		t.Fatal(err)
	}
	description := strings.Repeat("Plan code checks. ", 34)
	if err := os.WriteFile(filepath.Join(repo, "code", "SKILL.md"), []byte("---\nname: local-code\ndescription: \""+description+"\"\nlicense: MIT\nmetadata:\n  author: Example\n---\n\nUse exact snapshots.\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, folder := range []string{"code/duplicate", "code/another", "code/missing-name", "outside"} {
		if err := os.MkdirAll(filepath.Join(repo, folder), 0700); err != nil {
			t.Fatal(err)
		}
		nameLine := "name: duplicate\n"
		if folder == "code/missing-name" {
			nameLine = ""
		}
		if err := os.WriteFile(filepath.Join(repo, folder, "SKILL.md"), []byte("---\n"+nameLine+"description: Can check code\n---\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	run("add", "--", "code", "outside")
	run("commit", "--quiet", "-m", "fixture")
	pin := run("rev-parse", "HEAD")
	if err := os.WriteFile(filepath.Join(repo, "code", "SKILL.md"), []byte("untracked edit"), 0600); err != nil {
		t.Fatal(err)
	}
	got, skills, err := readGitSkills(t.Context(), repo, pin)
	if err != nil || got != pin || !strings.Contains(string(skills["local-code"]["SKILL.md"]), "exact snapshots") {
		t.Fatalf("did not read pinned regular blob: got=%q pin=%q %v", got, pin, err)
	}
	scoped, paths, skipped, err := readGitSkillFolder(t.Context(), repo, pin, "code")
	if err != nil || len(scoped) != 1 || paths["local-code"] != "code" || len(skipped) != 3 {
		t.Fatalf("scoped import must skip both nested duplicates: paths=%v skipped=%v err=%v", paths, skipped, err)
	}
	if _, _, _, err := readGitSkillFolder(t.Context(), repo, pin, "missing"); err == nil {
		t.Fatal("missing folder fell back to the full tree")
	}
}

func TestPinnedExternalCandidateAdoptsOnlyWhenResolved(t *testing.T) {
	m := testLibrary(t, nil)
	ctx := t.Context()
	source, err := m.db.AddSkillSource(ctx, "https://example.invalid/fixture")
	if err != nil {
		t.Fatal(err)
	}
	source.State, source.Commit, source.RefreshedAt = "ready", strings.Repeat("a", 40), "2026-01-01T00:00:00Z"
	id := stableID("git:"+source.ID, "csv-check")
	version, err := m.prepareVersion(store.SkillStatus{ID: id, SourceID: source.ID, SourceCommit: source.Commit, SourceLabel: source.Label, External: true, State: "provisional"},
		skillFiles{"SKILL.md": []byte("---\nname: csv-check\ndescription: Check CSV parsing\n---\n\nCheck quoted cells.\n")})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.db.CommitSkillSourceVersion(ctx, source, []store.SkillVersionInput{version}); err != nil {
		t.Fatal(err)
	}
	folder := m.skillFolder(id, version.Item.Version)
	if _, err := os.Stat(folder); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unselected source was materialized: %v", err)
	}
	hits, err := m.Select(ctx, "CSV parsing", 3)
	if err != nil || len(hits) != 1 || !hits[0].External || hits[0].Path != "" {
		t.Fatalf("bad external shortlist: %+v %v", hits, err)
	}
	resolved, err := m.Resolve(ctx, []string{id})
	if err != nil || len(resolved) != 1 || resolved[0].External || resolved[0].Path == "" {
		t.Fatalf("bad adoption: %+v %v", resolved, err)
	}
	if _, err := os.Stat(resolved[0].Path); err != nil {
		t.Fatal(err)
	}
	item, _, err := m.db.ExportSkill(ctx, id)
	if err != nil || item.AdoptedAt == "" || item.SourceCommit != source.Commit {
		t.Fatalf("missing provenance: %+v %v", item, err)
	}
}

func TestVendoredSeedRestoresSelectionAndRejectsLearning(t *testing.T) {
	embedded, err := fs.Sub(seed.Files, "skills")
	if err != nil {
		t.Fatal(err)
	}
	m := testLibrary(t, embedded)
	ctx := t.Context()
	const name = "principle-subtract-before-you-add"
	exact, err := fs.ReadFile(embedded, name+"/SKILL.md")
	if err != nil {
		t.Fatal(err)
	}
	pinned, err := m.Resolve(ctx, []string{name})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.ApplyLearning(ctx, Learning{ID: pinned[0].ID, BaseVersion: pinned[0].Version, Body: "A wrong lesson"}); !errors.Is(err, store.ErrInvalid) {
		t.Fatalf("vendored mutation accepted: %v", err)
	}
	item, archive, err := m.db.ExportSkill(ctx, pinned[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	files, err := decodeArchive(archive)
	if err != nil {
		t.Fatal(err)
	}
	files["SKILL.md"] = append(files["SKILL.md"], []byte("\nIncorrect historic lesson.\n")...)
	historical, err := m.save(ctx, item, files)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.RecordUse(ctx, Use{ID: item.ID, Version: historical.Version, AttemptID: "historic", ObservedFiles: []string{"SKILL.md"}}); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(ctx, filepath.Dir(m.root), m.db, embedded)
	if err != nil {
		t.Fatal(err)
	}
	active, err := reopened.Resolve(ctx, []string{name})
	if err != nil || len(active) != 1 || active[0].Version != pinned[0].Version {
		t.Fatalf("vendored pin not restored: %+v %v", active, err)
	}
	actual, err := os.ReadFile(active[0].Path)
	if err != nil || sha256.Sum256(actual) != sha256.Sum256(exact) {
		t.Fatalf("active vendored bytes differ from the seed: %v", err)
	}
	status, _, err := m.db.ExportSkill(ctx, item.ID)
	if err != nil || status.Uses != 1 {
		t.Fatalf("historic evidence was discarded: %+v %v", status, err)
	}
	if _, err := m.db.SkillVersion(ctx, item.ID, historical.Version); err != nil {
		t.Fatal(err)
	}
}
func TestFilesReturnsStoredSkillWithoutSidecar(t *testing.T) {
	embedded, err := fs.Sub(seed.Files, "skills")
	if err != nil {
		t.Fatal(err)
	}
	manager := testLibrary(t, embedded)
	index, err := manager.db.Skills(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var id string
	for _, item := range index.Skills {
		if item.Name == "unslop" {
			id = item.ID
		}
	}
	if id == "" {
		t.Fatal("seeded unslop skill missing")
	}
	files, err := manager.Files(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	want, _ := fs.ReadFile(embedded, "unslop/SKILL.md")
	if string(files["SKILL.md"]) != string(want) || files["LICENSE"] == nil || files["agentchat-skill.json"] != nil {
		t.Fatalf("reader files differ from the seed: %v", len(files))
	}
	if _, err := manager.Files(t.Context(), "missing"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("missing skill: %v", err)
	}
}

func TestScopedSkillSourcesKeepLegacyIdentityAndRetainedVersion(t *testing.T) {
	m := testLibrary(t, nil)
	ctx := t.Context()
	url := "https://example.invalid/repository"
	legacy, err := m.db.AddSkillSource(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	active, err := m.db.AddScopedSkillSource(ctx, url, "feature/skills", "head", "tools")
	if err != nil {
		t.Fatal(err)
	}
	other, err := m.db.AddScopedSkillSource(ctx, url, "feature/skills", "head", "examples")
	if err != nil {
		t.Fatal(err)
	}
	legacyAgain, err := m.db.AddSkillSource(ctx, url)
	if err != nil || legacy.ID != legacyAgain.ID || active.ID == legacy.ID || active.ID == other.ID {
		t.Fatalf("unexpected source identity")
	}
	oldCommit, newCommit := strings.Repeat("a", 40), strings.Repeat("b", 40)
	save := func(name, commit string) store.SkillVersionInput {
		t.Helper()
		id := stableID("git:"+active.ID, name)
		version, err := m.prepareVersion(store.SkillStatus{ID: id, SourceID: active.ID, SourceCommit: commit, State: "provisional", External: true}, skillFiles{"SKILL.md": []byte("---\nname: " + name + "\ndescription: Review a source skill\n---\n")})
		if err != nil {
			t.Fatal(err)
		}
		return version
	}
	old, removed := save("retained-skill", oldCommit), save("removed-skill", oldCommit)
	active.State, active.RefreshedAt, active.Commit = "ready", "2026-01-01T00:00:00Z", oldCommit
	if err := m.db.CommitSkillSourceVersion(ctx, active, []store.SkillVersionInput{old, removed}); err != nil {
		t.Fatal(err)
	}
	fresh := save("new-skill", newCommit)
	active.Commit = newCommit
	active.Members = map[string]string{old.Item.ID: "tools/retained", fresh.Item.ID: "tools/new"}
	if err := m.db.CommitSkillSourceVersion(ctx, active, []store.SkillVersionInput{fresh}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.db.AdoptSkill(ctx, removed.Item.ID, removed.Item.Version); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("removed candidate still adoptable: %v", err)
	}
	item, err := m.db.AdoptSkill(ctx, old.Item.ID, old.Item.Version)
	if err != nil || item.SourceCommit != oldCommit {
		t.Fatalf("retained version lost its provenance: %v, %v", item, err)
	}
}

func TestSourceFolderLinkUsesWholeLongestRefAndShowsTie(t *testing.T) {
	oid := strings.Repeat("a", 40)
	rows := oid + "\trefs/heads/feature\n" + oid + "\trefs/tags/feature/one\n" + oid + "\trefs/heads/feature/one\n" + oid + "\trefs/tags/feature/one^{}\n"
	ref, kinds := matchSourceRef("feature/one/skills", rows)
	if ref != "feature/one" || len(kinds) != 2 || kinds[0] != "tag" || kinds[1] != "head" {
		t.Fatalf("incorrect namespace tie: %q %v", ref, kinds)
	}
	ref, kinds = matchSourceRef("feature/one-more/skills", rows)
	if ref != "feature" || len(kinds) != 1 || kinds[0] != "head" {
		t.Fatalf("matched a partial segment: %q %v", ref, kinds)
	}
}
