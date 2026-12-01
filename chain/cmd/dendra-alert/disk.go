package main

import (
	"fmt"
	"path/filepath"
	"strconv"
)

// The disk check reads the file system that holds the node homes (DENDRA_ALERT_DISK_PATH) with statfs and fires on
// two conditions:
//
//   - early: the space used has reached DENDRA_ALERT_DISK_MAX_USED_PCT percent. The owner needs weeks to grow the
//     disk and the access node keeps every block, about 250 MB a day, so this is the one that leaves time.
//   - urgent: the free space is under DENDRA_ALERT_DISK_MIN_FREE_GIB GiB. When the disk is full both nodes stop.
//
// The figures are the ones df prints: free is Bavail (what a process that is not root may still write), and the
// percentage is used / (used + Bavail) rounded up, with used = Blocks - Bfree.
//
// The defaults (75 percent, 10 GiB) are the thresholds of dendra/ops/hote/mainnet-host/dendra_host.sh::check_disk
// (warn at 75 %, fail under 10 GiB), and so is the figure of 250 MB a day, counted there as 256000 KiB: keep the
// two equal.
const (
	setDiskPath   = "DENDRA_ALERT_DISK_PATH"
	setDiskMaxPct = "DENDRA_ALERT_DISK_MAX_USED_PCT"
	setDiskMinGiB = "DENDRA_ALERT_DISK_MIN_FREE_GIB"

	diskBlocksKiBPerDay = 256000 // the growth of the access node, as dendra_host.sh::check_disk counts it
)

// diskStat is what statfs gives, in the units of the file system.
type diskStat struct {
	blockSize uint64
	blocks    uint64 // Blocks: size of the file system in blocks
	free      uint64 // Bfree: free blocks, those reserved for root included
	avail     uint64 // Bavail: free blocks a process that is not root can use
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
	path := a.cfg.diskPath
	read := "df -h " + path
	unreadable := func(why string) checkResult {
		return checkResult{Findings: []finding{{
			Key: "disk", Fingerprint: "unreadable", Read: read,
			Text: fmt.Sprintf("The free space of %s is ?: %s. Both nodes stop when the disk is full.", path, clean(why, 200)),
		}}}
	}
	st, err := a.statfs(path)
	if err != nil {
		return unreadable(err.Error())
	}
	if st.blockSize == 0 || st.blocks == 0 || st.free > st.blocks || st.avail > st.free {
		return unreadable("statfs answered figures that do not fit together")
	}
	used := (st.blocks - st.free) * st.blockSize
	avail := st.avail * st.blockSize
	if used+avail == 0 {
		return unreadable("statfs reports a file system with no usable space")
	}
	pct := (used*100 + (used + avail) - 1) / (used + avail) // rounded up, as df prints it
	freeGiB := avail >> 30
	days := avail / 1024 / diskBlocksKiBPerDay
	note := fmt.Sprintf("%s is %d %% used, %d GiB free (about %d days of blocks at 250 MB a day)", path, pct, freeGiB, days)
	switch {
	case avail < a.cfg.diskMinGiB<<30:
		return checkResult{Note: note, Findings: []finding{{
			Key: "disk", Fingerprint: "urgent", Read: read,
			Text: fmt.Sprintf("Urgent: %s is %d %% used with %d GiB free, under the floor of %d GiB; about %d days of blocks are left at 250 MB a day. When it is full both nodes stop.",
				path, pct, freeGiB, a.cfg.diskMinGiB, days),
		}}}
	case pct >= a.cfg.diskMaxPct:
		return checkResult{Note: note, Findings: []finding{{
			Key: "disk", Fingerprint: "early", Read: read,
			Text: fmt.Sprintf("%s is %d %% used (limit %d %%) with %d GiB free; about %d days of blocks are left at 250 MB a day. Growing the disk takes weeks.",
				path, pct, a.cfg.diskMaxPct, freeGiB, days),
		}}}
	}
	return checkResult{Note: note}
}
