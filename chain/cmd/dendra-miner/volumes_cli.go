package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

func init() {
	verbs["volumes"] = volumesCLI
	verbsWithoutNetwork["volumes"] = true
}

// volumesCLI rejects volumes the engine cannot write before the first model download.
func volumesCLI(args []string) int {
	if len(args) < 3 || args[0] != "--model-tools" {
		return checkVolumes(args, os.Stderr)
	}
	if code := checkVolumes(args[2:], os.Stderr); code != 0 {
		return code
	}
	executable, err := os.Executable()
	if err == nil {
		err = stageModelFetcher(args[1], executable)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "volumes: cannot install the verified model fetcher:", err)
		return exitRefused
	}
	return 0
}

// stageModelFetcher passes the image's binary to the initializers without mounting any engine data over it.
func stageModelFetcher(dir, executable string) error {
	src, err := os.Open(executable)
	if err != nil {
		return err
	}
	defer src.Close()
	dst, err := os.CreateTemp(dir, ".model-tools-*")
	if err != nil {
		return err
	}
	defer os.Remove(dst.Name())
	_, err = io.Copy(dst, src)
	if err := errors.Join(err, dst.Chmod(0o555), dst.Close()); err != nil {
		return err
	}
	return os.Rename(dst.Name(), filepath.Join(dir, "dendra-miner"))
}

func checkVolumes(dirs []string, stderr io.Writer) int {
	if len(dirs) == 0 {
		fmt.Fprintln(stderr, "volumes takes the directories the engine volumes are mounted on")
		return exitRefused
	}
	uid := effectiveUID()
	if uid == 0 {
		fmt.Fprintln(stderr, "volumes refused: it runs as root (uid 0), and a check made as root says nothing of user 65532")
		return exitRefused
	}
	bad := 0
	for _, d := range dirs {
		if err := writable(d); err != nil {
			bad++
			fmt.Fprintf(stderr, "volumes refused: %s is not writable by user %d: %v. The volume was likely created by an "+
				"engine run as root before the engines ran as user 65532: remove that model volume (the engine pulls its "+
				"models again) and start the kit again.\n", d, uid, err)
		}
	}
	if bad > 0 {
		return exitRefused
	}
	fmt.Fprintf(os.Stdout, "volumes: %d engine volume(s) writable by user %d\n", len(dirs), uid)
	return 0
}

// writable creates and removes one file in dir: the only proof that the user can write there, whatever the mode bits,
// the owner or a read-only mount say.
func writable(dir string) error {
	st, err := os.Stat(dir)
	if err != nil {
		return err
	}
	if !st.IsDir() {
		return errors.New("not a directory")
	}
	f, err := os.CreateTemp(dir, ".dendra-write-check-*")
	if err != nil {
		return err
	}
	name := f.Name()
	cerr := f.Close()
	rerr := os.Remove(filepath.Clean(name))
	return errors.Join(cerr, rerr)
}
