package codexruntime

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"io"
	"os/exec"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"

	"agentchat/src/internal/runtimeapi"
)

const commandEventFilter = `
select(length <= 2097152) | fromjson? |
select(.type == "item.started" or .type == "item.completed") |
.type as $event | .item |
select(.type == "command_execution" and (.id | type == "string" and test("^item_[0-9]{1,18}$")) and .status != "declined") |
[
  (.id|@base64), $event,
  (if (.command | type == "string" and length <= 4096) then (.command|@base64) else "-" end),
  (if .status == "in_progress" or .status == "completed" or .status == "failed" or .status == "interrupted" then .status else "-" end),
  (if (.exit_code | type == "number") and (.exit_code == (.exit_code|floor))
    and .exit_code >= -255 and .exit_code <= 255 then .exit_code else "-" end)
] | @tsv
`

const commandObservationLineLimit = 2 << 20

type commandObservation struct {
	input   io.WriteCloser
	done    chan struct{}
	frame   []byte
	discard bool
}

func startCommandObservation(ctx context.Context, jq string) *commandObservation {
	if !runtimeapi.HasCommandObserver(ctx) {
		return nil
	}
	cmd := exec.Command(jq, "--unbuffered", "-Rr", commandEventFilter)
	input, err := cmd.StdinPipe()
	if err != nil {
		return nil
	}
	output, err := cmd.StdoutPipe()
	if err != nil {
		_ = input.Close()
		return nil
	}
	if err = cmd.Start(); err != nil {
		_ = input.Close()
		_ = output.Close()
		return nil
	}
	observation := &commandObservation{input: input, done: make(chan struct{})}
	go func() {
		defer close(observation.done)
		defer cmd.Wait()
		readCommandObservations(ctx, output)
	}()
	return observation
}

// Write always reports success to the Codex process. Observer failure must
// never change a provider result or trigger a retry of the native turn.
func (o *commandObservation) Write(p []byte) (int, error) {
	n := len(p)
	for len(p) > 0 {
		end := bytes.IndexByte(p, '\n')
		if end < 0 {
			o.appendFrame(p)
			break
		}
		o.appendFrame(p[:end+1])
		if !o.discard {
			_, _ = o.input.Write(o.frame)
		}
		o.frame = o.frame[:0]
		o.discard = false
		p = p[end+1:]
	}
	return n, nil
}

func (o *commandObservation) appendFrame(data []byte) {
	if o.discard {
		return
	}
	if len(o.frame)+len(data) > commandObservationLineLimit {
		o.frame = o.frame[:0]
		o.discard = true
		return
	}
	o.frame = append(o.frame, data...)
}

func (o *commandObservation) close() {
	if o != nil && o.input != nil {
		if !o.discard && len(o.frame) != 0 {
			_, _ = o.input.Write(o.frame)
		}
		o.frame = nil
		_ = o.input.Close()
		<-o.done
		o.input = nil
	}
}

func readCommandObservations(ctx context.Context, output io.Reader) {
	scanner := bufio.NewScanner(output)
	scanner.Buffer(make([]byte, 4096), 16384)
	active := make(map[string]runtimeapi.CommandEvent)
	// A closed stream is not a provider report that a particular command ended.
	for scanner.Scan() {
		event, ok := readCommandObservation(scanner.Text())
		if !ok {
			continue
		}
		if event.Status == "running" {
			if _, exists := active[event.ID]; !exists && len(active) < 128 {
				active[event.ID] = event
				_ = runtimeapi.ObserveCommand(context.WithoutCancel(ctx), event)
			}
			continue
		}
		if previous, exists := active[event.ID]; exists && event.Command == omittedCommand {
			event.Command = previous.Command
		}
		delete(active, event.ID)
		_ = runtimeapi.ObserveCommand(context.WithoutCancel(ctx), event)
	}
}

var nativeItemID = regexp.MustCompile(`^item_[0-9]{1,18}$`)

