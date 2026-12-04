package service

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"mime"
	"reflect"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"agentchat/src/internal/runtimeapi"
)

var errStalledReceiptScopeChanged = workItemPlanning("the backlog receipt scope changed before disposition")
var errStalledReceiptDeferred = workItemPlanning("the project owner deferred the backlog receipt assessment")

const stalledReceiptContentRecovery = "Private reassessment with newly available original file contents. Give the current PO disposition only. Keep the report private. If evidence remains insufficient, explicitly defer and give the exact reason. Do not send progress or files to Root."
const stalledReceiptFileBytes = 4 << 10
const stalledReceiptTotalBytes = 12 << 10

// The ordinary PO carrier already quotes and verifies text/plain and Markdown.
// Add bounded structured text only for linked originals of this worker receipt.
func stalledReceiptInlineText(tx *sql.Tx, receipt, attachment string, limit int) (*runtimeapi.AttachmentText, error) {
	var media string
	var content []byte
	err := tx.QueryRow(`SELECT a.media_type,a.content FROM attachments a
	 JOIN message_attachments linked ON linked.attachment_id=a.id AND linked.message_id=a.message_id
	 WHERE a.message_id=? AND a.id=? AND length(a.content) BETWEEN 1 AND ?`,
		receipt, attachment, limit).Scan(&media, &content)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil || !readableStalledReceiptContent(media, content) {
		return nil, err
	}
	sum := sha256.Sum256(content)
	return &runtimeapi.AttachmentText{SHA256: hex.EncodeToString(sum[:]), Text: string(content)}, nil
}

func projectStalledReceiptContent(tx *sql.Tx, req *runtimeapi.Request, scope backlogMilestoneScope, apply bool) (bool, error) {
	remaining := stalledReceiptTotalBytes
	var added bool
	for i := range req.Context {
		message := &req.Context[i]
		if message.ID != scope.receipt || message.Role != "worker" {
			continue
		}
		for j := range message.Attachments {
			ref := &message.Attachments[j]
			if remaining == 0 || ref.InlineText != nil ||
				!slices.ContainsFunc(scope.files, func(file backlogMilestoneFile) bool { return file.id == ref.ID }) {
				continue
			}
			evidence, err := stalledReceiptInlineText(tx, scope.receipt, ref.ID, min(stalledReceiptFileBytes, remaining))
			if err != nil {
				return false, err
			}
			if evidence != nil {
				added = true
				remaining -= len(evidence.Text)
				if apply {
					ref.InlineText = evidence
				}
			}
		}
	}
	return added, nil
}

func readableStalledReceiptContent(media string, content []byte) bool {
	kind, params, err := mime.ParseMediaType(media)
	if err != nil || !utf8.Valid(content) {
		return false
	}
	if charset := params["charset"]; charset != "" && !strings.EqualFold(charset, "utf-8") {
		return false
	}
	if !structuredStalledReceiptMedia(kind) {
		return false
	}
	for _, r := range string(content) {
		if r != '\t' && r != '\r' && r != '\n' && (unicode.IsControl(r) || unicode.Is(unicode.Cf, r)) {
			return false
		}
	}
	return true
}

// An actual lack of acceptance must never trigger the normal saved assignment
// follow-up. No other action or routing fields can travel through this case.
func stalledReceiptProgressOnly(j job, result runtimeapi.Result) bool {
	if len(result.Attachments) != 0 || len(result.Actions) != 1 {
		return false
	}
	a := result.Actions[0]
	if a.Type != "report_progress" || strings.TrimSpace(a.Body) == "" ||
		(a.Project != "" && a.Project != j.Project) || (a.Recipient != "" && a.Recipient != root) {
		return false
	}
	a.Type, a.Project, a.Recipient, a.Title, a.Body = "", "", "", "", ""
	if len(a.DependsOn) == 0 {
		a.DependsOn = nil
	}
	if len(a.ReferenceIDs) == 0 {
		a.ReferenceIDs = nil
	}
	return reflect.DeepEqual(a, runtimeapi.Action{})
}

func stalledReceiptDeferral(j job, result runtimeapi.Result) bool {
	return stalledReceiptProgressOnly(j, result) ||
		len(result.Attachments) == 0 && len(result.Actions) == 0 && strings.TrimSpace(result.Text) != ""
}

func structuredStalledReceiptMedia(kind string) bool {
	return kind == "text/csv" || kind == "text/tab-separated-values" || kind == "application/json"
}

func protectedStalledReceiptProse(req runtimeapi.Request, receipt string) bool {
	if strings.HasPrefix(req.Instructions, stalledReceiptContentRecovery) {
		return true
	}
	for _, message := range req.Context {
		if message.ID != receipt {
			continue
		}
		for _, ref := range message.Attachments {
			if ref.InlineText != nil {
				kind, _, err := mime.ParseMediaType(ref.MediaType)
				if err == nil && structuredStalledReceiptMedia(kind) {
					return true
				}
			}
		}
	}
	return false
}
