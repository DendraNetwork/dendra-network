//go:build linux

package minerapp

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/kit"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/workmodel"
	"github.com/DendraNetwork/dendra-network/chain/internal/telemetry"
)

const unknown = "Not read"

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
	Notice                                   string
	Log                                      []logEntry
	Filter                                   string
	Pay                                      group
	Income                                   income
	Lookup, Locked                           bool
	Waiting, Due                             string
	Missing                                  []field
	Height, Job                              string
	Repairs                                  []repair
	Rig                                      *overview
	Tile                                     tile
	Slot                                     int
	Slots                                    []int
	View, Service, Name, CID, State, Problem string
	Groups                                   []group
	GPUControls, JudgeControls               bool
	JudgeSetting, JudgeResult                string
	HasLocalNode, AlertsOn, AlertFailed      bool
	AlertsInKit                              bool
	AlertIssue                               string
	Stake                                    *stakeControls
	Cards                                    []card
	Search                                   *searchPanel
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
		list = append(list, workmodel.Display(name))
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
	return at.UTC().Format("2006-01-02 15:04:05 UTC") + " (" + state + ")"
}
func epochDate(raw string, limit time.Duration) string {
	ts, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || ts <= 0 {
		return ""
	}
	return dated(time.Unix(ts, 0), limit)
}
func (i *installation) updateResult() string {
	now := time.Now()
	result, _ := i.updateVerdict(now, uptime(), i.updateFacts(now))
	return result
}

func (i *installation) visits(now time.Time) (telemetry.UpdateVisits, bool) {
	raw, err := readSmall(filepath.Join(i.root, "app-public", "kit-update.json"))
	if err != nil {
		return telemetry.UpdateVisits{}, false
	}
	v, ok := telemetry.ReadUpdateVisits([]byte(raw), now)
	if f, err := os.Lstat(filepath.Join(i.root, "kit-update.last")); err == nil && f.Mode().IsRegular() && !f.ModTime().After(now) {
		v.Visit = max(v.Visit, f.ModTime().Unix())
	}
	return v, ok
}
func (i *installation) view(ctx context.Context, slot int, view, service, height, jobID string, batch *readings) page {
	p := page{Slot: slot, View: view, Service: service}
	cards, _ := i.cards()
	for n := range cards {
		p.Slots = append(p.Slots, n)
	}
	var containers inventory
	if batch != nil {
		containers = batch.containers
	}
	if cards != nil && slot >= len(cards) {
		p.Problem = "No card is installed in this slot."
		return p
	}
	t, err := i.checkedTarget(ctx, slot, containers)
	if err != nil {
		p.Problem = sentence(err)
	}
	t.Pause = i.pause(t, time.Now())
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
		if t.State == "running" {
			d := i.doc(ctx, t.CID, minerBin, "status", "--json")
			block, _ := item(d, "blocks", "kit").(map[string]any)
			line, _, _ := kit.VoteNotice(block, time.Now())
			p.Groups[0].add("Voted minimum", line)
		}
		if more, stake, yes := i.offer(); more > 0 {
			g := group{Title: "Cards without a miner"}
			g.add("Supported cards", strconv.Itoa(more)+", each with a miner of its own, which has its own key to back "+
				"up. The memory and disk that are free then decide how many start")
			g.add("What each one locks", stake)
			g.add("To say yes", yes)
			p.Groups = append(p.Groups, g)
		}
	case "logs":
		p.Log = i.logs(ctx, t, service)
		if p.Log == nil {
			p.Groups = []group{{Title: "Recent service log", Fields: []field{{"Reading", unknown}}}}
		}
	default:
		monitor, role := i.monitorDoc(ctx, t)
		d, _ := monitor["status"].(map[string]any)
		if d == nil && t.State == "running" {
			d = i.doc(ctx, t.CID, minerBin, "status", "--json")
		}
		if value(d, "schema") != "1" {
			d = nil
		}
		blocks, _ := d["blocks"].(map[string]any)
		p.Tile.Memory = value(monitor, "card_memory")
		if p.Tile.Memory == "" {
			p.Tile.Memory = value(blocks, "card_memory", "message")
		}

		if view == "earnings" {
			p.Height, p.Job = count(height), word(jobID)
			p.Income = i.history.report(slot, word(value(blocks, "identity", "id")), time.Now())
			p.Groups, p.Pay = i.earnings(ctx, t, blocks, role, height, jobID)
			p.Waiting, p.Due = i.waiting(ctx, t, blocks)
			break
		}
		i.statusPage(ctx, &p, t, batch, cards, monitor, d, blocks, role)
	}
	return p
}

