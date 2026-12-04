package codexruntime

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"slices"
	"strings"

	"agentchat/src/internal/runtimeapi"
)

var standingGuidanceProjectID = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)

func standingGuidanceProjectsValid(projects *[]string) bool {
	if projects == nil {
		return true // Historical marked request, eligible only for a saved schema.
	}
	for i, project := range *projects {
		if !standingGuidanceProjectID.MatchString(project) || slices.Contains((*projects)[:i], project) {
			return false
		}
	}
	return true
}

func standingGuidanceOrigin(req runtimeapi.Request) (runtimeapi.Message, bool) {
	var origin runtimeapi.Message
	if !referenceIDPattern.MatchString(req.StandingGuidanceSource) || req.Role != "root" || req.AgentID != "root" ||
		req.Kind != "operator_message" || req.TaskID != "" || req.RootFileHandoffProject != "" ||
		req.LocalCandidateIntake || req.AllowOperatorResolveHold || req.BacklogPlan != nil ||
		!standingGuidanceProjectsValid(req.StandingGuidanceProjectIDs) {
		return origin, false
	}
	for _, message := range req.Context {
		if message.ID != req.StandingGuidanceSource {
			continue
		}
		if origin.ID != "" || message.Sender != "operator" || message.Role != "operator" ||
			strings.TrimSpace(message.Text) == "" || len(message.Attachments) != 0 {
			return runtimeapi.Message{}, false
		}
		origin = message
	}
	return origin, origin.ID != ""
}

func earlierStandingGuidancePrompt(req runtimeapi.Request) string {
	return fmt.Sprintf("\n\nUse standalone record_standing_guidance when the operator only asks to keep, correct or withdraw an enduring instruction. Set only project and standing_guidance; do not create or delegate work just to record guidance. If the operator separately asks for a real delegation, a normal delegate may instead include standing_guidance, otherwise set it to null. For either action, use only current authenticated operator message %q. Copy up to %d distinct exact excerpts, each contiguous in that message, with at most %d UTF-8 bytes total. Skip intervening one-off work and private context. Set supersedes to the exact offered IDs explicitly corrected or withdrawn (up to %d), or an empty list. A withdrawal has an empty texts list and at least one such ID. Recording standing guidance grants no permission, does not schedule another turn and does not change delivery requirements.", req.StandingGuidanceSource, runtimeapi.MaxStandingGuidanceExcerpts, runtimeapi.MaxStandingGuidanceBytes, runtimeapi.MaxStandingGuidanceExcerpts)
}

func standingGuidancePrompt(req runtimeapi.Request) string {
	offer := "Use standalone record_standing_guidance for an existing offered project only when the operator asks to keep, correct or withdraw an enduring instruction. It must include at least one exact instruction excerpt or one superseded instruction ID. A standalone guidance record does not dispatch work. When the operator asks for work, use the appropriate offered handoff action; do not substitute a guidance-only action."
	if req.StandingGuidanceProjectIDs != nil && len(*req.StandingGuidanceProjectIDs) == 0 {
		offer = "This turn offers no existing project for delegation or standalone guidance."
	}
	return fmt.Sprintf("\n\n%s For a new project, create_project already sends its body as the initial project-owner task. Put that task and any expressly project-wide guidance on the same create_project action, with an empty supersedes list. Do not emit a separate delegate or guidance action for that startup. An ordinary delegate for existing work can carry its guidance on that same action. Otherwise leave standing_guidance null. Set project_wide true only when the operator explicitly wants the instruction to endure across this project's work, rather than only within its current saved goal. A saved-goal instruction needs an existing offered saved scope. Copy up to %d distinct excerpts exactly, including their original punctuation and wording, from contiguous passages in the current authenticated operator message %q, with at most %d UTF-8 bytes total. Skip intervening one-off work and private context. Only when explicitly correcting or withdrawing, supply the exact offered supersedes IDs in the same scope (up to %d). A withdrawal has an empty texts list and at least one such ID. Recording standing guidance grants no permission, does not schedule another turn and does not change delivery requirements.", offer, runtimeapi.MaxStandingGuidanceExcerpts, req.StandingGuidanceSource, runtimeapi.MaxStandingGuidanceBytes, runtimeapi.MaxStandingGuidanceExcerpts)
}

