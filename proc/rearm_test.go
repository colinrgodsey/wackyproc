package proc_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/colinrgodsey/wackyproc/proc"
)

func TestRearmStartsIdenticalJobAndRefusesRunning(t *testing.T) {
	cwd := setupTestEnv(t)
	createExecutable(t, cwd, "watch-tool", "echo watched")
	id, err := proc.Run(cwd, "watch-tool", nil, nil)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	// still running: refuse
	if _, err := proc.Rearm(cwd, id); err == nil || !strings.Contains(err.Error(), "still running") {
		t.Fatalf("rearm of a running job must refuse, got %v", err)
	}
	// wait for it to finish
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(filepath.Join(cwd, proc.ProcDirName, id, "exit")); err == nil {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	newID, err := proc.Rearm(cwd, id)
	if err != nil {
		t.Fatalf("rearm: %v", err)
	}
	if newID == id {
		t.Fatal("rearm must print a new id")
	}
	info, err := proc.Describe(cwd, newID)
	if err != nil {
		t.Fatal(err)
	}
	if info.RearmedFrom != id || info.RearmCount != 1 {
		t.Fatalf("lineage missing: %+v", info)
	}
	// unknown id refuses
	if _, err := proc.Rearm(cwd, "nosuch"); err == nil {
		t.Fatal("unknown id must refuse")
	}
}
