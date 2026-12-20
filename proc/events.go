package proc

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
)

// EventsDirName is the per-job folder holding event files emitted by a running job's
// `wackyproc notify`. Each event has its own notified flag, drained oldest-first.
const EventsDirName = "events"

// Event is one notification a running job emitted without exiting.
type Event struct {
	N        int    `json:"n"`
	Text     string `json:"text"`
	Notified bool   `json:"notified,omitempty"`
}

func eventsDir(procDir string) string { return filepath.Join(procDir, EventsDirName) }

// AppendEvent records one event under the job's record and returns its sequence number.
func AppendEvent(procDir, text string) (int, error) {
	dir := eventsDir(procDir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return 0, err
	}
	entries, _ := os.ReadDir(dir)
	n := len(entries) + 1
	b, err := json.Marshal(Event{N: n, Text: text})
	if err != nil {
		return 0, err
	}
	if err := os.WriteFile(filepath.Join(dir, strconv.Itoa(n)), b, 0o644); err != nil {
		return 0, err
	}
	return n, nil
}

// PendingEvents returns the un-notified events oldest-first.
func PendingEvents(procDir string) []Event {
	entries, err := os.ReadDir(eventsDir(procDir))
	if err != nil {
		return nil
	}
	var out []Event
	for _, e := range entries {
		n, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		b, err := os.ReadFile(filepath.Join(eventsDir(procDir), e.Name()))
		if err != nil {
			continue
		}
		var ev Event
		if json.Unmarshal(b, &ev) != nil {
			continue
		}
		ev.N = n
		if !ev.Notified {
			out = append(out, ev)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].N < out[j].N })
	return out
}

// MarkEventsNotified sets the notified flag on the given event numbers.
func MarkEventsNotified(procDir string, ns []int) {
	for _, n := range ns {
		p := filepath.Join(eventsDir(procDir), strconv.Itoa(n))
		b, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		var ev Event
		if json.Unmarshal(b, &ev) != nil {
			continue
		}
		ev.Notified = true
		if nb, err := json.Marshal(ev); err == nil {
			_ = os.WriteFile(p, nb, 0o644)
		}
	}
}

// ReturnEventPending is the event half of wake-failed: a failed wake puts the event back.
func ReturnEventPending(procDir string, n int) {
	p := filepath.Join(eventsDir(procDir), strconv.Itoa(n))
	b, err := os.ReadFile(p)
	if err != nil {
		return
	}
	var ev Event
	if json.Unmarshal(b, &ev) != nil {
		return
	}
	ev.Notified = false
	if nb, err := json.Marshal(ev); err == nil {
		_ = os.WriteFile(p, nb, 0o644)
	}
	appendHookLog(filepath.Join(procDir, hookLogFileName), fmt.Sprintf("event %d wake failed, returned to pending", n))
}

// PendingEventsAll returns the un-notified events of every job in the workspace,
// oldest-first, capped at cap events.
func PendingEventsAll(cwd string, cap int) []Event {
	base := filepath.Join(cwd, ProcDirName)
	entries, err := os.ReadDir(base)
	if err != nil {
		return nil
	}
	var out []Event
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		out = append(out, PendingEvents(filepath.Join(base, e.Name()))...)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].N < out[j].N })
	if cap > 0 && len(out) > cap {
		out = out[:cap]
	}
	return out
}
