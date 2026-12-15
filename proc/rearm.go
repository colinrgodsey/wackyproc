package proc

import (
	"fmt"
	"path/filepath"
)

// Rearm starts a new job from a finished one: same tool, args, cwd and agent folder as
// recorded in the old record's meta.json. The tool is resolved again the way run does
// (<cwd>/tools/<tool>, no PATH fallback), so a job whose tool has been unlinked since is
// refused rather than run from a stale path. The link is recorded on the new record as
// rearmed_from and rearm_count; the old record is left alone and can be pruned as usual.
func Rearm(cwd, id string) (string, error) {
	dir := filepath.Join(cwd, ProcDirName, id)
	meta, err := readMeta(dir)
	if err != nil {
		return "", err
	}
	lv, err := CheckLiveness(dir, &meta)
	if err != nil {
		return "", err
	}
	if !isTerminal(lv.Status) {
		return "", fmt.Errorf("job %s is still running (%s): rearm only finished jobs", id, lv.Status)
	}
	// Resolve the tool the way run does; an unlinked tool refuses instead of running stale.
	if _, err := ResolveToolPath(meta.Cwd, meta.Tool); err != nil {
		return "", err
	}
	// The lineage goes into the INITIAL meta.json so nothing rewrites the record after the
	// job starts and races MarkNotified or wake-failed.
	return RunWithOptions(meta.Cwd, meta.Tool, meta.Args, nil, RunOpts{
		AgentDir:    meta.AgentDir,
		RearmedFrom: id,
		RearmCount:  meta.RearmCount + 1,
	})
}
