package server

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/TKrisee/agent-chat/internal/skills"
	"github.com/TKrisee/agent-chat/internal/store"
)

type SkillBridge interface {
	LocalImports(context.Context) ([]store.LocalSkill, error)
	Import(context.Context, []string) error
	WakeSource(context.Context, store.SkillSource)
	Refresh(context.Context, string) (skills.RefreshResult, error)
	Upload(context.Context, []byte) (store.SkillStatus, error)
	UploadFolder(context.Context, map[string][]byte) (store.SkillStatus, error)
	SetState(context.Context, string, string) (store.SkillStatus, error)
	Export(context.Context, string) ([]byte, error)
	Files(context.Context, string) (map[string][]byte, error)
}

func (s *Server) SetSkillBridge(bridge SkillBridge) { s.skillBridge = bridge }

func (s *Server) skills(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/api/skills":
		if !allowMethod(w, r, http.MethodGet) {
			return
		}
		library, err := s.store.Skills(r.Context())
		if err != nil {
			s.writeStoreError(w, err)
			return
		}

		library.Skills = slices.DeleteFunc(library.Skills, func(item store.SkillStatus) bool { return item.External })
		for i := range library.Sources {
			source := &library.Sources[i]
			if source.FetchedCommit == "" {
				source.FetchedCommit = source.Commit
			}
			for j := range library.Skills {
				item := &library.Skills[j]
				if source.Includes(*item) && item.SourceCommit != source.Commit {
					item.KeptFromOlderCommit = true
				}
			}
			source.Members = nil
		}
		for i := range library.Skills {
			item := &library.Skills[i]
			available := item.State == "active" && item.Command != nil && *item.Command
			item.Command = &available
		}
		writeJSON(w, http.StatusOK, library)
	case "/api/skills/local-imports":
		if !allowMethod(w, r, http.MethodGet) {
			return
		}
		if s.skillBridge == nil {
			s.writeStoreError(w, store.ErrUnsupported)
			return
		}
		imports, err := s.skillBridge.LocalImports(r.Context())
		if err != nil {
			s.writeStoreError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"localImports": imports})
	case "/api/skills/refresh":
		if !allowMethod(w, r, http.MethodPost) {
			return
		}
		var input struct {
			ID string `json:"id"`
		}
		if !decodeBody(w, r, &input) {
			return
		}
		if s.skillBridge == nil {
			s.writeStoreError(w, store.ErrUnsupported)
			return
		}
		result, err := s.skillBridge.Refresh(r.Context(), input.ID)
		if err != nil {
			s.writeStoreError(w, err)
			return
		}
		if result.Source != nil {
			source := *result.Source
			if source.FetchedCommit == "" {
				source.FetchedCommit = source.Commit
			}
			source.Members = nil
			result.Source = &source
		}
		writeJSON(w, http.StatusOK, result)
	case "/api/skills/state":
		if !allowMethod(w, r, http.MethodPost) {
			return
		}
		var input struct {
			ID    string `json:"id"`
			State string `json:"state"`
		}
		if !decodeBody(w, r, &input) {
			return
		}
		if s.skillBridge == nil {
			s.writeStoreError(w, store.ErrUnsupported)
			return
		}
		item, err := s.skillBridge.SetState(r.Context(), input.ID, input.State)
		if err != nil {
			s.writeStoreError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "skill": item})
	case "/api/skills/sources", "/api/skills/sources/resolve":
		if !allowMethod(w, r, http.MethodPost) {
			return
		}
		var input skills.SourceRef
		if !decodeBody(w, r, &input) {
			return
		}
		if r.URL.Path == "/api/skills/sources/resolve" {
			resolver, ok := s.skillBridge.(interface {
				ResolveSource(context.Context, skills.SourceRef) (skills.SourceRef, error)
			})
			if !ok {
				s.writeStoreError(w, store.ErrUnsupported)
				return
			}
			result, err := resolver.ResolveSource(r.Context(), input)
			if err != nil {
				writeError(w, http.StatusBadRequest, err.Error())
				return
			}
			writeJSON(w, http.StatusOK, result)
			return
		}
		if err := skills.ValidateSourceRef(input); err != nil {
			s.writeStoreError(w, err)
			return
		}
		source, err := s.store.AddScopedSkillSource(r.Context(), input.URL, input.Ref, input.RefKind, input.Folder)
		if err != nil {
			s.writeStoreError(w, err)
			return
		}
		if s.skillBridge != nil && source.State == "pending" {
			s.skillBridge.WakeSource(context.WithoutCancel(r.Context()), source)
		}
		source.Members = nil
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "source": source})
	case "/api/skills/import":
		if !allowMethod(w, r, http.MethodPost) {
			return
		}
		var input struct {
			IDs []string `json:"ids"`
		}
		if !decodeBody(w, r, &input) {
			return
		}
		if s.skillBridge == nil {
			s.writeStoreError(w, store.ErrUnsupported)
			return
		}
		if len(input.IDs) == 0 || len(input.IDs) > 100 {
			s.writeStoreError(w, store.ErrInvalid)
			return
		}
		if err := s.skillBridge.Import(r.Context(), input.IDs); err != nil {
			s.writeStoreError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	case "/api/skills/upload":
		if allowMethod(w, r, http.MethodPost) {
			s.uploadSkill(w, r)
		}
	case "/api/skills/files":
		if !allowMethod(w, r, http.MethodGet) {
			return
		}
		if s.skillBridge == nil {
			s.writeStoreError(w, store.ErrUnsupported)
			return
		}
		files, err := s.skillBridge.Files(r.Context(), r.URL.Query().Get("id"))
		if err != nil {
			s.writeStoreError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"files": readableSkillFiles(files)})
	case "/api/skills/export":
		if !allowMethod(w, r, http.MethodGet) {
			return
		}
		if s.skillBridge == nil {
			s.writeStoreError(w, store.ErrUnsupported)
			return
		}
		archive, err := s.skillBridge.Export(r.Context(), r.URL.Query().Get("id"))
		if err != nil {
			s.writeStoreError(w, err)
			return
		}
		w.Header().Set("Content-Type", "application/zip")
		w.Header().Set("Content-Disposition", `attachment; filename="skill.zip"`)
		w.Write(archive)
	default:
		writeError(w, http.StatusNotFound, "Endpoint is not available")
	}
}

