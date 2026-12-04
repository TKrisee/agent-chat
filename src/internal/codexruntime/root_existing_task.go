package codexruntime

import (
	"context"
	"fmt"
	"os/exec"
	"slices"
	"strings"

	"agentchat/src/internal/runtimeapi"
)

func rootExistingTaskOffered(req runtimeapi.Request) bool {
	offer := req.RootExistingTask
	return offer != nil && req.AgentID == "root" && req.Role == "root" && req.Kind == "operator_message" &&
		req.TaskID == "" && req.FastRouting && !req.AllowOperatorResolveHold && req.RootFileHandoffProject == "" &&
		(req.ProjectID == "" || req.ProjectID == offer.ProjectID) && referenceIDPattern.MatchString(offer.TaskID) &&
		standingGuidanceProjectID.MatchString(offer.ProjectID) && strings.TrimSpace(offer.Title) != ""
}

func rootExistingTaskGuidanceAllowed(req runtimeapi.Request) bool {
	if !rootExistingTaskOffered(req) || req.StandingGuidanceProjectIDs == nil ||
		!slices.Contains(*req.StandingGuidanceProjectIDs, req.RootExistingTask.ProjectID) {
		return false
	}
	_, valid := standingGuidanceOrigin(req)
	return valid
}

const rootExistingTaskProjection = `
def strip_fast:
  walk(if type=="object" and (.properties.type.enum|type)=="array"
    then .properties.type.enum -= ["fast_delegate"] else . end);
({
  type:"object",additionalProperties:false,required:["type","project","task","title","body","recipient"],
  properties:{
    type:{type:"string",enum:["fast_delegate"]},project:{type:"string",enum:[$project]},
    task:{type:"string",enum:[$task]},title:{type:"string",enum:[""]},
    body:{type:"string",minLength:1},recipient:{type:"string",enum:[""]}
  }
} |
if $guidance == "yes" then
  .required += ["standing_guidance"] |
  .properties.standing_guidance = {anyOf:[{type:"null"},{
    type:"object",additionalProperties:false,required:["texts","supersedes","project_wide"],properties:{
      texts:{type:"array",maxItems:4,items:{type:"string",minLength:1,maxLength:1024}},
      supersedes:{type:"array",maxItems:4,items:{type:"string",minLength:1}},
      project_wide:{type:"boolean"}
    }
  }]}
else . end) as $action |
{type:"array",minItems:1,maxItems:1,items:$action} as $handoff |
$base |
if $confirmed == "yes" then
  .properties.actions = {anyOf:[$handoff,{type:"array",maxItems:0,items:$action}]} |
  .properties.attachments.maxItems = 0
else .properties.actions |= ({anyOf:[((.anyOf // [.])[] | strip_fast),$handoff]}) end
`

func projectRootExistingTaskSchema(ctx context.Context, jq string, req runtimeapi.Request, schema string) (string, error) {
	offer := req.RootExistingTask
	confirmed, guidance := "no", "no"
	if offer.Confirmed {
		confirmed = "yes"
	}
	if rootExistingTaskGuidanceAllowed(req) {
		guidance = "yes"
	}
	cmd := exec.CommandContext(ctx, jq, "-cn", "--argjson", "base", schema, "--arg", "project", offer.ProjectID,
		"--arg", "task", offer.TaskID, "--arg", "confirmed", confirmed, "--arg", "guidance", guidance, rootExistingTaskProjection)
	output, err := cmd.Output()
	if err != nil {
		return "", noLaunchError{"Native run was withheld: could not project the exact existing Root assignment."}
	}
	return strings.TrimSuffix(strings.TrimSuffix(string(output), "\n"), "\r"), nil
}

func rootExistingTaskPrompt(req runtimeapi.Request) string {
	offer := req.RootExistingTask
	binding := fmt.Sprintf("Existing appointment: project=%q task=%q title=%q.", offer.ProjectID, offer.TaskID, offer.Title)
	if offer.Confirmed {
		binding += " The app authenticated an explicit continuation of this exact task. Dispatch the requested bounded continuation with fast_delegate. If the supplied evidence establishes a concrete blocker, explain it in text without claiming the handoff happened."
	} else {
		binding += " If this message asks for work on this exact assignment, dispatch it with fast_delegate instead of just describing the next step or recording a standing instruction. If it only asks a question or changes enduring guidance, use the ordinary answer or applicable guidance action; the named task alone does not authorize dispatch."
	}
	if rootExistingTaskGuidanceAllowed(req) {
		binding += " A genuine enduring instruction may accompany the handoff as optional standing_guidance. Leave that field null for a one-time request."
	}
	return binding
}
