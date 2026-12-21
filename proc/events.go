package proc

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// EventsDirName is the per-job folder holding event files emitted by a running job's
// `wackyproc notify`. Each event carries its job id and its own notified flag.
const EventsDirName = "events"

// MaxEventsPerJob caps how many events one job may hold, in line with the record cap.
const MaxEventsPerJob = 100

// Event is one notification a running job emitted without exiting.
type Event struct {
	N        int    `json:"n"`
	Job      string `json:"job"`
	Text     string `json:"text"`
	Notified bool   `json:"notified,omitempty"`
}

func eventsDir(procDir string) string { return filepath.Join(procDir, EventsDirName) }

// AppendEvent records one event under the job's record. Numbers are claimed with O_EXCL so
// concurrent notifies cannot collide, writes are temp+rename, and a job is capped at
// MaxEventsPerJob.
func AppendEvent(procDir, job, text string) (int, error) {
	dir := eventsDir(procDir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return 0, err
	}
	// The cap is on PENDING events, not lifetime: a job that has had its events delivered
	// may keep emitting, and numbers run past MaxEventsPerJob once delivered ones exist.
	if len(PendingEvents(procDir)) >= MaxEventsPerJob {
		return 0, fmt.Errorf("job %s already holds %d un-notified events", job, MaxEventsPerJob)
	}
	entries0, _ := os.ReadDir(dir)
	next := 1
	for _, e := range entries0 {
		if v, err := strconv.Atoi(e.Name()); err == nil && v >= next {
			next = v + 1
		}
	}
	for n := next; ; n++ {
		p := filepath.Join(dir, strconv.Itoa(n))
		b, err := json.Marshal(Event{N: n, Job: job, Text: text})
		if err != nil {
			return 0, err
		}
		// Claim the number with O_EXCL so two notifies cannot take the same one, then
		// swap the content in with a unique-temp rename so a reader never sees a half file.
		// One O_EXCL create-and-write: the number is claimed and the content lands in the
		// same call, so no reader ever sees a 0-byte event and two notifies cannot collide.
		f, err := os.OpenFile(p, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
		if err != nil {
			if os.IsExist(err) {
				continue
			}
			return 0, err
		}
		if _, werr := f.Write(b); werr != nil {
			_ = f.Close()
			_ = os.Remove(p)
			return 0, werr
		}
		if err := f.Close(); err != nil {
			_ = os.Remove(p)
			return 0, err
		}
		// Prune delivered events now that n is claimed, so numbering stays stable.
		for _, e := range entries0 {
			if strings.HasSuffix(e.Name(), ".claim") {
				// Orphan claim: its event is gone, so drop it.
				if _, err := os.Stat(filepath.Join(dir, strings.TrimSuffix(e.Name(), ".claim"))); err != nil {
					_ = os.Remove(filepath.Join(dir, e.Name()))
				}
				continue
			}
			if v, err := strconv.Atoi(e.Name()); err == nil && v < n {
				if ev, ok := readEvent(procDir, v); ok && ev.Notified {
					// Skip BOTH the event and a fresh claim so an in-flight wake-failed --event
					// still finds its event; only an old claim is pruned.
					if ci, cerr := os.Stat(filepath.Join(dir, e.Name()+".claim")); cerr == nil && time.Since(ci.ModTime()) <= time.Minute {
						continue
					}
					_ = os.Remove(filepath.Join(dir, e.Name()+".claim"))
					_ = os.Remove(filepath.Join(dir, e.Name()))
				}
			}
		}
		return n, nil
	}
}

func readEvent(procDir string, n int) (Event, bool) {
	b, err := os.ReadFile(filepath.Join(eventsDir(procDir), strconv.Itoa(n)))
	if err != nil {
		return Event{}, false
	}
	var ev Event
	if json.Unmarshal(b, &ev) != nil {
		return Event{}, false
	}
	ev.N = n
	return ev, true
}

// PendingEvents returns the un-notified events of one job, oldest-first.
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
		if ev, ok := readEvent(procDir, n); ok && !ev.Notified {
			out = append(out, ev)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].N < out[j].N })
	return out
}

// PendingEventsAll returns the un-notified events of every job, ordered by job then number,
// capped at cap.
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
	sort.Slice(out, func(i, j int) bool {
		if out[i].Job != out[j].Job {
			return out[i].Job < out[j].Job
		}
		return out[i].N < out[j].N
	})
	if cap > 0 && len(out) > cap {
		out = out[:cap]
	}
	return out
}

// MarkEventsNotified claims and marks the given events of one job; it returns the ones it
// actually claimed so a caller never delivers an event another path already took.
func MarkEventsNotified(procDir string, ns []int) ([]int, error) {
	var claimed []int
	for _, n := range ns {
		p := filepath.Join(eventsDir(procDir), strconv.Itoa(n))
		ev, ok := readEvent(procDir, n)
		if !ok {
			continue
		}
		// Claim the event so the piggyback and the idle wake cannot both deliver it.
		cf, err := os.OpenFile(filepath.Join(eventsDir(procDir), strconv.Itoa(n)+".claim"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
		if err != nil {
			if errors.Is(err, fs.ErrExist) {
				continue
			}
			return claimed, err
		}
		_ = cf.Close()
		claimed = append(claimed, n)
		ev.Notified = true
		if nb, err := json.Marshal(ev); err == nil {
			if err := WriteEventFile(p, nb); err != nil {
				_ = os.Remove(filepath.Join(eventsDir(procDir), strconv.Itoa(n)+".claim"))
				claimed = claimed[:len(claimed)-1]
				return claimed, err
			}
		}
	}
	return claimed, nil
}

// ReturnEventPending is the event half of wake-failed: a failed wake puts the event back.
func ReturnEventPending(procDir string, n int) error {
	ev, ok := readEvent(procDir, n)
	if !ok {
		return fmt.Errorf("event %d not found in %s", n, procDir)
	}
	ev.Notified = false
	_ = os.Remove(filepath.Join(eventsDir(procDir), strconv.Itoa(n)+".claim"))
	nb, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	if err := writeAtomic(filepath.Join(eventsDir(procDir), strconv.Itoa(n)), nb); err != nil {
		return err
	}
	appendHookLog(filepath.Join(procDir, hookLogFileName), fmt.Sprintf("event %d wake failed, returned to pending", n))
	return nil
}

// ReadMetaForID exposes the record's meta.json to callers outside the package (notify).
func ReadMetaForID(procDir string) (Meta, error) { return readMeta(procDir) }

// writeSeq makes each writeAtomic temp name unique within the process.
var writeSeq uint64

// writeAtomic writes via a temp file and rename so a concurrent reader never sees a half file.
func writeAtomic(path string, b []byte) error {
	tmp := fmt.Sprintf("%s.%d.%d.tmp", path, os.Getpid(), atomic.AddUint64(&writeSeq, 1))
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// WriteEventFile is the swap point tests use to force a write failure.
var WriteEventFile = writeAtomic
