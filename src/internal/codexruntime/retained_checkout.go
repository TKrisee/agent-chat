package codexruntime

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"agentchat/src/internal/runtimeapi"
)

var retainedCheckoutIdentity = regexp.MustCompile(`^[0-9]+:[0-9]+$`)

func validateRetainedCheckoutRequest(req runtimeapi.Request) error {
	if (req.RetainedCheckoutApproval || req.RetainedCheckoutWork) && !runtimeapi.RetainedCheckoutHostSupported {
		return noLaunchError{"Native run was withheld: retained checkout operations are available on macOS only."}
	}

	if req.RetainedCheckoutApproval && (req.Role != "po" || req.ProjectID == "" || req.TaskID == "" ||
		req.Scratch != "" || req.Workspace == "" || !retainedCheckoutApprovalKind(req.Kind) ||
		req.RetainedCheckoutWork || req.FastHandoff || req.FastRouting || req.ReportOnly) {
		return noLaunchError{"Native run was withheld: invalid retained-checkout approval request."}
	}
	if req.RetainedCheckoutWork {
		if req.Role != "worker" || req.Kind != "work" || req.ProjectID == "" || req.TaskID == "" ||
			!filepath.IsAbs(req.Workspace) || req.Scratch != "" || req.FastHandoff || req.FastRouting ||
			req.LocalCandidateWork || req.LocalCandidateIntake || req.ReportOnly || req.Provider != "" ||
			!retainedCheckoutIdentity.MatchString(req.RetainedCheckoutIdentity) {
			return noLaunchError{"Native run was withheld: invalid retained-checkout worker request."}
		}
		for _, message := range req.Context {
			if len(message.Attachments) != 0 {
				return noLaunchError{"Native run was withheld: retained checkout work cannot add file roots."}
			}
		}
	} else if req.RetainedCheckoutIdentity != "" {
		return noLaunchError{"Native run was withheld: unexpected retained-checkout identity."}
	}
	return nil
}

func retainedCheckoutApprovalKind(kind string) bool {
	switch kind {
	case "assignment", "review", "po_followup", "po_continue":
		return true
	}
	return false
}

func verifyRetainedCheckout(req runtimeapi.Request) error {
	actual, err := canonicalRetainedIdentity(req.Workspace)
	if err != nil || actual != req.RetainedCheckoutIdentity {
		return noLaunchError{"Native run was withheld: the approved retained checkout changed or is unavailable."}
	}
	return nil
}

// Test the shell restrictions on an application-owned directory. The old
// checkout remains untouched before the service releases the actual launch.
func prepareRetainedCheckoutSandbox(ctx context.Context, executable, stateDir string, req runtimeapi.Request, probeBoundary func(context.Context, string, string, runtimeapi.Request) ([]string, error)) ([]string, error) {
	if !runtimeapi.HasStartGate(ctx) {
		return nil, noLaunchError{"Native run was withheld: retained checkout work requires its service launch gate."}
	}
	if err := verifyRetainedCheckout(req); err != nil {
		return nil, err
	}
	probe, err := os.MkdirTemp(stateDir, ".retained-checkout-boundary-")
	if err != nil {
		return nil, noLaunchError{"Native run was withheld: could not prepare the retained checkout boundary check."}
	}
	defer os.RemoveAll(probe)
	probeRequest := runtimeapi.Request{Workspace: probe}
	if _, err := probeBoundary(ctx, executable, stateDir, probeRequest); err != nil {
		return nil, err
	}
	rules, _, err := candidatePathRules(runtimeapi.Request{}, req.Workspace)
	if err != nil {
		return nil, noLaunchError{"Native run was withheld: could not restrict the retained checkout."}
	}
	network := "permissions." + candidateProfile + ".network={enabled=false}"
	return scopedWorkspaceArgs(req.Workspace, rules, network), nil
}

func validateRetainedScope(scope runtimeapi.RetainedCheckoutScope) error {
	for _, id := range []string{scope.SourceJob, scope.AcceptedReport, scope.Worker} {
		if !referenceIDPattern.MatchString(id) {
			return errors.New("retained checkout source IDs are invalid")
		}
	}
	if !filepath.IsLocal(scope.RelativePath) || filepath.Clean(scope.RelativePath) != scope.RelativePath ||
		strings.Contains(scope.RelativePath, "\\") {
		return errors.New("retained checkout path must be relative to the authorized workspace")
	}
	return nil
}

const retainedCheckoutScopeSchema = `"retained_checkout":{"anyOf":[{"type":"null"},{"type":"object","additionalProperties":false,
"required":["source_job","accepted_report","worker","relative_path"],"properties":{
"source_job":{"type":"string"},"accepted_report":{"type":"string"},"worker":{"type":"string"},"relative_path":{"type":"string"}}}]}`
