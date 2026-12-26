//go:build debug

package debug

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestATranscriptHasBothSidesLineByLine(t *testing.T) {
	data, err := os.MkdirTemp("", "slop-machine-debug-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(data) }) // on Windows app.log stays: it is open until the program ends
	if err := os.MkdirAll(filepath.Join(data, "debug"), 0o700); err != nil {
		t.Fatal(err)
	}
	old := filepath.Join(data, "debug", "old.jsonl")
	if err := errors.Join(os.WriteFile(old, nil, 0o600), os.Chtimes(old, time.Time{}, time.Now().Add(-kept-time.Hour))); err != nil {
		t.Fatal(err)
	}
	if err := Open(data); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(old); err == nil {
		t.Fatal("a log older than three days stayed")
	}
	talk := NewTranscript("worker", map[string]string{"model": "sonnet"})
	talk.Sent([]byte(`{"headers":{"Authorization":"Bearer secret"}}`))
	picture := `"` + strings.Repeat("x", longest) + `"`
	// The process writes in pieces that don't end where its lines do.
	read := talk.Tee(io.MultiReader(strings.NewReader(`{"ans`), strings.NewReader("wer\":1}\nnot json\n"),
		strings.NewReader(`{"result":{"config":{"env":{"KEY":"secret"}},"origins":{}}}`+"\n"), strings.NewReader(picture+"\n")))
	if _, err := io.Copy(io.Discard, read); err != nil {
		t.Fatal(err)
	}
	talk.Close(nil)
	files, _ := filepath.Glob(filepath.Join(data, "debug", "*-worker-*.jsonl"))
	if len(files) != 1 {
		t.Fatalf("transcripts: %v", files)
	}
	file, err := os.Open(files[0])
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	var got []string
	for lines := bufio.NewScanner(file); lines.Scan(); {
		var entry map[string]any
		if err := json.Unmarshal(lines.Bytes(), &entry); err != nil {
			t.Fatalf("%v in %s", err, lines.Text())
		}
		delete(entry, "at")
		text, _ := json.Marshal(entry)
		got = append(got, string(text[:min(len(text), 60)]))
	}
	want := []string{`{"about":{"model":"sonnet"}}`, `{"to":{"headers":{"Authorization":"hidden"}}}`, `{"from":{"answer":1}}`, `{"from":"not json","length":8}`, `{"from":"the operator's Codex settings, left out"}`}
	if len(got) != 6 || strings.Join(got[:5], "\n") != strings.Join(want, "\n") || !strings.HasPrefix(got[5], `{"from":"\"xxx`) {
		t.Fatalf("transcript:\n%s", strings.Join(got, "\n"))
	}
}
