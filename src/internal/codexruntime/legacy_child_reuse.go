package codexruntime

import (
	"bytes"
	"context"
	"io"
	"os/exec"
	"time"
)

// IsLegacyChildReusePlanning inspects declarations only. It never opens or
// forwards their paths; the rejected batch is not replayed.
func (r *Runner) IsLegacyChildReusePlanning(ctx context.Context, payload []byte, project, worker string) bool {
	if len(payload) == 0 || len(payload) > 1<<20 || project == "" || worker == "" {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	const filter = `
def nonblank: type=="string" and (gsub("^\\s+|\\s+$";"")|length>0);
type=="object" and keys==["actions","attachments","text"] and (.text|type=="string") and
(.attachments|type=="array" and length==3) and all(.attachments[];type=="object" and keys==["media_type","name","path"] and (.path|nonblank) and (.name|nonblank) and (.media_type=="text/html" or .media_type=="text/markdown")) and
(.actions|type=="array" and length==3) and .actions[0].type=="accept_result" and .actions[1].type=="report" and .actions[2].type=="queue_work_item" and
all(.actions[]; type=="object" and ((keys-["type","project","title","body","recipient","task","reply_to","depends_on","model","category","model_reason","provider","effort","reuse_workspace_job"])==[]) and
([.type,.project,.title,.body,.recipient,(.task//""),(.reply_to//""),(.reuse_workspace_job//"")]|all(.[];type=="string")) and (.project=="" or .project==$project) and (.task//"")=="" and (.reply_to//"")=="" and ((.depends_on//[])==[]) and ((.model//"")=="") and ((.provider//"")=="") and ((.effort//"")=="") and
if .type=="accept_result" then (.recipient=="" or .recipient==$worker) and (.title|nonblank) and (.body|nonblank) and ((.reuse_workspace_job//"")=="") and ((.category//"")=="") and ((.model_reason//"")=="")
elif .type=="report" then (.recipient=="" or .recipient=="root" or .recipient==$worker) and (.title|nonblank) and (.body|nonblank) and ((.reuse_workspace_job//"")=="") and ((.category//"")=="") and ((.model_reason//"")=="")
else (.recipient|nonblank) and (.title|nonblank) and (.body|nonblank) and (.reuse_workspace_job|test("^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$")) and ((.category//"")|type=="string") and ((.model_reason//"")|type=="string") end)`
	cmd := exec.CommandContext(ctx, r.cfg.JQPath, "-e", "--arg", "project", project, "--arg", "worker", worker, filter)
	cmd.Stdin = bytes.NewReader(payload)
	cmd.Stdout = io.Discard
	cmd.Stderr = io.Discard
	return cmd.Run() == nil
}
