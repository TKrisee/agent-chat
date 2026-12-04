package runtimeapi

import (
	"reflect"
	"strings"
)

const RequestProductChoiceAction = "request_product_choice"
const RootProductChoiceAnswerKind = "root_product_choice_answer"

type ProductChoiceOption struct {
	ID    string `json:"id"`
	Label string `json:"label"`
}

type ProductChoice struct {
	Mode          string                `json:"mode"`
	Options       []ProductChoiceOption `json:"options"`
	MinSelections int                   `json:"min_selections"`
	MaxSelections int                   `json:"max_selections"`
	SelectedIDs   []string              `json:"selected_ids,omitempty"`
}

func RootProductChoiceShape(a Action) bool {
	if a.Type != RequestProductChoiceAction || a.ProductChoice == nil ||
		strings.TrimSpace(a.Title) == "" || strings.TrimSpace(a.Body) == "" {
		return false
	}
	a.Type, a.Project, a.Title, a.Body, a.ProductChoice = "", "", "", "", nil
	if len(a.DependsOn) == 0 {
		a.DependsOn = nil
	}
	if len(a.ReferenceIDs) == 0 {
		a.ReferenceIDs = nil
	}
	return reflect.DeepEqual(a, Action{})
}

func ProjectReportChoiceShape(a Action, project string) bool {
	return project != "" && (a.Project == "" || a.Project == project) &&
		RootProductChoiceShape(a) && a.ProductChoice.Mode == "single" &&
		ValidActionProductChoice(a.ProductChoice)
}

const AcceptedReportFeedbackKind = "po_accepted_report_feedback"
const AcceptedReportFeedbackAnswerKind = "po_accepted_report_feedback_answer"

func IsAcceptedReportFeedback(kind string) bool {
	return kind == AcceptedReportFeedbackKind || kind == AcceptedReportFeedbackAnswerKind
}

func AcceptedReportFeedbackChoiceShape(a Action) bool {
	if len(a.ReferenceIDs) == 0 || len(a.ReferenceIDs) > 32 {
		return false
	}
	a.ReferenceIDs = nil
	return RootProductChoiceShape(a)
}
