package proc_test

import (
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/colinrgodsey/wackyproc/proc"
)

func TestEventsDrainOldestFirstAndReturnPending(t *testing.T) {
	cwd := setupTestEnv(t)
	createExecutable(t, cwd, "slow-tool", "sleep 5")
	id, err := proc.Run(cwd, "slow-tool", nil, nil)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	time.Sleep(200 * time.Millisecond)
	dir := filepath.Join(cwd, proc.ProcDirName, id)
	if _, err := proc.AppendEvent(dir, "first"); err != nil {
		t.Fatal(err)
	}
	if _, err := proc.AppendEvent(dir, "second"); err != nil {
		t.Fatal(err)
	}
	ev := proc.PendingEvents(dir)
	if len(ev) != 2 || ev[0].Text != "first" || ev[1].Text != "second" {
		t.Fatalf("events not oldest-first: %+v", ev)
	}
	proc.MarkEventsNotified(dir, []int{1})
	ev = proc.PendingEvents(dir)
	if len(ev) != 1 || ev[0].Text != "second" {
		t.Fatalf("notified event still pending: %+v", ev)
	}
	proc.ReturnEventPending(dir, 1)
	ev = proc.PendingEvents(dir)
	if len(ev) != 2 {
		t.Fatalf("return pending did not restore: %+v", ev)
	}
	info, err := proc.Describe(cwd, id)
	if err != nil {
		t.Fatal(err)
	}
	if info.EventsPending != 2 {
		t.Fatalf("describe events_pending = %d", info.EventsPending)
	}
	_ = io.Discard
	_ = os.Stdout
}
