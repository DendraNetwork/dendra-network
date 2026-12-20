package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/capacity"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/hw"
	"github.com/DendraNetwork/dendra-network/chain/internal/telemetry"
)

func TestPrivateMachineReadings(t *testing.T) {
	root := t.TempDir()
	write := func(path, value string) {
		path = filepath.Join(root, path)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("proc/cpuinfo", "processor : 0\nphysical id : 0\ncore id : 0\nmodel name : Bench CPU\n\nprocessor : 1\nphysical id : 0\ncore id : 0\n")
	write("proc/meminfo", "MemTotal: 8192 kB\nMemFree: 2048 kB\nMemAvailable: 3072 kB\n")
	write("proc/sys/kernel/osrelease", "6.8-microsoft")
	write("host/os-release", "ID=ubuntu\nVERSION_ID=24.04")
	detail := hw.Detail{CardsState: "read", Host: hw.ReadHost(nil, root, 0)}
	num := int64(32)
	name, driver := "Example GPU", "570.42"
	detail.Cards = []hw.Card{{Fingerprint: strings.Repeat("a", 64), Text: map[string]*string{"name": &name, "driver": &driver}, Numbers: map[string]*int64{"power_enforced_w": &num, "pcie_gen_max": &num}}}
	if err := writeTelemetryProbe(root, root, detail, nil); err != nil {
		t.Fatal(err)
	}
	p := readTelemetryProbe(root, time.Now())
	b, _ := json.Marshal(p.Inventory)
	for _, want := range []string{`"physical_cores":"1"`, `"ram_free_mib":"2"`, `"ram_available_mib":"3"`, `"wsl":"yes"`, `"power_enforced_w":"32"`, `"pcie_gen_max":"32"`, `"power_default_w":"?"`, `"cuda_driver":"?"`, `"docker_version":"?"`} {
		if !strings.Contains(string(b), want) {
			t.Errorf("missing %s in %s", want, b)
		}
	}
}

func TestUnknownCapacityAtBoot(t *testing.T) {
	dir := t.TempDir()
	writeCapacityInventory(dir, "machine", "model", nil)
	inv, why := capacity.ReadInventory(filepath.Join(dir, capacity.InventoryName))
	if inv == nil || string(inv.Get("gpu_count")) != `"?"` {
		t.Fatalf("unreadable card count at boot: %v", why)
	}
}

func TestDeclaredMachineFields(t *testing.T) {
	root := t.TempDir()
	write := func(name, value string) {
		path := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("app/built-for/DENDRAD_VERSION", "1.2.3")
	write("proc/self/mountinfo", "24 12 8:16 / / rw - ext4 /dev/sdb rw\n")
	write("sys/dev/block/8:16/queue/rotational", "0")
	write("sys/bus/pci/devices/0000:01:00.0/class", "0x020000")
	write("host/package-status", "Package: nvidia-container-toolkit\nStatus: install ok installed\nVersion: 1.17.6\n")
	write("proc/sys/kernel/osrelease", "6.8.4")
	write("host/os-release", "ID=ubuntu\nVERSION_ID=24.04")
	write("proc/cpuinfo", "processor : 0\nmodel name : Bench CPU\nphysical id : 0\ncore id : 3\n")
	write("proc/meminfo", "MemTotal: 8192 kB\nMemFree: 2048 kB\nMemAvailable: 3072 kB\n")
	for _, key := range []string{"HIVEOS", "CLOUD_POD", "DOCKER"} {
		t.Setenv("DENDRA_INVENTORY_"+key, "yes")
	}
	t.Setenv("DENDRA_INVENTORY_DOCKER_VERSION", "27.5.0")
	t.Setenv("DENDRA_INVENTORY_TOOLKIT_VERSION", "1.17.6")
	digest := strings.Repeat("a", 64)
	t.Setenv("DENDRA_INVENTORY_IMAGE", "registry.invalid/miner@sha256:"+digest)
	detail := hw.Detail{CardsState: "read", Host: hw.ReadHost(nil, root, 0)}
	if err := writeTelemetryProbe(root, root, detail, nil); err != nil {
		t.Fatal(err)
	}
	p := readTelemetryProbe(root, time.Now())
	if p.Inventory == nil {
		t.Fatal("unread snapshot")
	}
	h := p.Inventory
	if h.CPU != "Bench CPU" || h.Cores == nil || *h.Cores != 1 || h.RAM == nil || *h.RAM != 8 || h.Kernel != "6.8.4" || h.Distribution != "ubuntu" || h.Release != "24.04" {
		t.Fatalf("machine inventory: %+v", h)
	}
	expected := map[string]string{"physical_cores": "1", "ram_free_mib": "2", "ram_available_mib": "3", "disk_type": "solid-state", "gpu_count": "0", "docker_version": "27.5.0", "toolkit_version": "1.17.6", "dendrad_version": "1.2.3", "image": "registry.invalid/miner", "image_digest": digest, "hiveos": "yes", "cloud_pod": "yes", "wsl": "no", "docker": "yes", "nvidia_toolkit": "yes"}
	total := hw.DiskTotalMiB(root)
	if total == nil || *total <= 0 {
		t.Fatal("could not stat fixture volume")
	}
	expected["disk_total_mib"] = fmt.Sprint(*total)
	if !reflect.DeepEqual(map[string]string(h.Details), expected) {
		t.Fatalf("machine fields: %+v\nwant %+v", h.Details, expected)
	}
	for _, key := range []string{"HIVEOS", "CLOUD_POD", "DOCKER", "NVIDIA_TOOLKIT", "DOCKER_VERSION", "TOOLKIT_VERSION", "IMAGE"} {
		t.Setenv("DENDRA_INVENTORY_"+key, "")
	}
	missing := telemetry.MachineReadings(t.TempDir(), root, telemetry.Hardware{})
	for key := range expected {
		if missing[key] != "?" {
			t.Errorf("%s reused a value on an empty tree", key)
		}
	}
}

func TestPodStatusBeforeFirstInventoryReceipt(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("DENDRA_INVENTORY_CLOUD_POD", "yes")
	t.Setenv("DENDRA_TELEMETRY_STATUS_DIR", dir)
	p := filepath.Join(dir, "capacity.json")
	t.Setenv("DENDRA_CAPACITY_STATUS_FILE", p)
	t.Setenv("DENDRA_HW_STATUS_FILE", filepath.Join(dir, "missing"))
	if err := os.WriteFile(p, []byte(`{"outcome":"retry"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if statusCLI([]string{"--json", "--file", filepath.Join(dir, "missing")}) != exitStopped {
		t.Fatal("pod capacity result invisible before the first inventory receipt")
	}
}

func TestUnknownCapacityCPU(t *testing.T) {
	dir := t.TempDir()
	if err := writeCapacityInventory(dir, "machine", "", &telemetry.Hardware{}); err != nil {
		t.Fatal(err)
	}
	inv, why := capacity.ReadInventory(filepath.Join(dir, capacity.InventoryName))
	if inv == nil || string(inv.Get("cpu_model")) != "null" {
		t.Fatalf("expected a null CPU model: %s", why)
	}
}
