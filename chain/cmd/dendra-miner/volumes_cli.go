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

// volumesCLI is the one-shot engine-volumes service of the mainnet kit (deploy/mainnet-miner/docker-compose.yml,
// G76). The engines run as user 65532, not root, and write their models into named volumes. A fresh volume takes the
// owner of the image directory it is first mounted on: this service mounts each model volume on a directory of the
// miner's image owned by 65532 (docker/Dockerfile.miner-go), before any engine starts, and checks that it can write
// there. A volume an engine run as root created earlier keeps its owner: it is refused here, by name of its mount
// point, so that the engines do not start and fail one pull later. It opens no key, reads no settings and makes no
// network call.
func volumesCLI(args []string) int {
	return checkVolumes(args, os.Stderr)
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
