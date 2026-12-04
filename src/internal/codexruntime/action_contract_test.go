package codexruntime

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

func readContractRaw(t *testing.T, req runtimeapi.Request, raw string) (runtimeapi.Result, error) {
	t.Helper()
	dir := t.TempDir()
	for name, data := range map[string]string{"schema.json": newJobSchema(req), "result.json": raw} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	r := Runner{cfg: Config{JQPath: "jq", MaxOutputBytes: 1 << 20}}
	return r.readResult(context.Background(), dir, req)
}
