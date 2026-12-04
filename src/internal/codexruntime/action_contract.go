package codexruntime

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"

	"agentchat/src/internal/runtimeapi"
)

func mixedDelegationFor(req runtimeapi.Request) (runtimeapi.DelegationActionContract, bool) {
	contract, found := runtimeapi.MixedDelegationActionContract(req)
	return contract, found && schemaActionOffered(req, contract.Action())
}

func mixedDelegationSchema(req runtimeapi.Request, contract runtimeapi.DelegationActionContract) string {
	legacy := legacyJobSchema(req)
	return `{"description":` + strconv.Quote(contract.Guidance()) + "," + legacy[1:]
}

func journalMixedDelegation(ctx context.Context, jq, dir string, req runtimeapi.Request) (runtimeapi.DelegationActionContract, bool, standingGuidanceDialect, error) {
	contract, found := mixedDelegationFor(req)
	if !found {
		return contract, false, currentStandingGuidance, nil
	}
	schema, err := os.ReadFile(filepath.Join(dir, "schema.json"))
	if errors.Is(err, os.ErrNotExist) {
		return contract, false, currentStandingGuidance, nil
	}
	if err != nil {
		return contract, false, currentStandingGuidance, err
	}
	if req.CurrentRootRequestSource != "" || req.RootExistingTask != nil {
		current, err := providerJobSchema(ctx, jq, req)
		if err != nil {
			return contract, false, currentStandingGuidance, err
		}
		if string(schema) != current {
			return contract, false, currentStandingGuidance, errActionContractShape
		}
		return contract, true, currentStandingGuidance, nil
	}
	switch string(schema) {
	case mixedDelegationSchema(req, contract):
		if req.StandingGuidanceSource != "" {
			return contract, false, currentStandingGuidance, errActionContractShape
		}
		return contract, true, currentStandingGuidance, nil
	case legacyJobSchema(req):
		if req.StandingGuidanceSource != "" {
			return contract, false, currentStandingGuidance, errActionContractShape
		}
		return contract, false, currentStandingGuidance, nil
	default:
		current, err := providerJobSchema(ctx, jq, req)
		if err != nil {
			return contract, false, currentStandingGuidance, err
		}
		if string(schema) == current {
			return contract, true, currentStandingGuidance, nil
		}
		if req.StandingGuidanceSource != "" && req.StandingGuidanceProjectIDs != nil {
			previous, err := previousPinnedStandingGuidanceSchema(ctx, jq, req)
			if err != nil {
				return contract, false, currentStandingGuidance, err
			}
			if string(schema) == previous {
				return contract, true, currentStandingGuidance, nil
			}
		}
		if req.StandingGuidanceSource != "" && req.StandingGuidanceProjectIDs == nil {
			for _, prior := range []struct {
				dialect    standingGuidanceDialect
				projection string
			}{{earlierStandingGuidance, earlierStandingGuidanceProjection}, {legacyStandingGuidance, legacyStandingGuidanceProjection}} {
				older, err := projectPriorStandingGuidanceSchema(ctx, jq, req, prior.projection)
				if err != nil {
					return contract, false, currentStandingGuidance, err
				}
				if string(schema) == older {
					return contract, true, prior.dialect, nil
				}
			}
		}
		return contract, false, currentStandingGuidance, errActionContractShape
	}
}

var (
	errActionContractShape   = errors.New("native output violates the turn action contract")
	errActionContractBinding = errors.New("native output does not bind to the offered action inputs")
	errActionContractProject = errors.New("native output names a foreign project in an otherwise valid supplemental selection")
	errActionContractWorker  = errors.New("native output names an unoffered worker in an otherwise valid supplemental selection")
)

// A legacy invocation keeps its original parser and prompt. An unrecognized
// saved schema must never be treated as permission to run a different turn.
func journalActionContract(dir string, req runtimeapi.Request) (runtimeapi.TurnActionContract, bool, error) {
	contract, found := runtimeapi.NativeActionContract(req)
	if !found {
		return contract, false, nil
	}
	schema, err := os.ReadFile(filepath.Join(dir, "schema.json"))
	if errors.Is(err, os.ErrNotExist) {
		if req.BacklogMilestonePublication {
			return contract, false, errActionContractShape
		}
		return contract, false, nil
	}
	if err != nil {
		return contract, false, err
	}
	switch string(schema) {
	case contract.OutputSchema():
		return contract, true, nil
	case legacyJobSchema(req):
		if req.BacklogMilestonePublication {
			return contract, false, errActionContractShape
		}
		return contract, false, nil
	default:
		return contract, false, errActionContractShape
	}
}

