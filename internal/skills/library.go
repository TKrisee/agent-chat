// Package skills is the app's skill library. A skill is one folder in the
// data folder's skills folder, named after the skill: its files, and a note
// of where they came from and whether the skill is archived.
package skills

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"go.yaml.in/yaml/v4"

	"github.com/TKrisee/slop-machine/internal/store"
)

// The source of a skill says who wrote its current files.
const (
	appSource  = "Slop Machine"
	thirdParty = "pstack (MIT)"
	upload     = "Upload"
	// Learned is the source of a skill that agents wrote or improved.
	Learned = "Learned"
)

// noteFile holds a skill's note in its folder. It isn't one of its files. Its
// date is when the skill was last saved, used or restored.
const noteFile = ".agentchat.json"

// unusedFor is how long a learned skill stays in use without being used, as
// in Hermes Agent.
const unusedFor = 30 * 24 * time.Hour

var namePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)

// Refused says in plain words why files can't be added as a skill.
type Refused string

func (r Refused) Error() string { return string(r) }

type note struct {
	Source   string `json:"sourceLabel"`
	Archived bool   `json:"archived"`
	Uses     int    `json:"uses"` // how often an agent was given it to work with
}

type Skill struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	// Command lists the skill in the chat's / menu.
	Command bool `json:"command"`
	note
	// Path is the skill's SKILL.md.
	Path string `json:"-"`
}

// Editable reports whether agents may improve the skill. Third-party ones stay
// as published.
func (s Skill) Editable() bool { return s.Source != thirdParty }

type Library struct {
	root    string
	builtIn map[string]bool
	mu      sync.Mutex // one change of a skill's folder at a time
}

// Open opens the library in the data folder and adds the built-in skills. A
// built-in skill follows the build until the operator or learning replaces it.
func Open(dataDirectory string, builtIn fs.FS) (*Library, error) {
	root := filepath.Join(dataDirectory, "skills")
	if err := os.MkdirAll(root, 0o700); err != nil {
		return nil, err
	}
	root, err := filepath.EvalSymlinks(root)
	if err != nil {
		return nil, err
	}
	l := &Library{root: root, builtIn: map[string]bool{}}
	if builtIn == nil {
		return l, nil
	}
	entries, err := fs.ReadDir(builtIn, ".")
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		l.builtIn[entry.Name()] = true
		folder, err := fs.Sub(builtIn, entry.Name())
		if err != nil {
			return nil, err
		}
		files, err := loadTree(folder)
		if err != nil {
			return nil, err
		}
		source := appSource
		if files["LICENSE"] != nil {
			source = thirdParty
		}
		have, err := l.read(entry.Name())
		if err == nil && have.Source != source {
			continue
		}
		if err := l.save(note{Source: source, Archived: have.Archived}, files); err != nil {
			return nil, err
		}
	}
	return l, l.tidy()
}

// Root is the folder that holds one folder per skill.
func (l *Library) Root() string { return l.root }

// List returns every skill by name, archived ones too.
func (l *Library) List() ([]Skill, error) {
	entries, err := os.ReadDir(l.root)
	if err != nil {
		return nil, err
	}
	list := []Skill{}
	for _, entry := range entries {
		if skill, err := l.read(entry.Name()); err == nil {
			list = append(list, skill)
		}
	}
	return list, nil
}

// Pick finds active skills by name, and lists the names it doesn't have.
func (l *Library) Pick(names []string) (found []Skill, missing []string) {
	for _, name := range names {
		if skill, err := l.read(name); err != nil || skill.Archived {
			missing = append(missing, name)
		} else {
			found = append(found, skill)
		}
	}
	return found, missing
}

// Used counts that an agent was given these skills.
func (l *Library) Used(given []Skill) {
	for _, skill := range given {
		if err := l.change(skill.Name, func(about *note) { about.Uses++ }); err != nil {
			slog.Warn("A skill's use was not counted", "skill", skill.Name, "error", err)
		}
	}
}

