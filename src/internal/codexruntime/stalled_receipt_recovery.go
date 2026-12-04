package codexruntime

import (
	"strings"

	"agentchat/src/internal/runtimeapi"
)

func recoveredStalledReceiptReview(req runtimeapi.Request) bool {
	kind := req.StalledReceiptRecovery
	return (kind == runtimeapi.StalledReceiptRecoveryStandard || kind == runtimeapi.StalledReceiptRecoveryPrivate) &&
		req.Kind == "review" && req.Role == "po" && req.IndependentReviewIsolation &&
		req.ProjectID != "" && req.TaskID != "" && req.Scratch == "" &&
		!req.BlockedParentReceiptReview && !req.ReceiptEvidenceReassessment &&
		len(req.ReceiptEvidenceFiles) == 0 && len(req.ReviewBatch) == 0
}

const recoveredStalledReceiptProjection = `
.properties.attachments.maxItems = 0 |
.properties.actions.maxItems = 2 |
if $private == "yes" then
  .properties.actions.items |= (
    . as $shape | {anyOf:[
      ($shape | .properties.type.enum = ["accept_result"] | .properties.recipient = {type:"string",enum:[""]}),
      ($shape | .properties.type.enum = ["report"] | .properties.recipient = {type:"string",enum:[""]})
    ]}
  )
else . end
`

func recoveredStalledReceiptResultAllowed(req runtimeapi.Request, result runtimeapi.Result) bool {
	if len(result.Attachments) != 0 {
		return false
	}
	switch len(result.Actions) {
	case 0:
		return strings.TrimSpace(result.Text) != ""
	case 1:
		action := result.Actions[0]
		return action.Type == "accept_result" && (req.StalledReceiptRecovery != runtimeapi.StalledReceiptRecoveryPrivate || action.Recipient == "") ||
			receiptRevisionOffered(req) && runtimeapi.ReceiptRevisionActionValid(action, req.ProjectID)
	case 2:
		first, second := result.Actions[0], result.Actions[1]
		if first.Type != "accept_result" {
			return false
		}
		if req.StalledReceiptRecovery == runtimeapi.StalledReceiptRecoveryPrivate {
			return first.Recipient == "" && second.Type == "report" && second.Recipient == ""
		}
		return second.Type == "report" || second.Type == "report_progress"
	default:
		return false
	}
}
