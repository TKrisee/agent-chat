package skills

import (
	"archive/zip"
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/TKrisee/slop-machine/seed"
)

func skillFile(name, description, text string) []byte {
	return []byte("---\nname: " + name + "\ndescription: " + description + "\n---\n\n" + text + "\n")
}

func open(t *testing.T, data string, builtIn fs.FS) *Library {
	t.Helper()
	library, err := Open(data, builtIn)
	if err != nil {
		t.Fatal(err)
	}
	return library
}

// get returns the skill and its SKILL.md.
func get(t *testing.T, library *Library, name string) (Skill, string) {
	t.Helper()
	list, err := library.List()
	if err != nil {
		t.Fatal(err)
	}
	files, err := library.Files(name)
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return list[slices.IndexFunc(list, func(skill Skill) bool { return skill.Name == name })], string(files["SKILL.md"])
}

func TestShippedSkillsAllOpen(t *testing.T) {
	builtIn, err := fs.Sub(seed.Files, "skills")
	if err != nil {
		t.Fatal(err)
	}
	library := open(t, t.TempDir(), builtIn)
	list, err := library.List()
	if err != nil {
		t.Fatal(err)
	}
	names, _ := fs.ReadDir(builtIn, ".")
	if len(list) != len(names) {
		t.Fatalf("%d of %d built-in skills opened", len(list), len(names))
	}
	for name, want := range map[string]Skill{
		"how":        {Command: true, note: note{Source: thirdParty}},
		"status":     {Command: true, note: note{Source: appSource}},
		"milestones": {note: note{Source: appSource}},
	} {
		if skill, _ := get(t, library, name); skill.Command != want.Command || skill.note != want.note {
			t.Errorf("%s: %+v", name, skill)
		}
	}
	files, err := library.Files("typescript-best-practices")
	if err != nil || files["references/patterns.md"] == nil || files[noteFile] != nil {
		t.Fatalf("a skill's files: %d %v", len(files), err)
	}
}

func TestBuiltInSkillFollowsTheBuildUntilItIsReplaced(t *testing.T) {
	data := t.TempDir()
	build := func(text string) fs.FS {
		files := fstest.MapFS{}
		for _, name := range []string{"plain", "improved", "uploaded", "archived"} {
			files[name+"/SKILL.md"] = &fstest.MapFile{Data: skillFile(name, "From the build", text)}
			files[name+"/references/more.md"] = &fstest.MapFile{Data: []byte("More")}
		}
		return files
	}
	library := open(t, data, build("first build"))
	if err := library.Save("improved", "Learned to do it", "---\nname: other\ndescription: Other\n---\nlearned line", map[string][]byte{"start.sh": []byte("run")}); err != nil {
		t.Fatal(err)
	}
	if err := library.Upload(map[string][]byte{"my.md": skillFile("uploaded", "Mine", "my own")}); err != nil {
		t.Fatal(err)
	}
	if err := library.Archive("archived", true); err != nil {
		t.Fatal(err)
	}
	library = open(t, data, build("second build"))
	for name, want := range map[string]struct {
		text string
		note note
	}{
		"plain":    {"second build", note{Source: appSource}},
		"improved": {"learned line", note{Source: Learned}},
		"uploaded": {"my own", note{Source: upload}},
		"archived": {"second build", note{Source: appSource, Archived: true}},
	} {
		if skill, text := get(t, library, name); !strings.Contains(text, want.text) || skill.note != want.note {
			t.Errorf("%s: %+v\n%s", name, skill, text)
		}
	}
	// An agent gives it a new text and more files; its others stay.
	files, _ := library.Files("improved")
	if skill, _ := get(t, library, "improved"); skill.Description != "Learned to do it" || files["references/more.md"] == nil || files["start.sh"] == nil {
		t.Fatalf("improving a skill lost something: %+v", skill)
	}
	// An upload replaces the whole skill.
	if files, _ = library.Files("uploaded"); len(files) != 1 {
		t.Fatalf("the upload kept the old skill's files: %d", len(files))
	}
	found, missing := library.Pick([]string{"plain", "archived", "nowhere"})
	if len(found) != 1 || !slices.Equal(missing, []string{"archived", "nowhere"}) {
		t.Fatalf("picked %+v, missing %q", found, missing)
	}
	if err := library.Archive("archived", false); err != nil {
		t.Fatal(err)
	}
	if _, missing = library.Pick([]string{"archived"}); missing != nil {
		t.Fatal("a restored skill can't be picked")
	}
}