// CheckLearned refuses names that aren't learned skills in use. The others
// are the customer's to archive.
func (l *Library) CheckLearned(names []string) error {
	for _, name := range names {
		if skill, err := l.read(name); err != nil || !l.learned(skill) {
			return Refused(name + " isn't a learned skill in use. The customer can archive any skill in Settings.")
		}
	}
	return nil
}

func (l *Library) learned(skill Skill) bool {
	return !skill.Archived && skill.Source == Learned && !l.builtIn[skill.Name]
}

// tidy archives the learned skills that nobody has used for unusedFor.
func (l *Library) tidy() error {
	list, err := l.List()
	for _, skill := range list {
		info, statErr := os.Stat(filepath.Join(l.root, skill.Name, noteFile))
		if statErr == nil && l.learned(skill) && time.Since(info.ModTime()) > unusedFor {
			err = errors.Join(err, l.Archive(skill.Name, true))
		}
	}
	return err
}

func (l *Library) read(name string) (Skill, error) {
	if !namePattern.MatchString(name) {
		return Skill{}, store.ErrNotFound
	}
	skill := Skill{Path: filepath.Join(l.root, name, "SKILL.md")}
	entry, err := os.ReadFile(skill.Path)
	about, aboutErr := os.ReadFile(filepath.Join(l.root, name, noteFile))
	if err := errors.Join(err, aboutErr); errors.Is(err, fs.ErrNotExist) {
		return Skill{}, store.ErrNotFound
	} else if err != nil {
		return Skill{}, err
	}
	header, err := parse(entry)
	if err != nil {
		return Skill{}, err
	}
	skill.Name, skill.Description, skill.Command = header.Name, header.Description, header.command()
	return skill, json.Unmarshal(about, &skill.note)
}

// save makes files the skill its SKILL.md names, in place of the one with
// that name, whose uses still count.
func (l *Library) save(about note, files map[string][]byte) error {
	header, err := parse(files["SKILL.md"])
	if err != nil {
		return err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if have, err := l.read(header.Name); err == nil {
		about.Uses = have.Uses
	}
	tmp, err := os.MkdirTemp(l.root, ".new-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	if err := write(filepath.Join(tmp, "new"), about, files); err != nil {
		return err
	}
	target := filepath.Join(l.root, header.Name)
	if err := os.Rename(target, filepath.Join(tmp, "old")); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return os.Rename(filepath.Join(tmp, "new"), target)
}

// write writes a skill's folder. Hidden files at its top, such as .git, are
// left out.
func write(folder string, about note, files map[string][]byte) error {
	if err := os.Mkdir(folder, 0o700); err != nil {
		return err
	}
	// The root refuses a file name that leads out of the folder.
	root, err := os.OpenRoot(folder)
	if err != nil {
		return err
	}
	defer root.Close()
	for name, data := range files {
		if strings.HasPrefix(name, ".") {
			continue
		}
		if err := root.MkdirAll(path.Dir(name), 0o700); err != nil {
			return err
		}
		if err := root.WriteFile(name, data, 0o600); err != nil {
			return err
		}
	}
	data, err := json.Marshal(about)
	if err != nil {
		return err
	}
	return root.WriteFile(noteFile, data, 0o600)
}

func loadTree(root fs.FS) (map[string][]byte, error) {
	files := map[string][]byte{}
	return files, fs.WalkDir(root, ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		files[name], err = fs.ReadFile(root, name)
		return err
	})
}

// Files returns a skill's files by path.
func (l *Library) Files(name string) (map[string][]byte, error) {
	skill, err := l.read(name)
	if err != nil {
		return nil, err
	}
	files, err := loadTree(os.DirFS(filepath.Dir(skill.Path)))
	delete(files, noteFile)
	return files, err
}

// Archive hides a skill from agents and the chat, or brings it back.
func (l *Library) Archive(name string, archived bool) error {
	return l.change(name, func(about *note) { about.Archived = archived })
}

// change rewrites a skill's note in one step, because agents may be given the
// skill meanwhile.
func (l *Library) change(name string, set func(*note)) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	skill, err := l.read(name)
	if err != nil {
		return err
	}
	set(&skill.note)
	data, err := json.Marshal(skill.note)
	if err != nil {
		return err
	}
	next := filepath.Join(l.root, ".note")
	if err := os.WriteFile(next, data, 0o600); err != nil {
		return err
	}
	return os.Rename(next, filepath.Join(filepath.Dir(skill.Path), noteFile))
}