func legacyStandingGuidancePrompt(req runtimeapi.Request) string {
	return fmt.Sprintf("\n\nFor a normal delegate only, standing_guidance is null unless the current authenticated operator message %q explicitly requests an enduring direction or correction for the existing saved project scope. Copy the minimum exact excerpts, each contiguous in that message. Use up to %d distinct excerpts and at most %d UTF-8 bytes in total. Skip intervening one-off work, private conversation and wording that merely requests a future action once. Leave supersedes empty unless the operator explicitly corrects or withdraws an exact existing offered guidance ID for this scope. For a withdrawal only, use an empty texts list and that exact ID. Never quote another message, infer persistence, or create a delegation merely to save guidance. This field grants no permission, does not schedule another turn and does not change delivery requirements.", req.StandingGuidanceSource, runtimeapi.MaxStandingGuidanceExcerpts, runtimeapi.MaxStandingGuidanceBytes)
}

const legacyStandingGuidanceProjection = `
.properties.actions.items |= (
  . as $shape | {anyOf: [
    ($shape | .properties.type.enum -= ["delegate"]),
    ($shape | .properties.type.enum = ["delegate"] |
      .properties.standing_guidance = {anyOf:[{type:"null"}, {
        type:"object",additionalProperties:false,required:["texts","supersedes"],properties:{
          texts:{type:"array",maxItems:4,items:{type:"string",minLength:1,maxLength:1024}},supersedes:{type:"string"}
        }
      }]} | .required += ["standing_guidance"])
  ]}
)
`

// Extract the annotation independently of the legacy action wire format.
// An unmarked journal continues through the original exact jq filter.
const legacyStandingGuidanceExtraction = `
if (.actions | type) == "array" and all(.actions[];
  if .type == "delegate" then
    has("standing_guidance") and (.standing_guidance == null or
      (.standing_guidance | type=="object" and keys==["supersedes","texts"] and
       (.texts|type)=="array" and all(.texts[];type=="string" and length>0) and (.supersedes|type)=="string"))
  else has("standing_guidance") | not end)
then
  (.actions | to_entries[] | select(.value.standing_guidance != null) |
    ["standing-guidance",(.key|tostring|@base64),((.value.standing_guidance.texts|map(@base64)|join(","))|@base64),
      (([.value.standing_guidance.supersedes | select(.!="")]|map(@base64)|join(","))|@base64),("false"|@base64)] | @tsv),
  (.actions |= map(del(.standing_guidance)) |
`

const earlierStandingGuidanceProjection = `
def guidance: {type:"object",additionalProperties:false,required:["texts","supersedes"],properties:{
  texts:{type:"array",maxItems:4,items:{type:"string",minLength:1,maxLength:1024}},
  supersedes:{type:"array",maxItems:4,items:{type:"string"}}
}};
.properties.actions.items |= (
  . as $shape | {anyOf: [
    ($shape | .properties.type.enum -= ["delegate"]),
    ($shape | .properties.type.enum = ["delegate"] |
      .properties.standing_guidance = {anyOf:[{type:"null"},guidance]} | .required += ["standing_guidance"]),
    {type:"object",additionalProperties:false,required:["type","project","standing_guidance"],properties:{
      type:{type:"string",enum:["record_standing_guidance"]},project:{type:"string",minLength:1},standing_guidance:guidance
    }}
  ]}
)
`

const earlierStandingGuidanceExtraction = `
def guidance_shape: type=="object" and keys==["supersedes","texts"] and
  (.texts|type)=="array" and all(.texts[];type=="string" and length>0) and
  (.supersedes|type)=="array" and all(.supersedes[];type=="string" and length>0);
if (.actions | type) == "array" and all(.actions[];
  if .type == "delegate" then
    has("standing_guidance") and (.standing_guidance == null or (.standing_guidance | guidance_shape))
  elif .type == "record_standing_guidance" then
    keys == ["project","standing_guidance","type"] and (.project|type)=="string" and (.standing_guidance|guidance_shape)
  else has("standing_guidance") | not end)
then
  (.actions | to_entries[] | select(.value.standing_guidance != null) |
    ["standing-guidance",(.key|tostring|@base64),((.value.standing_guidance.texts|map(@base64)|join(","))|@base64),
      ((.value.standing_guidance.supersedes|map(@base64)|join(","))|@base64),("false"|@base64)] | @tsv),
  (.actions |= map(del(.standing_guidance) | if .type == "record_standing_guidance" then . + {title:"",body:"",recipient:""} else . end) |
`

