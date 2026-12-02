package main

import (
	"flag"
	"fmt"
	"os"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/hw"
)

func init() { verbs["probe"] = probeCLI }

// probeCLI is the reader of the machine. `probe --hw --out <dir>` is hw_reader.py: it reads the cards and the
// host and writes the private detail into dir, every hour or once with --once. It opens no keyring, starts no
// chain CLI and makes no network call, so it runs in the hw-reader service, which has neither a key nor a
// network (G67). --root reads /proc and /sys under another directory (the equivalence bench's fabricated
// machine). `probe --role` (deploy/hw_probe.sh --role) is not ported yet.
func probeCLI(args []string) int {
	flags := flag.NewFlagSet("dendra-miner probe", flag.ContinueOnError)
	hwMode := flags.Bool("hw", false, "read the private hardware detail")
	role := flags.Bool("role", false, "say the role of this machine: miner, judge or refused")
	out := flags.String("out", "", "directory the detail is written to (--hw)")
	once := flags.Bool("once", false, "one reading, then exit (--hw)")
	root := flags.String("root", "/", "directory /proc and /sys are read under (--hw)")
	if err := flags.Parse(args); err != nil || flags.NArg() != 0 || *hwMode == *role {
		fmt.Fprintln(os.Stderr, "probe takes exactly one of --hw or --role")
		return exitRefused
	}
	if *role {
		fmt.Fprintln(os.Stderr, "probe --role is not ported yet: deploy/hw_probe.sh --role decides the role")
		return exitUnproven
	}
	if *out == "" {
		fmt.Fprintln(os.Stderr, "probe --hw needs --out")
		return exitRefused
	}
	// The free disk is read where the detail is written: in the kit, the volume beside the miner's.
	env := environment()
	env["DENDRA_HW_DIR"] = *out
	for {
		d := hw.Read(env, hw.Exec, *root, time.Now(), 250*time.Millisecond)
		if err := hw.Write(*out, d); err != nil {
			fmt.Printf("hardware detail not written (%s)\n", "write refused")
			if *once {
				return exitFailed
			}
		} else {
			fmt.Printf("hardware detail read: cards %s %s (%d), next reading in %d min\n", d.CardsState, d.CardsReason, len(d.Cards), int(hw.Period.Minutes()))
		}
		if *once {
			return exitStopped
		}
		time.Sleep(hw.Period)
	}
}
