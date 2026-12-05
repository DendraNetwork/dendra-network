package telemetry

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSystemAndPartialCards(t *testing.T) {
	root := t.TempDir()
	write := func(name, value string) {
		p := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("host/os-release", "ID=ubuntu\nVERSION_ID=26.04\nPRETTY_NAME=private workstation")
	write("proc/sys/kernel/osrelease", "6.6.1-microsoft-standard-WSL2")
	write("sys/bus/pci/devices/0000:01:00.0/class", "0x020000")
	h := BasicHardware(root)
	PCIModels(root, &h, nil)
	if h.Platform != "wsl" || h.Distribution != "ubuntu" || h.Release != "26.04" || h.CardsState != "unavailable" {
		t.Fatalf("WSL must distinguish an invisible GPU from a measured absence: %+v", h)
	}
	write("sys/bus/pci/devices/0000:01:01.0/class", "0x030000")
	write("sys/bus/pci/devices/0000:01:01.0/vendor", "0x1002")
	write("sys/bus/pci/devices/0000:01:01.0/device", "0x7f20")
	write("sys/bus/pci/devices/0000:01:01.0/mem_info_vram_total", "4294967296")
	PCIModels(root, &h, nil)
	if h.CardsState != "partial" || len(h.Cards) != 1 || h.Cards[0].Memory == nil || *h.Cards[0].Memory != 4096 {
		t.Fatalf("partial GPU discovery: %+v", h)
	}
}

func TestGraphicsCensus(t *testing.T) {
	root := t.TempDir()
	write := func(bus, field, value string) {
		dir := filepath.Join(root, "sys/bus/pci/devices", bus)
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, field), []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	nvidia := "0000:03:00.0"
	write(nvidia, "class", "0x030000")
	gpu := Hardware{Cards: []Card{{Model: "NVIDIA"}}}
	PCIModels(root, &gpu, []string{"00000000:03:00.0"})
	if gpu.CardsState != "measured" || len(gpu.Cards) != 1 {
		t.Fatal("matching PCI card was counted twice")
	}
	write("0000:04:00.0", "class", "0x030200")
	write("0000:04:00.0", "vendor", "0x1002")
	write("0000:04:00.0", "device", "0x73bf")
	PCIModels(root, &gpu, []string{nvidia})
	if gpu.CardsState != "partial" || len(gpu.Cards) != 2 || gpu.Cards[1].Model != "PCI 0x1002:0x73bf" {
		t.Fatal("mixed PCI inventory lost a card")
	}
	write(nvidia, "class", "0x03oops")
	write("0000:04:00.0", "class", "?")
	unknown := Hardware{}
	PCIModels(root, &unknown, nil)
	if unknown.CardsState != "unavailable" {
		t.Fatal("malformed PCI class became a measured zero")
	}
}

func TestRemovedToolkit(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "host"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DENDRA_INVENTORY_TOOLKIT_VERSION", "1.17.6")
	if state, _ := toolkitPackage(root); state != "" {
		t.Fatal("unreadable package source supplied a state")
	}
	for _, state := range []string{"install ok installed", "deinstall ok config-files"} {
		status := "Package: nvidia-container-toolkit\nStatus: " + state + "\nVersion: 1.18.0\n"
		if err := os.WriteFile(filepath.Join(root, "host/package-status"), []byte(status), 0600); err != nil {
			t.Fatal(err)
		}
		if observed, _ := toolkitPackage(root); observed != strings.Fields(state)[2] {
			t.Fatalf("package state = %q", observed)
		}
		r := MachineReadings(root, root, Hardware{})
		if state == "install ok installed" && (r["nvidia_toolkit"] != "yes" || r["toolkit_version"] != "1.18.0") {
			t.Fatal("installed toolkit unread")
		}
		if state == "deinstall ok config-files" && (r["nvidia_toolkit"] != "?" || r["toolkit_version"] != "?") {
			t.Fatal("removed toolkit still reported")
		}
	}
}

func TestWorkspaceDisk(t *testing.T) {
	root := t.TempDir()
	for _, path := range []string{"sys/dev/block/8:16/queue", "proc/self", "work space/dendra/hw"} {
		if err := os.MkdirAll(filepath.Join(root, path), 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "sys/dev/block/8:16/queue/rotational"), []byte("1"), 0600); err != nil {
		t.Fatal(err)
	}
	mounts := "24 12 8:16 / /work\\040space rw - ext4 /dev/sdb rw\n25 12 8:32 / / rw - ext4 /dev/sdc rw\n"
	if err := os.WriteFile(filepath.Join(root, "proc/self/mountinfo"), []byte(mounts), 0600); err != nil {
		t.Fatal(err)
	}
	if got := diskType(root, filepath.Join(root, "work space/dendra/hw")); got != "rotating" {
		t.Fatalf("pod disk type = %s", got)
	}
}
