package codexruntime

import (
	"context"
	"fmt"
	"os/exec"
	"strings"

	"agentchat/src/internal/runtimeapi"
)

func standingGuidanceOrigin(req runtimeapi.Request) (runtimeapi.Message, bool) {
	var origin runtimeapi.Message
	if !referenceIDPattern.MatchString(req.StandingGuidanceSource) || req.Role != "root" || req.AgentID != "root" ||
		req.Kind != "operator_message" || req.TaskID != "" || req.RootFileHandoffProject != "" ||
		req.LocalCandidateIntake || req.AllowOperatorResolveHold || req.BacklogPlan != nil {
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

func standingGuidancePrompt(req runtimeapi.Request) string {
	return fmt.Sprintf("\n\nUse standalone record_standing_guidance when the operator only asks to keep, correct or withdraw an enduring instruction. Set only project and standing_guidance; do not create or delegate work just to record guidance. If the operator separately asks for a real delegation, a normal delegate may instead include standing_guidance, otherwise set it to null. For either action, use only current authenticated operator message %q. Copy up to %d distinct exact excerpts, each contiguous in that message, with at most %d UTF-8 bytes total. Skip intervening one-off work and private context. Set supersedes to the exact offered IDs explicitly corrected or withdrawn (up to %d), or an empty list. A withdrawal has an empty texts list and at least one such ID. Recording standing guidance grants no permission, does not schedule another turn and does not change delivery requirements.", req.StandingGuidanceSource, runtimeapi.MaxStandingGuidanceExcerpts, runtimeapi.MaxStandingGuidanceBytes, runtimeapi.MaxStandingGuidanceExcerpts)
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
      (([.value.standing_guidance.supersedes | select(.!="")]|map(@base64)|join(","))|@base64)] | @tsv),
  (.actions |= map(del(.standing_guidance)) |
`

const standingGuidanceProjection = `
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

const standingGuidanceExtraction = `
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
      ((.value.standing_guidance.supersedes|map(@base64)|join(","))|@base64)] | @tsv),
  (.actions |= map(del(.standing_guidance) | if .type == "record_standing_guidance" then . + {title:"",body:"",recipient:""} else . end) |
`

func legacyStandingGuidanceSchema(ctx context.Context, jq string, req runtimeapi.Request) (string, error) {
	cmd := exec.CommandContext(ctx, jq, "-c", "-e", legacyStandingGuidanceProjection)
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
