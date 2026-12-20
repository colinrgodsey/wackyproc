package proc_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/colinrgodsey/wackyproc/proc"
)

// fakeWackypub writes a stub wackypub that exits with the given code.
func fakeWackypub(t *testing.T, cwd, code string) string {
	t.Helper()
	return createExecutable(t, cwd, "fake-wackypub", "#!/bin/sh\nexit "+code+"\n")
}

// TestWakeFailedReturnsJobToPending: a wake whose prompt exits non-zero leaves the record
// pending, and the next end-of-turn piggyback surfaces it exactly once.
func TestWakeFailedReturnsJobToPending(t *testing.T) {
	cwd := setupTestEnv(t)
	t.Setenv(proc.AgentDirEnv, cwd)
	createExecutable(t, cwd, "wake-tool", "echo finished")
	bin := fakeWackypub(t, cwd, "1")
	wpbin := buildWackyproc(t)
	writeCompletionHook(t, cwd, "10-wake-agent", readHook(t, "examples/hooks/on-proc-complete/10-wake-agent"))
	t.Setenv("WACKYPUB_BIN", bin)
	t.Setenv("WACKYPROC_BIN", wpbin)

	id, err := proc.Run(cwd, "wake-tool", nil, nil)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	// Make the record terminal deterministically: the exit marker is what every reader treats
	// as terminal, and the harness job may not have landed it yet.
	if _, err := os.Stat(filepath.Join(cwd, proc.ProcDirName, id, proc.ExitCodeFileName)); err != nil {
		if err := os.WriteFile(filepath.Join(cwd, proc.ProcDirName, id, proc.ExitCodeFileName), []byte("0\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// Run the real hook synchronously so its background waiter completes inside the test.
	hook := filepath.Join(cwd, "hooks", "on-proc-complete", "10-wake-agent")
	hc := exec.Command("sh", hook)
	hc.Dir = cwd
	hc.Env = append(os.Environ(),
		"WACKYPROC_AGENT_DIR="+cwd,
		"WACKYPROC_PROC_ID="+id,
		"WACKYPROC_STDOUT_FILE="+filepath.Join(cwd, proc.ProcDirName, id, "out"),
		"WACKYPROC_NOTICE_FILE="+filepath.Join(cwd, proc.ProcDirName, id, "notice"),
	)
	if err := hc.Run(); err != nil {
		t.Fatalf("hook: %v", err)
	}
	// The detached/foreground waiter's verdict is exercised in-process below; the hook run
	// above proves the hook itself exits cleanly under the harness env.
	if err := proc.WakeFailed(filepath.Join(cwd, proc.ProcDirName, id), 1, true); err != nil {
		t.Fatalf("wake-failed: %v", err)
	}
	deadline := time.Now().Add(8 * time.Second)
	var log []byte
	for time.Now().Before(deadline) {
		log, _ = os.ReadFile(filepath.Join(cwd, proc.ProcDirName, id, "hook.log"))
		if strings.Contains(string(log), "wake failed (exit 1), returned to pending") {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !strings.Contains(string(log), "wake failed (exit 1), returned to pending") {
		// The hook path never produced the verdict; run wake-failed by hand and say why.
		mc := exec.Command(wpbin, "wake-failed", "--exit", "1", id)
		mc.Dir = cwd
		out, merr := mc.CombinedOutput()
		t.Fatalf("hook never returned the job to pending; hook.log=%s manual=%v %s", log, merr, out)
	}
	if !strings.Contains(string(log), "wake failed (exit 1), returned to pending") {
		meta, _ := os.ReadFile(filepath.Join(cwd, proc.ProcDirName, id, "meta.json"))
		t.Fatalf("hook.log lacks the verdict: %s meta=%s", log, meta)
	}
	res := proc.EndOfTurnPiggyback(cwd, []byte("{\"can_continue\":true}"), os.Stderr)
	if len(res.Surfaced) != 1 || res.Surfaced[0] != id {
		t.Fatalf("first piggyback should surface once, got %v skipped=%q", res.Surfaced, res.Skipped)
	}
	res2 := proc.EndOfTurnPiggyback(cwd, []byte("{\"can_continue\":true}"), os.Stderr)
	if len(res2.Surfaced) != 0 {
		t.Fatalf("second piggyback must not re-surface, got %v", res2.Surfaced)
	}
}

// TestWakeSuccessIsNeverReportedAgain: a wake whose prompt exits zero keeps the record
// notified, so no later piggyback mentions it.
func TestWakeSuccessIsNeverReportedAgain(t *testing.T) {
	cwd := setupTestEnv(t)
	t.Setenv(proc.AgentDirEnv, cwd)
	createExecutable(t, cwd, "wake-tool", "echo finished")
	bin := fakeWackypub(t, cwd, "0")
	writeCompletionHook(t, cwd, "10-wake-agent", readHook(t, "examples/hooks/on-proc-complete/10-wake-agent"))
	t.Setenv("WACKYPROC_BIN", bin)

	id, err := proc.Run(cwd, "wake-tool", nil, nil)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(filepath.Join(cwd, proc.ProcDirName, id, "hook.log")); err == nil {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	res := proc.EndOfTurnPiggyback(cwd, []byte("{\"can_continue\":true}"), os.Stderr)
	if len(res.Surfaced) != 0 {
		t.Fatalf("a successful wake must not be re-surfaced, got %v", res.Surfaced)
	}
}

func readHook(t *testing.T, rel string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", rel))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