func installedSettings(t target, monitor, blocks map[string]any) group {
	config := group{Title: "Installed settings"}
	config.add("Identity name", word(t.Name))
	config.add("Model", configuredModels(t.Conf["models"]))
	config.add("Graphics card", word(t.Env["DENDRA_GPU_UUID"]))
	config.add("Judge requested", word(t.Conf["judge"]))
	config.add("Local node", displayNode(t.Conf["local_node"]))
	if why := value(blocks, "local_node_sync", "node_why"); why != "" {
		config.add("Local node off", why)
	} else if lag := value(blocks, "local_node_sync", "lag_blocks"); lag != "" {
		config.add("Local node delay", lag+" blocks behind, last block "+
			readableSeconds(value(blocks, "local_node_sync", "age_seconds"))+" old, estimated time left "+
			readableSeconds(value(blocks, "local_node_sync", "eta_seconds")))
	}
	if message := value(monitor, "local_node_budget", "message"); message != "" {
		config.add("Local node disk", message)
	} else if message := value(blocks, "local_node_budget", "message"); message != "" {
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
	return config
}

func minerReadings(t target, stamp time.Time, blocks map[string]any, models []string) (group, string, bool) {
	observed := group{Title: "Miner readings"}
	if t.Pause != "" {
		observed.add("Container", t.Pause)
	} else {
		observed.add("Container", t.State)
	}
	observed.add("Status written", dated(stamp, 90*time.Second))
	observed.add("Miner ID", word(value(blocks, "identity", "id")))
	observed.add("Registration", word(value(blocks, "registration", "state")))
	if item(blocks, "registration", "owner_wait") == true {
		observed.add("Registration step", "Waiting for owner registration with this operator")
	}
	observed.add("Presence", proof(blocks))
	observed.add("Presence checked", epochDate(value(blocks, "presence", "at"), time.Hour))
	observed.add("Node in use", displayNode(value(blocks, "identity", "active_node")))
	observed.add("Judge role", word(value(blocks, "judge", "role")))
	observed.add("Seat declared", boolean(item(blocks, "judge", "judge_declaration", "read", "declared")))
	observed.add("Judge model loaded", boolean(item(blocks, "judge", "judge_memory", "resident")))
	observed.add("Kit version", count(value(blocks, "kit", "status", "kit_version")))
	kitBlock, _ := blocks["kit"].(map[string]any)
	vote, needsUpdate, _ := kit.VoteNotice(kitBlock, time.Now())
	observed.add("Voted minimum", vote)
	observed.add("Judge memory", word(value(blocks, "judge", "judge_memory", "mode")))
	if why := value(blocks, "work_model", "message"); why != "" {
		observed.add("Card policy", why)
	}
	observed.add("Registered models", strings.Join(models, ", "))
	observed.add("Hardware report", word(value(blocks, "hardware", "outcome")))
	observed.add("Hardware checked", epochDate(value(blocks, "hardware", "at"), 2*time.Hour))
	observed.add("Model declaration", word(value(blocks, "models", "state")))
	observed.add("Last job failure", epochDate(value(blocks, "jobs", "last_failure", "at"), time.Hour))
	observed.add("Last failure ended in refusal", boolean(item(blocks, "jobs", "last_failure", "refused")))
	observed.add("Requests in last relay poll", count(value(blocks, "jobs", "relay_poll", "requests")))
	return observed, vote, needsUpdate
}

func hardwareReadings(gpu gpuReading, batch *readings, blocks map[string]any) group {
	hardware := group{Title: "Hardware"}
	gpu.fields(&hardware)
	hardware.Fields = append(hardware.Fields, batch.host.Fields...)
	for _, x := range diskChecks(blocks) {
		hardware.add(x.Label, x.Value)
	}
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
		label := "Host RAM (GB)"
		if name == "MemAvailable" {
			label = "Available host RAM (GB)"
		}
		hardware.add(label, gb(mb))
	}
	return hardware
}

