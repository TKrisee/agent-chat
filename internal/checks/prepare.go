package checks

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

const manifestLimit = 1 << 20

func manifest(work, name string) ([]byte, error) {
	path := filepath.Join(work, name)
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > manifestLimit {
		return nil, fmt.Errorf("%s must be a bounded regular file", name)
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, manifestLimit+1))
	if len(data) > manifestLimit {
		return nil, fmt.Errorf("%s exceeds the manifest limit", name)
	}
	return data, err
}

var modulePath = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._~+/-]*$`)
var registryRange = regexp.MustCompile(`^[A-Za-z0-9.*xX^~<>=| +.-]+$`)
var npmName = regexp.MustCompile(`^(@[a-z0-9._-]+/)?[a-z0-9._-]+$`)

func goManifest(data []byte) error {
	scanner := bufio.NewScanner(bytes.NewReader(data))
	block := false
	for scanner.Scan() {
		line, _, _ := strings.Cut(scanner.Text(), "//")
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		if block && len(fields) == 1 && fields[0] == ")" {
			block = false
			continue
		}
		if !block {
			switch fields[0] {
			case "module", "go", "toolchain":
				if len(fields) != 2 || !modulePath.MatchString(fields[1]) {
					return errors.New("invalid Go module directive")
				}
				continue
			case "require":
				if len(fields) == 2 && fields[1] == "(" {
					block = true
					continue
				}
				fields = fields[1:]
			default:
				return fmt.Errorf("offline Go preparation does not support %q", fields[0])
			}
		}
		if len(fields) != 2 || !modulePath.MatchString(fields[0]) || !strings.Contains(fields[0], ".") || !strings.HasPrefix(fields[1], "v") || !modulePath.MatchString(fields[1]) {
			return errors.New("invalid offline Go requirement")
		}
	}
	if block {
		return errors.New("unterminated Go requirement block")
	}
	return scanner.Err()
}

func npmPackage(data []byte) error {
	var pkg map[string]json.RawMessage
	if err := json.Unmarshal(data, &pkg); err != nil {
		return err
	}
	if pkg == nil {
		return errors.New("package manifest must be an object")
	}
	for _, key := range []string{"workspaces", "overrides", "bundleDependencies", "bundledDependencies"} {
		if len(pkg[key]) != 0 {
			return fmt.Errorf("offline npm preparation does not accept %s", key)
		}
	}
	for _, key := range []string{"dependencies", "devDependencies", "optionalDependencies", "peerDependencies"} {
		if len(pkg[key]) == 0 {
			continue
		}
		var dependencies map[string]string
		if err := json.Unmarshal(pkg[key], &dependencies); err != nil {
			return err
		}
		for name, version := range dependencies {
			if !npmName.MatchString(name) || !registryRange.MatchString(version) {
				return fmt.Errorf("unsupported npm dependency %q", name)
			}
		}
	}
	return nil
}

func npmManifest(data, lock []byte) error {
	_, err := lockedNPMTarballs(data, lock)
	return err
}

var npmVersion = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+([-+][A-Za-z0-9.+-]+)?$`)

func lockedNPMTarballs(data, lock []byte) ([]npmTarball, error) {
	if err := npmPackage(data); err != nil {
		return nil, err
	}
	var locked struct {
		LockfileVersion int
		Packages        map[string]struct {
			Version, Resolved, Integrity                         string
			Link, HasInstallScript, InBundle                     bool
			Dependencies, OptionalDependencies, PeerDependencies map[string]string
		}
		Dependencies map[string]json.RawMessage
	}
	if err := json.Unmarshal(lock, &locked); err != nil {
		return nil, err
	}
	if _, ok := locked.Packages[""]; locked.LockfileVersion != 3 || !ok || len(locked.Dependencies) != 0 {
		return nil, errors.New("offline npm-ci requires a v3 lockfile")
	}
	var tarballs []npmTarball
	for name, pkg := range locked.Packages {
		for _, dependencies := range []map[string]string{pkg.Dependencies, pkg.OptionalDependencies, pkg.PeerDependencies} {
			for dependency, version := range dependencies {
				if !npmName.MatchString(dependency) || !registryRange.MatchString(version) {
					return nil, fmt.Errorf("unsupported locked npm dependency %q", dependency)
				}
			}
		}
		if name == "" {
			continue
		}
		path := strings.TrimPrefix(name, "node_modules/")
		if path == name || filepath.Clean(name) != name || pkg.Link || pkg.HasInstallScript || pkg.InBundle {
			return nil, fmt.Errorf("unsupported locked npm package %q", name)
		}
		for _, part := range strings.Split(path, "/node_modules/") {
			if !npmName.MatchString(part) || part == "." || part == ".." {
				return nil, fmt.Errorf("invalid npm package path %q", name)
			}
		}
		parts := strings.Split(path, "/node_modules/")
		pkgName := parts[len(parts)-1]
		want := "/" + pkgName + "/-/" + filepath.Base(pkgName) + "-" + pkg.Version + ".tgz"
		if !npmVersion.MatchString(pkg.Version) || pkg.Resolved != npmRegistry+want {
			return nil, fmt.Errorf("unapproved npm tarball for %q", name)
		}
		integrity, ok := strings.CutPrefix(pkg.Integrity, "sha512-")
		hash, err := base64.StdEncoding.DecodeString(integrity)
		if !ok || err != nil || len(hash) != 64 {
			return nil, fmt.Errorf("missing SHA-512 integrity for %q", name)
		}
		tarballs = append(tarballs, npmTarball{path: want, digest: hash})
	}
	return tarballs, nil
}

