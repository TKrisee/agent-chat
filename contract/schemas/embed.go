package schemas

import "embed"

//go:embed Intake.json LeadTurn.json WorkerReport.json Answer.json OperatorChanges.json Tester.json Reviewer.json
var Files embed.FS
