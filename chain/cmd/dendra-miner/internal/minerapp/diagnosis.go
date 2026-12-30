//go:build linux

package minerapp

import (
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/hostcmd"
)

type advice struct{ reading, next string }

func recent(raw string, now time.Time, limit time.Duration) bool {
	ts, err := strconv.ParseInt(raw, 10, 64)
	age := now.Sub(time.Unix(ts, 0))
	return err == nil && ts > 0 && age >= -15*time.Second && age < limit
}

func checkState(h map[string]any, id string) string {
	checks, _ := h["checks"].([]any)
	for _, entry := range checks {
		check, _ := entry.(map[string]any)
		if check["id"] == id {
			return value(check, "state")
		}
	}
	return ""
}

func (i *installation) earningPanel(t target, d, h map[string]any, gpus map[string]gpuReading, now time.Time) group {
	g := group{Title: "Earning status"}
	blocker := advice{}
	blocks, _ := d["blocks"].(map[string]any)
	stamp, _ := time.Parse(time.RFC3339Nano, value(d, "written_at"))
	if !recent(value(h, "generated_epoch"), now, 2*time.Hour) {
		h = nil
	}
	diskFailure := value(blocks, "jobs", "last_failure", "reason")
	diskAt := value(blocks, "jobs", "last_failure", "at")
	var disk syscall.Statfs_t
	_, present := gpus[t.Env["DENDRA_GPU_UUID"]]
	diskFull := t.CID != "" && syscall.Statfs(t.Dir, &disk) == nil && disk.Bavail == 0
	switch {
	case t.Pause == memoryStop:
		blocker = advice{memoryStop + ".", "Wait for the memory check to restart this slot."}
	case t.Pause == ownerStop:
		blocker = advice{ownerStop + ".", "Start this slot from Miner controls when you are ready."}
	case diskFull || (recent(diskAt, now, 2*time.Minute) && strings.Contains(diskFailure, "no space left on device")):
		blocker = advice{"The miner ran out of disk space.", "Free space on the filesystem used by the kit and Docker."}
	case t.State == "exited" || t.State == "created" || t.State == "paused" || t.State == "dead":
		blocker = advice{"The miner is stopped.", "Start this slot from Miner controls."}
	case t.CID != "" && gpus != nil && cardRE.MatchString(t.Env["DENDRA_GPU_UUID"]) && !present:
		blocker = advice{"The installed graphics card was not seen.", "Check that the NVIDIA driver lists the card with nvidia-smi -L."}
	case !stamp.IsZero() && stamp.Sub(now) > 90*time.Second:
		blocker = advice{"The miner status is dated in the future.", "Turn on automatic time synchronization on the rig."}
	case stamp.IsZero() || now.Sub(stamp) > 90*time.Second:
		blocker = advice{"The miner has no recent status reading.", "Read the miner service log."}
	case value(blocks, "registration", "state") == "deferred" || value(blocks, "registration", "state") == "refused" ||
		item(blocks, "registration", "owner_wait") == true:
		blocker = advice{"Registration has not completed.", "Follow the registration instructions in the miner terminal."}
	case item(blocks, "kit", "floor", "below_floor") == true && recent(value(blocks, "kit", "status", "kit_read_at"), now, 2*time.Hour):
		blocker = advice{"This kit is below the network's minimum version.", "Install the current signed kit."}
	case checkState(h, "C2") == "ko":
		blocker = advice{"The node has not caught up.", "Check node synchronization before restarting the miner."}
	case checkState(h, "C7") == "ko":
		blocker = advice{"The engine failed its answer test.", "Check the inference engine in the service logs."}
	case checkState(h, "C1") == "ko":
		blocker = advice{"The node did not report new blocks.", "Check the node RPC used by this slot."}
	}
	g.add("Payment", "Current earnings are unconfirmed. Recorded payments are on the Earnings page.")
	if blocker.reading != "" {
		g.add("Reading", blocker.reading)
		g.add("Next step", blocker.next)
		return g
	}
	switch {
	case item(blocks, "kit", "status", "kit_behind") == true && recent(value(blocks, "kit", "status", "kit_read_at"), now, 2*time.Hour):
		g.add("Kit", "A newer kit is available.")
		g.add("Next step", "Check the Updates page for the verified release.")
	case recent(value(blocks, "p2p", "checked_at"), now, 3*time.Minute) && value(blocks, "p2p", "inbound_status") == "outbound only":
		g.add("Peer port", "Peers could not connect to your node. This does not prevent mining through an RPC.")
		g.add("Next step", "Check the router's forwarding rule for the node peer port.")
	case item(blocks, "judge", "role") == "off":
		g.add("Judge", "Judging is off. This slot cannot earn judge rewards.")
		g.add("Next step", "Turn the judge on for g0 if you want to judge on this rig.")
	default:
		g.add("Next step", "Open Earnings to check recorded payments.")
	}
	return g
}