const priorProjectStandingGuidanceProjection = `
def guidance: {type:"object",additionalProperties:false,required:["texts","supersedes","project_wide"],properties:{
  texts:{type:"array",maxItems:4,items:{type:"string",minLength:1,maxLength:1024}},
  supersedes:{type:"array",maxItems:4,items:{type:"string"}},
  project_wide:{type:"boolean"}
}};
def annotated($shape; $type; $selection):
  $shape | .properties.type.enum = [$type] |
  .properties.standing_guidance = {anyOf:[{type:"null"},$selection]} | .required += ["standing_guidance"];
.properties.actions.items |= (
  . as $shape | {anyOf: [
    ($shape | .properties.type.enum -= ["delegate","create_project"]),
    annotated($shape; "delegate"; guidance),
    (if ($shape.properties.type.enum | index("create_project")) != null then
      annotated($shape; "create_project"; (guidance | .properties.project_wide.enum = [true] |
        .properties.texts.minItems = 1 | .properties.supersedes.maxItems = 0))
     else empty end),
    {type:"object",additionalProperties:false,required:["type","project","standing_guidance"],properties:{
      type:{type:"string",enum:["record_standing_guidance"]},project:{type:"string",minLength:1},standing_guidance:guidance
    }}
  ]}
)
`

const priorProjectStandingGuidanceExtraction = `
def guidance_shape: type=="object" and keys==["project_wide","supersedes","texts"] and
  (.texts|type)=="array" and all(.texts[];type=="string" and length>0) and
  (.supersedes|type)=="array" and all(.supersedes[];type=="string" and length>0) and (.project_wide|type)=="boolean";
if (.actions | type) == "array" and all(.actions[];
  if (.type == "delegate" or .type == "create_project") then
    has("standing_guidance") and (.standing_guidance == null or
      ((.standing_guidance | guidance_shape) and (.type != "create_project" or .standing_guidance.project_wide)))
  elif .type == "record_standing_guidance" then
    keys == ["project","standing_guidance","type"] and (.project|type)=="string" and (.standing_guidance|guidance_shape)
  else has("standing_guidance") | not end)
then
  (.actions | to_entries[] | select(.value.standing_guidance != null) |
    ["standing-guidance",(.key|tostring|@base64),((.value.standing_guidance.texts|map(@base64)|join(","))|@base64),
      ((.value.standing_guidance.supersedes|map(@base64)|join(","))|@base64),(.value.standing_guidance.project_wide|tostring|@base64)] | @tsv),
  (.actions |= map(del(.standing_guidance) | if .type == "record_standing_guidance" then . + {title:"",body:"",recipient:""} else . end) |
`

const standingGuidanceProjection = `
def guidance: {type:"object",additionalProperties:false,required:["texts","supersedes","project_wide"],properties:{
  texts:{type:"array",maxItems:4,items:{type:"string",minLength:1,maxLength:1024}},
  supersedes:{type:"array",maxItems:4,items:{type:"string"}},
  project_wide:{type:"boolean"}
}};
def annotated($shape; $type; $selection):
  $shape | .properties.type.enum = [$type] |
  .properties.standing_guidance = {anyOf:[{type:"null"},$selection]} | .required += ["standing_guidance"];
.properties.actions |= (
  . as $actions | .items as $shape | $ARGS.positional as $projects |
  ($actions | .items = {anyOf:[
    ($shape | .properties.type.enum -= (["create_project"] +
      (if ($projects|length)==0 then ["delegate","delegate_decision","fast_delegate"] else [] end)) |
      select(.properties.type.enum|length>0)),
    (if ($projects|length)>0 then
      annotated($shape; "delegate"; guidance) | .properties.project.enum = $projects | .properties.standing_guidance = guidance
     else empty end),
    (if ($shape.properties.type.enum | index("create_project")) != null then
      annotated($shape; "create_project"; (guidance | .properties.project_wide.enum = [true] |
        .properties.texts.minItems = 1 | .properties.supersedes.maxItems = 0))
     else empty end)
  ]}) as $work |
  if ($projects|length)==0 then $work else
    {anyOf:[$work, {type:"array",minItems:1,maxItems:1,items:{
      type:"object",additionalProperties:false,required:["type","project","standing_guidance"],properties:{
        type:{type:"string",enum:["record_standing_guidance"]},project:{type:"string",enum:$projects},standing_guidance:{anyOf:[
          (guidance | .properties.texts.minItems = 1 | .properties.supersedes.items.minLength = 1),
          (guidance | .properties.supersedes.minItems = 1 | .properties.supersedes.items.minLength = 1)
        ]}
      }
    }}]}
  end
)
`

