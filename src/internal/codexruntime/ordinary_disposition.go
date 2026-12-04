package codexruntime

import (
	"context"
	"os/exec"
	"strings"

	"agentchat/src/internal/runtimeapi"
)

func ordinaryDisposition(req runtimeapi.Request) bool {
	return req.CurrentRootRequestSource != "" && req.RootExistingTask == nil && req.StandingGuidanceProjectIDs != nil && len(*req.StandingGuidanceProjectIDs) > 0
}

const ordinaryDispositionProjection = `
.properties.actions as $actions |
($actions.anyOf[1].items // error("missing standalone edit")) as $edit |
.properties.actions = $actions.anyOf[0] |
.properties.actions.description = "Actions that carry out the current request. Use the supported project handoff for requested work. An answer alone does not dispatch work." |
.properties.guidance_edit = {description:"Optional lasting instruction edit only, from the current operator request. Null for one-off work or an ordinary answer.",anyOf:[{type:"null"},$edit]} |
.required += ["guidance_edit"]
`

// Translate a single unambiguous edit into the existing fully validated wire
// action. An incompatible supplemental edit is omitted without changing the
// primary actions, and the operator receives an explicit private note.
const ordinaryDispositionExtraction = `
def valid_edit: type=="object" and keys==["project","standing_guidance","type"] and
  .type=="record_standing_guidance" and (.project|type)=="string" and (.project|length)>0 and
  (.standing_guidance|type)=="object" and (.standing_guidance|keys)==["project_wide","supersedes","texts"] and
  (.standing_guidance.texts|type)=="array" and all(.standing_guidance.texts[];type=="string") and
  (.standing_guidance.supersedes|type)=="array" and all(.standing_guidance.supersedes[];type=="string") and
  (.standing_guidance.project_wide|type)=="boolean";
if has("guidance_edit") and (.text|type)=="string" and (.actions|type)=="array" then
  .guidance_edit as $edit | del(.guidance_edit) |
  if $edit == null then .
  elif ($edit|valid_edit|not) and (.actions|length)==0 then error("invalid standalone guidance edit")
  elif ($edit|valid_edit|not) then .text += "\nThe optional standing guidance edit was not saved because its target could not be matched unambiguously to the requested actions."
  elif (.actions|length)==0 then .actions = [$edit]
  elif (.actions|length)==1 and (.actions[0].type=="delegate" or .actions[0].type=="create_project") and .actions[0].project==$edit.project and (.actions[0].standing_guidance==null) then
    .actions[0].standing_guidance=$edit.standing_guidance
  else .text += "\nThe optional standing guidance edit was not saved because its target could not be matched unambiguously to the requested actions." end
else error("missing guidance disposition") end | `

func projectOrdinaryDisposition(ctx context.Context, jq string, schema string) (string, error) {
	cmd := exec.CommandContext(ctx, jq, "-c", "-e", ordinaryDispositionProjection)
	cmd.Stdin = strings.NewReader(schema)
	out, err := cmd.Output()
	return strings.TrimSuffix(strings.TrimSuffix(string(out), "\n"), "\r"), err
}
