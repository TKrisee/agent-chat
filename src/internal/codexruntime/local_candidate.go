package codexruntime

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	"agentchat/src/internal/runtimeapi"
)

const candidateProfile = "agentchat_local_candidate"

var candidateCommit = regexp.MustCompile(`^[a-f0-9]{40}$`)

func validateLocalCandidateRequest(req runtimeapi.Request) error {
	if req.LocalCandidateIntake && (req.LocalCandidateWork || req.Role != "root" || req.AgentID != "root" ||
		req.Kind != "operator_message" || req.ProjectID == "" || req.TaskID != "" || req.Scratch != "" ||
		len(req.Context) != 1 || req.Context[0].Sender != "operator" || req.Context[0].Role != "operator" ||
		req.Context[0].ID == "" || strings.TrimSpace(req.Context[0].Text) == "" || len(req.Context[0].Attachments) != 0 ||
		req.Context[0].GroupRecipient != "") {
		return noLaunchError{"Native run was withheld: invalid scoped local candidate intake."}
	}
	if req.LocalCandidateWork && (req.Role != "worker" || req.Kind != "work" || req.ProjectID == "" ||
		req.TaskID == "" || (req.Scratch != "" && !filepath.IsAbs(req.Scratch)) || req.FastHandoff || req.ReportOnly) {
		return noLaunchError{"Native run was withheld: invalid scoped local candidate worker request."}
	}
	if req.LocalCandidateSourceRoot != "" || req.LocalCandidateSourceRevision != "" {
		if !req.LocalCandidateWork || !filepath.IsAbs(req.LocalCandidateSourceRoot) || !candidateCommit.MatchString(req.LocalCandidateSourceRevision) {
			return noLaunchError{"Native run was withheld: invalid immutable local candidate source."}
		}
	}
	return nil
}

func localCandidateIntakeSchema(project string) string {
	return `{"type":"object","additionalProperties":false,"required":["text","actions","attachments"],"properties":{
		"text":{"type":"string"},
		"actions":{"type":"array","maxItems":1,"items":{"type":"object","additionalProperties":false,
			"required":["type","project","title","body","recipient","task","reply_to","depends_on"],
			"properties":{"type":{"type":"string","enum":["delegate"]},"project":{"type":"string","enum":[` + strconv.Quote(project) + `]},
				"title":{"type":"string"},"body":{"type":"string"},"recipient":{"type":"string","enum":[""]},
				"task":{"type":"string","enum":[""]},"reply_to":{"type":"string","enum":[""]},
				"depends_on":{"type":"array","maxItems":0,"items":{"type":"string"}}}}},
		"attachments":{"type":"array","maxItems":0,"items":{"type":"object","additionalProperties":false,"properties":{}}}}}`
}

func validLocalCandidateIntakeResult(req runtimeapi.Request, result runtimeapi.Result) bool {
	if len(result.Attachments) != 0 || len(result.Actions) > 1 {
		return false
	}
	if len(result.Actions) == 0 {
		return true
	}
	a := result.Actions[0]
	return a.Type == "delegate" && a.Project == req.ProjectID && strings.TrimSpace(a.Title) != "" &&
		a.Recipient == "" && a.Task == "" && a.ReplyTo == "" && len(a.DependsOn) == 0 && len(a.ReferenceIDs) == 0
}

func candidatePath(name string, directory bool) (string, error) {
	if !filepath.IsAbs(name) || name == string(filepath.Separator) {
		return "", errors.New("invalid candidate path")
	}
	canonical, err := filepath.EvalSymlinks(name)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(canonical)
	if err != nil {
		return "", err
	}
	if directory && !info.IsDir() || !directory && !info.Mode().IsRegular() {
		return "", errors.New("invalid candidate input type")
	}
	return canonical, nil
}