const standingGuidanceExtraction = `
def guidance_shape: type=="object" and keys==["project_wide","supersedes","texts"] and
  (.texts|type)=="array" and all(.texts[];type=="string" and length>0) and
  (.supersedes|type)=="array" and all(.supersedes[];type=="string" and length>0) and (.project_wide|type)=="boolean";
if (.actions | type) == "array" and all(.actions[];
  if (.type == "delegate" or .type == "create_project") then
    true
  elif .type == "record_standing_guidance" then
    keys == ["project","standing_guidance","type"] and (.project|type)=="string" and (.standing_guidance|guidance_shape)
  else has("standing_guidance") | not end)
then
  (.actions | to_entries[] | select(.value.standing_guidance != null) |
    if (.value.standing_guidance | guidance_shape) then
      ["standing-guidance",(.key|tostring|@base64),((.value.standing_guidance.texts|map(@base64)|join(","))|@base64),
        ((.value.standing_guidance.supersedes|map(@base64)|join(","))|@base64),(.value.standing_guidance.project_wide|tostring|@base64)]
    else ["standing-guidance-omitted",(.key|tostring|@base64)] end | @tsv),
  (.actions |= map(del(.standing_guidance) | if .type == "record_standing_guidance" then . + {title:"",body:"",recipient:""} else . end) |
`

const standingGuidanceOmittedReceipt = "The optional standing guidance did not match the authorized source or scope and was not saved."

// Reconstruct only the immediately preceding pinned-roster schema. Matching is
// exact and uses the same request and roster; result validation is unchanged.
func previousPinnedStandingGuidanceSchema(ctx context.Context, jq string, req runtimeapi.Request) (string, error) {
	const current = `standing_guidance:{anyOf:[
          (guidance | .properties.texts.minItems = 1 | .properties.supersedes.items.minLength = 1),
          (guidance | .properties.supersedes.minItems = 1 | .properties.supersedes.items.minLength = 1)
        ]}`
	if req.StandingGuidanceProjectIDs == nil || strings.Count(standingGuidanceProjection, current) != 1 {
		return "", errors.New("invalid previous pinned guidance projection")
	}
	projection := strings.Replace(standingGuidanceProjection, current, "standing_guidance:guidance", 1)
	args := append([]string{"-c", "-e", "--args", projection}, (*req.StandingGuidanceProjectIDs)...)
	cmd := exec.CommandContext(ctx, jq, args...)
	cmd.Stdin = strings.NewReader(newJobSchema(req))
	output, err := cmd.Output()
	return strings.TrimSuffix(strings.TrimSuffix(string(output), "\n"), "\r"), err
}

type standingGuidanceDialect int

const (
	currentStandingGuidance standingGuidanceDialect = iota
	legacyStandingGuidance
	earlierStandingGuidance
)

func legacyStandingGuidanceSchema(ctx context.Context, jq string, req runtimeapi.Request) (string, error) {
	return projectPriorStandingGuidanceSchema(ctx, jq, req, legacyStandingGuidanceProjection)
}

func projectPriorStandingGuidanceSchema(ctx context.Context, jq string, req runtimeapi.Request, projection string) (string, error) {
	cmd := exec.CommandContext(ctx, jq, "-c", "-e", projection)
	cmd.Stdin = strings.NewReader(newJobSchema(req))
	output, err := cmd.Output()
	return strings.TrimSuffix(strings.TrimSuffix(string(output), "\n"), "\r"), err
}

func validStandingGuidance(req runtimeapi.Request, selection runtimeapi.StandingGuidanceSelection) bool {
	origin, ok := standingGuidanceOrigin(req)
	if !ok || len(selection.Texts) > runtimeapi.MaxStandingGuidanceExcerpts || len(selection.Supersedes) > runtimeapi.MaxStandingGuidanceExcerpts {
		return false
	}
	replaced := make(map[string]bool, len(selection.Supersedes))
	for _, id := range selection.Supersedes {
		if !referenceIDPattern.MatchString(id) || replaced[id] {
			return false
		}
		replaced[id] = true
	}
	if len(selection.Texts) == 0 {
		return len(selection.Supersedes) != 0
	}
	total := 0
	seen := make(map[string]bool, len(selection.Texts))
	for _, excerpt := range selection.Texts {
		total += len(excerpt)
		if total > runtimeapi.MaxStandingGuidanceBytes || seen[excerpt] || strings.TrimSpace(excerpt) == "" || !strings.Contains(origin.Text, excerpt) {
			return false
		}
		seen[excerpt] = true
	}
	return true
}
