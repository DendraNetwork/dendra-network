package podtool

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

// tooMuch says what the program took beyond its limits, or nothing, and how many processes it has.
func (p program) tooMuch(proc string) (why string, running int, err error) {
	all, err := processesOf(proc, p.User)
	if err != nil {
		return "", 0, fmt.Errorf("the memory of the %s cannot be read, so it is not used: %w", p.Name, err)
	}
	var memory int64
	threads := 0
	for _, one := range all {
		memory += one.memory
		threads += one.threads
	}
	if threads > threadsMax {
		return fmt.Sprintf("runs %d threads, over its %d", threads, threadsMax), len(all), nil
	}
	if memory > memoryMax {
		return fmt.Sprintf("used %d MB of memory, over its %d", memory>>20, memoryMax>>20), len(all), nil
	}
	for _, f := range p.folders {
		size, err := folderSize(f.path)
		if err != nil {
			return "", 0, fmt.Errorf("a folder of the %s cannot be read, so it is not used: %w", p.Name, err)
		}
		if size > f.most {
			why := fmt.Sprintf("wrote %d KB in %s, over its %d", size>>10, strings.TrimPrefix(f.path, p.Root), f.most>>10)
			if f.kept {
				why += ". Remove what is in that folder"
			}
			return why, len(all), nil
		}
	}
	held, err := nameless(proc, p.User, all)
	if err != nil {
		return "hides the files that it holds open", len(all), nil
	}
	if held > namelessMax {
		return fmt.Sprintf("holds %d KB in files without a name, over its %d", held>>10, namelessMax>>10), len(all), nil
	}
	return "", len(all), nil
}

type fileID struct{ dev, ino uint64 }

// takes is the room of a file, the larger of what it says and what it has on the disk.
func takes(info fs.FileInfo) (fileID, int64) {
	size := int64(0)
	if info.Mode().IsRegular() {
		size = info.Size()
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fileID{}, size
	}
	return fileID{st.Dev, st.Ino}, max(size, st.Blocks*512)
}

// folderSize adds up what a folder holds, without following a link. Each name counts, whatever it stands for.
func folderSize(folder string) (total int64, err error) {
	err = filepath.WalkDir(folder, func(path string, e fs.DirEntry, err error) error {
		if errors.Is(err, fs.ErrNotExist) && path != folder { // removed since it was listed
			return nil
		} else if err != nil {
			return err
		}
		if info, err := e.Info(); err == nil && path != folder {
			_, size := takes(info)
			total += max(size, nameCost)
		}
		return nil
	})
	return total, err
}

// nameless adds up the files that processes hold open and that no folder shows: those they removed, and those made without a name,
// on the disk or in memory. The kernel shows that list to the owner of the process, or to rights that a pod does not give its root. So
// this thread takes the owner's number for a moment, for files only: the program gets no hold on this process by it.
func nameless(proc string, owner int, all []process) (total int64, err error) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	group, _ := unix.SetfsgidRetGid(owner)
	user, _ := unix.SetfsuidRetUid(owner)
	defer func() {
		_, _ = unix.SetfsuidRetUid(user)
		_, _ = unix.SetfsgidRetGid(group)
	}()
	// The kernel shows nobody the list of a thread that ends, and gives it back.
	gone := func(err error, thread string) bool {
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ESRCH) {
			return true
		}
		s, _ := readStatus(thread, owner)
		return !s.alive
	}
	seen := map[fileID]bool{}
	for _, p := range all {
		threads := filepath.Join(proc, strconv.Itoa(p.pid), "task") // each can have a list of its own
		tasks, err := os.ReadDir(threads)
		if err != nil && !gone(err, filepath.Dir(threads)) {
			return 0, err
		}
		for _, t := range tasks {
			thread := filepath.Join(threads, t.Name())
			folder := filepath.Join(thread, "fd")
			files, err := os.ReadDir(folder)
			if err != nil && !gone(err, thread) {
				return 0, err
			}
			for _, f := range files {
				info, err := os.Stat(filepath.Join(folder, f.Name()))
				if err != nil {
					if !gone(err, thread) {
						return 0, err
					}
					continue
				}
				st, ok := info.Sys().(*syscall.Stat_t)
				if id, size := takes(info); ok && st.Nlink == 0 && info.Mode().IsRegular() && !seen[id] {
					seen[id] = true
					total += size
				}
			}
		}
	}
	return total, nil
}

type process struct {
	pid     int
	memory  int64
	threads int
}

// processesOf lists the processes of a user, as /proc shows them. One that ended and that nobody collected is none: it takes
// nothing, and no signal removes it.
func processesOf(proc string, user int) ([]process, error) {
	entries, err := os.ReadDir(proc)
	if err != nil {
		return nil, err
	}
	var out []process
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		s, err := readStatus(filepath.Join(proc, e.Name()), user)
		if err != nil {
			return nil, err
		}
		if s.ended && s.threads > 1 {
			// Its first thread ended and others go on. The kernel then shows the memory of the process with those only.
			tasks, _ := os.ReadDir(filepath.Join(proc, e.Name(), "task"))
			for _, t := range tasks {
				one, err := readStatus(filepath.Join(proc, e.Name(), "task", t.Name()), user)
				if err != nil {
					return nil, err
				}
				s.memory = max(s.memory, one.memory)
			}
			s.ended = false
		}
		if s.mine && !s.ended {
			out = append(out, process{pid, s.memory, s.threads})
		}
	}
	return out, nil
}

type status struct {
	mine, ended bool
	alive       bool // it has memory, were it none
	threads     int
	memory      int64
}

func readStatus(folder string, user int) (s status, err error) {
	b, err := os.ReadFile(filepath.Join(folder, "status"))
	if err != nil { // it ended since it was listed
		return status{}, nil
	}
	for line := range strings.Lines(string(b)) {
		switch words := strings.Fields(line); {
		case len(words) == 5 && words[0] == "Uid:": // the real number, then the one it acts with
			s.mine = words[1] == strconv.Itoa(user) || words[2] == strconv.Itoa(user)
		case len(words) >= 2 && words[0] == "State:":
			s.ended = words[1] == "Z" || words[1] == "X"
		case len(words) == 2 && words[0] == "Threads:":
			s.threads, _ = strconv.Atoi(words[1])
		case len(words) == 3 && words[0] == "VmRSS:":
			kb, err := strconv.ParseInt(words[1], 10, 64)
			if err != nil {
				return s, fmt.Errorf("the memory of a process: %w", err)
			}
			s.memory, s.alive = kb<<10, true
		}
	}
	return s, nil
}
