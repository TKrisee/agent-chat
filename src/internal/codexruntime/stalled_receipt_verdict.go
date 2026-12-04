package codexruntime

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"os/exec"
	"slices"
	"strings"

	"agentchat/src/internal/runtimeapi"
)

const stalledReceiptVerdictSchema = `{
  "type":"object","additionalProperties":false,"required":["receipt_decision"],
  "properties":{"receipt_decision":{"description":"Give exactly one disposition for the current original receipt. Accept work that already satisfies its criteria. Defer when evidence is insufficient. Revise only when observed and required are genuinely different.", "anyOf":[
    {"type":"object","additionalProperties":false,"required":["verdict","basis","report"],"properties":{
      "verdict":{"type":"string","enum":["accept"]},
      "basis":{"type":"string","minLength":1,"maxLength":4096,"description":"What the supplied original evidence verifies."},
      "report":{"type":"string","enum":["private","root"],"description":"Keep the accepted result private, or explicitly share the accepted report when the supplied offer permits it."}
    }},
    {"type":"object","additionalProperties":false,"required":["verdict","reason"],"properties":{
      "verdict":{"type":"string","enum":["defer"]},
      "reason":{"type":"string","minLength":1,"maxLength":4096,"description":"The exact missing evidence or prerequisite. This starts no work."}
    }},
    {"type":"object","additionalProperties":false,"required":["verdict","observed","required","body","expected_result"],"properties":{
      "verdict":{"type":"string","enum":["revise"]},
      "observed":{"type":"string","minLength":1,"maxLength":4096,"description":"What is actually present or observed in the supplied worker receipt."},
      "required":{"type":"string","minLength":1,"maxLength":4096,"description":"The different required state that the present result does not meet."},
      "body":{"type":"string","minLength":1,"maxLength":4096,"description":"The concrete change needed on the same assigned deliverable."},
      "expected_result":{"type":"string","minLength":1,"maxLength":4096,"description":"One observable corrected result or verification to return."}
    }}
  ]}}
}`

const stalledReceiptMetadataVerdict = `,
    {"type":"object","additionalProperties":false,"required":["verdict","file","fact"],"properties":{
      "verdict":{"type":"string","enum":["verify_file_fact"]},
      "file":{"type":"string","enum":OFFERED_FILE_IDS},
      "fact":{"type":"string","enum":["identity","name","size","sha256"],"description":"One exact metadata fact about the original attachment, not its contents."}
    }}`

func stalledReceiptDecisionSchema(req runtimeapi.Request) string {
	if req.StalledReceiptRecovery == runtimeapi.StalledReceiptRecoveryPrivate {
		return strings.Replace(stalledReceiptVerdictSchema, `"enum":["private","root"]`, `"enum":["private"]`, 1)
	}
	if len(req.ReceiptEvidenceFiles) > 0 {
		ids, _ := json.Marshal(req.ReceiptEvidenceFiles) // []string is always serializable
		metadata := strings.Replace(stalledReceiptMetadataVerdict, "OFFERED_FILE_IDS", string(ids), 1)
		return strings.Replace(stalledReceiptVerdictSchema, "\n  ]}}", metadata+"\n  ]}}", 1)
	}
	return stalledReceiptVerdictSchema
}

const extractStalledReceiptVerdict = `
def exact($names): type=="object" and (keys)==($names|sort);
def optional_string($key): (has($key)|not) or (.[$key]|type)=="string";
if exact(["receipt_decision"]) and (.receipt_decision|type)=="object" then
  .receipt_decision as $decision | $decision |
  if exact(["verdict","basis","report"]) and .verdict=="accept" and (.basis|type)=="string" and
     (.report=="private" or ($root_report=="yes" and .report=="root")) then
    ["accept",(.basis|@base64),(.report|@base64)] | @tsv
  elif exact(["verdict","reason"]) and .verdict=="defer" and (.reason|type)=="string" then
    ["defer",(.reason|@base64)] | @tsv
  elif exact(["verdict","file","fact"]) and .verdict=="verify_file_fact" and (.file|type)=="string" and (.fact|type)=="string" then
    ["verify_file_fact",(.file|@base64),(.fact|@base64)] | @tsv
  elif .verdict=="revise" and (keys - ["verdict","observed","required","body","expected_result"] | length)==0 and
    all(["observed","required","body","expected_result"][]; . as $key | $decision | optional_string($key)) then
    ["revise",((.observed // "")|@base64),((.required // "")|@base64),
      ((.body // "")|@base64),((.expected_result // "")|@base64)] | @tsv
  else error("invalid receipt verdict") end
else error("invalid receipt disposition envelope") end
`

func (r *Runner) readStalledReceiptDecision(ctx context.Context, req runtimeapi.Request, file string) (runtimeapi.Result, error) {
	var result runtimeapi.Result
	rootReport := "yes"
	if req.StalledReceiptRecovery == runtimeapi.StalledReceiptRecoveryPrivate {
		rootReport = "no"
	}
	cmd := exec.CommandContext(ctx, r.cfg.JQPath, "-re", "--arg", "root_report", rootReport, extractStalledReceiptVerdict, file)
	output := &limitedBuffer{max: r.cfg.MaxOutputBytes*4 + 1024}
	cmd.Stdout = output
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return result, ctx.Err()
		}
		return result, errResultShape
	}
	fields := strings.Split(strings.TrimRight(output.b.String(), "\r\n"), "\t")
	for i := 1; i < len(fields); i++ {
		value, err := base64.StdEncoding.DecodeString(fields[i])
		if err != nil {
			return result, errResultShape
		}
		fields[i] = string(value)
	}
	switch {
	case len(fields) == 3 && fields[0] == "accept":
		if strings.TrimSpace(fields[1]) == "" {
			return result, nil
		}
		recipient := ""
		if fields[2] == "root" {
			recipient = "root"
		}
		result.Actions = []runtimeapi.Action{
			{Type: "accept_result", Project: req.ProjectID},
			{Type: "report", Project: req.ProjectID, Recipient: recipient, Body: fields[1]},
		}
	case len(fields) == 2 && fields[0] == "defer":
		result.Text = fields[1]
	case len(fields) == 3 && fields[0] == "verify_file_fact":
		if rootReport != "yes" || !slices.Contains(req.ReceiptEvidenceFiles, fields[1]) || !runtimeapi.ReceiptEvidenceFactAllowed(fields[2]) {
			return runtimeapi.Result{}, errRoleAction
		}
		result.Actions = []runtimeapi.Action{{
			Type: runtimeapi.RequestReceiptEvidenceAction, Project: req.ProjectID,
			ReplyTo: req.ReceiptRevision.ReceiptID, ReferenceIDs: []string{fields[1]}, Body: fields[2],
		}}
	case len(fields) == 5 && fields[0] == "revise":
		result.Actions = []runtimeapi.Action{{
			Type: runtimeapi.RequestReceiptRevisionAction, Project: req.ProjectID,
			ReceiptRevisionObserved: fields[1], ReceiptRevisionRequired: fields[2],
			Body: fields[3], ReceiptRevisionExpectedResult: fields[4],
		}}
	default:
		return runtimeapi.Result{}, errResultShape
	}
	return result, nil
}
