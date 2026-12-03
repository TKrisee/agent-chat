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
