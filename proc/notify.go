package proc

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"unicode"
)

// Completion notification, D1 of tasks/wackyproc/notify-on-completion.
//
// wackyproc has no daemon, so the only moment anything notices that a job finished is the
// supervisor's own exit. At that instant it looks for a wackyproc-owned hook in the owning
// agent's folder, hooks/on-proc-complete/, discovered with the same convention wackypub
// applies to its own hook events, and runs each script detached.
//
// The gate is deliberately skip-not-queue. A wake queued behind the agent's live turn would
// stack a second turn to deliver information the end-of-turn piggyback path can hand over
// inside the turn already running. Skipping costs nothing: the record stays un-notified, so
// a manual get/wait read, or the piggyback path once it exists, still surfaces it.
//
// Nothing here may block the supervisor or change its exit status. A missing directory, a
// refused lock probe, an unwritable notice, a broken script and an unforkable child all mean
// the same thing - the agent was not woken - which is precisely the state a manual read
// recovers from.
const (
	// CompletionHookEvent is the wackyproc-owned hook event. wackypub core never learns
	// it exists: only wackyproc looks for this directory.
	CompletionHookEvent = "on-proc-complete"

	hooksDirName        = "hooks"
	noticeFileName      = "notice.txt"
	hookLogFileName     = "hook.log"
	sessionLockFileName = "session.lock"

	// AgentDirEnv names the owning agent's folder. It is read at run time for callers
	// whose cwd is not the agent folder, and handed back to hook scripts so a script can
	// address the same agent without guessing.
	AgentDirEnv = "WACKYPROC_AGENT_DIR"

	HookEnvProcID     = "WACKYPROC_PROC_ID"
	HookEnvTool       = "WACKYPROC_TOOL"
	HookEnvStatus     = "WACKYPROC_STATUS"
	HookEnvExitCode   = "WACKYPROC_EXIT_CODE"
	HookEnvStdoutFile = "WACKYPROC_STDOUT_FILE"
	HookEnvStderrFile = "WACKYPROC_STDERR_FILE"
	HookEnvNoticeFile = "WACKYPROC_NOTICE_FILE"
	HookEnvBin        = "WACKYPROC_BIN"
)

// errNoAgentDir marks a record that cannot be attributed to an agent, so no hook can be
// found for it. Callers degrade to "not woken".
var errNoAgentDir = errors.New("no owning agent folder recorded")

// AgentFolder is the folder whose hooks/ and session.lock belong to the agent that owns this
// record: the recorded override when there is one, otherwise the cwd the job was started
// from, which is the agent's own directory under wackypub tool dispatch.
func (m Meta) AgentFolder() string {
	if m.AgentDir != "" {
		return m.AgentDir
	}
	return m.Cwd
}

// DiscoverCompletionHooks lists executable scripts in <agentDir>/hooks/on-proc-complete/ in
// ascending leading-number order, matching wackypub's hook-chain ordering. An absent
// directory is not an error: no hook registered is the normal case and changes nothing.
func DiscoverCompletionHooks(agentDir string) ([]string, error) {
	if agentDir == "" {
		return nil, nil
	}
	hookDir := filepath.Join(agentDir, hooksDirName, CompletionHookEvent)
	entries, err := os.ReadDir(hookDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to read hooks dir %s: %w", hookDir, err)
	}
	var scripts []string
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		path := filepath.Join(hookDir, entry.Name())
		info, err := os.Stat(path)
		if err != nil {
			continue
		}
		if !info.Mode().IsRegular() || info.Mode().Perm()&0111 == 0 {
			continue
		}
		scripts = append(scripts, path)
	}
	sort.Slice(scripts, func(i, j int) bool {
		baseI := filepath.Base(scripts[i])
		baseJ := filepath.Base(scripts[j])
		numI, hasI := leadingNumber(baseI)
		numJ, hasJ := leadingNumber(baseJ)
		if hasI && hasJ {
			if numI != numJ {
				return numI < numJ
			}
			return baseI < baseJ
		}
		if hasI != hasJ {
			return hasI
		}
		return baseI < baseJ
	})
	return scripts, nil
}

