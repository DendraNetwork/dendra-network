package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/config"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/hostcmd"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/hw"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/models"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/workmodel"
)

const probePeriod = 5 * time.Minute

func init() { verbs["probe"] = probeCLI }

// A new pod has only the signed network declaration when it first selects a model.
func cloudSchedule(first bool) (workmodel.Schedule, string, error) {
	var s workmodel.Schedule
	var installed string
	if !first {
		settings, err := config.Load(config.DefaultPath)
		if err != nil || settings.Network != "mainnet" || len(settings.Models) != 1 || workmodel.Lookup(settings.Models[0]).ID == "" {
			return s, "", fmt.Errorf("could not read one pinned work model in %s. Restore the pod settings and restart", config.DefaultPath)
		}
		installed = settings.Models[0]
	}
	if net, err := config.LoadNetwork(config.NetworkDir, "mainnet"); err == nil && net.Node != "" {
		if c, err := registryChain(net.Node); err == nil {
			s, _ = models.ReadSchedule(c)
		}
	}
	return s, installed, nil
}

// probeCLI reports a daily budget or samples the host and its cards.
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
		return dailyBudget(*out, *installed, *first)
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
	if !*once && env["DENDRA_NETWORK"] == "mainnet" {
		closeReader, err := serveTuningCard(filepath.Join(*out, tuningSocket), hw.Exec)
		if err != nil {
			fmt.Fprintln(os.Stderr, "Tuning needs a local hardware socket. Check the hardware directory permissions:", err)
		} else {
			defer closeReader()
		}
	}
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
					fmt.Fprintln(os.Stderr, "Card memory could not be recorded. Check df -h for space and restore write access "+
						"to the hardware folder. Retry the probe.")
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
				return probeWorkModel(*out, *installed, *first, env)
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

func dailyBudget(out, installed string, first bool) int {
	var d workmodel.Decision
	var err error
	if raw, ok := os.LookupEnv("DENDRA_WORK_SCHEDULE"); ok {
		s, _ := models.ScheduleFromRPC(raw)
		plan := workmodel.Rollout{Schedule: s, Installed: os.Getenv("DENDRA_INSTALLED_MODEL"),
			Ready: os.Getenv("DENDRA_READY_MODEL"), Preview: os.Getenv("DENDRA_WORK_PREVIEW") == "yes"}
		d, err = plan.UpdateBudget(out, os.Stdin, first, time.Now(), installed)
	} else {
		d, err = workmodel.UpdateBudget(out, os.Stdin, first, time.Now(), installed)
	}
	if err != nil {
		if errors.Is(err, workmodel.ErrRegistry) {
			fmt.Fprintln(os.Stderr, "The registry did not confirm a work model for this card. Check that the node "+
				"answers, then run the same command again.")
			return exitUnproven
		}
		fmt.Fprintln(os.Stderr, err)
		fmt.Fprintln(os.Stderr, "The kit needs one reliable memory reading per card. Check nvidia-smi and run "+
			hostcmd.Update("")+" to check the model again.")
		return exitUnproven
	}
	if notice := workmodel.Display(d.Notice()); notice != "" {
		fmt.Fprintln(os.Stderr, notice)
	}
	if d.Warning != "" {
		fmt.Fprintln(os.Stderr, d.Warning)
	}
	if d.Fetch != "" {
		fmt.Println("prepare", d.Model, d.Fetch)
		return exitStopped
	}
	if d.State == "unknown" {
		fmt.Println("unread")
		return exitStopped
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

func probeWorkModel(out, installed string, first bool, env map[string]string) int {
	rows, err := hw.ColdBudget(hw.Exec)
	var sampled workmodel.Decision
	if err == nil && env["DENDRA_INVENTORY_CLOUD_POD"] == "yes" && env["DENDRA_NETWORK"] == "mainnet" {
		schedule, previous, issue := cloudSchedule(first)
		if issue != nil {
			fmt.Fprintln(os.Stderr, issue)
			return exitUnproven
		}
		sampled, err = workmodel.UpdateCold(out, strings.NewReader(rows), time.Now(), schedule, previous)
		if sampled.Warning != "" {
			fmt.Fprintln(os.Stderr, sampled.Warning)
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return exitUnproven
		}
	} else if err == nil {
		sampled, err = workmodel.UpdateBudget(out, strings.NewReader(rows), first, time.Now(), installed)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "Card budget unavailable:", err)
	}
	decision := workmodel.Read(out, env["DENDRA_GPU_UUID"], time.Now())
	if decision.State == "unread" && sampled.Model == installed && installed != "" && decision.Refusal(installed,
		installed) == "" {
		decision.Model = installed
	}
	if decision.Model == "" {
		fmt.Fprintln(os.Stderr, "Card memory is", decision.State)
		fmt.Fprintln(os.Stderr, workmodel.Display(decision.Refusal("", "")))
		return exitUnproven
	}
	fmt.Println(decision.Model)
	return exitStopped
}
