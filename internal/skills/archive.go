package skills

import (
	"archive/zip"
	"bytes"
	"errors"
	"io"
	"io/fs"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/TKrisee/agent-chat/internal/store"
)

const maxFiles = 500
const maxSkillEntry = 8 << 10
const maxSkillDescription = 1024

var namePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)

type skillFiles map[string][]byte

func safePath(name string) bool {
	return name != "." && fs.ValidPath(name) && len(name) <= 240 && !strings.ContainsAny(name, "\\:\x00\r\n") &&
		!slices.Contains(strings.Split(name, "/"), ".git")
}

func loadTree(root fs.FS) (skillFiles, error) {
	files := skillFiles{}
	remaining := int64(store.MaxAttachmentBytes)
	err := fs.WalkDir(root, ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if name == "." {
			return nil
		}
		if !safePath(name) {
			return store.ErrInvalid
		}
		if entry.IsDir() {
			return nil
		}
		if len(files) >= maxFiles || !entry.Type().IsRegular() {
			return store.ErrInvalid
		}
		file, err := root.Open(name)
		if err != nil {
			return err
		}
		defer file.Close()
		info, err := file.Stat()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() || info.Size() > remaining {
			return store.ErrInvalid
		}
		data, err := io.ReadAll(io.LimitReader(file, remaining+1))
		if err != nil {
			return err
		}
		remaining -= int64(len(data))
		if remaining < 0 {
			return store.ErrInvalid
		}
		files[name] = data
		return nil
	})
	return files, err
}

func decodeArchive(data []byte) (skillFiles, error) {
	if len(data) > store.MaxAttachmentBytes {
		return nil, store.ErrInvalid
	}
	archive, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil || len(archive.File) > maxFiles {
		return nil, store.ErrInvalid
	}
	files := skillFiles{}
	entries := map[string]bool{}
	folder := ""
	remaining := int64(store.MaxAttachmentBytes)
	for _, entry := range archive.File {
		name := strings.TrimSuffix(entry.Name, "/")
		if !safePath(name) || entries[name] {
			return nil, store.ErrInvalid
		}
		entries[name] = true
		mode := entry.Mode()
		if mode.IsDir() {
			continue
		}
		if !mode.IsRegular() || entry.UncompressedSize64 > uint64(remaining) {
			return nil, store.ErrInvalid
		}
		r, err := entry.Open()
		if err != nil {
			return nil, err
		}
		content, err := io.ReadAll(io.LimitReader(r, remaining+1))
		closeErr := r.Close()
		remaining -= int64(len(content))
		if err != nil || closeErr != nil || remaining < 0 {
			return nil, store.ErrInvalid
		}
		if path.Base(name) == "SKILL.md" {
			if folder != "" {
				return nil, store.ErrInvalid
			}
			folder = path.Dir(name)
		}
		files[name] = content
	}
	if folder == "" {
		return nil, store.ErrInvalid
	}
	if folder == "." {
		return files, nil
	}
	out := skillFiles{}
	for name, data := range files {
		rel, ok := strings.CutPrefix(name, folder+"/")
		if !ok && name != "agentchat-skill.json" {
			return nil, store.ErrInvalid
		}
		if ok {
			out[rel] = data
		} else {
			out[name] = data
		}
	}
	return out, nil
}

func zipFiles(files skillFiles) ([]byte, error) {
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	slices.Sort(names)
	var data bytes.Buffer
	archive := zip.NewWriter(&data)
	for _, name := range names {
		file, err := archive.Create(name)
		if err != nil {
			return nil, err
		}
		if _, err := file.Write(files[name]); err != nil {
			return nil, err
		}
	}
	if err := archive.Close(); err != nil {
		return nil, err
	}
	return data.Bytes(), nil
}

func metadata(entry []byte) (string, string, error) {
	if len(entry) == 0 || len(entry) > maxSkillEntry {
		return "", "", store.ErrInvalid
	}
	head, ok := strings.CutPrefix(strings.ReplaceAll(string(entry), "\r\n", "\n"), "---\n")
	if !ok {
		return "", "", store.ErrInvalid
	}
	header, _, closed := strings.Cut(head, "\n---\n")
	if !closed {
		return "", "", store.ErrInvalid
	}
	var name, description string
	for _, line := range strings.Split(header, "\n") {
		key, value, ok := strings.Cut(line, ":")
		if !ok || (key != "name" && key != "description") {
			continue
		}
		value = strings.TrimSpace(value)
		if strings.HasPrefix(value, `"`) {
			decoded, err := strconv.Unquote(value)
			if err != nil {
				return "", "", store.ErrInvalid
			}
			value = decoded
		} else if len(value) >= 2 && value[0] == '\'' && value[len(value)-1] == '\'' {
			value = strings.ReplaceAll(value[1:len(value)-1], "''", "'")
		}
		switch key {
		case "name":
			if name != "" {
				return "", "", store.ErrInvalid
			}
			name = value
		case "description":
			if description != "" {
				return "", "", store.ErrInvalid
			}
			description = value
		}
	}
	if !namePattern.MatchString(name) || strings.TrimSpace(description) == "" || !utf8.ValidString(description) || utf8.RuneCountInString(description) > maxSkillDescription || strings.ContainsAny(description, "\r\n\x00") {
		return "", "", errors.New("skill needs a lowercase name and one-line description")
	}
	return name, description, nil
}
