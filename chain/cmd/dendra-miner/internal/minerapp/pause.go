//go:build linux

package minerapp

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	ownerStop  = "Stopped by request"
	memoryStop = "Memory check in progress"
)

// Stop requests belong to a slot. A memory check temporarily stops only
// the container it recorded on this boot. A later start ends either pause.
func (i *installation) pause(t target, now time.Time) string {
	if t.State != "exited" || t.CID == "" {
		return ""
	}
	started, err := time.Parse(time.RFC3339Nano, t.Started)
	if err != nil { // an old mark must not hide a later crash
		return ""
	}
	mark := filepath.Join(i.root, "app", "stopped-"+strconv.Itoa(t.Slot))
	if info, err := os.Lstat(mark); err == nil && info.Mode().IsRegular() && !info.ModTime().Before(started) && !info.ModTime().After(now) {
		return ownerStop
	}
	path := filepath.Join(t.Dir, "memtest.window")
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return ""
	}
	defer f.Close()
	info, err := f.Stat()
	// Allow the five-minute worker deadline plus time for Docker to stop and restore both services.
	if err != nil || !info.Mode().IsRegular() || info.ModTime().Before(started) || info.ModTime().After(now) || now.Sub(info.ModTime()) > 10*time.Minute {
		return ""
	}
	raw, err := io.ReadAll(io.LimitReader(f, 65537))
	var w struct {
		Boot       string
		PID        int
		Serving    bool
		Containers struct{ Miner string }
	}
	if err != nil || len(raw) > 65536 || json.Unmarshal(raw, &w) != nil || w.Serving || w.Containers.Miner != t.CID || w.PID <= 0 || w.Boot == "" {
		return ""
	}
	boot, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil || strings.TrimSpace(string(boot)) != w.Boot {
		return ""
	}
	if _, err := os.Stat(filepath.Join("/proc", strconv.Itoa(w.PID))); err != nil {
		return ""
	}
	return memoryStop
}
