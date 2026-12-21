package proc_test

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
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
	t.Logf("test env WACKYPROC_ID=%q", os.Getenv("WACKYPROC_ID"))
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
	_, _ = proc.MarkEventsNotified(dir, []int{1})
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

// The cap refuses the 101st event.
func TestEventCapRefuses(t *testing.T) {
	cwd := setupTestEnv(t)
	id := runningJob(t, cwd)
	dir := filepath.Join(cwd, proc.ProcDirName, id)
	for i := 0; i < proc.MaxEventsPerJob; i++ {
		if _, err := proc.AppendEvent(dir, id, "x"); err != nil {
			t.Fatalf("event %d: %v", i, err)
		}
	}
	if _, err := proc.AppendEvent(dir, id, "overflow"); err == nil {
		t.Fatal("cap not enforced")
	}
}

// A busy agent skips the event wake rather than queueing it.
func TestEventWakeSkippedWhenBusy(t *testing.T) {
	cwd := setupTestEnv(t)
	agent := t.TempDir()
	id := runningJob(t, cwd)
	_ = os.WriteFile(filepath.Join(agent, "WACKYPUB_ROOT"), []byte(""), 0o644)
	writeEventHook(t, agent, "echo woken")
	if _, err := proc.AppendEvent(filepath.Join(cwd, proc.ProcDirName, id), id, "busy"); err != nil {
		t.Fatal(err)
	}
	release := holdSessionLock(t, agent)
	defer release()
	meta, err := proc.ReadMetaForID(filepath.Join(cwd, proc.ProcDirName, id))
	if err != nil {
		t.Fatal(err)
	}
	meta.AgentDir = agent
	res := proc.MaybeFireEventHooks(meta, filepath.Join(cwd, proc.ProcDirName, id))
	if len(res.Fired) != 0 || res.Skipped == "" {
		t.Fatalf("busy agent should skip: %+v", res)
	}
}

// Events from two jobs sort by job then number.
func TestEventSortOrder(t *testing.T) {
	cwd := setupTestEnv(t)
	a := runningJob(t, cwd)
	b := runningJob(t, cwd)
	if b < a {
		a, b = b, a
	}
	proc.AppendEvent(filepath.Join(cwd, proc.ProcDirName, b), b, "b1")
	proc.AppendEvent(filepath.Join(cwd, proc.ProcDirName, a), a, "a1")
	proc.AppendEvent(filepath.Join(cwd, proc.ProcDirName, a), a, "a2")
	all := proc.PendingEventsAll(cwd, 100)
	if len(all) != 3 || all[0].Job != a || all[1].Job != a || all[2].Job != b {
		t.Fatalf("sort order wrong: %+v", all)
	}
}

// The CLI surface: notify refuses outside a job and records inside one.
func TestNotifyCLISurface(t *testing.T) {
	binary := buildWackyproc(t)
	cwd := setupTestEnv(t)
	out, err := runCmdEnv(t, binary, cwd, []string{"WACKYPROC_ID="}, []string{"notify", "hi"})
	if err == nil {
		t.Fatalf("notify outside a job must refuse, got %q", out)
	}
	id := runningJob(t, cwd)
	out, err = runCmdEnv(t, binary, cwd, []string{"WACKYPROC_ID=" + id, "WACKYPROC_PROC_DIR=" + filepath.Join(cwd, proc.ProcDirName, id)}, []string{"notify", "hello"})
	if err != nil {
		t.Fatalf("notify inside a job: %v %s", err, out)
	}
	if !strings.Contains(out, "event 1 recorded") {
		t.Fatalf("unexpected output %q", out)
	}
}

func runCmd(t *testing.T, binary, dir string, args ...string) (string, error) {
	return runCmdEnv(t, binary, dir, nil, args)
}