func TestUploadTakesAZipAFolderOrOneFile(t *testing.T) {
	entry := []byte("---\nname: tidy-notes\ndescription: >\n  Keeps notes tidy:\n  short and dated.\nuser-invocable: true\n---\nTidy them.\n")
	var archive bytes.Buffer
	pack := zip.NewWriter(&archive)
	for name, data := range map[string][]byte{"tidy/SKILL.md": entry, "tidy/examples/one.md": []byte("One"), "__MACOSX/tidy/._SKILL.md": []byte("x")} {
		file, err := pack.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		file.Write(data)
	}
	if err := pack.Close(); err != nil {
		t.Fatal(err)
	}
	for name, test := range map[string]struct {
		files map[string][]byte
		want  int
	}{
		"zip":    {map[string][]byte{"tidy.zip": archive.Bytes()}, 2},
		"folder": {map[string][]byte{"tidy/SKILL.md": entry, "tidy/examples/one.md": []byte("One"), "tidy/.git/config": []byte("x")}, 2},
		"file":   {map[string][]byte{"tidy notes.md": entry}, 1},
	} {
		library := open(t, t.TempDir(), nil)
		if err := library.Upload(test.files); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		files, err := library.Files("tidy-notes")
		if err != nil || len(files) != test.want {
			t.Fatalf("%s: %d files, want %d: %v", name, len(files), test.want, err)
		}
		if skill, _ := get(t, library, "tidy-notes"); skill.Description != "Keeps notes tidy: short and dated." || !skill.Command {
			t.Fatalf("%s: %+v", name, skill)
		}
	}
	library := open(t, t.TempDir(), nil)
	for name, files := range map[string]map[string][]byte{
		"no skill":       {"a/one.md": nil, "a/two.md": nil},
		"two skills":     {"a/SKILL.md": entry, "b/SKILL.md": entry},
		"no header":      {"SKILL.md": []byte("Tidy them.")},
		"no name":        {"SKILL.md": []byte("---\ndescription: Tidy\n---\nTidy them.")},
		"unusable name":  {"SKILL.md": skillFile("Tidy Notes", "Tidy", "Tidy them.")},
		"no description": {"SKILL.md": []byte("---\nname: tidy\n---\nTidy them.")},
		"broken header":  {"SKILL.md": skillFile("tidy", "Tidy. Triggers on: tidy", "Tidy them.")},
	} {
		var refused Refused
		if err := library.Upload(files); !errors.As(err, &refused) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if list, _ := library.List(); len(list) != 0 {
		t.Fatalf("a refused upload left %+v", list)
	}
}

func TestAgentsLeaveArchivedAndPublishedSkillsAlone(t *testing.T) {
	library := open(t, t.TempDir(), fstest.MapFS{
		"published/SKILL.md": &fstest.MapFile{Data: skillFile("published", "By its author", "as published")},
		"published/LICENSE":  &fstest.MapFile{Data: []byte("MIT")},
		"resting/SKILL.md":   &fstest.MapFile{Data: skillFile("resting", "Resting", "resting")},
	})
	if err := library.Archive("resting", true); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"published", "resting", "Not A Name"} {
		if err := library.Save(name, "Mine", "mine", nil); !errors.As(err, new(Refused)) {
			t.Errorf("%s: %v", name, err)
		}
	}
	const description = `Apply when: a "quoted" case`
	if err := library.Save("new-one", description, "first", nil); err != nil {
		t.Fatal(err)
	}
	if skill, text := get(t, library, "new-one"); skill.Description != description || !strings.Contains(text, "first") || skill.Source != Learned {
		t.Fatalf("%+v\n%s", skill, text)
	}
}

func TestALearnedSkillNobodyUsesForAMonthGoesToTheArchive(t *testing.T) {
	data := t.TempDir()
	app := fstest.MapFS{"house/SKILL.md": &fstest.MapFile{Data: skillFile("house", "Built in", "built in")}}
	library := open(t, data, app)
	for _, name := range []string{"house", "used", "unused"} {
		if err := library.Save(name, "Apply always", "text", nil); err != nil {
			t.Fatal(err)
		}
	}
	if err := library.Upload(map[string][]byte{"SKILL.md": skillFile("own", "Own", "own")}); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"house", "used", "unused", "own"} {
		long := time.Now().Add(-unusedFor - time.Hour)
		if err := os.Chtimes(filepath.Join(library.Root(), name, noteFile), long, long); err != nil {
			t.Fatal(err)
		}
	}
	picked, _ := library.Pick([]string{"used"})
	library.Used(picked)
	library.Used(picked)
	library = open(t, data, app)
	active, gone := library.Pick([]string{"house", "used", "own", "unused"})
	if len(active) != 3 || !slices.Equal(gone, []string{"unused"}) {
		t.Fatalf("in the archive: %v", gone)
	}
	if active[0].Uses != 0 || active[1].Uses != 2 {
		t.Fatalf("counted %d and %d uses, want 0 and 2", active[0].Uses, active[1].Uses)
	}
	if err := errors.Join(library.Save("used", "Apply always", "a better text", nil), library.Archive("unused", false)); err != nil {
		t.Fatal(err)
	}
	library = open(t, data, app)
	if active, gone = library.Pick([]string{"used", "unused"}); len(gone) != 0 || active[0].Uses != 2 {
		t.Fatalf("after a new text and a restore: %+v, in the archive: %v", active, gone)
	}
}

func TestScanFindsTheOperatorsSkillsAndCopiesTheChosenOnes(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	for folder, data := range map[string][]byte{
		".agents/skills/shared":                    skillFile("shared", "First", "from agents"),
		".claude/skills/shared":                    skillFile("shared", "Second", "from claude"),
		".claude/skills/own":                       skillFile("own", "Own", "own"),
		".codex/plugins/cache/a/b/1.0/skills/plug": skillFile("plug", "Plug", "plug"),
		".codex/skills/broken":                     []byte("no header"),
	} {
		path := filepath.Join(home, filepath.FromSlash(folder))
		if err := os.MkdirAll(path, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(path, "SKILL.md"), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	library := open(t, t.TempDir(), nil)
	if got := library.Personal(); !slices.Equal(got, []string{"own", "plug", "shared"}) {
		t.Fatalf("found %q", got)
	}
	if err := library.Import([]string{"shared"}); err != nil {
		t.Fatal(err)
	}
	if skill, text := get(t, library, "shared"); !strings.Contains(text, "from agents") || skill.Source != "Personal skills" {
		t.Fatalf("%+v\n%s", skill, text)
	}
	if got := library.Personal(); !slices.Equal(got, []string{"own", "plug"}) {
		t.Fatalf("an imported skill is still offered: %q", got)
	}
}
