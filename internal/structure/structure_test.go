// Package structure keeps the engine and workspace from growing back after
// they were cut down, and keeps removed names from returning. It measures
// code size, saved state, kinds of wait, compatibility code and the
// identifiers that were deleted. Every number is a ratchet. It may not rise
// above baseline.json, and once it falls the baseline must be lowered in the
// same change, so the gain can't creep back. Only the lines of code have room.
package structure

import (
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// room is how many lines of code a package may grow: enough for fixes and
// features, but not for thousands of lines.
const room = 1000

type baseline struct {
	Metrics map[string]int `json:"metrics"`
	// Gone lists identifiers that were deleted. They may not come back.
	Gone []string `json:"gone"`
}

// fixes says what to do instead when a number rises.
var fixes = map[string]string{
	"project_go_lines":     "internal/project may not grow by thousands of lines: delete the path you replaced",
	"workspace_go_lines":   "internal/workspace may not grow by thousands of lines: delete the path you replaced",
	"project_state_fields": "don't save a new projectState field: derive it from Git or the store",
	"hold_kinds":           "don't add a kind of wait: use the one Wait's kinds",
	"parked_writes":        "don't store Parked: it is derived by projectState.parked()",
	"compat_markers":       "no compatibility code for old saved state or old clients",
	"draft_mentions":       "the Lead judges the operator's uncommitted files: don't track drafts in code",
}

func TestStructureRatchet(t *testing.T) {
	root := filepath.Join("..", "..")
	got, err := measure(root)
	if err != nil {
		t.Fatal(err)
	}
	if out := os.Getenv("STRUCTURE_WRITE"); out != "" {
		data, _ := json.MarshalIndent(baseline{Metrics: got, Gone: []string{}}, "", "  ")
		if err := os.WriteFile(out, append(data, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Skipf("wrote the measured numbers to %s", out)
	}
	const path = "baseline.json"
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var base baseline
	if err := json.Unmarshal(raw, &base); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	for _, name := range slices.Sorted(maps.Keys(got)) {
		want, ok := base.Metrics[name]
		switch {
		case !ok:
			t.Errorf("%s = %d has no baseline: add it to %s", name, got[name], path)
		case strings.HasSuffix(name, "_go_lines") && got[name] <= want+room:
		case got[name] > want:
			t.Errorf("%s rose from %d to %d: %s", name, want, got[name], fixes[name])
		case got[name] < want:
			t.Errorf("%s fell from %d to %d: lower it to %d in %s so it can't creep back", name, want, got[name], got[name], path)
		}
	}
	hits, err := findGone(root, base.Gone)
	if err != nil {
		t.Fatal(err)
	}
	for _, hit := range hits {
		t.Error(hit)
	}
}

// findGone reports each line under internal and cmd where a gone identifier
// stands as a whole word.
func findGone(root string, gone []string) ([]string, error) {
	for i, id := range gone {
		gone[i] = regexp.QuoteMeta(id)
	}
	pattern, err := regexp.Compile(`\b(?:` + strings.Join(gone, "|") + `)\b`)
	if err != nil {
		return nil, err
	}
	var hits []string
	err = eachLine(root, []string{"internal", "cmd"}, func(at, line string) {
		for _, id := range pattern.FindAllString(line, -1) {
			hits = append(hits, id+" was deleted and is back at "+at)
		}
	})
	return hits, err
}

// measure computes every ratchet number for the tree at root.
func measure(root string) (map[string]int, error) {
	m := map[string]int{"parked_writes": 0}
	var err error
	if m["project_go_lines"], err = goLines(filepath.Join(root, "internal", "project")); err != nil {
		return nil, err
	}
	if m["workspace_go_lines"], err = goLines(filepath.Join(root, "internal", "workspace")); err != nil {
		return nil, err
	}
	files, err := parsePackage(filepath.Join(root, "internal", "project"))
	if err != nil {
		return nil, err
	}
	// Hold kinds are the constants of the one holdKind type, the kinds of Wait, plus any string
	// given as the Kind of an operatorWait directly, so a kind can't hide
	// outside the type.
	holds := map[string]bool{}
	for _, file := range files {
		ast.Inspect(file, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.ValueSpec:
				if typ, ok := n.Type.(*ast.Ident); ok && typ.Name == "holdKind" {
					for _, value := range n.Values {
						if lit, ok := value.(*ast.BasicLit); ok && lit.Kind == token.STRING {
							if value, _ := strconv.Unquote(lit.Value); value != "" {
								holds[value] = true
							}
						}
					}
				}
			case *ast.TypeSpec:
				if st, ok := n.Type.(*ast.StructType); ok && n.Name.Name == "projectState" {
					for _, field := range st.Fields.List {
						for _, name := range field.Names {
							if name.IsExported() {
								m["project_state_fields"]++
							}
						}
					}
				}
			case *ast.CompositeLit:
				if typ, ok := n.Type.(*ast.Ident); ok && typ.Name == "operatorWait" {
					for _, elt := range n.Elts {
						kv, ok := elt.(*ast.KeyValueExpr)
						if !ok {
							continue
						}
						if key, ok := kv.Key.(*ast.Ident); !ok || key.Name != "Kind" {
							continue
						}
						if lit, ok := kv.Value.(*ast.BasicLit); ok && lit.Kind == token.STRING {
							if value, _ := strconv.Unquote(lit.Value); value != "" {
								holds[value] = true
							}
						}
					}
				}
			case *ast.AssignStmt:
				for _, lhs := range n.Lhs {
					if sel, ok := lhs.(*ast.SelectorExpr); ok && sel.Sel.Name == "Parked" {
						m["parked_writes"]++
					}
				}
			}
			return true
		})
	}
	m["hold_kinds"] = len(holds)
	compat := regexp.MustCompile(`(?i)legacy|before §|pre-§|old receipts?\b|old clients?\b|stored proposals?\b`)
	hits, err := grep(root, compat)
	if err != nil {
		return nil, err
	}
	m["compat_markers"] = len(hits)
	hits, err = grep(root, regexp.MustCompile(`Draft`))
	if err != nil {
		return nil, err
	}
	m["draft_mentions"] = len(hits)
	return m, nil
}

func nonTestGo(path string, entry os.DirEntry) bool {
	return !entry.IsDir() && strings.HasSuffix(path, ".go") && !strings.HasSuffix(path, "_test.go")
}

func goLines(dir string) (int, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0, err
	}
	lines := 0
	for _, entry := range entries {
		path := filepath.Join(dir, entry.Name())
		if !nonTestGo(path, entry) {
			continue
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return 0, err
		}
		lines += strings.Count(string(data), "\n")
	}
	return lines, nil
}

