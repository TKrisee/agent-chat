package codexruntime

import (
	"strconv"
	"strings"

	"agentchat/src/internal/runtimeapi"
)

func snapshotStaffingSchema(project string) string {
	schema := `{"type":"object","additionalProperties":false,"required":["text","actions","attachments"],"properties":{"text":{"type":"string"},"actions":{"type":"array","maxItems":64,"items":{"type":"object","additionalProperties":false,"required":["type","project","title","body","task","recipient"],"properties":{"type":{"type":"string","enum":["ACTION"]},"project":{"type":"string","enum":[PROJECT]},"title":{"type":"string","description":"Exact issue ID"},"body":{"type":"string","description":"Exact issue revision"},"task":{"type":"string","description":"Exact current worker ID"},"recipient":{"type":"string","description":"Exact registered replacement worker ID"}}}},"attachments":{"type":"array","maxItems":0,"items":{"type":"object","additionalProperties":false,"required":["path","name","media_type"],"properties":{"path":{"type":"string"},"name":{"type":"string"},"media_type":{"type":"string"}}}}}}`
	schema = strings.Replace(schema, "ACTION", runtimeapi.ReassignSnapshotRowAction, 1)
	return strings.Replace(schema, "PROJECT", strconv.Quote(project), 1)
}
