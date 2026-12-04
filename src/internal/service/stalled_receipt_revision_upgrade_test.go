package service

import (
	"strings"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

func TestLegacyUnsupportedStalledDispositionAcceptsOnlyAnOptionalDisplayTitle(t *testing.T) {
	const project = "fixture"
	valid := runtimeapi.Action{
		Type: "hold_task", Project: project, Title: "Defer fixture child receipt",
		Body: "The fallback ID remains inconsistent after a reload.",
	}
	for _, test := range []struct {
		name   string
		mutate func(*runtimeapi.Action)
		want   bool
	}{
		{name: "verified shape with title", want: true},
		{name: "earlier empty title", mutate: func(a *runtimeapi.Action) { a.Title = "" }, want: true},
		{name: "oversized title", mutate: func(a *runtimeapi.Action) { a.Title = strings.Repeat("x", 251) }},
		{name: "title control characters", mutate: func(a *runtimeapi.Action) { a.Title = "Deferred\nreceipt" }},
		{name: "approval request", mutate: func(a *runtimeapi.Action) { a.Type = "request_approval" }},
		{name: "built-in explicit deferral", mutate: func(a *runtimeapi.Action) { a.Type = "report_progress" }},
		{name: "foreign project", mutate: func(a *runtimeapi.Action) { a.Project = "foreign" }},
		{name: "foreign route", mutate: func(a *runtimeapi.Action) { a.Recipient = "root" }},
		{name: "worker selection", mutate: func(a *runtimeapi.Action) { a.ReuseWorkspaceJob = "arbitrary-work" }},
		{name: "approvals or dependencies", mutate: func(a *runtimeapi.Action) { a.DependsOn = []string{"other"} }},
	} {
		t.Run(test.name, func(t *testing.T) {
			action := valid
			if test.mutate != nil {
				test.mutate(&action)
			}
			result := runtimeapi.Result{Actions: []runtimeapi.Action{action}, Attachments: []runtimeapi.Attachment{}}
			if got := legacyUnsupportedStalledDisposition(project, result); got != test.want {
				t.Fatalf("unexpected historical proof decision: %v", got)
			}
		})
	}
}
