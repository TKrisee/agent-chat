package runtimeapi

const (
	ForwardWorkerQuestionAction = "forward_worker_question"
	RelayWorkerAnswerAction     = "relay_worker_answer"
	RootWorkerQuestionKind      = "root_worker_question"
	POWorkerAnswerKind          = "po_worker_answer_relay"
	WorkerQuestionAnswerKind    = "worker_question_answer"
)

func WorkerQuestionForwardAllowed(req Request) bool {
	if req.IsolatedDirectAssignment || req.IndependentReviewIsolation || req.IndependentPOContinuationIsolation ||
		req.IndependentParentOutcome || req.BlockedParentReceiptReview || req.ChildReceiptOnly || req.ChildHoldReview ||
		req.ParentHoldProgressReview || req.ReportOnly || req.PlanRetirementOnly || len(req.ReviewBatch) != 0 {
		return false
	}
	return (req.Role == "po" && req.Kind == "review") ||
		(req.Role == "root" && req.Kind == RootWorkerQuestionKind)
}

func WorkerQuestionConversation(kind string) bool {
	return kind == RootWorkerQuestionKind || kind == POWorkerAnswerKind || kind == WorkerQuestionAnswerKind
}

func WorkerQuestionActionAllowed(req Request, action string) bool {
	switch action {
	case ForwardWorkerQuestionAction:
		return WorkerQuestionForwardAllowed(req)
	case RelayWorkerAnswerAction:
		return req.Role == "po" && req.Kind == POWorkerAnswerKind
	default:
		return false
	}
}
