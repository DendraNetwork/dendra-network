package telemetry

import (
	"bufio"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
)

func readText(root, path string) string {
	b, err := os.ReadFile(filepath.Join(root, path))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func System(root string, h *Hardware) {
	h.System = runtime.GOOS
	h.Architecture = runtime.GOARCH
	h.Kernel = SafeLabel(readText(root, "proc/sys/kernel/osrelease"))
	if strings.Contains(strings.ToLower(h.Kernel), "microsoft") {
		h.Platform = "wsl"
	}
	release := readText(root, "etc/os-release")
	if mounted := readText(root, "host/os-release"); mounted != "" {
		release = mounted
	}
	for _, line := range strings.Split(release, "\n") {
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		v = SafeLabel(strings.Trim(v, `"'`))
		switch k {
		case "ID":
			h.Distribution = v
		case "VERSION_ID":
			h.Release = v
		}
	}
}

func BasicHardware(root string) Hardware {
	h := Hardware{CardsState: "unavailable"}
	System(root, &h)
	var cores int64
	for _, line := range strings.Split(readText(root, "proc/cpuinfo"), "\n") {
		k, v, _ := strings.Cut(line, ":")
		switch strings.TrimSpace(k) {
		case "model name":
			if h.CPU == "" {
				h.CPU = SafeLabel(strings.TrimSpace(v))
			}
		case "processor":
			cores++
		}
	}
	if cores > 0 {
		h.Cores = &cores
	}
	for _, line := range strings.Split(readText(root, "proc/meminfo"), "\n") {
		f := strings.Fields(line)
		if len(f) == 3 && f[0] == "MemTotal:" && f[2] == "kB" {
			if kib, err := strconv.ParseInt(f[1], 10, 64); err == nil && kib > 0 {
				mib := kib / 1024
				h.RAM = &mib
			}
		}
	}
	return h
}

var pciClass = regexp.MustCompile(`^0x[0-9a-fA-F]{6}$`)
var pciAddress = regexp.MustCompile(`^(?:0000)?([0-9a-f]{4}:[0-9a-f]{2}:[0-9a-f]{2}[.][0-7])$`)

// PCIModels merges display controllers into the SMI inventory without changing sensor indices.
// The bus addresses stay in the reader. A partial PCI tree cannot attest to a total.
func PCIModels(root string, h *Hardware, buses []string) {
	devices, err := os.ReadDir(filepath.Join(root, "sys/bus/pci/devices"))
	complete := err == nil && len(devices) > 0 && h.CardsState != "partial"
	known := map[string]bool{}
	for _, bus := range buses {
		m := pciAddress.FindStringSubmatch(strings.ToLower(bus))
		if m == nil || known[m[1]] {
			complete = false
			continue
		}
		known[m[1]] = true
	}
	unlocated := len(known) < len(buses)
	for _, entry := range devices {
		dev := filepath.Join(root, "sys/bus/pci/devices", entry.Name())
		class := readText(dev, "class")
		if !pciClass.MatchString(class) {
			complete = false
			continue
		}
		if !strings.HasPrefix(class, "0x03") {
			continue
		}
		if known[entry.Name()] {
			delete(known, entry.Name())
			continue
		}
		vendor, model := readText(dev, "vendor"), readText(dev, "device")
		// An unlocated NVIDIA reading might already describe this controller.
		if (unlocated || (len(buses) > 0 && !pciAddress.MatchString(entry.Name()))) && (vendor == "0x10de" || vendor == "") {
			complete = false
			continue
		}
		complete = false
		if len(h.Cards) == 64 {
			continue
		}
		c := Card{Model: "?"}
		if vendor != "" && model != "" {
			if name := SafeLabel("PCI " + vendor + ":" + model); name != "" {
				c.Model = name
			}
		}
		if driver, err := os.Readlink(filepath.Join(dev, "driver")); err == nil {
			c.Driver = SafeLabel(filepath.Base(driver))
		}
		if bytes, err := strconv.ParseInt(readText(dev, "mem_info_vram_total"), 10, 64); err == nil && bytes > 0 {
			mib := bytes / (1 << 20)
			c.Memory = &mib
		}
		h.Cards = append(h.Cards, c)
	}
	switch {
	case complete && len(known) == 0 && (len(h.Cards) > 0 || h.Platform != "wsl"):
		h.CardsState = "measured"
	case len(h.Cards) > 0:
		h.CardsState = "partial"
	default:
		h.CardsState = "unavailable"
	}
}

// MachineReadings uses only the mounted system tree and explicit kit observations.
func MachineReadings(root, dir string, h Hardware) Readings {
	r := UnknownReadings("hardware")
	cores := map[string]bool{}
	blocks := strings.Split(strings.TrimSpace(readText(root, "proc/cpuinfo")), "\n\n")
	complete := true
	for _, block := range blocks {
		socket, core := "", ""
		for _, line := range strings.Split(block, "\n") {
			k, v, _ := strings.Cut(line, ":")
			v = strings.TrimSpace(v)
			if _, err := strconv.ParseUint(v, 10, 32); err != nil {
				continue
			}
			switch strings.TrimSpace(k) {
			case "physical id":
				socket = v
			case "core id":
				core = v
			}
		}
		if socket == "" || core == "" {
			complete = false
			break
		}
		cores[socket+":"+core] = true
	}
	if complete && len(cores) > 0 && h.Cores != nil && int64(len(blocks)) == *h.Cores {
		r["physical_cores"] = strconv.Itoa(len(cores))
	}
	for _, line := range strings.Split(readText(root, "proc/meminfo"), "\n") {
		f := strings.Fields(line)
		if len(f) != 3 || f[2] != "kB" {
			continue
		}
		// MemFree leaves out the page cache, which model files fill: a busy host reads almost nothing free.
		// MemAvailable is the kernel's estimate of what a new workload can take without swapping. A line that
		// is missing or unreadable leaves the "?" of UnknownReadings.
		key := ""
		switch f[0] {
		case "MemFree:":
			key = "ram_free_mib"
		case "MemAvailable:":
			key = "ram_available_mib"
		default:
			continue
		}
		if n, err := strconv.ParseUint(f[1], 10, 52); err == nil {
			r[key] = strconv.FormatUint(n/1024, 10)
		}
	}
	if h.Kernel != "" {
		r["wsl"] = "no"
		if strings.Contains(strings.ToLower(h.Kernel), "microsoft") {
			r["wsl"] = "yes"
		}
	}
	for _, k := range []string{"hiveos", "cloud_pod", "docker"} {
		v := os.Getenv("DENDRA_INVENTORY_" + strings.ToUpper(k))
		if v == "yes" || v == "no" {
			r[k] = v
		}
	}
	r.Label("docker_version", os.Getenv("DENDRA_INVENTORY_DOCKER_VERSION"))
	if state, version := toolkitPackage(root); state == "installed" {
		r["nvidia_toolkit"] = "yes"
		r.Label("toolkit_version", version)
	}
	raw := os.Getenv("DENDRA_INVENTORY_IMAGE")
	name, digest, _ := strings.Cut(raw, "@sha256:")
	r.Label("image", name)
	if SafeDigest(digest) != "" {
		r["image_digest"] = digest
	}
	r.Label("dendrad_version", readText(root, "app/built-for/DENDRAD_VERSION"))
	r["disk_type"] = diskType(root, dir)
	return r
}

// Mount paths in mountinfo are escaped and relative to the probe's mount namespace.
func diskType(root, dir string) string {
	absolute, err := filepath.Abs(dir)
	if err != nil {
		return "?"
	}
	resolved, err := filepath.EvalSymlinks(absolute)
	if err != nil {
		return "?"
	}
	root, err = filepath.Abs(root)
	if err != nil {
		return "?"
	}
	path, err := filepath.Rel(root, resolved)
	if err != nil || path == ".." || strings.HasPrefix(path, "../") {
		return "?"
	}
	path = filepath.Join("/", path)
	decode := strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`)
	mount, device := "", ""
	for _, line := range strings.Split(readText(root, "proc/self/mountinfo"), "\n") {
		cols := strings.Fields(line)
		if len(cols) < 6 {
			continue
		}
		point := decode.Replace(cols[4])
		if len(point) >= len(mount) && (path == point || strings.HasPrefix(path, strings.TrimSuffix(point, "/")+"/")) {
			mount, device = point, cols[2]
		}
	}
	if device == "" {
		return "?"
	}
	target, err := filepath.EvalSymlinks(filepath.Join(root, "sys/dev/block", device))
	if err != nil {
		return "?"
	}
	for _, dev := range []string{target, filepath.Dir(target)} {
		switch readText(dev, "queue/rotational") {
		case "0":
			return "solid-state"
		case "1":
			return "rotating"
		}
	}
	return "?"
}

// An installed package is observable between installer runs on dpkg-based hosts.
func toolkitPackage(root string) (string, string) {
	file, err := os.Open(filepath.Join(root, "host/package-status"))
	if err != nil {
		return "", ""
	}
	defer file.Close()
	scanner := bufio.NewScanner(io.LimitReader(file, 64<<20))
	observed, name, status, version := "", "", "", ""
	for {
		more := scanner.Scan()
		if !more && scanner.Err() != nil {
			return "", ""
		}
		line := scanner.Text()
		if !more || line == "" {
			fields := strings.Fields(status)
			if name == "nvidia-container-toolkit" && len(fields) == 3 && fields[1] == "ok" {
				observed = fields[2]
				if observed == "installed" {
					return observed, SafeLabel(version)
				}
			}
			if !more {
				return observed, ""
			}
			name, status, version = "", "", ""
			continue
		}
		key, value, _ := strings.Cut(line, ": ")
		switch key {
		case "Package":
			name = value
		case "Status":
			status = value
		case "Version":
			version = value
		}
	}
}