// A command is assembled only from fixed verbs, verified container names
// and the installed path. A check's free text is never a shell argument.
type repair struct{ Title, Read, Need, Step, Command, Check string }

// Keep the linked problem first even when a second check also failed.
func (p *page) firstRepair() {
	issue := p.Tile.Issue
	if issue == "" || len(p.Repairs) < 2 {
		return
	}
	title := map[string]string{
		"The miner ran out of disk space.":                 "Disk space",
		"Free space is below the disk floor.":              "Disk space",
		"Stake is below the requirement.":                  "Stake",
		"Registration has not completed.":                  "Registration",
		"The miner status is dated in the future.":         "Status report",
		"The miner has no recent status reading.":          "Status report",
		"This kit is below the network's minimum version.": "Kit version",
		"Model declaration refused.":                       "Model declaration",
		"The served models could not be confirmed.":        "Model declaration",
		"The engine failed its answer test.":               "C7",
		"The node has not caught up.":                      "C2",
		"The node did not report new blocks.":              "C1",
	}[issue]
	for k, r := range p.Repairs {
		if r.Read == issue || r.Title == title || title != "" && strings.HasPrefix(r.Title, title+" ") {
			copy(p.Repairs[1:k+1], p.Repairs[:k])
			p.Repairs[0] = r
			return
		}
	}
}

func (i *installation) commands(t target) hostcmd.Where {
	return hostcmd.From(func(key string) string {
		switch key {
		case "DENDRA_MINER_CONTAINER":
			if t.Container == "" {
				return t.Project + "-miner-1" // the name compose gives it
			}
			return t.Container
		case "DENDRA_HOST_SETTINGS":
			return filepath.Join(i.root, "dendra-miner.conf")
		}
		return t.Env[key]
	})
}

