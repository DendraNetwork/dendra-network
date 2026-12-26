package podtool

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	websearcher "github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/searcher"
)

// sharedFolders are those of a pod that every user can write in. The miner's home is the first: a program of the search could leave
// there a file that the miner takes for its own.
var sharedFolders = []string{"/tmp", "/var/tmp", "/dev/shm", "/dev/mqueue", "/run/lock"}

func keepPod(ctx context.Context, o podOptions, say io.Writer) error {
	if user := os.Geteuid(); user != 0 {
		return fmt.Errorf("the pod was started by user %d, and the search needs 0, root, to give each of its programs a user of its own: start the image with its default user", user)
	}
	door, searcher, err := o.programs()
	if err != nil {
		return err
	}
	lock, err := alone(ctx, filepath.Join(o.run, "lock"), say)
	if err != nil {
		return err
	}
	defer lock.Close()
	with := "with the web engines and the open sources"
	if o.sources {
		with = "with the open sources only"
	}
	fmt.Fprintf(say, "on for %s, %s.\n", o.models, with)
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	ended := make(chan error, 3)
	running := 2
	go func() { ended <- door.keep(ctx, say) }()
	go func() { ended <- searcher.keep(ctx, say) }()
	if !o.sources {
		running++
		go func() {
			if err := keepTool(ctx, o.root, say); err != nil && ctx.Err() == nil {
				fmt.Fprintf(say, "the web engines are left out and the open sources stay: %v.\n", err)
			}
			ended <- nil
		}()
	}
	var why error
	for range running {
		// The door and the searcher are of no use without each other.
		if err := <-ended; err != nil {
			why = errors.Join(why, err)
			stop()
		}
	}
	return why
}

// alone waits until the search of an earlier start of the pod has ended: each would stop the programs of the other. The kernel gives
// the lock back when its holder ends, however it ends.
func alone(ctx context.Context, path string, say io.Writer) (*os.File, error) {
	lock, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	for told := false; ; told = true {
		err := unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if err == nil || ctx.Err() != nil {
			return lock, nil
		}
		if !errors.Is(err, unix.EWOULDBLOCK) {
			return nil, errors.Join(fmt.Errorf("%s cannot be locked: %w", path, err), lock.Close())
		}
		if !told {
			fmt.Fprintln(say, "waiting for the search of the earlier start of this pod to end.")
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// programs makes the pod ready for the search, and says how its two programs of dendra-miner are started.
func (o podOptions) programs() (door, searcher program, err error) {
	self, err := os.Executable()
	if err != nil {
		return door, searcher, err
	}
	syscall.Umask(0o022)
	// Each socket has a folder of its own, that its program owns and that the group of the one caller may enter.
	if err := errors.Join(keepInherited(), shut(sharedFolders), os.MkdirAll(o.run, 0o711), os.Chmod(o.run, 0o711)); err != nil {
		return door, searcher, err
	}
	at := func(name string) string { return filepath.Join(o.run, name) }
	socket := func(path string, caller int) folder {
		return folder{path: path, group: caller, mode: 0o710, most: socketsMax}
	}
	engines, image := filepath.Join(o.root, "run/door"), o.image
	if o.sources {
		engines, image = at("engines"), ""
	}
	small := []string{"GOMAXPROCS=4", "GOMEMLIMIT=48MiB"}
	door = program{
		Name: "search door", User: DoorUser, Folder: "/", heard: true,
		Command:     []string{self, "search-door", "--open", at("open/door.sock"), "--lease", at("lease/lease.sock"), "--engines", filepath.Join(engines, "door.sock")},
		environment: func() []string { return small },
		folders:     []folder{socket(at("open"), SearcherUser), socket(at("lease"), SearcherUser), socket(engines, User)},
	}
	searcher = program{
		Name: "searcher", User: SearcherUser, Folder: "/", UnixOnly: true, heard: true,
		Command: []string{self, "searcher", "--pod", "--cards", "1", "--machines", strconv.Itoa(o.machines), "--state", o.state,
			"--ask", at("ask/ask.sock"), "--door", at("open/door.sock"), "--lease", at("lease/lease.sock"), "--tool", filepath.Join(o.root, "run/ask/ask.sock")},
		environment: func() []string { return append([]string{websearcher.ToolImageVariable + "=" + image}, small...) },
		folders:     []folder{socket(at("ask"), MinerUser), {path: o.state, group: SearcherUser, mode: 0o700, most: stateMax, kept: true}},
	}
	return door, searcher, nil
}

// keepInherited keeps for this program the files that the pod left open in it: a child would have them too.
func keepInherited() error {
	entries, err := os.ReadDir("/proc/self/fd")
	for _, e := range entries {
		if n, err := strconv.Atoi(e.Name()); err == nil && n > 2 {
			syscall.CloseOnExec(n)
		}
	}
	return err
}

// shut leaves a folder that everyone can write in to root and to the group of the miner. The others can still list it.
func shut(folders []string) error {
	for _, path := range folders {
		info, err := os.Stat(path)
		if errors.Is(err, fs.ErrNotExist) || err == nil && info.Mode()&0o002 == 0 {
			continue
		}
		if err == nil {
			err = errors.Join(os.Chown(path, -1, MinerUser), os.Chmod(path, info.Mode()&(os.ModeSticky|0o775)|0o070))
		}
		if err != nil {
			return err
		}
	}
	return nil
}
