package checks

import (
	"context"
	"os"
	"os/exec"
	"syscall"
	"testing"
	"time"
)

func TestProcessSupervisor(t *testing.T) {
	cases := []struct {
		name, command     string
		timeout           time.Duration
		code              int
		timedOut, limited bool
	}{
		{"success", "printf success", time.Second, 0, false, false},
		{"exit status", "exit 7", time.Second, 7, false, false},
		{"timeout", "sleep 10 & wait", 40 * time.Millisecond, -1, true, false},
		{"output cap", "/bin/dd if=/dev/zero bs=1024 count=300 2>/dev/null", time.Second, -1, false, true},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			output, err := createDescriptor(dir, "stdout")
			if err != nil {
				t.Fatal(err)
			}
			defer output.Close()
			stderr, err := createDescriptor(dir, "stderr")
			if err != nil {
				t.Fatal(err)
			}
			defer stderr.Close()
			ctx, cancel := context.WithTimeout(t.Context(), test.timeout)
			defer cancel()
			cmd := exec.Command("/bin/sh", "-c", test.command)
			cmd.Stdout, cmd.Stderr = output, stderr
			cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			state := waitCheck(ctx, cmd, output, stderr)
			if state.timedOut != test.timedOut || state.outputLimited != test.limited || (!test.limited && cmd.ProcessState.ExitCode() != test.code) {
				t.Fatalf("state=%+v exit=%d", state, cmd.ProcessState.ExitCode())
			}
			if test.limited {
				info, err := os.Stat(output.Name())
				if err != nil {
					t.Fatal(err)
				}
				if info.Size() <= outputLimit || len(readOutput(output)) != outputLimit {
					t.Fatal("output limit not exercised")
				}
			}
		})
	}
}
