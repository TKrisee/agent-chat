package server

import (
	"bytes"
	"context"
	"net/http"
	"slices"
	"strings"
	"unicode/utf8"
)

func (s *Server) skillLibrary(w http.ResponseWriter, _ *http.Request) {
	list, err := s.Skills.List()
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"skills": list})
}

func (s *Server) skillLocalImports(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"localImports": s.Skills.Local()})
}

type skillStateInput struct {
	Name     string `json:"name"`
	Archived bool   `json:"archived"`
}

func (s *Server) skillState(_ context.Context, input skillStateInput) (any, error) {
	return map[string]bool{"ok": true}, s.Skills.Archive(input.Name, input.Archived)
}

type importSkillsInput struct {
	Names []string `json:"names"`
}

func (s *Server) importSkills(_ context.Context, input importSkillsInput) (any, error) {
	return map[string]bool{"ok": true}, s.Skills.Import(input.Names)
}

func (s *Server) skillFiles(w http.ResponseWriter, r *http.Request) {
	files, err := s.Skills.Files(r.URL.Query().Get("name"))
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"files": readableSkillFiles(files)})
}

// uploadSkill takes the picked files, each named by its path.
func (s *Server) uploadSkill(w http.ResponseWriter, r *http.Request) {
	form, ok := s.readUpload(w, r)
	if !ok {
		return
	}
	files := map[string][]byte{}
	for name, headers := range form.File {
		data, err := uploaded(headers[0])
		if err != nil {
			s.writeStoreError(w, err)
			return
		}
		files[name] = data
	}
	if err := s.Skills.Upload(files); err != nil {
		s.writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

type skillFileView struct {
	Path   string `json:"path"`
	Size   int    `json:"size"`
	Text   string `json:"text,omitempty"`
	Binary bool   `json:"binary,omitempty"`
}

// readableSkillFiles lists a skill's files for the inline reader: SKILL.md
// first, then by path; text up to 256 KB, everything else as metadata only.
func readableSkillFiles(files map[string][]byte) []skillFileView {
	out := make([]skillFileView, 0, len(files))
	for path, data := range files {
		view := skillFileView{Path: path, Size: len(data)}
		if len(data) <= 256<<10 && utf8.Valid(data) && !bytes.ContainsRune(data, 0) {
			view.Text = string(data)
		} else {
			view.Binary = true
		}
		out = append(out, view)
	}
	slices.SortFunc(out, func(a, b skillFileView) int {
		if (a.Path == "SKILL.md") != (b.Path == "SKILL.md") {
			if a.Path == "SKILL.md" {
				return -1
			}
			return 1
		}
		return strings.Compare(a.Path, b.Path)
	})
	return out
}
