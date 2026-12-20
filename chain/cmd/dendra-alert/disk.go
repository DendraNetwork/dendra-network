package main

import (
	"fmt"
	"math"
	"math/bits"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// The disk check reads the file systems used by the node homes and their data directories, as the host check does.
// It fires on two conditions:
//
//   - early: the space used has reached DENDRA_ALERT_DISK_MAX_USED_PCT percent. The owner needs weeks to grow the
//     disk, so this is the one that leaves time.
//   - urgent: the free space is under DENDRA_ALERT_DISK_MIN_FREE_GIB GiB.
//
// The figures are the ones df prints: free is Bavail (what a process that is not root may still write), and the
// percentage is used / (used + Bavail) rounded up, with used = Blocks - Bfree.
//
// The defaults (75 percent, 10 GiB) are the thresholds of dendra/ops/hote/mainnet-host/dendra_host.sh::check_disk
// (warn at 75 %, fail under 10 GiB).
const (
	setDiskPath   = "DENDRA_ALERT_DISK_PATH"
	setDiskMaxPct = "DENDRA_ALERT_DISK_MAX_USED_PCT"
	setDiskMinGiB = "DENDRA_ALERT_DISK_MIN_FREE_GIB"
	nodeDiskRoot  = "/srv/dendra"
)

// diskStat is what statfs gives, in the units of the file system.
type diskStat struct {
	blockSize uint64
	blocks    uint64 // Blocks: size of the file system in blocks
	free      uint64 // Bfree: free blocks, those reserved for root included
	avail     uint64 // Bavail: free blocks a process that is not root can use
	device    uint64
}

// loadDiskConfig reads the three disk settings.
func loadDiskConfig(get func(string) string, c *config) error {
	c.diskPath = get(setDiskPath)
	if !filepath.IsAbs(c.diskPath) {
		return fmt.Errorf("%s must be an absolute path (read %q)", setDiskPath, c.diskPath)
	}
	raw := get(setDiskMaxPct)
	v, err := strconv.ParseUint(raw, 10, 64)
	if err != nil || v < 1 || v > 100 {
		return fmt.Errorf("%s must be a whole number from 1 to 100 (read %q)", setDiskMaxPct, raw)
	}
	c.diskMaxPct = v
	raw = get(setDiskMinGiB)
	// At most 2^20 GiB (a pebibyte): the floor is compared in bytes, v << 30, which must not overflow.
	if v, err = strconv.ParseUint(raw, 10, 64); err != nil || v < 1 || v > 1<<20 {
		return fmt.Errorf("%s must be a whole number from 1 to 1048576 (read %q)", setDiskMinGiB, raw)
	}
	c.diskMinGiB = v
	return nil
}

func (a *app) checkDisk() checkResult {
	var paths []string
	seenPath := map[string]bool{}
	add := func(path string) {
		if !seenPath[path] {
			paths = append(paths, path)
			seenPath[path] = true
		}
	}
	add(a.cfg.diskPath)
	mounts, err := os.ReadFile(a.mountInfo)
	if err != nil {
		return checkResult{Err: err}
	}
	// The kernel escapes whitespace and backslashes in mountinfo paths.
	unescape := strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`)
	var targets []string
	for _, line := range strings.Split(strings.TrimSpace(string(mounts)), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 6 {
			return checkResult{Err: fmt.Errorf("incomplete mount table in %s", a.mountInfo)}
		}
		targets = append(targets, unescape.Replace(fields[4]))
	}
	for _, root := range []string{a.cfg.diskPath, a.nodeRoot} {
		for _, node := range []string{"node", "validator"} {
			home := filepath.Join(root, node, "home")
			data := filepath.Join(home, "data")
			// A missing data directory is normal before initialization. Keep an unreadable one as a target.
			if _, err := os.Lstat(data); !os.IsNotExist(err) {
				add(data)
				if real, err := filepath.EvalSymlinks(data); err == nil {
					for _, target := range targets {
						if strings.HasPrefix(target, real+string(filepath.Separator)) {
							add(target)
						}
					}
				}
			}
			if _, err := os.Lstat(home); !os.IsNotExist(err) {
				add(home)
			}
		}
	}
	result := checkResult{diskAliases: map[string]string{}}
	var notes []string
	devices := map[uint64]string{}
	for _, path := range paths {
		key := "disk"
		if path != a.cfg.diskPath {
			key = "disk:" + path
		}
		st, err := a.statfs(path)
		if err == nil {
			old := key
			if existing, seen := devices[st.device]; seen {
				result.diskAliases[old] = existing
				continue
			}
			if path != a.cfg.diskPath {
				key = fmt.Sprintf("disk:dev-%d", st.device)
			}
			devices[st.device] = key
			result.diskAliases[old] = key
		}
		r := a.checkDiskPath(path, key, st, err)
		if r.Note != "" {
			notes = append(notes, r.Note)
		}
		result.Findings = append(result.Findings, r.Findings...)
	}
	result.Note = strings.Join(notes, "; ")
	return result
}

func (a *app) checkDiskPath(path, key string, st diskStat, err error) checkResult {
	read := "df -h " + path
	unreadable := func(why string) checkResult {
		return checkResult{Findings: []finding{{
			Key: key, Fingerprint: "unreadable", Read: read,
			Text: fmt.Sprintf("The free space of %s is ?: %s.", path, clean(why, 200)),
		}}}
	}
	if err != nil {
		return unreadable("statfs failed")
	}
	if st.blockSize == 0 || st.blocks == 0 || st.free > st.blocks || st.avail > st.free || st.blockSize > math.MaxUint64/st.blocks {
		return unreadable("statfs answered figures that do not fit together")
	}
	used := st.blocks - st.free
	total := used + st.avail
	if total == 0 {
		return unreadable("statfs reports a file system with no usable space")
	}
	hi, lo := bits.Mul64(used, 100)
	pct, remainder := bits.Div64(hi, lo, total)
	if remainder != 0 {
		pct++ // rounded up, as df prints it
	}
	avail := st.avail * st.blockSize
	freeGiB := avail >> 30
	note := fmt.Sprintf("%s is %d %% used, %d GiB free", path, pct, freeGiB)
	switch {
	case avail < a.cfg.diskMinGiB<<30:
		return checkResult{Note: note, Findings: []finding{{
			Key: key, Fingerprint: "urgent", Read: read,
			Text: fmt.Sprintf("Urgent: %s is %d %% used with %d GiB free, under the floor of %d GiB. A full filesystem stops the nodes that use it.",
				path, pct, freeGiB, a.cfg.diskMinGiB),
		}}}
	case pct >= a.cfg.diskMaxPct:
		return checkResult{Note: note, Findings: []finding{{
			Key: key, Fingerprint: "early", Read: read,
			Text: fmt.Sprintf("%s is %d %% used (limit %d %%) with %d GiB free. Growing the disk takes weeks.",
				path, pct, a.cfg.diskMaxPct, freeGiB),
		}}}
	}
	return checkResult{Note: note}
}
