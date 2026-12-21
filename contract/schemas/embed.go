package schemas

import "embed"

//go:embed Intake.json LeadTurn.json WorkerReport.json Learning.json LiveCorrection.json Consult.json
var Files embed.FS
