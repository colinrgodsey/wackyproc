package proc_test

import (
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/colinrgodsey/wackyproc/proc"
)

func runningJob(t *testing.T, cwd string) string {
	t.Helper()
	createExecutable(t, cwd, "slow-tool", "sleep 5")
	id, err := proc.Run(cwd, "slow-tool", nil, nil)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	time.Sleep(200 * time.Millisecond)
	return id
}

// An idle agent is woken by notify while the job keeps running.
func TestNotifyWakesIdleAgentWhileJobRuns(t *testing.T) {
	cwd := setupTestEnv(t)
	agent := t.TempDir()
	id := runningJob(t, cwd)
	_ = os.WriteFile(filepath.Join(agent, "WACKYPUB_ROOT"), []byte(""), 0o644)
	writeEventHook(t, agent, "echo woken >> \"$DUMP\"")
	meta, err := proc.ReadMetaForID(filepath.Join(cwd, proc.ProcDirName, id))
	if err != nil {
		t.Fatal(err)
	}
	meta.AgentDir = agent
	n, err := proc.AppendEvent(filepath.Join(cwd, proc.ProcDirName, id), id, "hello")
	if err != nil || n != 1 {
		t.Fatalf("append: %v %d", err, n)
	}
	res := proc.MaybeFireEventHooks(meta, filepath.Join(cwd, proc.ProcDirName, id))
	if len(res.Fired) == 0 {
		t.Fatalf("idle agent not woken: %+v", res)
	}
	// the job is still running
	if lv, err := proc.CheckLiveness(filepath.Join(cwd, proc.ProcDirName, id), &meta); err != nil || lv.Status != proc.StatusRunning {
		t.Fatalf("job not running: %v %+v", err, lv)
	}
}

// Events alone reach the piggyback exactly once.
func TestEventsOnlyPiggybackDeliveredOnce(t *testing.T) {
	cwd := setupTestEnv(t)
	id := runningJob(t, cwd)
	dir := filepath.Join(cwd, proc.ProcDirName, id)
	if _, err := proc.AppendEvent(dir, id, "only"); err != nil {
		t.Fatal(err)
	}
	res := proc.EndOfTurnPiggyback(cwd, []byte(`{"can_continue":true}`), os.Stderr)
	if res.Skipped != "" || res.Output.Action == nil || !contains(res.Output.Action.Output, "only") {
		t.Fatalf("events-only piggyback missing: %+v", res)
	}
	res2 := proc.EndOfTurnPiggyback(cwd, []byte(`{"can_continue":true}`), os.Stderr)
	if res2.Output.Action != nil && contains(res2.Output.Action.Output, "only") {
		t.Fatalf("event re-delivered: %+v", res2)
	}
}

// Two jobs' events stay apart.
func TestTwoJobsEventsKeptApart(t *testing.T) {
	cwd := setupTestEnv(t)
	a := runningJob(t, cwd)
	b := runningJob(t, cwd)
	if _, err := proc.AppendEvent(filepath.Join(cwd, proc.ProcDirName, a), a, "ea"); err != nil {
		t.Fatal(err)
	}
	if _, err := proc.AppendEvent(filepath.Join(cwd, proc.ProcDirName, b), b, "eb"); err != nil {
		t.Fatal(err)
	}
	all := proc.PendingEventsAll(cwd, 100)
	if len(all) != 2 || (all[0].Job != a && all[0].Job != b) || (all[1].Job != a && all[1].Job != b) || all[0].Job == all[1].Job {
		t.Fatalf("events interleaved: %+v", all)
	}
}

// Concurrent notifies do not collide.
func TestConcurrentNotifyNoCollision(t *testing.T) {
	cwd := setupTestEnv(t)
	id := runningJob(t, cwd)
	dir := filepath.Join(cwd, proc.ProcDirName, id)
	var wg sync.WaitGroup
	var mu sync.Mutex
	seen := map[int]bool{}
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			n, err := proc.AppendEvent(dir, id, "x")
			if err == nil {
				mu.Lock()
				seen[n] = true
				mu.Unlock()
			}
		}(i)
	}
	wg.Wait()
	if len(seen) != 20 {
		t.Fatalf("collided: %d distinct", len(seen))
	}
}

// A failed event wake returns the event to pending.
func TestFailedEventWakeReturned(t *testing.T) {
	cwd := setupTestEnv(t)
	id := runningJob(t, cwd)
	dir := filepath.Join(cwd, proc.ProcDirName, id)
	if _, err := proc.AppendEvent(dir, id, "x"); err != nil {
		t.Fatal(err)
	}
	proc.MarkEventsNotified(dir, []int{1})
	proc.ReturnEventPending(dir, 1)
	if len(proc.PendingEvents(dir)) != 1 {
		t.Fatal("event not pending after failed wake")
	}
}

func writeEventHook(t *testing.T, agent, body string) {
	t.Helper()
	dir := filepath.Join(agent, "hooks", "on-proc-event")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "10-dump.sh"), []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
}

func contains(s, sub string) bool {
	return len(s) >= len(sub) && indexOf(s, sub) >= 0
}
func indexOf(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}