func decodeContractAction(values []string, contract runtimeapi.TurnActionContract, req runtimeapi.Request) (runtimeapi.Action, bool, error) {
	if len(values) != 40 {
		return runtimeapi.Action{}, false, errActionContractShape
	}
	dependencies, err := decodeExtractedActionList(values[7])
	if err != nil {
		return runtimeapi.Action{}, false, errActionContractShape
	}
	references, err := decodeExtractedActionList(values[14])
	if err != nil {
		return runtimeapi.Action{}, false, errActionContractShape
	}
	choice, err := extractedProductChoice(values)
	if err != nil {
		return runtimeapi.Action{}, false, errActionContractShape
	}
	action := extractedAction(values, dependencies, references)
	action.ProductChoice = choice
	if action.Type == runtimeapi.FencedPODirectReceiptLinkAction {
		action.BacklogIssueID, action.ExternalIssueID = action.ExternalIssueID, ""
	}
	projectMismatch := req.IsolatedOperatorIntake && len(req.LocalCandidateIssueKeys) != 0 &&
		action.Project != "" && action.Project != req.ProjectID
	if projectMismatch {
		// Check the remaining bindings before reporting a project-only error.
		// The caller discards the entire response even when those bindings pass.
		action.Project = ""
	}
	action, ok := contract.Normalize(action)
	if !ok {
		return runtimeapi.Action{}, false, errActionContractBinding
	}
	return action, projectMismatch, nil
}

// Validate directly against the same schema the provider received. jq only
// projects checked data for the existing base64 column decoder.
const contractResultFilter = `
def contract_shape($s):
  . as $v |
  ($s.enum == null or ($s.enum | index($v)) != null) and
  (if $s.anyOf != null then any($s.anyOf[]; . as $branch | $v | contract_shape($branch))
  elif $s.type == "object" then
    type == "object" and (keys == ($s.required | sort)) and
    all(keys[]; . as $key | $v[$key] | contract_shape($s.properties[$key]))
  elif $s.type == "array" then
    type == "array" and length >= ($s.minItems // 0) and length <= ($s.maxItems // 2147483647) and
    all(.[]; contract_shape($s.items))
  elif $s.type == "string" then
    type == "string" and length >= ($s.minLength // 0) and length <= ($s.maxLength // 2147483647) and
    ($s.pattern == null or test($s.pattern))
  elif $s.type == "integer" then
    type == "number" and floor == . and . >= ($s.minimum // .) and . <= ($s.maximum // .)
  elif $s.type == "null" then . == null
  elif $s.type == "boolean" then type == "boolean"
  else false end);
. as $wire |
if (.actions | type) == "array" and all(.actions[]; type == "object") and
  ($contract.properties.actions.items.properties | has("project") | not) then
  .actions |= map(del(.project))
else . end |
(if contract_shape($contract) then {result:., worker_unoffered:false}
  elif $supplemental == "yes" then
    ($contract.properties.actions.items.properties.recipient.enum // []) as $workers |
    if ($workers|length) > 0 and (.actions|type) == "array" and all(.actions[]; type == "object") and
      ([.actions[] | .recipient as $id | select(($id|type) == "string" and $id != "" and ($workers|index($id)) == null)]|length) == 1
    then
      .actions |= map(.recipient as $id |
        if ($id|type) == "string" and $id != "" and ($workers|index($id)) == null then .recipient = $workers[0] else . end) |
      select(contract_shape($contract)) |
      {result:., worker_unoffered:true}
    else empty end
  else empty end
) as $projection |
($projection.result | .actions |= to_entries | .actions |= map(
  .key as $index |
  ($wire.actions[$index] | if has("project") then .project else "" end) as $project |
  select($project | type == "string") |
  {project:$project,title:"",body:"",recipient:""} +
    (.value | if has("issue") then .external_issue_id=.issue | del(.issue) else . end)
) |
select((.actions | length) == ($wire.actions | length))) as $checked |
(if $projection.worker_unoffered then "contract_worker_unoffered" else empty end),
($checked |
`

func directRootParentActionAllowed(req runtimeapi.Request, action string) bool {
	return !req.DirectRootParentAssignment || (action != "queue_worker" && action != "accept_result")
}
