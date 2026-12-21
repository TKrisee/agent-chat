package runner

import (
	"bufio"
	"io"
	"os/exec"
	"testing"
	"time"
)

func TestWorkerProcessGroupStopsChildHoldingStdout(t *testing.T) {
	// The descendant holds stdout after the leader exits, so EOF proves that
	// only killing the already-exited leader would have left work running.
	cmd := exec.Command("/bin/sh", "-c", "/bin/sleep 30 & printf 'ready\\n'")
	ownProcessGroup(cmd)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer cmd.Wait()
	defer stopProcess(cmd)
	reader := bufio.NewReader(stdout)
	line, err := reader.ReadString('\n')
	if err != nil || line != "ready\n" {
		t.Fatalf("worker startup: %q, %v", line, err)
	}
	stopProcess(cmd)
	done := make(chan error, 1)
	go func() { _, err := reader.ReadByte(); done <- err }()
	select {
	case err := <-done:
		if err != io.EOF {
			t.Fatalf("worker child stdout: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("worker child still holds stdout after group stop")
	}
}
