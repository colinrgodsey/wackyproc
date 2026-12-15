package proc

import (
	"fmt"
	"os"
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
	toolPath := filepath.Join(meta.Cwd, "tools", meta.Tool)
	if st, err := os.Lstat(toolPath); err != nil || st.Mode()&0o111 == 0 {
		return "", fmt.Errorf("tool %q is no longer executable at %s: rearm refuses", meta.Tool, toolPath)
	}
	newID, err := Run(meta.Cwd, meta.Tool, meta.Args, nil)
	if err != nil {
		return "", err
	}
	newDir := filepath.Join(cwd, ProcDirName, newID)
	nmeta, err := readMeta(newDir)
	if err != nil {
		return "", err
	}
	nmeta.RearmedFrom = id
	nmeta.RearmCount = meta.RearmCount + 1
	if err := writeMeta(newDir, nmeta); err != nil {
		return "", err
	}
	return newID, nil
}
