//go:build linux

package minerapp

import (
	"context"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"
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

func (i *installation) earningPanel(ctx context.Context, t target, d, h map[string]any, gpu string, now time.Time) group {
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
	diskFull := t.CID != "" && syscall.Statfs(t.Dir, &disk) == nil && disk.Bavail == 0
	switch {
	case diskFull || (recent(diskAt, now, 2*time.Minute) && strings.Contains(diskFailure, "no space left on device")):
		blocker = advice{"The miner ran out of disk space.", "Free space on the filesystem used by the kit and Docker."}
	case t.State == "exited" || t.State == "created" || t.State == "paused" || t.State == "dead":
		blocker = advice{"The miner is stopped.", "Start this slot from Miner controls."}
	case t.CID != "" && gpu == "" && cardRE.MatchString(t.Env["DENDRA_GPU_UUID"]) && cardMissing(ctx, t.Env["DENDRA_GPU_UUID"]):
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
		g.add("Next step", "Turn the judge on for slot 0 if you want to judge on this rig.")
	default:
		g.add("Next step", "Open Earnings to check recorded payments.")
	}
	return g
}

func cardMissing(ctx context.Context, id string) bool {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	out := &boundedBuffer{limit: 8192}
	cmd := exec.CommandContext(ctx, "nvidia-smi", "--query-gpu=uuid", "--format=csv,noheader")
	cmd.Stdout = out
	if cmd.Run() != nil {
		return strings.TrimSpace(out.buf.String()) == "No devices were found"
	}
	cards := strings.Fields(out.buf.String())
	for _, card := range cards {
		if !cardRE.MatchString(card) || card == id {
			return false
		}
	}
	return true
}
