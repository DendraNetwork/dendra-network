package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/selftest"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/status"
	"gopkg.in/yaml.v3"
)

func TestHourlyDiskReportsTheVolumeUnderItsFloor(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "status.json")
	e := selftest.Env{
		"DENDRA_MIN_DISK_GB": "15",
		"DENDRA_MINER_JUDGE": "0",
	}
	board := status.NewBoard()
	now := time.Now()
	read := func(path string) (diskSpace, error) {
		switch path {
		case dir:
			return diskSpace{Free: (15 << 30) - 1, Device: 1}, nil
		default:
			return diskSpace{}, errors.New("unexpected disk")
		}
	}
	var messages []string
	checks := publishDiskHealth(board, path, "", e, false, now, read, func(s string) {
		messages = append(messages, s)
	})
	doc, err := board.Document(nil, now)
	if err != nil {
		t.Fatal(err)
	}
	var disk []selftest.Result
	if err := json.Unmarshal(doc.Blocks["disk"], &disk); err != nil {
		t.Fatal(err)
	}
	if len(disk) != 1 || disk[0].State != selftest.KO ||
		!strings.Contains(disk[0].Measured, "15 GiB required") || !strings.Contains(disk[0].Fix, "unused models") {
		t.Fatalf("disk status: %+v", disk)
	}
	if len(messages) != 1 || !strings.Contains(messages[0], "unused models") {
		t.Fatalf("disk log: %v", messages)
	}
	report := &selftest.Report{Checks: []selftest.Result{{State: selftest.OK}}}
	addDiskHealth(report, checks)
	if err := recordHourlyHealth(hourlyHealthPath(path), "", report, nil); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(hourlyHealthPath(path))
	if err != nil {
		t.Fatal(err)
	}
	var saved hourlyHealthReport
	if err := json.Unmarshal(raw, &saved); err != nil || !saved.Alert || saved.RC != selftest.ExitKO || saved.Summary["checks"] != 2 {
		t.Fatalf("hourly status: %s (%v)", raw, err)
	}
}

func TestMainnetDiskObservationsAreWiredInCompose(t *testing.T) {
	type service struct {
		Environment map[string]string
		Volumes     []string
		NetworkMode string `yaml:"network_mode"`
	}
	dir := filepath.Join(composeRepoRoot(t), "deploy", "mainnet-miner")
	load := func(name string) map[string]service {
		t.Helper()
		raw, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		var config struct{ Services map[string]service }
		if err := yaml.Unmarshal(raw, &config); err != nil {
			t.Fatal(err)
		}
		return config.Services
	}
	node := load("docker-compose.node.yml")
	sample := node["node"].Environment[nodeDiskSampleEnv]
	if sample != "/run/dendra-observations/node-disk.json" || sample != node["miner"].Environment[nodeDiskSampleEnv] ||
		!slices.Contains(node["node"].Volumes, "node-readings:/run/dendra-observations") ||
		!slices.Contains(node["miner"].Volumes, "node-readings:/run/dendra-observations:ro") {
		t.Fatalf("the node and miner must share the node disk sample, got %q and %q", sample, node["miner"].Environment[nodeDiskSampleEnv])
	}
	base := load("docker-compose.yml")
	windowsBind := "${DENDRA_WSL_DISK_PROBE:-/sys/fs/cgroup}:" + windowsDiskProbe + ":ro"
	reader := base["hw-reader"]
	if reader.NetworkMode != "none" || !slices.Contains(reader.Volumes, windowsBind) ||
		slices.ContainsFunc(base["miner"].Volumes, func(mount string) bool { return strings.Contains(mount, windowsDiskProbe) }) {
		t.Fatal("only the offline hardware reader should mount the Windows disk probe")
	}
}

func TestHourlyDiskWithInstalledModelsAndUnreadReadings(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "status.json")
	now := time.Now()
	e := selftest.Env{"DENDRA_MINER_JUDGE": "1", "DENDRA_JUDGE_MODELS_DIR": "/judge-models",
		"DENDRA_ENGINE_MODELS_DIR": "/engine-models", "DENDRA_WSL_HOST_MOUNT": "/mnt/d"}
	free := uint64(40 << 30)
	read := func(path string) (diskSpace, error) {
		if path != dir {
			t.Fatalf("hourly disk check read a model store: %q", path)
		}
		return diskSpace{Free: free, Device: 1}, nil
	}
	node := filepath.Join(dir, "node-disk.json")
	if err := writeDiskSample(node, dir, read); err != nil {
		t.Fatal(err)
	}
	e["DENDRA_NODE_DISK_SAMPLE"] = node
	windowsSample := filepath.Join(dir, windowsDiskSample)
	checks := publishDiskHealth(status.NewBoard(), path, windowsSample, e, true, now, read, func(string) {})
	if len(checks) != 2 || checks[0].State != selftest.OK || !strings.Contains(checks[0].Measured, "32 GiB required") ||
		checks[1].State != selftest.Unmeasured || !strings.Contains(checks[1].Name, "/mnt/d") {
		t.Fatalf("shared disk and Windows reading: %+v", checks)
	}
	free = 31 << 30
	if err := writeDiskSample(windowsSample, dir, read); err != nil {
		t.Fatal(err)
	}
	checks = publishDiskHealth(status.NewBoard(), path, windowsSample, e, true, now, read, func(string) {})
	if len(checks) != 2 || checks[1].State != selftest.KO || !strings.Contains(checks[1].Fix, "Windows drive") {
		t.Fatalf("low Windows backing drive: %+v", checks)
	}
	free = 11 << 30
	later := now.Add(time.Hour)
	if err := writeDiskSample(windowsSample, dir, read); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(windowsSample, later, later); err != nil {
		t.Fatal(err)
	}
	free = 40 << 30
	checks = publishDiskHealth(status.NewBoard(), path, windowsSample, e, true, later, read, func(string) {})
	if len(checks) != 3 || checks[0].State != selftest.OK || checks[1].State != selftest.Unmeasured ||
		!strings.Contains(checks[1].Name, "node") || checks[2].State != selftest.Unmeasured {
		t.Fatalf("stale node reading: %+v", checks)
	}
	e["DENDRA_MIN_DISK_GB_JUDGE"] = "-1"
	checks = publishDiskHealth(status.NewBoard(), path, windowsSample, e, false, now, read, func(string) {})
	if checks[0].State != selftest.Unmeasured || !strings.Contains(checks[0].Reason, "DENDRA_MIN_DISK_GB_JUDGE") {
		t.Fatalf("invalid floor: %+v", checks)
	}
}
