//go:build linux

package minerapp

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Read optional Linux sensors without requiring new privileges on the rig.
func rigSensor(path string, scale float64, limit float64) string {
	raw, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return sensorText(string(raw), scale, limit)
}

func sensorText(raw string, scale, limit float64) string {
	n, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
	if err != nil || !(n >= 0 && n <= limit*scale) {
		return ""
	}
	return strconv.FormatFloat(n/scale, 'f', -1, 64)
}

func hostReadings(g *group) {
	files, _ := filepath.Glob("/sys/class/hwmon/hwmon*/name")
	var temp string
	for _, f := range files {
		name, _ := os.ReadFile(f)
		switch strings.TrimSpace(string(name)) {
		case "coretemp", "k10temp", "zenpower", "cpu_thermal":
			temp = rigSensor(filepath.Join(filepath.Dir(f), "temp1_input"), 1000, 150)
		}
		if temp != "" {
			break
		}
	}
	g.add("CPU temperature (C)", temp)
	// CPU tick and package energy deltas are computed between successive page readings.
	if raw, err := os.ReadFile("/proc/stat"); err == nil {
		fields := strings.Fields(strings.SplitN(string(raw), "\n", 2)[0])
		if len(fields) >= 9 && fields[0] == "cpu" {
			var total, idle uint64
			for i, s := range fields[1:9] {
				n, err := strconv.ParseUint(s, 10, 64)
				if err != nil {
					return
				}
				total += n
				if i == 3 || i == 4 {
					idle += n
				}
			}
			g.add("CPU ticks", strconv.FormatUint(total, 10))
			g.add("Idle ticks", strconv.FormatUint(idle, 10))
		}
	}
	g.add("CPU package energy (uJ)", rigSensor("/sys/class/powercap/intel-rapl:0/energy_uj", 1, 1e15))
}

func sensorGPU(ctx context.Context, id string, g *group) {
	if !cardRE.MatchString(id) {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()
	output := &boundedBuffer{limit: 256}
	cmd := exec.CommandContext(ctx, "nvidia-smi", "-i", id, "--query-gpu=temperature.gpu,power.draw,utilization.gpu,memory.used,memory.total", "--format=csv,noheader,nounits")
	cmd.Stdout = output
	if cmd.Run() != nil {
		return
	}
	values := strings.Split(strings.TrimSpace(output.buf.String()), ",")
	if len(values) != 5 {
		return
	}
	for i, s := range []string{"GPU temperature (C)", "GPU power (W)", "GPU utilization (%)", "VRAM used (MiB)", "VRAM total (MiB)"} {
		g.add(s, sensorText(values[i], 1, []float64{150, 5000, 100, 2e6, 2e6}[i]))
	}
}
