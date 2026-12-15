package proc_test

import (
	"io"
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

// TestRearmFastJobKeepsLineageAndNotified: a tool that exits immediately must not lose the
// lineage or get its notified flag reset by a late rewrite of meta.json.
func TestRearmFastJobKeepsLineageAndNotified(t *testing.T) {
	cwd := setupTestEnv(t)
	createExecutable(t, cwd, "fast-tool", "exit 0")
	id, err := proc.Run(cwd, "fast-tool", nil, nil)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(filepath.Join(cwd, proc.ProcDirName, id, "exit")); err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	newID, err := proc.Rearm(cwd, id)
	if err != nil {
		t.Fatalf("rearm: %v", err)
	}
	// let the fast job finish and be marked notified by a manual read
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(filepath.Join(cwd, proc.ProcDirName, newID, "exit")); err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err := proc.Get(cwd, newID, io.Discard, io.Discard); err != nil {
		t.Fatalf("get: %v", err)
	}
	info, err := proc.Describe(cwd, newID)
	if err != nil {
		t.Fatal(err)
	}
	if info.RearmedFrom != id {
		t.Fatalf("lineage lost: %+v", info)
	}
	if !info.Notified {
		t.Fatal("notified was reset by a late meta rewrite")
	}
}
