package codexruntime

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"agentchat/src/internal/runtimeapi"
)

func poReportTaskProjection(req runtimeapi.Request) bool {
	if req.Role != "po" || len(req.ReviewBatch) != 0 || technicalHoldResolutionAllowed(req) {
		return false
	}
	if _, typed := runtimeapi.NativeActionContract(req); typed {
		return false
	}
	switch req.Kind {
	case "assignment", "review", "po_followup", "po_continue", "approval_approved":
	default:
		return false
	}
	return schemaActionOffered(req, "report_progress") || schemaActionOffered(req, "report")
}

func flatPOReportTaskSchema(req runtimeapi.Request, schema string) string {
	if !poReportTaskProjection(req) || schemaActionOffered(req, runtimeapi.TransferSnapshotWorkAction) {
		return schema
	}
	return strings.Replace(schema, `"task":{"type":"string"}`, `"task":{"type":"string","enum":[""]}`, 1)
}

// The two branches preserve the same strict flat fields. The transfer branch
// alone can select an explicit child ID. All ordinary report/queue siblings
// continue to use their authenticated current task.
const poTransferTaskProjection = `
.properties.actions.items |= (
  . as $shape |
  {anyOf: [
    ($shape | .properties.type.enum -= ["transfer_snapshot_work"] | del(.properties.task) | .required -= ["task"]),
    ($shape | .properties.type.enum = ["transfer_snapshot_work"] |
      .properties = ({task:{type:"string",minLength:1}} + (.properties | del(.task))) |
      .required = (["task"] + (.required - ["task"])))
  ]}
)
`

const poReceiptReferenceProjection = `
.properties.actions.items |= (
  . as $shape |
  {anyOf: [
    ($shape | .properties.type.enum -= ["request_receipt_evidence"] |
      del(.properties.reference_ids) | .required -= ["reference_ids"]),
    ($shape | .properties.type.enum = ["request_receipt_evidence"] |
      .properties.reference_ids |= (.minItems = 1 | .maxItems = 1 | .items.enum = $ARGS.positional))
  ]}
)
`

func providerJobSchema(ctx context.Context, jq string, req runtimeapi.Request) (string, error) {
	if scopedStalledReceiptDecision(req) {
		return stalledReceiptDecisionSchema(req), nil
	}
	schema, err := providerBaseJobSchema(ctx, jq, req)
	if err != nil {
		return schema, err
	}
	if ordinaryDisposition(req) {
		return projectOrdinaryDisposition(ctx, jq, schema)
	}
	if !rootExistingTaskOffered(req) {
		return schema, nil
	}
	return projectRootExistingTaskSchema(ctx, jq, req, schema)
}

func providerBaseJobSchema(ctx context.Context, jq string, req runtimeapi.Request) (string, error) {
	schema := newJobSchema(req)
	var args []string
	switch {
	case req.StandingGuidanceSource != "":
		if _, ok := standingGuidanceOrigin(req); !ok || !schemaActionOffered(req, "delegate") {
			return "", noLaunchError{"Native run was withheld: invalid standing guidance source."}
		}
		args = []string{"-c", "-e", priorProjectStandingGuidanceProjection}
		if req.StandingGuidanceProjectIDs != nil {
			args = append([]string{"-c", "-e", "--args", standingGuidanceProjection}, (*req.StandingGuidanceProjectIDs)...)
		}
	case recoveredStalledReceiptReview(req):
		private := "no"
		if req.StalledReceiptRecovery == runtimeapi.StalledReceiptRecoveryPrivate {
			private = "yes"
		}
		projection := recoveredStalledReceiptProjection
		if receiptRevisionOffered(req) {
			projection += " | " + poReceiptRevisionProjection
		}
		args = []string{"-c", "-e", "--arg", "private", private, projection}
	case receiptRevisionOffered(req):
		if schemaActionOffered(req, runtimeapi.RequestReceiptEvidenceAction) {
			args = append([]string{"-c", "-e", "--args", poReceiptReferenceProjection + " | " + poReceiptRevisionProjection}, req.ReceiptEvidenceFiles...)
		} else {
			args = []string{"-c", "-e", poReceiptRevisionProjection}
		}
	case schemaActionOffered(req, runtimeapi.RequestReceiptEvidenceAction):
		args = append([]string{"-c", "-e", "--args", poReceiptReferenceProjection}, req.ReceiptEvidenceFiles...)
	case poReportTaskProjection(req) && schemaActionOffered(req, runtimeapi.TransferSnapshotWorkAction):
		args = []string{"-c", "-e", poTransferTaskProjection}
	default:
		return schema, nil
	}
	cmd := exec.CommandContext(ctx, jq, args...)
	cmd.Stdin = strings.NewReader(schema)
	output, err := cmd.Output()
	if err != nil {
		return "", noLaunchError{"Native run was withheld: could not project the PO action scope."}
	}
	return strings.TrimSuffix(strings.TrimSuffix(string(output), "\n"), "\r"), nil
}

func currentPOReportTaskProjection(ctx context.Context, jq, dir string, req runtimeapi.Request) (bool, error) {
	if !poReportTaskProjection(req) {
		return false, nil
	}
	saved, err := os.ReadFile(filepath.Join(dir, "schema.json"))
	if errors.Is(err, os.ErrNotExist) {
		if req.ReceiptRevision != nil || req.StalledReceiptRecovery != "" {
			return false, errActionContractShape
		}
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if receiptRevisionOffered(req) || recoveredStalledReceiptReview(req) {
		current, err := providerJobSchema(ctx, jq, req)
		if err != nil {
			return false, err
		}
		if string(saved) != current {
			return false, errActionContractShape
		}
		return true, nil
	}
	if string(saved) == legacyJobSchema(req) {
		return false, nil
	}
	if delegation, ok := mixedDelegationFor(req); ok && string(saved) == mixedDelegationSchema(req, delegation) {
		return false, nil
	}
	// Older receipt reviews used the flat provider schema. Keep its saved
	// task projection and result validation when recovering that journal.
	if schemaActionOffered(req, runtimeapi.RequestReceiptEvidenceAction) && string(saved) == newJobSchema(req) {
		return true, nil
	}
	current, err := providerJobSchema(ctx, jq, req)
	if err != nil {
		return false, err
	}
	if string(saved) != current {
		return false, errActionContractShape
	}
	return true, nil
}
