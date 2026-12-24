//go:build debug

// Package debug writes down what the app does, for whoever looks for a fault
// in it. Only a build with the debug tag (make debug) does so: in every other
// build its functions do nothing.
package debug

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sync"
	"sync/atomic"
	"time"
)

const On = true

const (
	kept    = 3 * 24 * time.Hour
	longest = 256 << 10 // a longer line is mostly a picture
	stamp   = "20060102-150405"
)

// Codex answers the app with the operator's whole configuration, API keys
// included, and is told the token for the app's own tools.
var (
	settings = []byte(`"origins":{`)
	token    = regexp.MustCompile(`("Authorization":")[^"]*`)
)

var (
	folder string
	count  atomic.Int64
)

// Open starts the log of this run in the data folder's debug folder. What is
// older than three days goes.
func Open(data string) error {
	folder = filepath.Join(data, "debug")
	if err := os.MkdirAll(folder, 0o700); err != nil {
		return err
	}
	tidy()
	log, err := create("app.log")
	if err != nil {
		return err
	}
	slog.SetDefault(slog.New(slog.NewTextHandler(io.MultiWriter(log, os.Stderr), &slog.HandlerOptions{Level: slog.LevelDebug})))
	slog.Debug("This is a debug build", "logs", folder)
	return nil
}

func create(name string) (*os.File, error) {
	return os.OpenFile(filepath.Join(folder, time.Now().Format(stamp)+"-"+name), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
}

func tidy() {
	files, _ := os.ReadDir(folder)
	for _, file := range files {
		if info, err := file.Info(); err == nil && time.Since(info.ModTime()) > kept {
			_ = os.Remove(filepath.Join(folder, file.Name()))
		}
	}
}

// Took logs a step once it is over, with its error:
//
//	defer debug.Took("git", "args", args)(&err)
func Took(step string, about ...any) func(*error) {
	started := time.Now()
	return func(err *error) {
		about = append(about, "took", time.Since(started).Round(time.Millisecond))
		if *err != nil {
			about = append(about, "error", *err)
		}
		slog.Debug(step, about...)
	}
}

// Requests logs what the page and the agents' tools ask the server for.
func Requests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started, answer := time.Now(), &answer{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(answer, r)
		if r.URL.Path == "/api/debug" {
			return // the page's report is in the log itself
		}
		slog.Debug("request", "method", r.Method, "path", r.URL.Path, "status", answer.status, "took", time.Since(started).Round(time.Millisecond))
	})
}

type answer struct {
	http.ResponseWriter
	status int
}

func (a *answer) WriteHeader(status int) {
	a.status = status
	a.ResponseWriter.WriteHeader(status)
}

func (a *answer) Unwrap() http.ResponseWriter { return a.ResponseWriter }

// Transcript is everything an agent's process and the app say to each other,
// one JSON object per line: `to` the process or `from` it.
type Transcript struct {
	mu   sync.Mutex
	file *os.File
	rest []byte // of a line that isn't complete yet
}

// NewTranscript starts the file of one process, with what it is about.
func NewTranscript(name string, about any) *Transcript {
	if folder == "" {
		return nil
	}
	tidy()
	name = fmt.Sprintf("%s-%d.jsonl", name, count.Add(1))
	file, err := create(name)
	if err != nil {
		slog.Warn("No transcript of an agent", "error", err)
		return nil
	}
	slog.Debug("agent process started", "transcript", file.Name())
	t := &Transcript{file: file}
	line, _ := json.Marshal(about)
	t.line("about", line)
	return t
}

// Sent notes a line the app sent.
func (t *Transcript) Sent(line []byte) {
	if t != nil {
		t.mu.Lock()
		defer t.mu.Unlock()
		t.line("to", line)
	}
}

// Tee notes what is read from the process.
func (t *Transcript) Tee(r io.Reader) io.Reader {
	if t == nil {
		return r
	}
	return io.TeeReader(r, t)
}

func (t *Transcript) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.rest = append(t.rest, p...)
	for {
		line, rest, complete := bytes.Cut(t.rest, []byte{'\n'})
		if !complete {
			return len(p), nil
		}
		t.line("from", line)
		t.rest = append([]byte(nil), rest...)
	}
}

func (t *Transcript) line(direction string, line []byte) {
	line = token.ReplaceAll(line, []byte("${1}hidden"))
	entry := map[string]any{"at": time.Now().Format("15:04:05.000"), direction: json.RawMessage(line)}
	if bytes.Contains(line, settings) {
		entry[direction] = "the operator's Codex settings, left out"
	} else if len(line) > longest || !json.Valid(line) {
		entry[direction], entry["length"] = string(line[:min(len(line), 4<<10)]), len(line)
	}
	data, _ := json.Marshal(entry)
	_, _ = t.file.Write(append(data, '\n'))
}

// Close notes how the process ended.
func (t *Transcript) Close(err error) {
	if t != nil {
		slog.Debug("agent process ended", "transcript", t.file.Name(), "error", err)
		_ = t.file.Close()
	}
}
