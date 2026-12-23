package emulator

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func TestRunning(t *testing.T) {
	run := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", run)
	dir := filepath.Join(run, "avd/running")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	write := func(pid int, avd string) {
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("pid_%d.ini", pid)), []byte("avd.id="+avd+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(os.Getpid(), "running_test_on")
	write(1<<30, "running_test_crashed") // no such process
	for avd, want := range map[string]bool{"running_test_on": true, "running_test_crashed": false, "running_test_off": false} {
		if got := Running(avd); got != want {
			t.Errorf("Running(%s) = %v, want %v", avd, got, want)
		}
	}
}
