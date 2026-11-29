package codexruntime

import (
	"bytes"
	"context"
	"encoding/base64"
	"io"
	"os/exec"
	"strings"
	"time"
)

// IsLegacyApprovedProgress proves only the pre-apply approval callback shape.
func (r *Runner) LegacyApprovedProgress(ctx context.Context, payload []byte, project string) (string, string, bool) {
	if len(payload) == 0 || len(payload) > 1<<20 || project == "" {
		return "", "", false
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	const filter = `
def nonblank: type=="string" and (gsub("^\\s+|\\s+$";"")|length>0);
type=="object" and keys==["actions","attachments","text"] and (.text|type=="string") and .attachments==[] and
(.actions|type=="array" and length==2) and .actions[0].type=="queue_work_item" and .actions[1].type=="report_progress" and
all(.actions[]; type=="object" and ((keys-["type","project","title","body","recipient","task","reply_to","depends_on","model","category","model_reason","provider","effort","reuse_workspace_job"])==[]) and ([.type,.project,.title,.body,.recipient,(.task//""),(.reply_to//"")]|all(.[];type=="string")) and (.project=="" or .project==$project) and (.task//"")=="" and (.reply_to//"")=="" and (.body|nonblank) and ((.model//"")=="") and ((.provider//"")=="") and ((.effort//"")=="") and ((.model_reason//"")=="") and
if .type=="queue_work_item" then (.title|nonblank) and (.recipient|nonblank) and ((.depends_on//[])|type=="array" and length<=24 and all(.[];nonblank)) and ((.category//"") as $c | ["","reasoning","implementation","precise_edits","research","routine_checks"]|index($c)!=null) and ((.reuse_workspace_job//"")|type=="string" and test("^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$"))
else .title=="" and (.recipient=="" or .recipient=="root") and ((.depends_on//[])==[]) and ((.category//"")=="") and ((.reuse_workspace_job//"")=="") end)`
	cmd := exec.CommandContext(ctx, r.cfg.JQPath, "-r", "-e", "--arg", "project", project, `if (`+filter+`) then [(.actions[0].recipient|@base64),(.actions[0].reuse_workspace_job|@base64)]|@tsv else empty end`)
	cmd.Stdin = bytes.NewReader(payload)
	cmd.Stderr = io.Discard
	output, err := cmd.Output()
	if err != nil {
		return "", "", false
	}
	parts := strings.Split(strings.TrimSpace(string(output)), "\t")
	if len(parts) != 2 {
		return "", "", false
	}
	a, e := base64.StdEncoding.DecodeString(parts[0])
	if e != nil {
		return "", "", false
	}
	b, e := base64.StdEncoding.DecodeString(parts[1])
	if e != nil {
		return "", "", false
	}
	return string(a), string(b), true
}