func (e *Executor) Prepare(ctx context.Context, req PrepareRequest) (result Result, runErr error) {
	if req.Timeout <= 0 {
		return Result{}, errors.New("preparation requires a positive timeout")
	}
	var chain Toolchain
	switch req.Recipe {
	case "go-mod-download":
		chain = ToolchainGo
	case "npm-ci", "npm-install":
		chain = ToolchainNode
	default:
		return Result{}, fmt.Errorf("offline preparation recipe %q is unavailable", req.Recipe)
	}
	if e.benchmarkTimings {
		// The recipe switch above accepts only fixed, public names.
		defer logBenchmarkTiming("prepare", req.Recipe, time.Now())
	}
	ctx, cancel := context.WithTimeout(ctx, req.Timeout)
	defer cancel()
	t, err := e.verifiedTool(ctx, chain)
	if err != nil {
		return Result{}, err
	}
	repo, err := e.repository(ctx, req.Worktree)
	if err != nil {
		return Result{}, err
	}
	if err := repo.configureWorkspace(false, req.WarmReadRoots); err != nil {
		return Result{}, err
	}
	if err := e.addCompositeReadRoots(ctx, &repo, req.CompositeReadRoots); err != nil {
		return Result{}, err
	}
	e.mu.Lock()
	if e.active[repo.work] {
		e.mu.Unlock()
		return Result{}, errors.New("check worktree already has an active launcher")
	}
	e.active[repo.work] = true
	e.mu.Unlock()
	defer func() { e.mu.Lock(); delete(e.active, repo.work); e.mu.Unlock() }()
	stage, err := os.MkdirTemp(repo.work, ".agentchat-prepare-")
	if err != nil {
		return Result{}, err
	}
	defer func() {
		if err := removePreparation(stage); err != nil {
			result.Passed = false
			runErr = errors.Join(runErr, fmt.Errorf("remove private preparation stage: %w", err))
		}
	}()
	result, err = e.prepareStage(ctx, repo, t, req, stage)
	if err != nil || !result.Passed || req.Recipe != "npm-install" {
		return result, err
	}
	lock, err := manifest(stage, "package-lock.json")
	if err != nil {
		return result, err
	}
	if err := writeGeneratedLock(repo.work, lock); err != nil {
		result.Passed = false
		return result, err
	}
	return result, nil
}

func (e *Executor) prepareStage(ctx context.Context, repo repositoryPaths, t tool, req PrepareRequest, stage string) (Result, error) {
	result := Result{Command: req.Recipe}
	scoped := repo
	scoped.work = stage
	scoped.home = ""
	files := map[string][]byte{}
	var args, env []string
	if req.Recipe != "go-mod-download" {
		return e.prepareNPM(ctx, repo, scoped, t, req, stage)
	}
	input, err := manifest(repo.work, "go.mod")
	if err != nil {
		return result, err
	}
	if err := goManifest(input); err != nil {
		return result, err
	}
	sums, err := manifest(repo.work, "go.sum")
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return result, err
	}
	files["go.mod"] = input
	if len(sums) > 0 {
		files["go.sum"] = sums
	}
	modules := filepath.Join(stage, "modules")
	if err := os.Mkdir(modules, 0700); err != nil {
		return result, err
	}
	env = append(env, "GOMODCACHE="+modules, "GOFLAGS=-modcacherw")
	proxy, err := e.cacheDirectory("go-proxy")
	if err != nil {
		return result, err
	}
	if proxy != "" {
		env = append(env, "GOPROXY="+(&url.URL{Scheme: "file", Path: proxy}).String())
		scoped.read = append(scoped.read, proxy)
	}
	args = []string{t.binary, "mod", "download", "all"}
	for name, data := range files {
		if err := os.WriteFile(filepath.Join(stage, name), data, 0600); err != nil {
			return result, err
		}
	}
	result, err = e.launch(ctx, Request{Worktree: stage, Timeout: req.Timeout}, result, scoped, t, args, env, nil)
	if err != nil || !result.Passed {
		return result, err
	}
	result.Passed = false
	sums, err = manifest(stage, "go.sum")
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return result, err
	}
	pinned := map[string]bool{}
	for _, line := range strings.Split(string(files["go.sum"]), "\n") {
		pinned[line] = true
	}
	for _, line := range strings.Split(string(sums), "\n") {
		if !pinned[line] {
			return result, errors.New("offline Go cache requires every module checksum to be pinned in go.sum")
		}
	}
	result.Passed = true
	return result, nil
}

func writeGeneratedLock(work string, lock []byte) error {
	path := filepath.Join(work, "package-lock.json")
	if info, err := os.Lstat(path); err == nil && !info.Mode().IsRegular() {
		return errors.New("package-lock.json is not a regular file")
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	temp, err := os.CreateTemp(work, ".agentchat-lock-")
	if err != nil {
		return err
	}
	defer os.Remove(temp.Name())
	_, err = temp.Write(lock)
	if closeErr := temp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(temp.Name(), path)
}