// Upload adds the one skill that files hold: a zip, a folder or a single
// SKILL.md under any name.
func (l *Library) Upload(files map[string][]byte) error {
	if len(files) == 1 {
		for _, data := range files {
			archive, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
			if err != nil {
				files = map[string][]byte{"SKILL.md": data}
			} else if files, err = loadTree(archive); err != nil {
				return Refused("This zip can't be read: " + err.Error())
			}
		}
	}
	var folders []string
	for name := range files {
		if path.Base(name) == "SKILL.md" {
			folders = append(folders, strings.TrimSuffix(name, "SKILL.md"))
		}
	}
	if len(folders) != 1 {
		return Refused(fmt.Sprintf("Upload one skill at a time: a .zip, a folder or a SKILL.md. This holds %d SKILL.md files.", len(folders)))
	}
	skill := map[string][]byte{}
	for name, data := range files {
		if inside, ok := strings.CutPrefix(name, folders[0]); ok {
			skill[inside] = data
		}
	}
	return l.save(note{Source: upload}, skill)
}

// Save keeps what an agent wrote as a skill: a new one, or a new text for the
// one with that name, whose other files stay.
func (l *Library) Save(name, description, text string, more map[string][]byte) error {
	files, top := map[string][]byte{}, map[string]any{}
	have, err := l.read(name)
	switch {
	case errors.Is(err, store.ErrNotFound):
	case err != nil:
		return err
	case !have.Editable():
		return Refused(name + " stays as its author published it. Give yours another name.")
	case have.Archived:
		return Refused(name + " was taken out of use. Give yours another name.")
	default:
		if files, err = l.Files(name); err != nil {
			return err
		}
		header, _ := split(string(files["SKILL.md"]))
		if err := yaml.Unmarshal([]byte(header), &top); err != nil {
			return err
		}
	}
	top["name"], top["description"] = name, description
	header, err := yaml.Marshal(top)
	if err != nil {
		return err
	}
	maps.Copy(files, more)
	_, text = split(text)
	files["SKILL.md"] = join(string(header), text)
	return errors.Join(l.save(note{Source: Learned}, files), l.tidy())
}

type header struct {
	Name, Description string
	Invocable         any `yaml:"user-invocable"`
}

// parse reads a SKILL.md's header.
func parse(entry []byte) (header, error) {
	var h header
	text, _ := split(string(entry))
	if err := yaml.Unmarshal([]byte(text), &h); err != nil {
		return h, Refused("The header of this SKILL.md can't be read: " + err.Error())
	}
	h.Description = strings.Join(strings.Fields(h.Description), " ")
	if !namePattern.MatchString(h.Name) || h.Description == "" {
		return h, Refused("A SKILL.md starts with a header that gives its name, in lowercase letters, numbers and hyphens, and a description.")
	}
	return h, nil
}

// command reports whether the chat's / menu lists the skill: the app's own
// choice, and skills whose header says so. The app's commands come first.
func (h header) command() bool {
	return !slices.Contains([]string{"stop", "pause", "resume", "model", "open"}, h.Name) && (h.Invocable == true ||
		slices.Contains([]string{"bro", "ketchup", "sharpen", "reframe", "in-your-own-words", "tdd", "unslop", "status", "eta", "how", "why", "teach", "correct", "learn", "approved"}, h.Name))
}

// split separates a SKILL.md into its YAML header and its text.
func split(entry string) (header, text string) {
	entry = strings.TrimSpace(strings.ReplaceAll(entry, "\r\n", "\n")) + "\n"
	if rest, ok := strings.CutPrefix(entry, "---\n"); ok {
		if header, text, ok := strings.Cut(rest, "\n---\n"); ok {
			return header, strings.TrimSpace(text)
		}
	}
	return "", strings.TrimSpace(entry)
}

func join(header, text string) []byte {
	return []byte("---\n" + strings.TrimSpace(header) + "\n---\n\n" + text + "\n")
}
