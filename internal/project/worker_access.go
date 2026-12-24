package project

func normalWorkerAccess(role string, writable bool, scope turnScope) bool {
	return writable && (role == "worker" || role == "narrow") &&
		!scope.ReplyOnly && !scope.AttachmentOnly
}
