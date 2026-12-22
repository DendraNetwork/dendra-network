//go:build linux

package minerapp

import (
	"context"
	"strings"
	"time"
)

const inspectFields = `{{json .Mounts}}|{{json .Config.Cmd}}|{{.State.Status}}`
const listFormat = `{{.ID}}|{{.Label "com.docker.compose.project"}}`
const batchFormat = `{{.Id}}|{{.Name}}|{{.State.StartedAt}}|` + inspectFields

type containerRow struct {
	id, name, started string
	parts             []string
}
type inventory map[string]containerRow
type readings struct {
	containers inventory
	gpus       map[string]gpuReading
	host       group
	expires    time.Time
	generation uint64
}

// Only the monitor shares these results. A control always resolves its
// service again under the installer locks and acts by full container ID.
func (i *installation) inventory(ctx context.Context) inventory {
	out := inventory{}
	raw, err := i.run(ctx, "ps", "-a", "--no-trunc", "--filter", "label=com.docker.compose.service=miner", "--filter", "label=com.docker.compose.oneoff=False", "--format", listFormat)
	if err != nil {
		return out
	}
	projects := map[string]string{}
	seen := map[string]bool{}
	duplicate := map[string]bool{}
	args := []string{"inspect", "--type", "container", "--format", batchFormat}
	for line := range strings.SplitSeq(strings.TrimSpace(string(raw)), "\n") {
		id, project, ok := strings.Cut(line, "|")
		if !ok || !cidRE.MatchString(id) {
			return out
		}
		if project != "dendra-miner-mainnet" && !strings.HasPrefix(project, "dendra-miner-mainnet-g") {
			continue
		}
		if seen[project] {
			duplicate[project] = true
			continue
		}
		seen[project] = true
		projects[id] = project
		args = append(args, id)
	}
	if len(projects) == 0 || len(projects) > 64 {
		return out
	}
	raw, err = i.run(ctx, args...)
	if err != nil {
		return out
	}
	for line := range strings.SplitSeq(strings.TrimSpace(string(raw)), "\n") {
		fields := strings.Split(line, "|")
		if len(fields) != 6 {
			continue
		}
		id, name := fields[0], strings.TrimPrefix(fields[1], "/")
		project := projects[id]
		if duplicate[project] || project == "" || !nameRE.MatchString(name) || cidRE.MatchString(name) {
			continue
		}
		out[project] = containerRow{id, name, fields[2], fields[3:]}
	}
	return out
}

func (i *installation) machine(ctx context.Context, rig bool) *readings {
	m := &i.monitor
	m.hardware.Lock()
	defer m.hardware.Unlock()
	m.mu.Lock()
	gen := m.generation
	m.mu.Unlock()
	if old := m.batch; rig && old != nil && old.generation == gen && time.Now().Before(old.expires) {
		return old
	}
	data := &readings{generation: gen}
	data.containers = i.inventory(ctx)
	data.gpus = sensors(ctx)
	hostReadings(&data.host, &m.cpu)
	data.expires = time.Now().Add(m.ttl)
	m.batch = data
	return data
}