func leadingNumber(name string) (int64, bool) {
	var digits []rune
	for _, r := range name {
		if unicode.IsDigit(r) {
			digits = append(digits, r)
		} else {
			break
		}
	}
	if len(digits) == 0 {
		return 0, false
	}
	n, err := strconv.ParseInt(string(digits), 10, 64)
	if err != nil {
		return 0, false
	}
	return n, true
}

// CompletionNotice is the text a woken turn is handed: one line, with the job ID as the
// whole payload. Everything else about the job (tool, status, exit code, captured
// output) belongs to wackyproc get and describe, which a turn that has the ID can reach
// on its own, so repeating it here only spent context on every wake. The full verdict
// is still recorded in the record's hook.log for an operator.
// The ID is the payload, so it is the one thing this must never lose.
func CompletionNotice(meta Meta) string {
	return "[wackyproc] A background task has finished: " + meta.ID
}

// HookFireResult reports one completion-hook decision. Skipped is empty only when at least
// one script started. Every reason is also written to the record's hook.log, so an operator
// can reconstruct why no wake happened.
type HookFireResult struct {
	Fired   []string
	Skipped string
	// Quiet marks a skip that is the ordinary outcome of an unconfigured or already
	// handled job. Those verdicts are not worth a log line on every process record;
	// the interesting ones (busy agent, failed probe, broken script) are not quiet.
	Quiet bool
}

// MaybeFireCompletionHooks is the idle-wake gate. The supervisor calls it as its last act,
// after the terminal state is on disk; status and exit code are read back from the record so
// the gate describes what an operator would see, not what the supervisor remembered.
func MaybeFireCompletionHooks(meta Meta, procDir string) HookFireResult {
	agentDir := meta.AgentFolder()
	if agentDir == "" {
		return HookFireResult{Skipped: errNoAgentDir.Error(), Quiet: true}
	}
	if isNotified(procDir) {
		return HookFireResult{Skipped: "already notified", Quiet: true}
	}
	scripts, err := DiscoverCompletionHooks(agentDir)
	if err != nil {
		return HookFireResult{Skipped: err.Error()}
	}
	if len(scripts) == 0 {
		return HookFireResult{Skipped: "no " + CompletionHookEvent + " hooks registered", Quiet: true}
	}
	busy, err := SessionLockBusy(agentDir)
	if err != nil {
		return HookFireResult{Skipped: fmt.Sprintf("session lock probe failed: %v", err)}
	}
	if busy {
		return HookFireResult{Skipped: "agent is mid-turn: wake skipped rather than queued, job left un-notified"}
	}

	status := StatusCrashed
	var exitCode *int
	if liveness, err := CheckLiveness(procDir, &meta); err == nil {
		status = liveness.Status
		exitCode = liveness.ExitCode
		// The exit marker is what wake-failed and every later reader treat as terminal;
		// write it before the hooks fire so a failed wake can return the job.
		if exitCode != nil {
			_ = writeRecord(procDir, ExitCodeFileName, strconv.Itoa(*exitCode)+"\n")
		}
	}

	notice := CompletionNotice(meta)
	noticePath := filepath.Join(procDir, noticeFileName)
	if err := os.WriteFile(noticePath, []byte(notice), 0o644); err != nil {
		return HookFireResult{Skipped: fmt.Sprintf("cannot write completion notice: %v", err)}
	}

	env, logPath := hookEnv(meta, status, exitCode, procDir, noticePath)
	fired := make([]string, 0, len(scripts))
	for _, script := range scripts {
		if err := startHookDetached(script, env, notice, logPath); err != nil {
			appendHookLog(logPath, fmt.Sprintf("script %s could not start: %v", script, err))
			continue
		}
		fired = append(fired, script)
	}
	if len(fired) == 0 {
		return HookFireResult{Skipped: "no hook script could be started"}
	}
	// Marking here means "a wake was dispatched", not "the wake turn succeeded". The
	// supervisor cannot wait for a hook it does not observe, so a hook that starts and then
	// dies is a lost wake with a hook.log line beside it rather than a re-fire storm.
	if err := MarkNotified(procDir); err != nil {
		appendHookLog(logPath, fmt.Sprintf("hook fired but the notified flag could not be written: %v", err))
	}
	appendHookLog(logPath, fmt.Sprintf("woke agent %s for job %s (%s) via %d script(s)", agentDir, meta.ID, status, len(fired)))
	return HookFireResult{Fired: fired}
}

