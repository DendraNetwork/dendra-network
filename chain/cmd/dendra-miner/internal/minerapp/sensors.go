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

type cpuReading struct{ total, idle uint64 }

func hostReadings(g *group, previous *cpuReading) {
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
	// Only a pair of increasing counters can establish utilization.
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
			if previous.total > 0 && total > previous.total && idle >= previous.idle && idle-previous.idle <= total-previous.total {
				g.add("CPU load (%)", strconv.FormatFloat(100*(1-float64(idle-previous.idle)/float64(total-previous.total)), 'f', 0, 64))
			}
			*previous = cpuReading{total, idle}
		}
	}
}

func watts(raw string) string {
	n, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		return ""
	}
	return strconv.FormatFloat(n, 'f', 0, 64)
}
func gb(raw string) string {
	n, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		return ""
	}
	return strings.TrimSuffix(strconv.FormatFloat(n/1024, 'f', 1, 64), ".0")
}
func proof(b map[string]any) string {
	result := phrase(value(b, "presence", "result"))
	if result != "proven" {
		return result
	}
	at, err := strconv.ParseInt(value(b, "presence", "at"), 10, 64)
	if err != nil || at <= 0 {
		return ""
	}
	minutes := (time.Now().Unix() - at) / 60
	if minutes < 0 {
		return "Check the clock"
	}
	switch {
	case minutes == 0:
		return "Proven just now"
	case minutes < 120:
		return "Proven " + strconv.FormatInt(minutes, 10) + " min ago"
	}
	return "Proven " + strconv.FormatInt(minutes/60, 10) + " h ago"
}

type gpuReading struct {
	Name, Temp, Watts, Limit, Load, Used, Total string
}

func sensors(ctx context.Context) map[string]gpuReading {
	ctx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()
	output := &boundedBuffer{limit: 64 * 512}
	cmd := exec.CommandContext(ctx, "nvidia-smi", "--query-gpu=uuid,name,temperature.gpu,power.draw,power.limit,utilization.gpu,memory.used,memory.total", "--format=csv,noheader,nounits")
	cmd.Stdout = output
	cmd.WaitDelay = 200 * time.Millisecond
	readings := map[string]gpuReading{}
	failed := cmd.Run() != nil
	if ctx.Err() != nil {
		return nil
	}
	if strings.TrimSpace(output.buf.String()) == "No devices were found" {
		return readings
	}
	// One lost card makes the tool fail or adds a line of its own. The other
	// cards are still read, and the lost one is missing from the result.
	for line := range strings.SplitSeq(strings.TrimSpace(output.buf.String()), "\n") {
		id, csv, ok := strings.Cut(line, ",")
		if !ok || !cardRE.MatchString(id) {
			failed = true
			continue
		}
		if _, dup := readings[id]; dup {
			return nil
		}
		values := strings.Split(csv, ",")
		readings[id] = gpuReading{}
		if len(values) != 7 {
			continue
		}
		for k, limit := range []float64{150, 5000, 5000, 100, 2e6, 2e6} {
			values[k+1] = sensorText(values[k+1], 1, limit)
		}
		readings[id] = gpuReading{phrase(strings.TrimSpace(values[0])), values[1], values[2], values[3], values[4], values[5], values[6]}
	}
	if failed && len(readings) == 0 {
		return nil
	}
	return readings
}
func (r gpuReading) fields(g *group) {
	g.add("GPU", r.Name)
	g.add("GPU temperature (C)", r.Temp)
	g.add("GPU power (W)", watts(r.Watts))
	g.add("Power limit (W)", watts(r.Limit))
	g.add("GPU utilization (%)", r.Load)
	g.add("VRAM used (GB)", gb(r.Used))
	g.add("VRAM total (GB)", gb(r.Total))
}

func (r gpuReading) incomplete() bool {
	return r.Name == "" || r.Watts == "" || r.Limit == "" || r.Used == "" || r.Total == "" || r.Temp == "" || r.Load == ""
}
