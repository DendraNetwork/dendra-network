//go:build linux

package minerapp

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const unknown = "?"

type field struct{ Label, Value string }
type group struct {
	Title  string
	Fields []field
}

func (g *group) add(label, value string) {
	if value == "" {
		value = unknown
	}
	g.Fields = append(g.Fields, field{label, value})
}

type page struct {
	Slot                                     int
	Slots                                    []int
	View, Service, Name, CID, State, Problem string
	Groups                                   []group
	GPUControls, JudgeControls               bool
	JudgeSetting, JudgeResult                string
	HasLocalNode, AlertsOn, AlertFailed      bool
	Stake                                    *stakeControls
	Cards                                    []card
}

func item(v map[string]any, keys ...string) any {
	for n, k := range keys {
		a := v[k]
		if n == len(keys)-1 {
			return a
		}
		v, _ = a.(map[string]any)
	}
	return nil
}
func value(v map[string]any, keys ...string) string {
	switch x := item(v, keys...).(type) {
	case string:
		return x
	case json.Number:
		return x.String()
	case bool:
		return strconv.FormatBool(x)
	}
	return ""
}
func word(s string) string {
	if nameRE.MatchString(s) {
		return s
	}
	return ""
}

var modelRE = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._:/-]{0,127}$`)

func model(s string) string {
	if modelRE.MatchString(s) {
		return s
	}
	return ""
}
func configuredModels(raw string) string {
	var list []string
	for _, name := range strings.Split(raw, ",") {
		name = model(strings.TrimSpace(name))
		if name == "" {
			return ""
		}
		list = append(list, name)
	}
	return strings.Join(list, ", ")
}
func boolean(v any) string {
	if b, ok := v.(bool); ok {
		return strconv.FormatBool(b)
	}
	return ""
}
func count(v string) string {
	if _, err := strconv.ParseUint(v, 10, 64); err == nil {
		return v
	}
	return ""
}
func endpoint(s string) string {
	u, err := url.Parse(s)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return ""
	}
	switch u.Scheme {
	case "tcp", "http", "https":
		return u.Scheme + "://" + u.Host + u.EscapedPath()
	}
	return ""
}

// Only show ordinary RPC paths. A provider can put an API credential in its URL path.
func displayNode(s string) string {
	raw := endpoint(s)
	if raw == "" {
		return ""
	}
	u, _ := url.Parse(raw)
	if u.Path != "" && u.Path != "/" && u.Path != "/rpc" {
		return u.Scheme + "://" + u.Host + "/…"
	}
	return raw
}
func (i *installation) doc(ctx context.Context, id string, args ...string) map[string]any {
	if id == "" {
		return nil
	}
	raw, err := i.run(ctx, append([]string{"exec", id}, args...)...)
	if err != nil {
		return nil
	}
	return decode(raw)
}
func dated(at time.Time, limit time.Duration) string {
	if at.IsZero() {
		return ""
	}
	age := time.Since(at)
	state := "current"
	if age < -time.Minute {
		state = "clock mismatch"
	} else if age > limit {
		state = "stale"
	}
	return at.UTC().Format(time.RFC3339) + " (" + state + ")"
}
func epochDate(raw string, limit time.Duration) string {
	ts, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || ts <= 0 {
		return ""
	}
	return dated(time.Unix(ts, 0), limit)
}
func (i *installation) view(ctx context.Context, slot int, view, service, height, jobID string) page {
	p := page{Slot: slot, View: view, Service: service}
	cards, _ := i.cards()
	for n := range cards {
		p.Slots = append(p.Slots, n)
	}
	t, err := i.target(ctx, slot)
	if err != nil {
		p.Problem = sentence(err)
	}
	p.Name, p.CID, p.State = t.Name, t.CID, t.State
	if view == "status" && slot == 0 {
		p.JudgeResult = i.judgeResult()
	}
	if view == "status" && t.CID != "" {
		p.GPUControls = t.gpuInstalled() && t.Conf["judge"] == "off"
		p.JudgeSetting = word(t.Conf["judge"])
		p.HasLocalNode = settings(filepath.Join(i.root, ".env"))["DENDRA_NODE_MODE"] == "on"
		if slot == 0 {
			p.JudgeControls = i.judgeScript() != ""
		}
	}
	switch view {
	case "stake":
		p.Groups, p.Stake = i.stakeView(ctx, t)
	case "updates":
		p.Groups = []group{i.updates(t)}
	case "logs":
		p.Groups = []group{i.logs(ctx, t, service)}
	default:
		d := i.doc(ctx, t.CID, minerBin, "status", "--json")
		if value(d, "schema") != "1" {
			d = nil
		}
		blocks, _ := d["blocks"].(map[string]any)
		if view == "earnings" {
			p.Groups = i.earnings(ctx, t, blocks, height, jobID)
			break
		}
		config := group{Title: "Installed settings"}
		config.add("Identity name", word(t.Name))
		config.add("Model", configuredModels(t.Conf["models"]))
		config.add("Graphics card", word(t.Env["DENDRA_GPU_UUID"]))
		config.add("Judge requested", word(t.Conf["judge"]))
		config.add("Local node", displayNode(t.Conf["local_node"]))
		if message := value(blocks, "local_node_budget", "message"); message != "" {
			config.add("Local node disk", message)
		}
		remote := t.Conf["node"]
		if remote == "" {
			remote = value(blocks, "identity", "network_node")
		}
		config.add("Network node", displayNode(remote))
		mode := ""
		if t.Conf != nil {
			mode = "Machine"
			if t.Conf["owner"] != "" {
				mode = "Owner wallet"
			}
		}
		config.add("Configured registration mode", mode)
		observed := group{Title: "Miner readings"}
		observed.add("Container", t.State)
		stamp, _ := time.Parse(time.RFC3339Nano, value(d, "written_at"))
		observed.add("Status written", dated(stamp, 90*time.Second))
		observed.add("Miner ID", word(value(blocks, "identity", "id")))
		observed.add("Registration", word(value(blocks, "registration", "state")))
		if item(blocks, "registration", "owner_wait") == true {
			observed.add("Registration step", "Waiting for owner registration with this operator")
		}
		observed.add("Presence", phrase(value(blocks, "presence", "result")))
		observed.add("Presence checked", epochDate(value(blocks, "presence", "at"), time.Hour))
		observed.add("Node in use", displayNode(value(blocks, "identity", "active_node")))
		observed.add("Judge role", word(value(blocks, "judge", "role")))
		observed.add("Seat declared", boolean(item(blocks, "judge", "judge_declaration", "read", "declared")))
		observed.add("Judge memory", word(value(blocks, "judge", "judge_memory", "mode")))
		var models []string
		if list, ok := item(blocks, "models", "declared").([]any); ok {
			for _, v := range list {
				s, _ := v.(string)
				if w := model(s); w != "" {
					models = append(models, w)
				} else {
					models = nil
					break
				}
			}
			if len(list) == 0 {
				models = []string{"None"}
			}
		}
		if why := value(blocks, "work_model", "message"); why != "" {
			observed.add("Card policy", why)
		}
		observed.add("Registered models", strings.Join(models, ", "))
		observed.add("Hardware report", word(value(blocks, "hardware", "outcome")))
		observed.add("Hardware checked", epochDate(value(blocks, "hardware", "at"), 2*time.Hour))
		gpu := ""
		if t.CID != "" && cardRE.MatchString(t.Env["DENDRA_GPU_UUID"]) {
			raw, err := cardReading(ctx, t.Env["DENDRA_GPU_UUID"])
			if err == nil {
				gpu = raw
			}
		}
		observed.add("GPU and memory (MiB)", gpu)
		hostReadings(&observed)
		if t.CID != "" {
			sensorGPU(ctx, t.Env["DENDRA_GPU_UUID"], &observed)
		}
		observed.add("Installed kit", release(t.Env["DENDRA_APP_RELEASE"]))
		memory, _ := os.ReadFile("/proc/meminfo")
		for _, name := range []string{"MemTotal", "MemAvailable"} {
			var mb string
			for line := range strings.SplitSeq(string(memory), "\n") {
				var kib uint64
				if count, _ := fmt.Sscanf(line, name+": %d kB", &kib); count == 1 {
					mb = strconv.FormatUint(kib/1024, 10)
					break
				}
			}
			label := "Host RAM (MiB)"
			if name == "MemAvailable" {
				label = "Available host RAM (MiB)"
			}
			observed.add(label, mb)
		}
		h := i.doc(ctx, t.CID, minerBin, "status", "--hourly")
		if value(h, "miner_id") == "" || value(h, "miner_id") != value(blocks, "identity", "id") {
			h = nil
		}
		health := group{Title: "Hourly diagnostic"}
		health.add("Last check", epochDate(value(h, "generated_epoch"), 2*time.Hour))
		health.add("Result", map[string]string{"0": "Healthy", "1": "Failed", "2": "Incomplete"}[value(h, "rc")])
		health.add("Alert active", boolean(item(h, "ALERT")))
		health.add("Failed checks", count(value(h, "summary", "ko")))
		health.add("Unmeasured checks", count(value(h, "summary", "unmeasured")))
		if checks, ok := h["checks"].([]any); ok {
			for _, entry := range checks {
				m, _ := entry.(map[string]any)
				state := value(m, "state")
				if state == "ko" || state == "unmeasured" {
					name := phrase(value(m, "name"))
					if name != "" {
						health.add(name, state)
					}
				}
			}
		}
		presenceAt, _ := strconv.ParseInt(value(blocks, "presence", "at"), 10, 64)
		hourlyAt, _ := strconv.ParseInt(value(h, "generated_epoch"), 10, 64)
		p.Cards = dashboardCards(dashInput{Now: time.Now(), Container: t.State, WrittenAt: stamp,
			Registration: word(value(blocks, "registration", "state")), OwnerWait: item(blocks, "registration", "owner_wait") == true,
			Presence: phrase(value(blocks, "presence", "result")), PresenceAt: presenceAt,
			HourlyRC: value(h, "rc"), HourlyAt: hourlyAt, HourlyKO: count(value(h, "summary", "ko")),
			Judge: word(t.Conf["judge"]), JudgeSeat: boolean(item(blocks, "judge", "judge_declaration", "read", "declared")),
			Update: word(settings(filepath.Join(i.root, "kit-update.result"))["result"])})
		if reading := relayQueueReading(d, time.Now()); reading.State == "failed" {
			p.Cards = append(p.Cards, newCard("Relay queue", levelBad, reading.message()))
		}
		p.Groups = []group{i.earningPanel(ctx, t, d, h, gpu, time.Now()), config, observed, health}
		if len(cards) > 0 {
			backups := group{Title: "Key backups"}
			backups.add("Save off this machine", "For each key the kit creates, back up the Docker volume together with its passphrase file. File paths start in the installation's chain directory.")
			for n := range cards {
				volume, dir := "dendra-mainnet", ""
				if n > 0 {
					volume += "-g" + strconv.Itoa(n)
					dir = filepath.Join("gpu", strconv.Itoa(n))
				}
				backups.add(fmt.Sprintf("g%d", n), volume+"-miner-keys with "+filepath.Join(dir, "secrets", "keyring-passphrase"))
			}
			p.Groups = append(p.Groups, backups)
		}
	}
	return p
}

var simplePhrase = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9 ._(),/-]{0,88}$`)

