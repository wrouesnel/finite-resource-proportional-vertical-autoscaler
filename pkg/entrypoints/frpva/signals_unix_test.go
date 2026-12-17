//go:build !windows

package frpva_test

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestOperatorSignals(t *testing.T) {
	dir := t.TempDir()
	memProfile, goroutines := filepath.Join(dir, "mem.pprof"), filepath.Join(dir, "goroutines.txt")
	c := startCluster(t, defaultPolicy(), "--mem-profile-output-path", memProfile, "--go-routine-output-path", goroutines)

	// SIGUSR1 and SIGUSR2 dump profiles and the operator carries on; SIGTERM stops it.
	for _, sig := range []syscall.Signal{syscall.SIGUSR1, syscall.SIGUSR2} {
		if err := syscall.Kill(os.Getpid(), sig); err != nil {
			t.Fatal(err)
		}
	}
	for _, path := range []string{memProfile + ".0", goroutines + ".0"} {
		deadline := time.Now().Add(waitTimeout)
		for _, err := os.Stat(path); err != nil; _, err = os.Stat(path) {
			if time.Now().After(deadline) {
				t.Fatalf("profile %s was not written: %v", path, err)
			}
			time.Sleep(pollInterval)
		}
	}
	// The webhook still admits pods.
	c.create(newPod("default", "after-profiles", "100m", "100Mi"))

	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if code := c.waitForExit(); code != 0 {
		t.Fatalf("operator exited with %d after SIGTERM", code)
	}
}
