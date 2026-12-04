package codexruntime

import (
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"

	"agentchat/src/internal/runtimeapi"
)

var standingSourceDigest = regexp.MustCompile(`^[a-f0-9]{64}$`)

func validateStandingSourceRequest(req runtimeapi.Request) error {
	input := req.StandingSource
	if input == nil {
		return nil
	}
	repo, err := url.Parse(input.Repository)
	if runtime.GOOS != "darwin" || err != nil || repo.Scheme != "https" || repo.Host == "" ||
		repo.User != nil || repo.RawQuery != "" || repo.Fragment != "" || repo.Path == "" ||
		!filepath.IsAbs(input.Root) || !candidateCommit.MatchString(input.Revision) ||
		!standingSourceDigest.MatchString(input.ManifestSHA256) || req.Role != "worker" || req.Kind != "work" ||
		req.ProjectID == "" || req.TaskID == "" || req.Scratch != "" || req.LocalCandidateWork ||
		req.LocalCandidateIntake || req.LocalCandidateSourceRoot != "" || req.RetainedCheckoutWork ||
		req.FastHandoff || req.ReportOnly {
		return noLaunchError{"Native run was withheld: invalid scoped standing project source or unsupported host."}
	}
	return nil
}

func writeStandingSourceGuide(b *strings.Builder, req runtimeapi.Request) {
	source := req.StandingSource
	fmt.Fprintf(b, "\nAuthorized shared source: %q, Git revision %q from %q (file manifest SHA-256 %q). Read this export as input. Write only to your private workspace %q; keep the shared source unchanged. Return changed files or a patch and verification evidence via the normal PO review. Do not copy the full export, access remote services or held workspaces, invoke Unity or Xcode, or commit or publish. Report any specific missing inputs or checks you could not run.\n",
		source.Root, source.Revision, source.Repository, source.ManifestSHA256, req.Workspace)
	for _, module := range source.UnavailableModules {
		fmt.Fprintf(b, "Separate repository component unavailable in this export: %q.\n", module)
	}
}

// Save directory identity before probing the sandbox and recheck inside the
// service's start gate. The service owns the immutable manifest verification.
func standingSourceLaunchCheck(req runtimeapi.Request) (func() error, error) {
	if req.StandingSource == nil {
		return func() error { return nil }, nil
	}
	source := req.StandingSource.Root
	paths := []string{source, req.Workspace}
	originals := make([]os.FileInfo, 0, len(paths))
	for _, path := range paths {
		info, err := os.Lstat(path)
		if err != nil || !info.IsDir() {
			return nil, noLaunchError{"Native run was withheld: standing source directories are unavailable."}
		}
		originals = append(originals, info)
	}
	return func() error {
		for i, path := range paths {
			info, err := os.Lstat(path)
			if err != nil || !os.SameFile(info, originals[i]) {
				return runtimeapi.ErrStartWithheld
			}
		}
		return nil
	}, nil
}
