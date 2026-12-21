package server

import (
	"bytes"
	"errors"
	"io"
	"mime"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/TKrisee/agent-chat/internal/store"
)

func (s *Server) attachments(w http.ResponseWriter, r *http.Request) {
	if id, ok := strings.CutPrefix(r.URL.Path, "/api/attachments/"); ok {
		if !allowMethod(w, r, http.MethodGet) {
			return
		}
		if id == "" || strings.Contains(id, "/") {
			s.writeStoreError(w, store.ErrNotFound)
			return
		}
		a, data, err := s.store.AttachmentContent(r.Context(), store.OperatorID, id)
		if err != nil {
			s.writeStoreError(w, err)
			return
		}
		disposition := "inline"
		if r.URL.Query().Get("download") == "1" || a.MIME == "application/octet-stream" {
			disposition = "attachment"
		}
		w.Header().Set("Content-Type", a.MIME)
		w.Header().Set("Content-Disposition", mime.FormatMediaType(disposition, map[string]string{"filename": a.Name}))
		w.Header().Set("Content-Security-Policy", "sandbox; default-src 'none'; frame-ancestors 'self'")
		http.ServeContent(w, r, a.Name, time.Time{}, bytes.NewReader(data))
		return
	}
	switch r.Method {
	case http.MethodGet:
		s.listAttachments(w, r)
	case http.MethodPost:
		s.uploadAttachment(w, r)
	default:
		w.Header().Set("Allow", "GET, POST")
		writeError(w, http.StatusMethodNotAllowed, "Method is not allowed")
	}
}

func (s *Server) listAttachments(w http.ResponseWriter, r *http.Request) {
	values := r.URL.Query()
	before, ok := cursor(values.Get("before"))
	if !ok {
		s.writeStoreError(w, store.ErrInvalid)
		return
	}
	limit := 50
	if raw := values.Get("limit"); raw != "" {
		var err error
		limit, err = strconv.Atoi(raw)
		if err != nil {
			s.writeStoreError(w, store.ErrInvalid)
			return
		}
	}
	page, err := s.store.ListAttachments(r.Context(), store.OperatorID, values.Get("projectId"), before, limit)
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, page)
}

func (s *Server) uploadAttachment(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, store.MaxAttachmentBytes+(64<<10))
	reader, err := r.MultipartReader()
	if err != nil {
		s.writeStoreError(w, store.ErrInvalid)
		return
	}
	var channel, name string
	var file []byte
	for {
		part, err := reader.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			s.writeStoreError(w, store.ErrInvalid)
			return
		}
		switch part.FormName() {
		case "channelId":
			if channel != "" {
				s.writeStoreError(w, store.ErrInvalid)
				return
			}
			value, err := io.ReadAll(io.LimitReader(part, 257))
			if err != nil || len(value) > 256 {
				s.writeStoreError(w, store.ErrInvalid)
				return
			}
			channel = string(value)
		case "file":
			if name != "" || part.FileName() == "" {
				s.writeStoreError(w, store.ErrInvalid)
				return
			}
			name = part.FileName()
			file, err = io.ReadAll(io.LimitReader(part, store.MaxAttachmentBytes+1))
			if err != nil || len(file) > store.MaxAttachmentBytes {
				writeError(w, http.StatusRequestEntityTooLarge, "File exceeds the upload limit")
				return
			}
		default:
			s.writeStoreError(w, store.ErrInvalid)
			return
		}
		if err := part.Close(); err != nil {
			s.writeStoreError(w, store.ErrInvalid)
			return
		}
	}
	if name == "" || channel == "" {
		s.writeStoreError(w, store.ErrInvalid)
		return
	}
	typ, kind := attachmentType(name, file)
	a, err := s.store.SaveAttachment(r.Context(), store.OperatorID, channel, name, typ, kind, file)
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "attachment": a})
}

func attachmentType(name string, data []byte) (string, string) {
	detected := http.DetectContentType(data)
	switch detected {
	case "image/png", "image/jpeg", "image/gif", "image/webp", "image/bmp", "image/x-icon":
		return detected, "image"
	case "application/pdf":
		return detected, "pdf"
	case "application/zip", "application/x-gzip":
		return "application/octet-stream", "archive"
	}
	if strings.HasPrefix(detected, "text/") {
		switch strings.ToLower(filepath.Ext(name)) {
		case ".csv":
			return "text/plain; charset=utf-8", "csv"
		case ".go", ".ts", ".tsx", ".js", ".json", ".html", ".css", ".xml", ".sh", ".py", ".rb", ".rs":
			return "text/plain; charset=utf-8", "code"
		default:
			return "text/plain; charset=utf-8", "text"
		}
	}
	return "application/octet-stream", "other"
}
