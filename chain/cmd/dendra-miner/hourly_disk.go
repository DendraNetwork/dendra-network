package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/selftest"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/status"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

const (
	diskGiB           = 1 << 30
	minerDiskFloor    = 12
	nodeDiskReserve   = 20
	windowsDiskProbe  = "/run/dendra-wsl-disk-probe"
	windowsDiskSample = "windows-disk.json"
	hardwareDetailDir = "/data/hw"
	nodeDiskSampleEnv = "DENDRA_NODE_DISK_SAMPLE"
)

type diskSpace struct {
	Free   uint64 `json:"free_bytes"`
	Device uint64 `json:"device"`
}

func writeDiskSample(sample, path string, read func(string) (diskSpace, error)) error {
	space, err := read(path)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(space)
	if err != nil {
		return err
	}
	return wire.PrivateWrite(sample, raw)
}

func readDiskSample(sample string, now time.Time, maxAge time.Duration) (diskSpace, error) {
	f, err := os.Open(sample)
	if err != nil {
		return diskSpace{}, errors.New("no disk reading is available")
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return diskSpace{}, errors.New("the disk reading is unreadable")
	}
	if age := now.Sub(info.ModTime()); age < -time.Minute || age > maxAge {
		return diskSpace{}, errors.New("the disk reading is out of date")
	}
	raw, err := io.ReadAll(io.LimitReader(f, 257))
	var reading struct {
		Free   *uint64 `json:"free_bytes"`
		Device uint64  `json:"device"`
	}
	if err != nil || len(raw) > 256 || json.Unmarshal(raw, &reading) != nil || reading.Free == nil || reading.Device == 0 {
		return diskSpace{}, errors.New("the disk reading is unreadable")
	}
	return diskSpace{Free: *reading.Free, Device: reading.Device}, nil
}

// The installer checks model downloads. Hourly health reserves space for the kit and growing node data.
func publishDiskHealth(board *status.Board, statusPath, windowsSample string, e selftest.Env, localNode bool, now time.Time,
	read func(string) (diskSpace, error), log func(string)) []selftest.Result {
	var checks, unknown []selftest.Result
	unread := func(name, why string) {
		unknown = append(unknown, selftest.Result{Name: name, State: selftest.Unmeasured, Measured: "?", Reason: why})
	}
	floorEnv := "DENDRA_MIN_DISK_GB"
	judge := e["DENDRA_MINER_JUDGE"]
	if judge == "1" {
		floorEnv = "DENDRA_MIN_DISK_GB_JUDGE"
	}
	floor := uint64(minerDiskFloor)
	var floorErr error
	if judge != "0" && judge != "1" {
		floorErr = errors.New("the judge role is unread")
	}
	if raw := e[floorEnv]; raw != "" {
		value, err := strconv.ParseUint(raw, 10, 32)
		if err != nil || value == 0 || value > 999999999 || strconv.FormatUint(value, 10) != raw {
			floorErr = errors.New(floorEnv + " must be a positive whole number of GiB")
		}
		floor = value
	}

	type diskBudget struct {
		name string
		diskSpace
		floor uint64
	}
	var disks []diskBudget
	add := func(name string, reserve uint64, space diskSpace, err error) {
		if err != nil {
			unread(name, err.Error())
			return
		}
		for i := range disks {
			if disks[i].Device == space.Device {
				disks[i].floor += reserve
				disks[i].Free = min(disks[i].Free, space.Free)
				disks[i].name += ", " + name
				return
			}
		}
		disks = append(disks, diskBudget{name: name, diskSpace: space, floor: reserve})
	}
	if floorErr != nil {
		unread("miner state disk", floorErr.Error())
	} else {
		root, err := read(filepath.Dir(statusPath))
		add("miner state disk", floor, root, err)
	}
	if localNode {
		space, err := readDiskSample(e[nodeDiskSampleEnv], now, 3*time.Minute)
		add("local node disk", nodeDiskReserve, space, err)
	}

	var windowsFloor uint64
	for _, disk := range disks {
		windowsFloor += disk.floor
		checks = append(checks, diskVerdict(disk.name, disk.Free, disk.floor,
			"Free space on this filesystem by removing old logs, unused images or unused models. Keep the active models, node data and miner keys."))
	}
	checks = append(checks, unknown...)
	if drive := e["DENDRA_WSL_HOST_MOUNT"]; drive != "" {
		name := "Windows backing drive " + drive
		space, err := readDiskSample(windowsSample, now, 2*probePeriod)
		switch {
		case err != nil:
			checks = append(checks, selftest.Result{Name: name, State: selftest.Unmeasured, Measured: "?", Reason: err.Error()})
		case len(unknown) != 0:
			checks = append(checks, selftest.Result{Name: name, State: selftest.Unmeasured, Measured: "?", Reason: "one or more disk budgets are unread"})
		default:
			checks = append(checks, diskVerdict(name, space.Free, windowsFloor, "Free unused files on the Windows drive that holds the WSL virtual disk."))
		}
	}
	_ = board.Set("disk", checks)
	for _, check := range checks {
		if check.State == selftest.KO {
			log(check.Name + ": " + check.Measured + ". " + check.Fix)
		}
	}
	return checks
}

func diskVerdict(name string, free, floor uint64, fix string) selftest.Result {
	check := selftest.Result{Name: name, State: selftest.OK,
		Measured: fmt.Sprintf("%.2f GiB free (%d bytes), %d GiB required", float64(free)/diskGiB, free, floor)}
	if free < floor*diskGiB {
		check.State, check.Reason, check.Fix = selftest.KO, "free space is below the disk floor", fix
	}
	return check
}

func addDiskHealth(report *selftest.Report, checks []selftest.Result) {
	report.Checks = append(report.Checks, checks...)
	report.RC = selftest.Aggregate(report.Checks)
	report.Summary = selftest.Counts(report.Checks)
	report.Summary["checks"] = len(report.Checks)
}
