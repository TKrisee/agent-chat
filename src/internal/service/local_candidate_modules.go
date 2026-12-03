package service

import (
	"context"
	"fmt"
	"io"
	"os/exec"
	"strings"
)

// A submodule's logical name is not necessarily its checkout path. Consult
// only the pinned parent blob using Git's config parser with includes disabled.
func readCandidateModuleNames(ctx context.Context, holder, gitDir string, env []string, revision string, selected, names map[string]string) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", "--git-dir", gitDir, "config", "--no-includes", "--null",
		"--blob", revision+":.gitmodules", "--get-regexp", `^submodule\..*\.path$`)
	cmd.Dir, cmd.Env = holder, env
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err = cmd.Start(); err != nil {
		return err
	}
	const limit = 64 << 10
	data, err := io.ReadAll(io.LimitReader(stdout, limit+1))
	if err != nil || len(data) > limit {
		cancel()
		_ = cmd.Wait()
		return fmt.Errorf("%w: committed submodule path map could not be read within its limit", errConflict)
	}
	if err = cmd.Wait(); err != nil {
		return fmt.Errorf("%w: selected parent commit has no usable .gitmodules path map", errConflict)
	}
	return bindCandidateModuleNames(string(data), selected, names)
}

func bindCandidateModuleNames(data string, selected, names map[string]string) error {
	seen := map[string]bool{}
	for _, record := range strings.Split(strings.TrimSuffix(data, "\x00"), "\x00") {
		key, path, ok := strings.Cut(record, "\n")
		if !ok {
			return fmt.Errorf("%w: invalid committed submodule path map", errConflict)
		}
		if _, ok = selected[path]; !ok {
			continue
		}
		name := strings.TrimSuffix(strings.TrimPrefix(key, "submodule."), ".path")
		if key != "submodule."+name+".path" || len(name) > 512 || !candidateSourcePath(name) || names[path] != "" || seen[name] {
			return fmt.Errorf("%w: selected submodule %q has an unsafe or ambiguous committed module name", errConflict, path)
		}
		names[path], seen[name] = name, true
	}
	for path := range selected {
		if names[path] == "" {
			return fmt.Errorf("%w: selected submodule %q has no matching committed .gitmodules path", errConflict, path)
		}
	}
	return nil
}
