package codexruntime

import (
	"context"
	"os/exec"
	"slices"
	"strings"

	"agentchat/src/internal/runtimeapi"
)

// The provider refuses any strict object with a declared property missing
// from required. Validate every generated schema before starting the CLI,
// including legacy producers whose action projection is still built locally.
const generatedSchemaCheck = `
if (.type == "object") and all(.. | objects | select(.type == "object");
  .additionalProperties == false and
  ((.properties | type) == "object") and
  ((.properties | keys) == ((.required // []) | sort)))
then
  (.properties.actions | (.anyOf // [.])[]) |
  if .maxItems == 0 then "" else
    (.items | (.anyOf // [.])[]) |
      (.properties.type.enum // error("missing offered action types"))[]
  end
else error("non-strict response schema") end
`

func validateGeneratedSchema(ctx context.Context, jq string, req runtimeapi.Request, schema string) error {
	if scopedStalledReceiptDecision(req) {
		if schema != stalledReceiptDecisionSchema(req) {
			return noLaunchError{"Native run was withheld: invalid scoped receipt disposition schema."}
		}
		return nil
	}
	check := exec.CommandContext(ctx, jq, "-r", generatedSchemaCheck)
	check.Stdin = strings.NewReader(schema)
	output, err := check.Output()
	if err != nil {
		return noLaunchError{"Native run was withheld: the generated structured response schema is invalid or could not be verified."}
	}
	contract, scoped := runtimeapi.NativeActionContract(req)
	for _, action := range strings.Fields(string(output)) {
		allowed := false
		switch {
		case scoped:
			allowed = slices.Contains(contract.ActionTypes(), action)
		case req.Kind == runtimeapi.BacklogPlanKind:
			allowed = action == runtimeapi.BacklogPlanIssueAction || action == runtimeapi.BacklogPlanPreparationAction
			if req.BacklogPlan != nil && req.BacklogPlan.PreparationOnly {
				allowed = action == runtimeapi.BacklogPlanPreparationAction
			}
		case req.Kind == runtimeapi.SnapshotStaffingKind:
			allowed = action == runtimeapi.ReassignSnapshotRowAction
		case action == "resolve_hold" && technicalHoldResolutionAllowed(req):
			allowed = true
		default:
			allowed = actionAllowed(req.Role, action) && schemaActionOffered(req, action)
		}
		if !allowed {
			return noLaunchError{"Native run was withheld: the generated response schema offers an action outside the recorded turn role."}
		}
	}
	return nil
}