func hookEnv(meta Meta, status string, exitCode *int, procDir, noticePath string) ([]string, string) {
	exit := ""
	if exitCode != nil {
		exit = strconv.Itoa(*exitCode)
	}
	env := []string{
		AgentDirEnv + "=" + meta.AgentFolder(),
		HookEnvProcID + "=" + meta.ID,
		HookEnvTool + "=" + meta.Tool,
		HookEnvStatus + "=" + status,
		HookEnvExitCode + "=" + exit,
		HookEnvStdoutFile + "=" + filepath.Join(procDir, StdoutFileName),
		HookEnvStderrFile + "=" + filepath.Join(procDir, StderrFileName),
		HookEnvNoticeFile + "=" + noticePath,
	}
	bin := os.Getenv(HookEnvBin)
	if bin == "" {
		if ex, err := os.Executable(); err == nil {
			bin = ex
		}
	}
	if bin != "" {
		env = append(env, HookEnvBin+"="+bin)
	}
	// WACKYPUB_BIN lets an operator (or a test) point the wake hook at a specific wackypub.
	if bin := os.Getenv("WACKYPUB_BIN"); bin != "" {
		env = append(env, "WACKYPUB_BIN="+bin)
	}
	return env, filepath.Join(procDir, hookLogFileName)
}

