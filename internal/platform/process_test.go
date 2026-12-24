package platform

import (
	"bufio"
	"io"
	"os"
	"os/exec"
	"testing"
	"time"
)

const groupEnv = "PLATFORM_TEST_GROUP"

// The test binary is also the command: the leader leaves a child running
// that holds the leader's output open.
func TestMain(m *testing.M) {
	switch os.Getenv(groupEnv) {
	case "leader":
		child := exec.Command(os.Args[0])
		child.Env = append(os.Environ(), groupEnv+"=child")
		child.Stdout = os.Stdout
		if child.Start() != nil {
			os.Exit(1)
		}
		_, _ = os.Stdout.WriteString("ready\n")
		os.Exit(0)
	case "child":
		time.Sleep(30 * time.Second)
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func TestEndingAGroupEndsWhatTheCommandLeftRunning(t *testing.T) {
	path, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(path)
	cmd.Env = append(os.Environ(), groupEnv+"=leader")
	read, write, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer read.Close()
	cmd.Stdout = write
	group := NewGroup(cmd)
	err = group.Start()
	_ = write.Close()
	if err != nil {
		t.Fatal(err)
	}
	out := bufio.NewReader(read)
	if line, err := out.ReadString('\n'); err != nil || line != "ready\n" {
		t.Fatalf("start: %q %v", line, err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	if err := group.End(); err != nil {
		t.Fatal(err)
	}
	ended := make(chan error, 1)
	go func() { _, err := out.ReadByte(); ended <- err }()
	select {
	case err := <-ended:
		if err != io.EOF {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the child outlived its group")
	}
}
