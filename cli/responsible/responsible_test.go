package responsible

import (
	"os"
	"os/exec"
	"testing"
)

// A child belongs to the same process as its parent.
func TestPID(t *testing.T) {
	child := exec.Command("/bin/cat")
	stdin, err := child.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	self, pid := os.Getpid(), child.Process.Pid
	ours, its := PID(self), PID(pid)
	stdin.Close()
	if err := child.Wait(); err != nil {
		t.Error(err)
	}
	if ours < 1 {
		t.Fatalf("macOS did not answer: %d", ours)
	}
	// Each belongs to itself when the process that both belonged to has ended.
	if its != ours && (ours != self || its != pid) {
		t.Errorf("the child %d belongs to %d, this process %d to %d", pid, its, self, ours)
	}
	if got := PID(pid); got > 0 && got != pid {
		t.Errorf("an ended process belongs to %d", got)
	}
}