func readCommandObservation(row string) (runtimeapi.CommandEvent, bool) {
	fields := strings.Split(row, "\t")
	if len(fields) != 5 {
		return runtimeapi.CommandEvent{}, false
	}
	nativeID, err := base64.StdEncoding.DecodeString(fields[0])
	if err != nil || len(nativeID) == 0 || len(nativeID) > 128 {
		return runtimeapi.CommandEvent{}, false
	}
	id := string(nativeID)
	if !nativeItemID.MatchString(id) {
		return runtimeapi.CommandEvent{}, false
	}
	command, _ := base64.StdEncoding.DecodeString(fields[2])
	event := runtimeapi.CommandEvent{ID: id, Command: safeCommandSummary(string(command)), At: time.Now().UTC()}
	if fields[1] == "item.started" {
		event.Status = "running"
		return event, true
	}
	switch fields[3] {
	case "completed", "failed", "interrupted":
		event.Status = fields[3]
	default:
		event.Status = "unknown"
	}
	if code, err := strconv.Atoi(fields[4]); err == nil && code >= -255 && code <= 255 {
		event.ExitCode = &code
	}
	return event, true
}

const omittedCommand = "[command details withheld]"

var shellWrapper = regexp.MustCompile(`^(?:/bin/)?(?:bash|zsh|sh|fish)[ \t]+-(?:l?c)[ \t]+`)
var literalShellCommand = regexp.MustCompile(`^[a-zA-Z0-9_./-]+(?:[ \t]+[a-zA-Z0-9_./-]+)*$`)
var unityVersion = regexp.MustCompile(`^[0-9]{1,4}\.[0-9]{1,3}\.[0-9]{1,4}[abfp][0-9]{1,4}$`)
var simpleWord = regexp.MustCompile(`^[a-zA-Z0-9_./-]+$`)

// Use static vocabulary, not secret-name heuristics. For example arbitrary
// values after printf, curl -H, or unity --args are never emitted.
func safeCommandSummary(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" || strings.ContainsAny(raw, "\r\n\x00") {
		return omittedCommand
	}
	if wrapper := shellWrapper.FindStringIndex(raw); wrapper != nil {
		script := raw[wrapper[1]:]
		switch {
		case len(script) >= 2 && (script[0] == '\'' || script[0] == '"') && script[len(script)-1] == script[0]:
			raw = script[1 : len(script)-1]
		case literalShellCommand.MatchString(script):
			// Codex can display a simple shell payload without outer quotes.
			// Keep the same static executable/subcommand vocabulary below.
			raw = script
		default:
			return path.Base(strings.Fields(raw)[0]) + " " + omittedCommand
		}
	}
	words := strings.Fields(raw)
	if len(words) == 0 || !simpleWord.MatchString(words[0]) {
		return omittedCommand
	}
	name := path.Base(words[0])
	switch name {
	case "bash", "cat", "chmod", "cp", "curl", "date", "diff", "echo", "find", "git", "go", "grep", "head", "jq", "ls", "make", "mkdir", "mv", "node", "npm", "open", "printf", "ps", "pwd", "python", "python3", "rg", "rm", "sh", "sleep", "sqlite3", "stat", "tail", "tar", "unity", "wc", "which", "xcodebuild", "zsh":
	default:
		return omittedCommand
	}
	if len(words) == 1 {
		return name
	}
	switch name + " " + words[1] {
	case "git status", "git diff", "git log", "git show", "git rev-parse", "go test", "go build",
		"npm run", "npm test", "unity open", "unity close", "unity status", "unity run", "unity test":
		name += " " + words[1]
	}
	if name == "unity open" && !strings.ContainsAny(raw, "|&;<>$`\\") {
		wait := false
		version := ""
		for i := 2; i < len(words); i++ {
			// A quoted command/path may include strings that look like flags.
			// Only read flags from the simple, unquoted prefix.
			if strings.ContainsAny(words[i], "'\"") {
				break
			}
			if words[i] == "--args" {
				break
			}
			switch words[i] {
			case "--wait":
				wait = true
			case "--editor-version":
				if i+1 < len(words) && unityVersion.MatchString(words[i+1]) {
					version = words[i+1]
					i++
				}
			}
		}
		if wait {
			name += " --wait"
		}
		if version != "" {
			name += " --editor-version " + version
		}
	}
	return name + " " + omittedCommand
}