func hourlyReadings(h map[string]any) group {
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
			switch value(m, "id") {
			case "C2":
				health.add("Node at last check", nodeLag.FindString(value(m, "measured")))
			case "C7":
				if timing := sampleTiming.FindStringSubmatch(value(m, "measured")); state == "ok" && timing != nil {
					health.add("Last engine test", timing[1]+" tokens in "+timing[2]+" seconds")
				}
			}
			if state == "ko" || state == "unmeasured" {
				name := phrase(value(m, "name"))
				if name != "" {
					health.add(name, state)
				}
			}
		}
	}
	return health
}

func (i *installation) statusPage(ctx context.Context, p *page, t target, batch *readings, cards []string,
	monitor, d, blocks map[string]any, role string) {
	config := installedSettings(t, monitor, blocks)
	stamp, _ := time.Parse(time.RFC3339Nano, value(d, "written_at"))
	models := modelList(item(blocks, "models", "declared"))
	observed, vote, needsUpdate := minerReadings(t, stamp, blocks, models)
	var gpu gpuReading
	if t.CID != "" {
		gpu = batch.gpus[t.Env["DENDRA_GPU_UUID"]]
	}
	hardware := hardwareReadings(gpu, batch, blocks)
	config.add("Installed kit", release(settings(filepath.Join(i.root, ".env"))["DENDRA_APP_RELEASE"]))
	h, _ := monitor["hourly"].(map[string]any)
	loaded := modelList(monitor["loaded"])
	if t.State == "running" && monitor == nil {
		h = i.doc(ctx, t.CID, minerBin, "status", "--hourly")
	}
	hardware.add("Models in engine memory", strings.Join(loaded, ", "))
	if value(h, "miner_id") == "" || value(h, "miner_id") != value(blocks, "identity", "id") {
		h = nil
	}
	health := hourlyReadings(h)
	presenceAt, _ := strconv.ParseInt(value(blocks, "presence", "at"), 10, 64)
	hourlyAt, _ := strconv.ParseInt(value(h, "generated_epoch"), 10, 64)
	offered, _, _ := i.offer()
	p.Cards = dashboardCards(dashInput{Now: time.Now(), Container: t.State, WrittenAt: stamp,
		Registration: word(value(blocks, "registration", "state")),
		OwnerWait:    item(blocks, "registration", "owner_wait") == true,
		Presence:     phrase(value(blocks, "presence", "result")), PresenceAt: presenceAt,
		HourlyRC: value(h, "rc"), HourlyAt: hourlyAt, HourlyKO: count(value(h, "summary", "ko")),
		Judge: word(t.Conf["judge"]), JudgeSeat: boolean(item(blocks, "judge", "judge_declaration", "read", "declared")),
		Update: i.updateResult(), Offered: offered})
	if t.Pause != "" {
		p.Cards[0] = newCard("Miner container", levelUnread, t.Pause+".")
	}
	if needsUpdate {
		p.Cards = append(p.Cards, newCard("Voted minimum", levelWarn, vote))
	}
	if reading := relayQueueReading(d, time.Now()); reading.State == "failed" {
		p.Cards = append(p.Cards, newCard("Relay queue", levelBad, reading.message()))
	}
	earning := i.earningPanel(t, d, h, batch.gpus, time.Now())
	p.Tile.ID = word(value(blocks, "identity", "id"))
	i.readMoney(ctx, t, blocks, role, monitor, &p.Tile)
	p.Tile.Income = i.history.report(p.Slot, p.Tile.ID, time.Now())
	p.Tile.Income.Days = nil
	p.describe(t, blocks, models, gpu, earning)
	observed.add("Network block sampled", p.Tile.Height)
	if t.Pause == "" {
		p.Repairs = i.repairs(t, *p, blocks, h)
	}
	p.firstRepair()
	stake := group{Title: "Stake"}
	stake.add("Held", amount(p.Tile.Stake))
	stake.add("Required", amount(p.Tile.Required))
	p.Groups = []group{earning, health, hardware, stake, observed, config}
	if len(cards) > 0 {
		backups := group{Title: "Key backups"}
		backups.add("Save off this machine", "For each key the kit creates, back up the Docker volume together with "+
			"its passphrase file. File paths start in the installation's chain directory.")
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
	for k, g := range p.Groups {
		kept := g.Fields[:0]
		for _, f := range g.Fields {
			if f.Value == unknown {
				p.Missing = append(p.Missing, f)
			} else {
				kept = append(kept, f)
			}
		}
		p.Groups[k].Fields = kept
	}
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

func (i *installation) offer() (more int, stake, yes string) {
	record := settings(filepath.Join(i.root, ".cards-offered"))
	more, err := strconv.Atoi(record["more"])
	stake, yes = record["stake"], record["yes"]
	unprintable := func(r rune) bool { return !unicode.IsPrint(r) }
	if err != nil || more < 1 || more > 64 || stake == "" || yes == "" || strings.ContainsFunc(stake+yes, unprintable) {
		return 0, "", ""
	}
	return more, stake, yes
}

func (i *installation) updates(t target) group {
	g := group{Title: "Kit updates"}
	env := settings(filepath.Join(i.root, ".env"))
	g.add("Installed release", release(env["DENDRA_APP_RELEASE"]))
	now := time.Now()
	facts := i.updateFacts(now)
	v, recorded, record := facts.visits, facts.recorded, facts.result
	result, reading := i.updateVerdict(now, uptime(), facts)
	g.add("Verified eligible release", release(record["candidate"]))
	g.add("Last result", map[string]string{"current": "Release check recorded", "updated": "Updated (recorded result)", "skipped": "Skipped", "failed": "Installation failed", "refused": "Verification or precondition refused", "unmeasured": "Check incomplete", "checked": "Checked",
		"waiting": "Waiting for a retry", "available": "Release found"}[record["result"]])
	if why := updateReason[record["reason"]]; why != "" {
		g.add("Why it stopped", why)
	}
	tm, _ := time.Parse(time.RFC3339, record["at"])
	g.add("Result recorded", dated(tm, 48*time.Hour))
	test := i.commands(t).Update("--verify-schedule")
	if recorded {
		g.add("Automatic checks", map[string]string{"cron": "Every day, by cron", "systemd": "Every day, by a systemd timer",
			"loop": "Every day, by a background process that ends when this computer restarts", "package": "Every day, by the Dendra package of this rig",
			"none": "Not scheduled. Run the installer again, or start cron first"}[v.Schedule])
		g.add("Schedule tested", map[string]string{"ok": "Yes, the schedule ran a test visit", "package": "By the package"}[v.Proof])
		if why := updateReason[v.Proof]; why != "" {
			g.add("What the test found", why)
		} else if v.Proof == "no_write" {
			g.add("What the test found", "The kit cannot write its own log or lock. An earlier run with sudo may own them")
		}
		if v.Proof != "ok" && v.Proof != "package" {
			g.add("To test the schedule", test)
		}
	} else {
		g.add("Automatic checks", "Unknown. Check the schedule on this machine.")
	}
	passage := ""
	if f, err := os.Lstat(filepath.Join(i.root, "kit-update.last")); err == nil && f.Mode().IsRegular() {
		passage = dated(f.ModTime(), 48*time.Hour)
	} else if os.IsNotExist(err) {
		passage = "No scheduled visit recorded"
	}
	g.add("Last scheduled visit", passage)
	if result != "" {
		verdict := updateCard(result)
		if verdict.Level != levelOK {
			g.add("Warning", verdict.Text)
		} else {
			g.add("Update check", verdict.Text)
		}
		if reading.Cause == "overdue" {
			g.add("What to do", "Check that this computer is on for a few minutes each day and that cron runs. To see what stops the visits: "+test)
		}
	}
	if recorded && v.Schedule == "package" {
		g.add("Update channel", "Rig management package")
	}
	return g
}

var updateReason = map[string]string{
	"settings":      "The settings of the kit could not be read",
	"tools":         "A program it needs is missing: git, ssh-keygen, sha256sum, flock, timeout or python3",
	"lock":          "Another update or the node check held the lock for 15 minutes",
	"clone":         "The kit's folder is no git clone that can be read",
	"local_changes": "Files of the kit were changed on this machine, and an update never overwrites them. Run git status in the kit's folder",
	"signers":       "The release signers are not the ones this kit recorded",
	"interrupted":   "The record of an update that was cut cannot be read",
	"node":          "The local node did not confirm which network rules it runs. Check that it runs and has caught up with the network",
	"epoch":         "The release is for another epoch of the network",
	"docker":        "Docker did not answer. Check that it runs",
	"origin":        "The project's repository did not answer. Check the connection",
	"release":       "The release could not be verified",
	"cards":         "The card check did not finish. Check nvidia-smi -L",
	"judge":         "The judge did not answer",
	"judge_seat":    "The judge sits on a jury. The update comes back by itself in a few minutes",
	"start":         "The new release did not start. The end of kit-update.log says why",
	"rollback":      "The return to the previous release was not confirmed. Check kit-update.log",
}

var nodeLag = regexp.MustCompile(`^(?:caught up \(its own flag\)|catching up), [0-9]+ block\(s\) behind the network`)
var diskText = regexp.MustCompile(`^[0-9]+[.][0-9]{2} GiB free [(][0-9]+ bytes[)], [0-9]+ GiB required$`)

func diskChecks(b map[string]any) []field {
	list, _ := b["disk"].([]any)
	var out []field
	for _, raw := range list {
		d, _ := raw.(map[string]any)
		name, n := phrase(value(d, "name")), value(d, "measured")
		if name != "" && diskText.MatchString(n) {
			out = append(out, field{name, strings.SplitN(n, " (", 2)[0] + ", " + strings.SplitN(n, "), ", 2)[1]})
		}
	}
	if len(out) == 0 {
		return []field{{"Free disk space", unknown}}
	}
	return out
}

func modelList(raw any) []string {
	list, ok := raw.([]any)
	if !ok || len(list) > 64 {
		return nil
	}
	if len(list) == 0 {
		return []string{"None"}
	}
	names := make([]string, len(list))
	for k, v := range list {
		s, _ := v.(string)
		if model(s) == "" {
			return nil
		}
		names[k] = workmodel.Display(s)
	}
	return names
}

// readableSeconds writes a whole number of seconds as a person reads it, and keeps ? for a reading that is missing.
func readableSeconds(s string) string {
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n < 0 {
		return "?"
	}
	switch {
	case n < 120:
		return fmt.Sprintf("%d s", n)
	case n < 2*3600:
		return fmt.Sprintf("%d min", n/60)
	case n < 48*3600:
		return fmt.Sprintf("%d h %d min", n/3600, n%3600/60)
	}
	return fmt.Sprintf("%d days %d h", n/86400, n%86400/3600)
}
