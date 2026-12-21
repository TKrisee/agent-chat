package checks

import (
	"context"
	"crypto/sha512"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

const npmRegistry = "https://registry.npmjs.org"

func npmRegistryClient() *http.Client {
	return &http.Client{
		// A new transport has no environment proxy or credential machinery.
		Transport: &http.Transport{DisableCompression: true, ResponseHeaderTimeout: 15 * time.Second, IdleConnTimeout: time.Second},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return errors.New("npm registry redirects are forbidden")
		},
	}
}

type npmTarball struct {
	path   string
	digest []byte
}

func hydrateNPMLock(ctx context.Context, cache string, tarballs []npmTarball) error {
	const maxArchive int64 = 64 << 20
	var budget int64 = 256 << 20
	client := npmRegistryClient()
	defer client.CloseIdleConnections()
	for _, tarball := range tarballs {
		hash := hex.EncodeToString(tarball.digest)
		path := filepath.Join(cache, "_cacache", "content-v2", "sha512", hash[:2], hash[2:4], hash[4:])
		if info, err := os.Stat(path); err == nil && info.Mode().IsRegular() {
			continue // npm verifies the content hash before installation
		}
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			return err
		}
		if budget <= 0 {
			return errors.New("npm tarballs exceeded private cache budget")
		}
		limit := min(budget, maxArchive)
		n, err := fetchNPMTarball(ctx, client, path, tarball, limit)
		if err != nil {
			return err
		}
		budget -= n
	}
	return nil
}

func fetchNPMTarball(ctx context.Context, client *http.Client, path string, tarball npmTarball, limit int64) (int64, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, npmRegistry+tarball.path, nil)
	if err != nil {
		return 0, err
	}
	res, err := client.Do(req)
	if err != nil {
		return 0, fmt.Errorf("approved npm tarball fetch: %w", err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK || res.ContentLength > limit {
		return 0, fmt.Errorf("approved npm tarball unavailable or exceeds byte limit (HTTP %d)", res.StatusCode)
	}
	file, err := os.CreateTemp(filepath.Dir(path), ".agentchat-npm-")
	if err != nil {
		return 0, err
	}
	defer os.Remove(file.Name())
	sum := sha512.New()
	n, err := io.Copy(io.MultiWriter(file, sum), io.LimitReader(res.Body, limit+1))
	err = errors.Join(err, file.Close())
	if err != nil {
		return n, err
	}
	if n > limit || subtle.ConstantTimeCompare(sum.Sum(nil), tarball.digest) != 1 {
		return n, errors.New("npm archive exceeded byte limit or failed SHA-512 integrity")
	}
	return n, os.Rename(file.Name(), path)
}

// The broker serves only public package metadata. npm cannot fetch archives
// until the entire generated lock has passed the same validation as npm ci.
func openNPMMetadataBroker(ctx context.Context) (string, func(), error) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return "", nil, err
	}
	client := npmRegistryClient()
	var requests atomic.Int64
	var budget atomic.Int64
	budget.Store(64 << 20)
	server := &http.Server{ReadHeaderTimeout: time.Second, WriteTimeout: 20 * time.Second, MaxHeaderBytes: 16 << 10}
	server.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name, ok := npmMetadataName(r)
		if !ok {
			http.Error(w, "unsupported npm metadata request", http.StatusForbidden)
			return
		}
		if requests.Add(1) > 256 || budget.Load() <= 0 {
			http.Error(w, "npm metadata budget exceeded", http.StatusTooManyRequests)
			return
		}
		requestContext, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		req, err := http.NewRequestWithContext(requestContext, http.MethodGet, npmRegistry+"/"+url.PathEscape(name), nil)
		if err != nil {
			http.Error(w, "invalid npm metadata request", http.StatusBadRequest)
			return
		}
		req.Header.Set("Accept", "application/vnd.npm.install-v1+json")
		res, err := client.Do(req)
		if err != nil {
			http.Error(w, "approved npm metadata unavailable", http.StatusBadGateway)
			return
		}
		defer res.Body.Close()
		if res.StatusCode != http.StatusOK {
			http.Error(w, "approved npm metadata unavailable", res.StatusCode)
			return
		}
		const limit = 12 << 20
		body, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
		if err != nil || len(body) > limit || budget.Add(-int64(len(body))) < 0 {
			http.Error(w, "npm metadata budget exceeded", http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body)
	})
	go func() { _ = server.Serve(listener) }()
	return strconv.Itoa(listener.Addr().(*net.TCPAddr).Port), func() {
		_ = server.Close()
		client.CloseIdleConnections()
	}, nil
}

