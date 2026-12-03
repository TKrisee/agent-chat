//go:build codexruntime && !darwin && !linux

package service

import (
	"context"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

// The Unix native fixture uses a POSIX shell script. Exercise the same
// claimed service actions through the portable runner on other platforms.
func runDecisionAssignmentFixture(t *testing.T, f fastHandoffE2E, j job, result runtimeapi.Result) {
	t.Helper()
	runner := fastHandoffTestRunner(func(ctx context.Context, _ runtimeapi.Request) (runtimeapi.Result, error) {
		if err := runtimeapi.StartThroughGate(ctx, func() error { return nil }); err != nil {
			return runtimeapi.Result{}, err
		}
		runtimeapi.NotifyStart(ctx)
		return result, nil
	})
	if err := f.s.runJob(context.Background(), runner, j); err != nil {
		t.Fatal(err)
	}
}
