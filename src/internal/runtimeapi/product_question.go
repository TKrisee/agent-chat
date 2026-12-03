package runtimeapi

import (
	"reflect"
	"strings"
)

const ProductQuestionAction = "request_product_question"

func ProductQuestionAllowed(req Request) bool {
	return ScopedProjectDecisionAllowed(req) && req.ReferenceSelection
}

func ProductQuestionShape(a Action) bool {
	if a.Type != ProductQuestionAction || a.Project == "" || a.ReplyTo == "" ||
		strings.TrimSpace(a.Title) == "" || len(a.Title) > 250 ||
		strings.TrimSpace(a.Body) == "" || len(a.Body) > 4096 ||
		(a.Recipient != "" && a.Recipient != "operator") || len(a.ReferenceIDs) > 16 {
		return false
	}
	a.Type, a.Project, a.ReplyTo, a.Title, a.Body, a.Recipient = "", "", "", "", "", ""
	a.ReferenceIDs = nil
	a.ProductChoice = nil
	if len(a.DependsOn) == 0 {
		a.DependsOn = nil
	}
	return reflect.DeepEqual(a, Action{})
}