func parsePackage(dir string) ([]*ast.File, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	fset := token.NewFileSet()
	var files []*ast.File
	for _, entry := range entries {
		path := filepath.Join(dir, entry.Name())
		if !nonTestGo(path, entry) {
			continue
		}
		file, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			return nil, err
		}
		files = append(files, file)
	}
	return files, nil
}

// grep returns file:line for each non-test Go line under internal that
// matches pattern.
func grep(root string, pattern *regexp.Regexp) ([]string, error) {
	var hits []string
	err := eachLine(root, []string{"internal"}, func(at, line string) {
		if pattern.MatchString(line) {
			hits = append(hits, at)
		}
	})
	return hits, err
}

// eachLine calls visit with file:line and the text of every non-test Go line
// under dirs. This package is skipped: it names the patterns it looks for.
func eachLine(root string, dirs []string, visit func(at, line string)) error {
	for _, dir := range dirs {
		err := filepath.WalkDir(filepath.Join(root, dir), func(path string, entry os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if entry.IsDir() && entry.Name() == "structure" {
				return filepath.SkipDir
			}
			if !nonTestGo(path, entry) {
				return nil
			}
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			rel, _ := filepath.Rel(root, path)
			for i, line := range strings.Split(string(data), "\n") {
				visit(fmt.Sprintf("%s:%d", rel, i+1), line)
			}
			return nil
		})
		if err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}