func candidateWithin(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// Codex's macOS minimal runtime profile includes shared temporary roots.
// Keep these out of the candidate's visible and writable filesystem.
var candidateSharedTempRoots = []string{"/private/tmp", "/private/var/tmp"}

func candidatePathRules(req runtimeapi.Request, workspace string) (string, []string, error) {
	rules := map[string]string{":minimal": "read", workspace: "write"}
	for _, temp := range candidateSharedTempRoots {
		rules[temp] = "deny"
	}
	toolRoots := []string{"/usr/local/share/dotnet", "/usr/local/bin", "/opt/homebrew", "/opt/dotnet"}
	if req.StandingSource == nil {
		toolRoots = append(toolRoots, "/Library/Developer/CommandLineTools", "/Applications/Xcode.app", "/Applications/Unity/Hub/Editor")
	} else {
		for _, path := range []string{"/Applications", "/Library/Developer"} {
			if canonical, err := filepath.EvalSymlinks(path); err == nil {
				rules[canonical] = "deny"
			}
		}
	}
	for _, path := range toolRoots {
		if canonical, err := filepath.EvalSymlinks(path); err == nil {
			rules[canonical] = "read"
		}
	}
	var inputs []string
	sourceRoot := req.LocalCandidateSourceRoot
	if req.StandingSource != nil {
		sourceRoot = req.StandingSource.Root
	}
	if sourceRoot != "" {
		root, err := candidatePath(sourceRoot, true)
		if err != nil || candidateWithin(root, workspace) || candidateWithin(workspace, root) {
			return "", nil, errors.New("pinned export must be separate from the writable workspace")
		}
		if _, err := os.Lstat(filepath.Join(root, ".git")); !os.IsNotExist(err) {
			return "", nil, errors.New("pinned export contains checkout metadata")
		}
		if req.StandingSource != nil && root != sourceRoot {
			return "", nil, errors.New("standing source path must be canonical")
		}
		rules[root] = "read"
		inputs = append(inputs, root)
	}
	for _, m := range req.Context {
		for _, ref := range m.Attachments {
			path, err := candidatePath(ref.Path, false)
			if err != nil || candidateWithin(workspace, path) {
				return "", nil, errors.New("a selected reference is not independently staged")
			}
			rules[path] = "read"
			inputs = append(inputs, path)
		}
	}
	keys := make([]string, 0, len(rules))
	for path := range rules {
		keys = append(keys, path)
	}
	sort.Strings(keys)
	var entries []string
	for _, path := range keys {
		entries = append(entries, strconv.Quote(path)+"="+strconv.Quote(rules[path]))
	}
	return "permissions." + candidateProfile + ".filesystem={" + strings.Join(entries, ",") + "}", inputs, nil
}

// Test a disposable app-owned read boundary before launching the model.
func prepareLocalCandidateSandbox(ctx context.Context, executable, stateDir string, req runtimeapi.Request) ([]string, error) {
	if runtime.GOOS != "darwin" {
		return nil, noLaunchError{"Native run was withheld: this platform has no verified local candidate sandbox."}
	}
	workspace, err := candidatePath(req.Workspace, true)
	if err != nil {
		return nil, noLaunchError{"Native run was withheld: local candidate workspace is unavailable."}
	}
	rules, inputs, err := candidatePathRules(req, workspace)
	if err != nil {
		return nil, noLaunchError{"Native run was withheld: " + err.Error() + "."}
	}
	home, err := os.MkdirTemp(workspace, ".agentchat-local-candidate-")
	if err != nil {
		return nil, noLaunchError{"Native run was withheld: local candidate temporary directory is unavailable."}
	}
	blocked, err := os.CreateTemp(stateDir, ".candidate-boundary-")
	if err != nil {
		return nil, noLaunchError{"Native run was withheld: could not verify the local candidate boundary."}
	}
	blocked.Close()
	defer os.Remove(blocked.Name())
	var tempProbes []string
	for _, temp := range candidateSharedTempRoots {
		probe, err := os.CreateTemp(temp, ".agentchat-candidate-boundary-")
		if err != nil {
			return nil, noLaunchError{"Native run was withheld: could not verify shared temporary storage isolation."}
		}
		probe.Close()
		defer os.Remove(probe.Name())
		tempProbes = append(tempProbes, probe.Name())
	}
	marker := filepath.Join(home, "boundary-test")
	defer os.Remove(marker)
	network := "permissions." + candidateProfile + ".network={enabled=false}"
	probe, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	args := []string{"sandbox", "-c", rules, "-c", network, "-P", candidateProfile,
		"--cd", workspace, "--", "/bin/sh", "-c",
		`set -e; deny() { ! /bin/cat "$1" >/dev/null 2>&1 || exit 1; ! (printf x >>"$1") 2>/dev/null || exit 1; }; deny "$1"; deny "$3"; deny "$4"; printf ok >"$2"; shift 4; for path do [ -r "$path" ] || exit 1; done`,
		"agentchat-candidate-boundary", blocked.Name(), marker}
	args = append(args, tempProbes...)
	cmd := exec.CommandContext(probe, executable, append(args, inputs...)...)
	cmd.Dir = home
	if err := cmd.Run(); err != nil {
		return nil, noLaunchError{"Native run was withheld: the local candidate sandbox could not enforce the required read and write boundary."}
	}
	data, err := os.ReadFile(marker)
	if err != nil || string(data) != "ok" {
		return nil, noLaunchError{"Native run was withheld: the local candidate sandbox returned no valid proof."}
	}
	return scopedWorkspaceArgs(home, rules, network), nil
}

func scopedWorkspaceArgs(home, rules, network string) []string {
	env := `shell_environment_policy.set={HOME=` + strconv.Quote(home) + `,TMPDIR=` + strconv.Quote(home) +
		`,DOTNET_CLI_HOME=` + strconv.Quote(home) +
		`,DOTNET_SKIP_FIRST_TIME_EXPERIENCE="1",GIT_CONFIG_NOSYSTEM="1",GIT_CONFIG_GLOBAL="/dev/null",GIT_LFS_SKIP_SMUDGE="1",PATH="/usr/bin:/bin:/usr/sbin:/sbin:/opt/homebrew/bin:/usr/local/bin:/usr/local/share/dotnet:/opt/dotnet"}`
	return []string{"--strict-config", "--ignore-user-config", "--ignore-rules",
		"--disable", "apps", "--disable", "multi_agent", "--disable", "multi_agent_v2",
		"--disable", "image_generation", "--disable", "skill_mcp_dependency_install",
		"-c", `default_permissions="` + candidateProfile + `"`, "-c", rules, "-c", network, "-c", env,
		"-c", `approval_policy="never"`, "-c", `web_search="disabled"`, "-c", "project_doc_max_bytes=0",
		"-c", `mcp_servers={}`, "-c", `shell_environment_policy.inherit="none"`}
}
