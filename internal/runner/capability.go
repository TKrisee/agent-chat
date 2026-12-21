package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

const MinimumCodexVersion = "0.177.1"

// ProviderVersionError identifies a rejected local CLI version without
// exposing arbitrary subprocess output to startup diagnostics.
type ProviderVersionError struct {
	Provider, Minimum, Version string
}

func (e *ProviderVersionError) Error() string {
	if e.Version == "" {
		return fmt.Sprintf("%s version could not be verified; %s or newer is required", e.Provider, e.Minimum)
	}
	return fmt.Sprintf("%s %s or newer is required, found %s", e.Provider, e.Minimum, e.Version)
}

func rejectedProviderVersion(provider, minimum, reported string, pattern *regexp.Regexp) error {
	var version string
	if parts := pattern.FindStringSubmatch(reported); len(parts) == 4 && len(reported) <= 64 {
		version = strings.Join(parts[1:], ".")
	}
	return &ProviderVersionError{provider, minimum, version}
}

var versionPattern = regexp.MustCompile(`^codex-cli ([0-9]+)\.([0-9]+)\.([0-9]+)$`)

func supportedVersion(version string) bool {
	matched := versionPattern.FindStringSubmatch(version)
	if len(matched) != 4 {
		return false
	}
	minimum := []int{0, 177, 1}
	for i, threshold := range minimum {
		value, err := strconv.Atoi(matched[i+1])
		if err != nil {
			return false
		}
		if value != threshold {
			return value > threshold
		}
	}
	return true
}

type protocolSchema struct {
	Properties  map[string]json.RawMessage
	Definitions map[string]protocolSchema
	OneOf       []protocolSchema
}

func verifyCapabilities(ctx context.Context, executable string) error {
	before, err := os.Stat(executable)
	if err != nil {
		return err
	}
	scratch, err := os.MkdirTemp("", "agentchat-app-server-capabilities-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(scratch)
	home := filepath.Join(scratch, "home")
	schema := filepath.Join(scratch, "schema")
	for _, dir := range []string{home, schema} {
		if err := os.Mkdir(dir, 0700); err != nil {
			return err
		}
	}
	cmd := exec.CommandContext(ctx, executable, "app-server", "generate-json-schema", "--experimental", "--out", schema)
	cmd.Env = append(os.Environ(), "CODEX_HOME="+home)
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("generate local Codex protocol schema: %w", err)
	}
	read := func(name string) (protocolSchema, error) {
		path := filepath.Join(schema, name)
		info, err := os.Stat(path)
		if err != nil {
			return protocolSchema{}, err
		}
		if info.Size() > 16<<20 {
			return protocolSchema{}, errors.New("Codex capability schema exceeds size limit")
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return protocolSchema{}, err
		}
		var decoded protocolSchema
		err = json.Unmarshal(data, &decoded)
		return decoded, err
	}
	requests, err := read("ClientRequest.json")
	if err != nil {
		return err
	}
	methods := map[string]bool{}
	for _, request := range requests.OneOf {
		var method struct{ Enum []string }
		if json.Unmarshal(request.Properties["method"], &method) == nil {
			for _, name := range method.Enum {
				methods[name] = true
			}
		}
	}
	for _, method := range []string{"initialize", "thread/start", "thread/unsubscribe", "turn/start", "turn/steer", "turn/interrupt", "account/read", "account/rateLimits/read", "model/list"} {
		if !methods[method] {
			return fmt.Errorf("Codex protocol does not support %s", method)
		}
	}
	thread, err := read("v2/ThreadStartParams.json")
	if err != nil {
		return err
	}
	if err := requiredProtocolFields(thread, "ephemeral", "cwd", "approvalPolicy", "sandbox", "config", "developerInstructions", "model"); err != nil {
		return err
	}
	turn, err := read("v2/TurnStartParams.json")
	if err != nil {
		return err
	}
	if err := requiredProtocolFields(turn, "threadId", "input", "cwd", "approvalPolicy", "sandboxPolicy", "outputSchema", "model", "effort"); err != nil {
		return err
	}
	policies := map[string]protocolSchema{}
	for _, variant := range turn.Definitions["SandboxPolicy"].OneOf {
		var name struct{ Enum []string }
		if json.Unmarshal(variant.Properties["type"], &name) == nil && len(name.Enum) == 1 {
			policies[name.Enum[0]] = variant
		}
	}
	if err := requiredProtocolFields(policies["readOnly"], "networkAccess"); err != nil {
		return fmt.Errorf("Codex read-only sandbox: %w", err)
	}
	if err := requiredProtocolFields(policies["workspaceWrite"], "networkAccess", "writableRoots", "excludeSlashTmp", "excludeTmpdirEnvVar"); err != nil {
		return fmt.Errorf("Codex workspace sandbox: %w", err)
	}
	after, err := os.Stat(executable)
	if err != nil {
		return err
	}
	if !os.SameFile(before, after) || before.Size() != after.Size() || !before.ModTime().Equal(after.ModTime()) {
		return errors.New("Codex executable changed during the protocol probe")
	}
	return nil
}

func requiredProtocolFields(schema protocolSchema, names ...string) error {
	var missing []string
	for _, name := range names {
		if schema.Properties[name] == nil {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("Codex protocol is missing fields %s", strings.Join(missing, ", "))
	}
	return nil
}