func phrase(s string) string {
	if simplePhrase.MatchString(s) {
		return s
	}
	return ""
}

var releaseRE = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+$`)

func release(s string) string {
	if releaseRE.MatchString(s) {
		return s
	}
	return ""
}
func (i *installation) updates(t target) group {
	g := group{Title: "Kit updates"}
	env := settings(filepath.Join(i.root, ".env"))
	g.add("Installed release", release(env["DENDRA_APP_RELEASE"]))
	record := settings(filepath.Join(i.root, "kit-update.result"))
	g.add("Verified eligible release", release(record["candidate"]))
	g.add("Last result", map[string]string{"current": "Up to date", "updated": "Updated", "skipped": "Skipped", "failed": "Installation failed", "refused": "Verification or precondition refused", "unmeasured": "Check incomplete", "checked": "Checked"}[record["result"]])
	tm, _ := time.Parse(time.RFC3339, record["at"])
	g.add("Result recorded", dated(tm, 48*time.Hour))
	g.add("Automatic checks", map[string]string{"1": "Enabled", "0": "Off"}[env["DENDRA_AUTO_UPDATE"]])
	passage := ""
	if f, err := os.Lstat(filepath.Join(i.root, "kit-update.last")); err == nil && f.Mode().IsRegular() {
		passage = dated(f.ModTime(), 48*time.Hour)
	} else if os.IsNotExist(err) && env["DENDRA_AUTO_UPDATE"] == "1" {
		passage = "No scheduled visit recorded"
	}
	g.add("Last scheduled visit", passage)
	if env["DENDRA_RENTED_HOST"] == "1" {
		g.add("Update channel", "Rig management package")
	}
	return g
}

// Render known event categories only. A container can print arbitrary multiline secrets.
func (i *installation) logs(ctx context.Context, t target, service string) group {
	g := group{Title: "Recent service log"}
	if t.CID == "" {
		g.add("Reading", "")
		return g
	}
	id := t.CID
	if service != "miner" {
		switch service {
		case "node", "ollama", "ollama-cpu":
		default:
			g.add("Reading", "")
			return g
		}
		var err error
		id, err = i.service(ctx, t.Project, service)
		if err != nil {
			g.add("Reading", "")
			return g
		}
	}
	raw, err := i.run(ctx, "logs", "--timestamps", "--tail", "40", id)
	if err != nil {
		g.add("Reading", "")
		return g
	}
	for ln := range strings.SplitSeq(strings.TrimSpace(string(raw)), "\n") {
		ts, msg, ok := strings.Cut(ln, " ")
		stamp, err := time.Parse(time.RFC3339Nano, ts)
		if !ok || err != nil {
			continue
		}
		label := "Service output"
		for _, known := range []struct{ prefix, label string }{{"[node]", "Node selection"}, {"[daemon]", "Miner activity"}, {"[judge]", "Judge activity"}, {"[presence]", "Presence check"}, {"[registration]", "Registration"}, {"Error", "Service error"}, {"error", "Service error"}, {"panic:", "Service stopped unexpectedly"}} {
			if strings.HasPrefix(msg, known.prefix) {
				label = known.label
				break
			}
		}
		g.add(stamp.UTC().Format(time.RFC3339), label)
	}
	if len(g.Fields) == 0 {
		g.add("Reading", "No timestamped entries")
	}
	return g
}
func cardReading(ctx context.Context, id string) (string, error) {
	ctx, done := context.WithTimeout(ctx, 2*time.Second)
	defer done()
	out := &boundedBuffer{limit: 256}
	c := exec.CommandContext(ctx, "nvidia-smi", "-i", id, "--query-gpu=name,memory.total", "--format=csv,noheader,nounits")
	c.Stdout = out
	if err := c.Run(); err != nil {
		return "", err
	}
	return phrase(strings.TrimSpace(out.buf.String())), nil
}