func (i *installation) repairs(t target, p page, b, h map[string]any) []repair {
	var out []repair
	add := func(title, read, need, step, cmd, check string) {
		out = append(out, repair{title, shown(read), shown(need), step, cmd, check})
	}
	on := i.commands(t)
	if t.CID == "" {
		add("Cannot verify this slot", p.Problem, "one verified miner", "Check Docker and the slot settings before starting anything.", on.Docker("ps -a --filter label=com.docker.compose.project="+t.Project), "Reopen this card and check its identity and container state.")
		return out
	}
	if t.State != "running" {
		command := on.Docker("start " + on.Container)
		step := "Start only this miner when you are ready."
		if t.State == "paused" {
			command = on.Docker("unpause " + on.Container)
			step = "Resume this miner when you are ready."
		}
		if t.State == "dead" || t.State == "restarting" {
			command = on.Docker("inspect --format '{{.State.Status}}' " + on.Container)
			step = "Inspect the state and resolve the startup error in Logs before restarting."
		}
		add("Miner stopped", t.State, "running", step, command, "Refresh this card. The container should say running.")
		return out
	}
	hourly := on.Miner("status --hourly")
	report := on.Miner("status --json")
	if cardRE.MatchString(t.Env["DENDRA_GPU_UUID"]) && p.Tile.GPU.incomplete() {
		add("GPU reading missing", "", "card "+t.Env["DENDRA_GPU_UUID"], "Check the driver and card connection.", "nvidia-smi -L", "Match the card ID, then refresh for watts and temperature.")
	}
	plan := on.Update("--plan")
	below := item(b, "kit", "floor", "below_floor") == true && recent(value(b, "kit", "status", "kit_read_at"), time.Now(), 2*time.Hour)
	if below || p.Tile.Advisory == "A newer kit is available." {
		need := count(value(b, "kit", "floor", "floor_in_force"))
		if !below {
			need = count(value(b, "kit", "status", "kit_latest"))
		}
		add("Kit version", count(value(b, "kit", "status", "kit_version")), need, "Review the signed update plan in the verified kit clone. If it is correct, repeat without --plan.", plan, "Compare the new version with the required version.")
	}
	if p.Tile.Issue == "A chain reading is missing." {
		add("Chain reading", p.Tile.Issue, "a current mainnet response", "Check the active node and the results of the hourly checks.", hourly, "Reopen the card and check the block, payment and stake readings.")
	}
	if p.Tile.Issue == "Model declaration refused." || p.Tile.Issue == "The served models could not be confirmed." {
		add("Model declaration", word(value(b, "models", "state")), "agreed or declared", "Check the engine and the configured model. Let the miner retry.", report, "Verify that the expected model appears under Registered models.")
	}
	for _, c := range p.Cards {
		if c.Level == levelOK {
			continue
		}
		switch c.Title {
		case "Status report":
			add(c.Title, c.Text, "a current report", "Check automatic time synchronization and the miner log.", report, "Check that the report time advances and matches the rig clock.")
		case "Registration":
			add(c.Title, c.Text, "registered", "Follow the registration step on the rig. An owner wallet must complete its own registration.", report, "Refresh and look for Registered on the chain.")
		case "Presence":
			add(c.Title, c.Text, "a recent successful proof", "Check that the model answers and wait for the next challenge.", hourly, "Check that the presence result changes to proven.")
		case "Hourly diagnostic":
			checks, _ := h["checks"].([]any)
			found := false
			for _, raw := range checks {
				row, _ := raw.(map[string]any)
				state := value(row, "state")
				if state != "ko" && state != "unmeasured" {
					continue
				}
				id := word(value(row, "id"))
				next := map[string]string{"C1": "Check that your node answers and its height increases.", "C2": "Let the local node catch up to its reference.", "C7": "Check the model download and engine log, then test this machine."}[id]
				if next == "" {
					next = "Review this check on the rig and follow its recovery instructions."
				}
				add(strings.TrimSpace(id+" "+phrase(value(row, "name"))), state, "ok", next, hourly, "Run the health check again and confirm that this check passes.")
				found = true
			}
			if !found {
				add(c.Title, c.Text, "a complete passing report", "Run the health check from Miner controls.", hourly, "Check the timestamp and failed check count.")
			}
		case "Judge":
			add(c.Title, c.Text, "a declared seat to judge", "Check the judge model and memory before enabling the judge on g0.", report, "Look for Seat declared set to true.")
		case "Kit updates":
			if below {
				continue
			}
			add(c.Title, c.Text, "a verified current release", "Review the plan in the signed kit clone. Resolve any refusal before updating.", plan, "Open Updates and compare the installed release with the verified candidate.")
		case "Relay queue":
			add(c.Title, c.Text, "a successful queue poll", "Restore connectivity to the configured relay and let the miner retry.", report, "Check that the relay poll shows a request count.")
		}
	}
	if p.Tile.Issue == "The miner ran out of disk space." || diskFailed(b) {
		add("Disk space", p.Tile.Issue, "free space above the reported floor", "Free unused space on the affected disk. Keep keys, active models and node data.", hourly, "Check the free and required figures in Hardware.")
	}
	if p.Tile.Issue == "Stake is below the requirement." {
		add("Stake", amount(p.Tile.Stake), amount(p.Tile.Required), "Review the stake and signer on the Stake page.", on.Miner("stake read"), "Read the stake again and compare it with the requirement.")
	}
	return out
}
func diskFailed(b map[string]any) bool {
	list, _ := b["disk"].([]any)
	for _, raw := range list {
		d, _ := raw.(map[string]any)
		if value(d, "state") == "ko" {
			return true
		}
	}
	return false
}
