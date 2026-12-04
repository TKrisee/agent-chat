package codexruntime

import (
	"strings"

	"agentchat/src/internal/runtimeapi"
)

func receiptRevisionOffered(req runtimeapi.Request) bool {
	offer := req.ReceiptRevision
	if offer == nil || req.Kind != "review" || req.Role != "po" || !req.IndependentReviewIsolation ||
		req.ProjectID == "" || req.TaskID == "" || req.ReceiptEvidenceReassessment || req.Scratch != "" ||
		len(req.ReviewBatch) != 0 || !referenceIDPattern.MatchString(offer.ReceiptID) ||
		strings.TrimSpace(offer.WorkerID) == "" || offer.WorkerID == req.AgentID || strings.TrimSpace(offer.IssueID) == "" {
		return false
	}
	var matches int
	for _, message := range req.Context {
		if message.ID == offer.ReceiptID {
			if message.Role != "worker" || message.Sender != offer.WorkerID {
				return false
			}
			matches++
		}
	}
	return matches == 1
}

const poReceiptRevisionProjection = `
.properties.actions |= {anyOf: [
  .,
  {type:"array",minItems:1,maxItems:1,items:{
    type:"object",additionalProperties:false,required:["type","body"],
    properties:{type:{type:"string",enum:["request_receipt_revision"]},body:{type:"string",minLength:1,maxLength:4096}}
  }}
]}
`

const receiptRevisionExtraction = `
if any(.actions[]?; .type == "request_receipt_revision") then
  if (.actions|length)==1 and (.attachments|type)=="array" and (.attachments|length)==0 and
    (.actions[0] | type=="object" and keys==["body","type"] and (.body|type)=="string")
  then .actions[0] += {project:$receipt_revision_project,title:"",recipient:""}
  else error("invalid receipt revision action") end
else . end |
`

func scopedStalledReceiptDecision(req runtimeapi.Request) bool {
	return req.StalledReceiptDecision && receiptRevisionOffered(req)
}