func (s *Server) uploadSkill(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, store.MaxAttachmentBytes+(64<<10))
	reader, err := r.MultipartReader()
	if err != nil {
		s.writeStoreError(w, store.ErrInvalid)
		return
	}
	var archive []byte
	files := map[string][]byte{}
	var total int
	for {
		part, err := reader.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil || part.FileName() == "" {
			s.writeStoreError(w, store.ErrInvalid)
			return
		}
		data, err := io.ReadAll(io.LimitReader(part, int64(store.MaxAttachmentBytes-total+1)))
		if err != nil || len(data) > store.MaxAttachmentBytes-total {
			s.writeStoreError(w, store.ErrInvalid)
			return
		}
		total += len(data)
		if part.FormName() == "file" && archive == nil && len(files) == 0 {
			archive = data
			continue
		}
		relative, ok := strings.CutPrefix(part.FormName(), "entry:")
		_, duplicate := files[relative]
		if !ok || archive != nil || duplicate || len(relative) > 240 || len(files) >= 500 {
			s.writeStoreError(w, store.ErrInvalid)
			return
		}
		files[relative] = data
	}
	if s.skillBridge == nil {
		s.writeStoreError(w, store.ErrUnsupported)
		return
	}
	var item store.SkillStatus
	if archive != nil {
		item, err = s.skillBridge.Upload(r.Context(), archive)
	} else {
		item, err = s.skillBridge.UploadFolder(r.Context(), files)
	}
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "skill": item})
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