// startHookDetached runs one hook script in its own session so it outlives the supervisor,
// with the notice text on stdin the way wackypub hands text to a hook chain. Output goes to
// the record's hook.log, never to the job's own stdout/stderr, so waking an agent cannot
// corrupt the result somebody else reads with get.
func startHookDetached(script string, env []string, notice, logPath string) error {
	logFile, err := os.OpenFile(logPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer logFile.Close()

	cmd := exec.Command(script)
	cmd.Dir = filepath.Dir(logPath)
	// A hook never inherits the job variables: WACKYPROC_ID/PROC_DIR point at the supervisor's
	// view, and Supervised attests the SUPERVISOR, not the hook. Strip them from the inherited
	// environment so every hook, not just the example, is safe.
	base := os.Environ()
	kept := base[:0]
	for _, e := range base {
		if strings.HasPrefix(e, "WACKYPROC_SUPERVISED=") || strings.HasPrefix(e, "WACKYPROC_ID=") || strings.HasPrefix(e, "WACKYPROC_SUPERVISE_ENTRYPOINT=") || strings.HasPrefix(e, "WACKYPROC_PROC_DIR=") {
			continue
		}
		kept = append(kept, e)
	}
	cmd.Env = append(kept, env...)
	// A strings.Reader stdin is copied by a goroutine that never runs when the hook exits
	// right after Start(); hand the notice as a FILE so the child reads it directly.
	// Each hook gets its own notice file (pid suffix) so sibling and concurrent hooks never
	// share or overwrite one; there is no silent strings.Reader fallback.
	noticePath := filepath.Join(filepath.Dir(logPath), fmt.Sprintf("hook-notice.%d", os.Getpid()))
	if err := os.WriteFile(noticePath, []byte(notice), 0o644); err != nil {
		return fmt.Errorf("write hook notice: %w", err)
	}
	nf, err := os.Open(noticePath)
	if err != nil {
		return fmt.Errorf("open hook notice: %w", err)
	}
	cmd.Stdin = nf
	defer nf.Close()
	// The child holds the fd; drop the file before Start so records do not accumulate one
	// notice per hook (the fd survives the unlink).
	_ = os.Remove(noticePath)
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	detachProcess(cmd)
	if err := cmd.Start(); err != nil {
		return err
	}
	// Deliberately not waited for: the supervisor is the last process that knows this job
	// exists and it must exit on schedule. The hook is reparented, so never calling Wait
	// leaks nothing beyond an unreaped child of a process that is about to exit.
	return nil
}

func appendHookLog(logPath, line string) {
	f, err := os.OpenFile(logPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	fmt.Fprintln(f, line)
}

// WakeFailed returns a terminal record to pending after its wake hook failed, and leaves the
// verdict in hook.log. notified goes back to false with the same atomic write MarkNotified
// uses, so the next end-of-turn piggyback (or idle wake) can surface the job again.
func WakeFailed(procDir string, exitCode int, force bool) error {
	meta, err := readMeta(procDir)
	if err != nil {
		return err
	}
	// The exit marker is the authority: a job whose process is still being reaped still
	// has a recorded exit code, and wake-failed must accept it.
	status, _, ok := statusFromExitCode(procDir)
	if !ok {
		status, _, ok = statusFromMarkers(procDir)
	}
	if !force && (!ok || !isTerminal(status)) {
		return fmt.Errorf("job %s is not terminal: nothing to return to pending", meta.ID)
	}
	meta.Notified = false
	if err := writeMeta(procDir, meta); err != nil {
		return err
	}
	appendHookLog(filepath.Join(procDir, hookLogFileName), fmt.Sprintf("wake failed (exit %d), returned to pending", exitCode))
	return nil
}

// MarkNotified records that this job's completion has been surfaced to its owning agent. It
// is the single source of truth shared by all notification paths: a manual get/wait read,
// the idle wake, and the end-of-turn piggyback once that lands.
func MarkNotified(procDir string) error {
	meta, err := readMeta(procDir)
	if err != nil {
		return err
	}
	if meta.Notified {
		return nil
	}
	meta.Notified = true
	return writeMeta(procDir, meta)
}

func isNotified(procDir string) bool {
	meta, err := readMeta(procDir)
	if err != nil {
		return false
	}
	return meta.Notified
}

// writeMeta rewrites meta.json through a temp file and rename, matching the durability
// precedent in id.go and seqlock.go. Losing meta.json would strand a record that a
// supervisor may still be signalling, so a half-written file is never left in place.
func writeMeta(procDir string, meta Meta) error {
	data, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to serialize %s: %w", MetaFileName, err)
	}
	path := filepath.Join(procDir, MetaFileName)
	tmp, err := os.CreateTemp(procDir, MetaFileName+".tmp-*")
	if err != nil {
		return fmt.Errorf("failed to create temp meta: %w", err)
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		os.Remove(tmpPath)
		return fmt.Errorf("failed to write temp meta: %w", err)
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpPath)
		return fmt.Errorf("failed to close temp meta: %w", err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		os.Remove(tmpPath)
		return fmt.Errorf("failed to replace %s: %w", MetaFileName, err)
	}
	return nil
}

// markReadNotified marks every listed ID that has reached a terminal state, used by
// wait, whose successful return hands the caller a completed job. IDs whose record cannot
// be read or written are skipped: the worst case is that a later wake path surfaces that
// job once, which is strictly better than losing a completion.
func markReadNotified(cwd string, ids []string) {
	for _, id := range ids {
		if id == "" {
			continue
		}
		procDir := filepath.Join(cwd, ProcDirName, id)
		meta, err := readMeta(procDir)
		if err != nil {
			continue
		}
		if liveness, liveErr := CheckLiveness(procDir, &meta); liveErr != nil || !isTerminal(liveness.Status) {
			continue
		}
		_ = MarkNotified(procDir)
	}
}

// MaybeFireEventHooks is the idle-wake gate for events: when the agent is idle and the job
// has un-notified events, the on-proc-event hooks run with the event text as the notice.
func MaybeFireEventHooks(meta Meta, procDir string) HookFireResult {
	ev := PendingEvents(procDir)
	if len(ev) == 0 {
		return HookFireResult{Quiet: true}
	}
	agentDir := meta.AgentFolder()
	if agentDir == "" {
		return HookFireResult{Skipped: errNoAgentDir.Error(), Quiet: true}
	}
	scripts, err := DiscoverEventHooks(agentDir)
	if err != nil {
		return HookFireResult{Skipped: err.Error()}
	}
	if len(scripts) == 0 {
		return HookFireResult{Skipped: "no " + EventHookEvent + " hooks registered", Quiet: true}
	}
	busy, err := SessionLockBusy(agentDir)
	if err != nil {
		return HookFireResult{Skipped: fmt.Sprintf("session lock probe failed: %v", err)}
	}
	if busy {
		return HookFireResult{Skipped: "agent is mid-turn: event wake skipped rather than queued"}
	}
	// Claim before building the notice/env so a losing path never wakes on an event it does
	// not own.
	claimed, err := MarkEventsNotified(procDir, eventNums(ev))
	if err != nil {
		return HookFireResult{Skipped: err.Error()}
	}
	claimSet := map[int]bool{}
	for _, n := range claimed {
		claimSet[n] = true
	}
	var owned []Event
	for _, e := range ev {
		if claimSet[e.N] {
			owned = append(owned, e)
		}
	}
	ev = owned
	if len(ev) == 0 {
		return HookFireResult{Quiet: true}
	}
	text := ""
	for _, e := range ev {
		if text != "" {
			text += "\n"
		}
		text += "[wackyproc event] " + e.Job + ": " + e.Text
	}
	noticePath := filepath.Join(procDir, "event-notice.txt")
	if err := os.WriteFile(noticePath, []byte(text), 0o644); err != nil {
		return HookFireResult{Skipped: fmt.Sprintf("cannot write event notice: %v", err)}
	}
	status := StatusRunning
	if lv, err := CheckLiveness(procDir, &meta); err == nil {
		status = lv.Status
	}
	nums := make([]string, 0, len(ev))
	for _, e := range ev {
		nums = append(nums, strconv.Itoa(e.N))
	}
	env, logPath := hookEnv(meta, status, nil, procDir, noticePath)
	// No job variables in a hook environment: a hook that reads WACKYPROC_ID or Supervise
	// would see the SUPERVISOR's, not the job's, and WACKYPROC_PROC_DIR points at the record
	// the hook already lives in. Strip all three so every hook is safe, not just the example.
	filtered := env[:0]
	for _, e := range env {
		if strings.HasPrefix(e, "WACKYPROC_SUPERVISED=") || strings.HasPrefix(e, "WACKYPROC_ID=") || strings.HasPrefix(e, "WACKYPROC_SUPERVISE_ENTRYPOINT=") {
			continue
		}
		filtered = append(filtered, e)
	}
	env = filtered

	env = append(env, "WACKYPROC_EVENT_N="+strings.Join(nums, ","))
	// Mark FIRST under the same claim pattern, then start the hooks; a hook that fails to
	// start puts its events back so a later turn can still deliver them.
	fired := make([]string, 0, len(scripts))
	for _, script := range scripts {
		if err := startHookDetached(script, env, text, logPath); err != nil {
			appendHookLog(logPath, fmt.Sprintf("script %s could not start: %v", script, err))
			continue
		}
		fired = append(fired, script)
	}
	if len(fired) == 0 {
		for _, e := range ev {
			_ = ReturnEventPending(procDir, e.N)
		}
		return HookFireResult{Skipped: "no event hook script could be started"}
	}
	return HookFireResult{Fired: fired}
}

const EventHookEvent = "on-proc-event"

func eventNums(ev []Event) []int {
	out := make([]int, 0, len(ev))
	for _, e := range ev {
		out = append(out, e.N)
	}
	return out
}

// DiscoverEventHooks lists executable scripts in <agentDir>/hooks/on-proc-event/.
func DiscoverEventHooks(agentDir string) ([]string, error) {
	dir := filepath.Join(agentDir, "hooks", EventHookEvent)
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var out []string
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		p := filepath.Join(dir, e.Name())
		if st, err := os.Stat(p); err == nil && st.Mode()&0o111 != 0 {
			out = append(out, p)
		}
	}
	sort.Strings(out)
	return out, nil
}

func pidAlive(pid int) bool {
	proc, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	return proc.Signal(syscall.Signal(0)) == nil
}