func runCmdEnv(t *testing.T, binary, dir string, envs, args []string) (string, error) {
	cmd := exec.Command(binary, args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), envs...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// More than 100 events with a delivery in between: the cap is on pending, not lifetime.
func TestEventCapIsPerPending(t *testing.T) {
	cwd := setupTestEnv(t)
	id := runningJob(t, cwd)
	dir := filepath.Join(cwd, proc.ProcDirName, id)
	var ns []int
	for i := 0; i < proc.MaxEventsPerJob; i++ {
		n, err := proc.AppendEvent(dir, id, "x")
		if err != nil {
			t.Fatalf("event %d: %v", i, err)
		}
		ns = append(ns, n)
	}
	_, _ = proc.MarkEventsNotified(dir, ns)
	for i := 0; i < 20; i++ {
		if _, err := proc.AppendEvent(dir, id, "y"); err != nil {
			t.Fatalf("post-delivery event %d: %v", i, err)
		}
	}
	if len(proc.PendingEvents(dir)) != 20 {
		t.Fatalf("pending = %d", len(proc.PendingEvents(dir)))
	}
	// and the cap still bites while 100 are pending
	for i := 0; i < proc.MaxEventsPerJob; i++ {
		if _, err := proc.AppendEvent(dir, id, "z"); err != nil {
			break
		}
	}
	if _, err := proc.AppendEvent(dir, id, "overflow"); err == nil {
		t.Fatal("cap not enforced at 100 pending")
	}
}

// The event hook environment carries none of the three job variables.
func TestEventHookEnvHasNoJobVars(t *testing.T) {
	cwd := setupTestEnv(t)
	agent := t.TempDir()
	id := runningJob(t, cwd)
	_ = os.WriteFile(filepath.Join(agent, "WACKYPROC_ROOT"), []byte(""), 0o644)
	dump := filepath.Join(t.TempDir(), "env.txt")
	// Set the job variables in the test process so a hook that inherits them would leak.
	t.Setenv("WACKYPROC_ID", "leak-id")
	t.Setenv("WACKYPROC_SUPERVISED", "1")
	t.Setenv("WACKYPROC_SUPERVISE_ENTRYPOINT", "/x")
	writeEventHook(t, agent, "echo ENVSENTINEL; env | grep -E '^WACKYPROC_(SUPERVISED|ID|SUPERVISE_ENTRYPOINT)=' || true")
	meta, err := proc.ReadMetaForID(filepath.Join(cwd, proc.ProcDirName, id))
	if err != nil {
		t.Fatal(err)
	}
	meta.AgentDir = agent
	_ = dump
	proc.AppendEvent(filepath.Join(cwd, proc.ProcDirName, id), id, "x")
	res := proc.MaybeFireEventHooks(meta, filepath.Join(cwd, proc.ProcDirName, id))
	if len(res.Fired) == 0 {
		t.Fatalf("hook did not fire: %+v", res)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(dump); err == nil {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	hl, err := os.ReadFile(filepath.Join(cwd, proc.ProcDirName, id, "hook.log"))
	if err != nil {
		t.Fatalf("hook never ran: %v", err)
	}
	if !strings.Contains(string(hl), "ENVSENTINEL") {
		t.Fatalf("hook ran but left no sentinel: %s", hl)
	}
	if strings.Contains(string(hl), "leak-id") || strings.Contains(string(hl), "WACKYPROC_SUPERVISED=") || strings.Contains(string(hl), "WACKYPROC_SUPERVISE_ENTRYPOINT=") {
		t.Fatalf("hook env leaked job vars: %s", hl)
	}
}

// The hook stdin survives a hook that exits right after Start().
func TestHookStdinSurvivesImmediateExit(t *testing.T) {
	cwd := setupTestEnv(t)
	agent := t.TempDir()
	id := runningJob(t, cwd)
	_ = os.WriteFile(filepath.Join(agent, "WACKYPUB_ROOT"), []byte(""), 0o644)
	out := filepath.Join(t.TempDir(), "got.txt")
	writeEventHook(t, agent, "cat > "+out)
	meta, err := proc.ReadMetaForID(filepath.Join(cwd, proc.ProcDirName, id))
	if err != nil {
		t.Fatal(err)
	}
	meta.AgentDir = agent
	proc.AppendEvent(filepath.Join(cwd, proc.ProcDirName, id), id, "the-notice")
	res := proc.MaybeFireEventHooks(meta, filepath.Join(cwd, proc.ProcDirName, id))
	if len(res.Fired) == 0 {
		t.Fatalf("hook did not fire: %+v", res)
	}
	deadline := time.Now().Add(5 * time.Second)
	var b []byte
	for time.Now().Before(deadline) {
		b, _ = os.ReadFile(out)
		if len(b) > 0 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !strings.Contains(string(b), "the-notice") {
		t.Fatalf("hook stdin lost the notice: %q", b)
	}
	// The per-hook notice file is removed once the hook has started (the child holds the fd).
	matches, _ := filepath.Glob(filepath.Join(cwd, proc.ProcDirName, id, "hook-notice.*"))
	if len(matches) != 0 {
		t.Fatalf("notice file not cleaned up: %v", matches)
	}
}

// The claim stops a second delivery path from taking the same event.
func TestEventClaimPreventsDoubleDelivery(t *testing.T) {
	cwd := setupTestEnv(t)
	id := runningJob(t, cwd)
	dir := filepath.Join(cwd, proc.ProcDirName, id)
	n, err := proc.AppendEvent(dir, id, "x")
	if err != nil {
		t.Fatal(err)
	}
	claimed, err := proc.MarkEventsNotified(dir, []int{n})
	if err != nil {
		t.Fatal(err)
	}
	if len(claimed) != 1 || claimed[0] != n {
		t.Fatalf("first mark did not claim: %v", claimed)
	}
	// A second mark of the same event must claim nothing: the claim is exclusive.
	claimed2, err := proc.MarkEventsNotified(dir, []int{n})
	if err != nil {
		t.Fatal(err)
	}
	if len(claimed2) != 0 {
		t.Fatalf("second mark claimed again: %v", claimed2)
	}
	if len(proc.PendingEvents(dir)) != 0 {
		t.Fatal("event still pending after mark")
	}
	proc.ReturnEventPending(dir, n)
	if len(proc.PendingEvents(dir)) != 1 {
		t.Fatal("returned event not pending")
	}
	// and it can be claimed and delivered again after the return cleared the claim
	claimed3, err := proc.MarkEventsNotified(dir, []int{n})
	if err != nil {
		t.Fatal(err)
	}
	if len(claimed3) != 1 {
		t.Fatalf("returned event not re-claimable: %v", claimed3)
	}
}

// AppendEvent prunes delivered events and numbering continues past them.
func TestAppendPrunesDelivered(t *testing.T) {
	cwd := setupTestEnv(t)
	id := runningJob(t, cwd)
	dir := filepath.Join(cwd, proc.ProcDirName, id)
	n1, _ := proc.AppendEvent(dir, id, "a")
	claimed, _ := proc.MarkEventsNotified(dir, []int{n1})
	_ = claimed
	_ = os.Remove(filepath.Join(dir, "events", strconv.Itoa(n1)+".claim"))
	n2, err := proc.AppendEvent(dir, id, "b")
	if err != nil {
		t.Fatal(err)
	}
	if n2 <= n1 {
		t.Fatalf("numbering did not continue: %d after %d", n2, n1)
	}
	if _, err := os.Stat(filepath.Join(dir, "events", strconv.Itoa(n1))); err == nil {
		t.Fatal("delivered event not pruned")
	}
}

// A caller that loses the claim wakes on nothing.
func TestLosingClaimNoWake(t *testing.T) {
	cwd := setupTestEnv(t)
	agent := t.TempDir()
	id := runningJob(t, cwd)
	_ = os.WriteFile(filepath.Join(agent, "WACKYPROC_ROOT"), []byte(""), 0o644)
	writeEventHook(t, agent, "echo woken")
	dir := filepath.Join(cwd, proc.ProcDirName, id)
	n, err := proc.AppendEvent(dir, id, "x")
	if err != nil {
		t.Fatal(err)
	}
	// Place the claim file first so MaybeFireEventHooks loses the claim for real.
	if err := os.WriteFile(filepath.Join(dir, "events", strconv.Itoa(n)+".claim"), []byte(""), 0o644); err != nil {
		t.Fatal(err)
	}
	meta, err := proc.ReadMetaForID(dir)
	if err != nil {
		t.Fatal(err)
	}
	meta.AgentDir = agent
	res := proc.MaybeFireEventHooks(meta, dir)
	if len(res.Fired) != 0 {
		t.Fatalf("losing path still woke: %+v", res)
	}
}

// The piggyback hands over only the events it claimed.
func TestPiggybackLosingClaimFiltersReport(t *testing.T) {
	cwd := setupTestEnv(t)
	id := runningJob(t, cwd)
	dir := filepath.Join(cwd, proc.ProcDirName, id)
	n, err := proc.AppendEvent(dir, id, "x")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "events", strconv.Itoa(n)+".claim"), []byte(""), 0o644); err != nil {
		t.Fatal(err)
	}
	res := proc.EndOfTurnPiggyback(cwd, []byte(`{"can_continue":true}`), os.Stderr)
	if res.Output.Action != nil && strings.Contains(res.Output.Action.Output, "[wackyproc event]") {
		t.Fatalf("piggyback reported a lost event: %s", res.Output.Action.Output)
	}
}

// An event emitted while the agent is busy is still deliverable by the piggyback.
func TestBusyEventDeliverableByPiggyback(t *testing.T) {
	cwd := setupTestEnv(t)
	agent := t.TempDir()
	id := runningJob(t, cwd)
	_ = os.WriteFile(filepath.Join(agent, "WACKYPROC_ROOT"), []byte(""), 0o644)
	writeEventHook(t, agent, "echo woken")
	dir := filepath.Join(cwd, proc.ProcDirName, id)
	n, err := proc.AppendEvent(dir, id, "x")
	if err != nil {
		t.Fatal(err)
	}
	release := holdSessionLock(t, agent)
	defer release()
	meta, err := proc.ReadMetaForID(dir)
	if err != nil {
		t.Fatal(err)
	}
	meta.AgentDir = agent
	res := proc.MaybeFireEventHooks(meta, dir)
	if len(res.Fired) != 0 {
		t.Fatalf("busy agent woke: %+v", res)
	}
	// the event is still pending and the piggyback can hand it over
	if len(proc.PendingEvents(dir)) != 1 {
		t.Fatal("busy agent swallowed the event")
	}
	res2 := proc.EndOfTurnPiggyback(cwd, []byte(`{"can_continue":true}`), os.Stderr)
	if res2.Output.Action == nil || !strings.Contains(res2.Output.Action.Output, "[wackyproc event]") {
		t.Fatalf("piggyback did not deliver the busy event: %+v", res2)
	}
	_ = n
}

// A failed write leaves no stale claim and reports the event as unclaimed.
func TestMarkWriteFailureReleasesClaim(t *testing.T) {
	cwd := setupTestEnv(t)
	id := runningJob(t, cwd)
	dir := filepath.Join(cwd, proc.ProcDirName, id)
	n, err := proc.AppendEvent(dir, id, "x")
	if err != nil {
		t.Fatal(err)
	}
	ed := filepath.Join(dir, "events")
	orig := proc.WriteEventFile
	proc.WriteEventFile = func(string, []byte) error { return errors.New("boom") }
	defer func() { proc.WriteEventFile = orig }()
	claimed, err := proc.MarkEventsNotified(dir, []int{n})
	if err == nil {
		t.Fatal("write failure not reported")
	}
	if len(claimed) != 0 {
		t.Fatalf("failed write still claimed: %v", claimed)
	}
	if _, err := os.Stat(filepath.Join(ed, strconv.Itoa(n)+".claim")); err == nil {
		t.Fatal("stale claim left after failed write")
	}
}