func npmMetadataName(r *http.Request) (string, bool) {
	name := strings.TrimPrefix(r.URL.Path, "/")
	return name, r.Method == http.MethodGet && r.URL.RawQuery == "" &&
		!r.URL.IsAbs() && npmName.MatchString(name) && name != "." && name != ".."
}

func (e *Executor) prepareNPM(ctx context.Context, repo, scoped repositoryPaths, tool tool, req PrepareRequest, stage string) (Result, error) {
	result := Result{Command: req.Recipe}
	pkg, err := manifest(repo.work, "package.json")
	if err != nil {
		return result, err
	}
	if err := npmPackage(pkg); err != nil {
		return result, err
	}
	lock, err := manifest(repo.work, "package-lock.json")
	if err != nil && (req.Recipe == "npm-ci" || !errors.Is(err, os.ErrNotExist)) {
		return result, err
	}
	var tarballs []npmTarball
	if lock != nil {
		tarballs, err = lockedNPMTarballs(pkg, lock)
		if err != nil {
			return result, err
		}
		if err := os.WriteFile(filepath.Join(stage, "package-lock.json"), lock, 0600); err != nil {
			return result, err
		}
	}
	if err := os.WriteFile(filepath.Join(stage, "package.json"), pkg, 0600); err != nil {
		return result, err
	}
	cache := filepath.Join(stage, "cache")
	if err := os.Mkdir(cache, 0700); err != nil {
		return result, err
	}
	seed, err := e.cacheDirectory("npm")
	if err != nil {
		return result, err
	}
	if seed != "" {
		if err := copyOfflineCache(ctx, seed, cache); err != nil {
			return result, err
		}
	}
	env := []string{"npm_config_cache=" + cache}
	command := func(action, registry, mode string) []string {
		return []string{tool.binary, tool.manager, action, "--prefix=" + stage,
			"--ignore-scripts", "--no-audit", "--no-fund", "--fetch-retries=0", "--registry=" + registry + "/", mode}
	}
	run := func(where repositoryPaths, args []string) (Result, error) {
		return e.launch(ctx, Request{Worktree: stage, Timeout: req.Timeout}, result, where, tool, args, env, nil)
	}
	if req.Recipe == "npm-install" {
		// Resolve from the private cache first. A cache miss can retry using
		// only the metadata broker after the OS socket restriction is active.
		pass, err := run(scoped, append(command("install", npmRegistry, "--offline"), "--package-lock-only"))
		if err != nil {
			return pass, err
		}
		if !pass.Passed && ctx.Err() == nil {
			port, closeBroker, err := openNPMMetadataBroker(ctx)
			if err != nil {
				return result, err
			}
			online := scoped
			online.npmBrokerPort = port
			online.npmSourceWorktree = repo.work
			pass, err = run(online, append(command("install", "http://127.0.0.1:"+port, "--offline=false"), "--package-lock-only"))
			closeBroker()
			if err != nil || !pass.Passed {
				return pass, err
			}
		} else if !pass.Passed {
			return pass, nil
		}
		lock, err = manifest(stage, "package-lock.json")
		if err != nil {
			return result, err
		}
		tarballs, err = lockedNPMTarballs(pkg, lock)
		if err != nil {
			return result, err
		}
	}
	if err := hydrateNPMLock(ctx, cache, tarballs); err != nil {
		return result, err
	}
	return run(scoped, command("ci", npmRegistry, "--offline"))
}

// Apply one Seatbelt profile directly. macOS does not permit a second
// sandbox-exec profile inside the Codex sandbox.
func npmMetadataProfile(repo repositoryPaths, data string, t tool) string {
	return fmt.Sprintf(`(version 1)
(allow default)
(deny file-read-data (subpath "/Users") (subpath "/Volumes") (subpath "/private/tmp") (subpath "/private/var/folders") (subpath "/private/var/root") (subpath %q) (subpath %q) (literal %q) (subpath %q) (subpath %q))
(deny file-write* process-exec network*)
(allow file-read-data (subpath %q) (subpath %q))
(allow file-write* (subpath %q))
(allow process-exec (literal %q))
(allow network-outbound (remote tcp "localhost:%s"))`, repo.npmSourceWorktree, data, repo.pointer, repo.git, repo.common,
		repo.work, t.root, repo.work, t.binary, repo.npmBrokerPort)
}
