package server

import (
	"bytes"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/TKrisee/slop-machine/internal/store"
)

func TestSkillUploadAnswersInPlainWords(t *testing.T) {
	db := openStore(t, nil)
	const host = "127.0.0.1:8415"
	config := testConfig(t, db, host)
	handler := New(config)
	cookie := signIn(t, handler)
	upload := func(path string, files map[string][]byte) *httptest.ResponseRecorder {
		t.Helper()
		var body bytes.Buffer
		form := multipart.NewWriter(&body)
		for name, data := range files {
			part, err := form.CreateFormFile(name, filepath.Base(name))
			if err != nil {
				t.Fatal(err)
			}
			part.Write(data)
		}
		if err := form.Close(); err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodPost, "http://"+host+path, &body)
		req.Header.Set("Origin", "http://"+host)
		req.Header.Set("Content-Type", form.FormDataContentType())
		req.AddCookie(cookie)
		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req)
		return rr
	}
	skill := []byte("---\nname: tidy-notes\ndescription: Keeps notes tidy.\n---\nTidy the notes.\n")
	folder := map[string][]byte{"tidy/SKILL.md": skill, "tidy/examples/one.md": []byte("One.")}
	if got := upload("/api/skills/upload", folder); got.Code != http.StatusOK {
		t.Fatalf("folder upload: %d %s", got.Code, got.Body.String())
	}
	files, err := config.Skills.Files("tidy-notes")
	if err != nil || string(files["examples/one.md"]) != "One." {
		t.Fatalf("the uploaded folder isn't in the library: %v", err)
	}
	got := upload("/api/skills/upload", map[string][]byte{"notes.md": []byte("Tidy the notes.")})
	if got.Code != http.StatusBadRequest || !strings.Contains(got.Body.String(), "A SKILL.md starts with a header") {
		t.Fatalf("a file without a header: %d %s", got.Code, got.Body.String())
	}
	if got := upload("/api/attachments", map[string][]byte{"file": make([]byte, store.MaxAttachmentBytes+(64<<10))}); got.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("an oversize upload was not refused with 413: %d %s", got.Code, got.Body.String())
	}
}
