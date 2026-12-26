package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/hostcmd"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/hw"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/workmodel"
)

const probePeriod = 5 * time.Minute

func init() { verbs["probe"] = probeCLI }

// probeCLI is the reader of the machine. `probe --hw --out <dir>` is hw_reader.py: it reads the cards and the
// host and writes the private detail into dir, every five minutes or once with --once. It opens no keyring, starts no
// chain CLI and makes no network call, so it runs in the hw-reader service, which has neither a key nor a
// network (G67). --root reads /proc and /sys under another directory (the equivalence bench's fabricated
// machine). `probe --role` (deploy/hw_probe.sh --role) is not ported yet.
func probeCLI(args []string) int {
	flags := flag.NewFlagSet("dendra-miner probe", flag.ContinueOnError)
	hwMode := flags.Bool("hw", false, "read the private hardware detail")
	daily := flags.Bool("daily-budget", false, "read the daily card memory sample from standard input")
	installed := flags.String("installed-small", "", "retain an installed small model while card memory is unread")
	first := flags.Bool("first-install", false, "apply the first card reading on a new installation")
	work := flags.Bool("work-model", false, "print the work model selected by this reading")
	role := flags.Bool("role", false, "say the role of this machine: miner, judge or refused")
	out := flags.String("out", "", "directory the detail is written to (--hw)")
	once := flags.Bool("once", false, "one reading, then exit (--hw)")
	root := flags.String("root", "/", "directory /proc and /sys are read under (--hw)")
	usage := func(reason string) int {
		fmt.Fprintln(os.Stderr, reason, "Check for missing or combined options with "+hostcmd.Miner("probe --help")+".")
		return exitRefused
	}
	if err := flags.Parse(args); err != nil || flags.NArg() != 0 {
		return usage("Invalid probe arguments. Choose one of --hw, --role or --daily-budget.")
	}
	if *daily {
		if *hwMode || *role || *out == "" || *work {
			return usage("--daily-budget needs --out and cannot be combined with --hw, --role or --work-model.")
		}
		d, err := workmodel.UpdateBudget(*out, os.Stdin, *first, time.Now(), *installed)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			fmt.Fprintln(os.Stderr, "The kit needs one reliable memory reading per card. Check nvidia-smi and run "+hostcmd.Update("")+" to check the model again.")
			return exitUnproven
		}
		if notice := d.Notice(); notice != "" {
			fmt.Fprintln(os.Stderr, notice)
		}
		if d.State == "unread" {
			fmt.Fprintln(os.Stderr, d.Refusal("", ""))
			fmt.Println("unread")
			return exitStopped
		}
		if d.Model == "" {
			fmt.Println("insufficient")
		} else {
			fmt.Println(d.Model)
		}
		return exitStopped
	}
	if *hwMode == *role || (*first && !*work) {
		return usage("Invalid probe mode. Choose --hw or --role. With --hw, --first-install needs --work-model.")
	}
	if *work && (!*hwMode || !*once) {
		return usage("--work-model needs both --hw and --once.")
	}
	if *role {
		fmt.Fprintln(os.Stderr, "probe --role is not ported yet: deploy/hw_probe.sh --role decides the role")
		return exitUnproven
	}
	if *out == "" {
		return usage("probe --hw needs --out. Choose a writable output directory.")
	}
	// The free disk is read where the detail is written: in the kit, the volume beside the miner's.
	env := environment()
	env["DENDRA_HW_DIR"] = *out
	for {
		if env["DENDRA_WSL_HOST_MOUNT"] != "" {
			if err := writeDiskSample(filepath.Join(*out, windowsDiskSample), windowsDiskProbe, readDiskSpace); err != nil {
				fmt.Fprintln(os.Stderr, "Windows disk reading could not be written:", err)
			}
		}
		d := hw.Read(env, hw.Exec, *root, time.Now(), 250*time.Millisecond)
		if len(d.Cards) > 0 {
			d.CUDA = hw.DriverCUDA(hw.Exec)
		}
		if err := hw.Write(*out, d); err != nil {
			fmt.Printf("hardware detail not written (%s)\n", "write refused")
			if *once {
				return exitFailed
			}
		} else {
			if *work || env["DENDRA_NETWORK"] == "mainnet" {
				if err := workmodel.Record(*out, d); err != nil {
					fmt.Fprintln(os.Stderr, "Card memory could not be recorded. Check df -h for space and restore write access to the hardware folder. Retry the probe.")
					if *once {
						return exitFailed
					}
				}
			}
			if err := writeTelemetryProbe(*out, *root, d, hw.ReadCardTelemetry(hw.Exec, d.Cards)); err != nil {
				fmt.Println("telemetry hardware snapshot could not be written")
				if *once {
					return exitFailed
				}
			}
			if *work {
				rows, err := hw.ColdBudget(hw.Exec)
				var sampled workmodel.Decision
				if err == nil {
					sampled, err = workmodel.UpdateBudget(*out, strings.NewReader(rows), *first, time.Now(), *installed)
				}
				if err != nil {
					fmt.Fprintln(os.Stderr, "Card budget unavailable:", err)
				}
				decision := workmodel.Read(*out, env["DENDRA_GPU_UUID"], time.Now())
				if decision.State == "unread" && sampled.Model == *installed && *installed != "" && decision.Refusal(*installed, *installed) == "" {
					decision.Model = *installed
				}
				if decision.Model == "" {
					fmt.Fprintln(os.Stderr, "Card memory is", decision.State)
					fmt.Fprintln(os.Stderr, decision.Refusal("", ""))
					return exitUnproven
				}
				fmt.Println(decision.Model)
				return exitStopped
			}
			if *once {
				fmt.Printf("hardware detail read: cards %s %s (%d)\n", d.CardsState, d.CardsReason, len(d.Cards))
			}
		}
		if *once {
			return exitStopped
		}
		time.Sleep(probePeriod)
	}
}
