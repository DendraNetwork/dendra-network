package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	neturl "net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// finding is one condition that is true now. Key names it across passes; Fingerprint changes when the
// condition changes in a way worth a new message (a new day, a different count).
type finding struct {
	Key         string
	Fingerprint string
	Text        string
	Read        string
	memoryKey   string
	memory      *memoryBaseline // advance the baseline after delivery
}

// A check can report findings from a successful read while another of its sources is unreadable.
// Note describes a successful check for the status command.
type checkResult struct {
	diskAliases map[string]string
	paused      bool // an observed upgrade halt holds the previous alert state
	Findings    []finding
	Note        string
	Err         error
	// What the board shows from this check's own read, so that the board does not read it again.
	fig checkFigures
}

// checkFigures are set only by the check that reads them, and only when its read succeeded.
type checkFigures struct {
	height          int64 // blocks: latest_block_height
	catchingUp      bool
	blockTime       time.Time // blocks: latest_block_time; zero when it did not parse
	memMiB          int64     // memory: anonymous cgroup memory, or node resident memory plus swap on testnet
	memThresholdMiB int64     // memory: alert threshold from this reading
	memRead         bool      // memory: memMiB was measured on a running node
	interval        string    // interval: the measured block interval beside the assumed one, empty when not measured
}

const maxBody = 4 << 20

var errTooLarge = errors.New("response larger than the 4 MiB limit")

// clean makes a value safe to put in one message line.
func clean(s string, max int) string {
	s = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return ' '
		}
		return r
	}, s)
	s = strings.TrimSpace(s)
	if len(s) > max {
		s = s[:max] + "..."
	}
	return s
}

// plainErr drops the URL that net/http puts in its errors, so that an error never carries a secret.
func plainErr(err error) error {
	var ue *neturl.Error
	if errors.As(err, &ue) {
		return ue.Err
	}
	return err
}

type httpStatus int

func (s httpStatus) Error() string { return fmt.Sprintf("HTTP %d instead of 200", s) }

// Only Docker's documented states belong in a message.
func knownContainerState(s string) bool {
	switch s {
	case "created", "running", "paused", "restarting", "removing", "exited", "dead":
		return true
	default:
		return false
	}
}

func (a *app) getBody(ctx context.Context, url string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("GET %s: bad request", url)
	}
	resp, err := a.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("GET %s: %v", url, plainErr(err))
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET %s: %w", url, httpStatus(resp.StatusCode))
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil {
		return nil, fmt.Errorf("GET %s: %v", url, plainErr(err))
	}
	if len(b) > maxBody {
		return nil, fmt.Errorf("GET %s: %w", url, errTooLarge)
	}
	return b, nil
}

func (a *app) getJSON(ctx context.Context, url string, v any) error {
	b, err := a.getBody(ctx, url)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(b, v); err != nil {
		return fmt.Errorf("GET %s: not the expected JSON (%v)", url, err)
	}
	return nil
}

// ---------------------------------------------------------------------------------------- blocks

// checkBlocks fires when the height read from the node's /status has not changed for stallS seconds.
// It updates st.Blocks; the caller decides whether to keep it.
func (a *app) checkBlocks(ctx context.Context, st *alertState) checkResult {
	var doc struct {
		Result *struct {
			SyncInfo *struct {
				Height     *string `json:"latest_block_height"`
				Time       *string `json:"latest_block_time"`
				CatchingUp *bool   `json:"catching_up"`
			} `json:"sync_info"`
		} `json:"result"`
	}
	if err := a.getJSON(ctx, a.cfg.rpcURL+"/status", &doc); err != nil {
		return checkResult{Err: err}
	}
	if doc.Result == nil || doc.Result.SyncInfo == nil || doc.Result.SyncInfo.Height == nil ||
		doc.Result.SyncInfo.Time == nil || doc.Result.SyncInfo.CatchingUp == nil {
		return checkResult{Err: errors.New("/status lacks result.sync_info.latest_block_height, latest_block_time or catching_up")}
	}
	si := doc.Result.SyncInfo
	h, err := strconv.ParseInt(*si.Height, 10, 64)
	if err != nil || h < 1 {
		return checkResult{Err: fmt.Errorf("/status latest_block_height is not a positive whole number (read %q)", clean(*si.Height, 40))}
	}
	now := a.now().Unix()
	b := &st.Blocks
	if !b.Seen || b.Height != h {
		b.Seen, b.Height, b.MovedAt = true, h, now
	}
	still := now - b.MovedAt
	age := "unreadable"
	fig := checkFigures{height: h, catchingUp: *si.CatchingUp}
	if t, err := time.Parse(time.RFC3339Nano, *si.Time); err == nil {
		age = fmt.Sprintf("%d s old", now-t.Unix())
		fig.blockTime = t
	}
	note := fmt.Sprintf("height %d, unchanged for %d s (limit %d s), latest block %s, catching_up=%v", h, still, a.cfg.stallS, age, *si.CatchingUp)
	if still < int64(a.cfg.stallS) {
		return checkResult{Note: note, fig: fig}
	}
	return checkResult{Note: note, fig: fig, Findings: []finding{{
		Key:         "blocks-stalled",
		Fingerprint: "stalled",
		Text: fmt.Sprintf("The chain height has stayed at %d for %d min (limit %d s). The latest block is %s; catching_up=%v.",
			h, still/60, a.cfg.stallS, age, *si.CatchingUp),
		Read: fmt.Sprintf("curl -s %s/status", a.cfg.rpcURL),
	}}}
}

// ---------------------------------------------------------------------------------------- memory

const bytesPerMiB = 1 << 20

var goMemorySize = regexp.MustCompile(`^([0-9]+)(B|KiB|MiB|GiB|TiB)?$`)

func parseGoMemorySize(raw string) (int64, bool) {
	parts := goMemorySize.FindStringSubmatch(raw)
	if parts == nil {
		return 0, false
	}
	units := map[string]int64{"": 1, "B": 1, "KiB": 1 << 10, "MiB": bytesPerMiB, "GiB": 1 << 30, "TiB": 1 << 40}
	unit := units[parts[2]]
	n, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil || n > math.MaxInt64/unit {
		return 0, false
	}
	return n * unit, true
}

func memorySizeText(bytes int64) string {
	if bytes%bytesPerMiB == 0 {
		return fmt.Sprintf("%d MiB", bytes/bytesPerMiB)
	}
	return fmt.Sprintf("%d bytes", bytes)
}

// vmKiB reads a "Name:   123 kB" line of /proc/<pid>/status.
func vmKiB(status, name string) (int64, error) {
	sc := bufio.NewScanner(strings.NewReader(status))
	for sc.Scan() {
		rest, ok := strings.CutPrefix(sc.Text(), name+":")
		if !ok {
			continue
		}
		f := strings.Fields(rest)
		if len(f) != 2 || f[1] != "kB" {
			return 0, fmt.Errorf("%s line is not \"<n> kB\" (read %q)", name, clean(rest, 40))
		}
		n, err := strconv.ParseInt(f[0], 10, 64)
		if err != nil || n < 0 {
			return 0, fmt.Errorf("%s is not a whole number (read %q)", name, clean(f[0], 40))
		}
		return n, nil
	}
	return 0, fmt.Errorf("no %s line", name)
}

func (a *app) readCmd(ctx context.Context, name string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Duration(a.cfg.readS)*time.Second)
	defer cancel()
	out, err := a.runCmd(ctx, name, args...)
	if err != nil {
		return nil, fmt.Errorf("%s %s: %v", name, args[0], clean(err.Error(), 200))
	}
	return out, nil
}

// checkMemory fires when no chain container runs or dendrad reaches its container-based memory threshold.
func (a *app) checkMemory(ctx context.Context) checkResult {
	readTip := fmt.Sprintf("docker stats --no-stream $(docker ps -q --filter label=com.docker.compose.project=%s --filter label=com.docker.compose.service=%s)",
		a.cfg.project, a.cfg.service)
	out, err := a.readCmd(ctx, "docker", "ps", "-q",
		"--filter", "label=com.docker.compose.project="+a.cfg.project,
		"--filter", "label=com.docker.compose.service="+a.cfg.service)
	if err != nil {
		return checkResult{Err: err}
	}
	ids := strings.Fields(string(out))
	if len(ids) == 0 {
		return checkResult{Findings: []finding{{
			Key: "chain-down", Fingerprint: "down",
			Text: fmt.Sprintf("No running container for service %s of project %s.", a.cfg.service, a.cfg.project),
			Read: "docker ps -a --filter label=com.docker.compose.service=" + a.cfg.service,
		}}}
	}
	if len(ids) != 1 {
		return checkResult{Err: fmt.Errorf("docker ps found %d running containers for the chain service, expected one", len(ids))}
	}
	out, err = a.readCmd(ctx, "docker", "inspect", ids[0])
	if err != nil {
		return checkResult{Err: err}
	}
	var insp []struct {
		State *struct {
			Pid    *int    `json:"Pid"`
			Status *string `json:"Status"`
		} `json:"State"`
		HostConfig struct {
			Memory int64 `json:"Memory"`
		} `json:"HostConfig"`
		Config struct {
			Env []string `json:"Env"`
		} `json:"Config"`
	}
	if err := json.Unmarshal(out, &insp); err != nil || len(insp) != 1 || insp[0].State == nil ||
		insp[0].State.Pid == nil || insp[0].State.Status == nil || !knownContainerState(*insp[0].State.Status) {
		return checkResult{Err: errors.New("docker inspect gave no State.Pid and State.Status for the chain container")}
	}
	if *insp[0].State.Status != "running" || *insp[0].State.Pid < 1 {
		return checkResult{Findings: []finding{{
			Key: "chain-down", Fingerprint: "down",
			Text: fmt.Sprintf("The chain container is %s (pid %d).", *insp[0].State.Status, *insp[0].State.Pid),
			Read: readTip,
		}}}
	}
	capBytes := insp[0].HostConfig.Memory
	if capBytes <= 0 {
		return checkResult{Err: fmt.Errorf("chain container %s has no memory limit", ids[0])}
	}
	pct := int64(a.cfg.memPercent)
	// Split the calculation to avoid overflow. The alert compares whole MiB.
	threshold := (capBytes/100*pct + capBytes%100*pct/100) / bytesPerMiB
	if err := checkGoMemoryLimit(insp[0].Config.Env, threshold*bytesPerMiB); err != nil {
		return checkResult{Err: fmt.Errorf("chain container %s (threshold %d MiB): %w", ids[0], threshold, err)}
	}
	raw, err := os.ReadFile(filepath.Join(a.procRoot, strconv.Itoa(*insp[0].State.Pid), "status"))
	if err != nil {
		return checkResult{Err: fmt.Errorf("cannot read the process status of the node: %v", plainErr(err))}
	}
	rss, err := vmKiB(string(raw), "VmRSS")
	if err != nil {
		return checkResult{Err: err}
	}
	swap, err := vmKiB(string(raw), "VmSwap")
	if err != nil {
		return checkResult{Err: err}
	}
	rssM, swapM := rss/1024, swap/1024
	limit := fmt.Sprintf("alert from %d MiB, %d %% of the %s cap", threshold, pct, memorySizeText(capBytes))
	note := fmt.Sprintf("dendrad %d MiB resident + %d MiB in swap = %d MiB (%s)", rssM, swapM, rssM+swapM, limit)
	fig := checkFigures{memMiB: rssM + swapM, memThresholdMiB: threshold, memRead: true}
	if rssM+swapM < threshold {
		return checkResult{Note: note, fig: fig}
	}
	return checkResult{Note: note, fig: fig, Findings: []finding{{
		Key: "chain-memory", Fingerprint: "over",
		Text: fmt.Sprintf("The node process holds %d MiB resident plus %d MiB in swap, %d MiB in all (%s).",
			rssM, swapM, rssM+swapM, limit),
		Read: readTip,
	}}}
}

func (a *app) checkCgroupMemory(ctx context.Context, st *alertState, view chainView) []namedResult {
	previous := st.memoryOOM
	st.memoryOOM = make(map[string]memoryBaseline, len(a.cfg.memoryTargets))
	results := make([]namedResult, 0, len(a.cfg.memoryTargets))
	planned, why := a.stopPlanned(view)
	for i, target := range a.cfg.memoryTargets {
		suffix := ""
		if i > 0 {
			suffix = "-" + target
		}
		oomKey := "memory-oom-kill-" + target
		if sample, ok := previous[oomKey]; ok {
			st.memoryOOM[oomKey] = sample
		}
		var plan *blockState
		var plannedStop string
		var plannedRestart bool
		if i == 0 || target == "dendra-validator/node" {
			if planned {
				plan = &blockState{Height: a.cfg.planHeight, MovedAt: view.movedAt}
				plannedStop = why
				plannedRestart = true
			} else if last := previous[oomKey].Plan; last != nil && last.Height == a.cfg.planHeight &&
				view.read && view.height > last.Height && a.withinPlanGrace(last.MovedAt) {
				plannedRestart = true
			}
		}
		r := a.checkMemoryTarget(ctx, target, suffix, oomKey, plannedStop, plannedRestart, plan, st)
		results = append(results, namedResult{"memory" + suffix, r})
	}
	return results
}

func (a *app) checkMemoryTarget(ctx context.Context, target, suffix, oomKey, plannedStop string, plannedRestart bool, plan *blockState, st *alertState) checkResult {
	current := memoryBaseline{Plan: plan}
	var goMemory []string
	downKey := "chain-down" + suffix
	path := filepath.Join("system.slice", target)
	before, seen := st.memoryOOM[oomKey]
	if project, service, compose := strings.Cut(target, "/"); compose {
		group, container, down, err := a.composeMemoryGroup(ctx, project, service)
		if err != nil {
			return unreadableMemory(target, err)
		}
		if container.ID != "" {
			current.Container, current.Restarts, current.OOMKilled = container.ID, *container.RestartCount, *container.OOMKilled
			if started, err := time.Parse(time.RFC3339Nano, container.StartedAt); err == nil && !started.IsZero() {
				current.StartedAt = started.UTC().Format(time.RFC3339Nano)
			}
		}
		if down != "" {
			if seen {
				if before.DownOOM != "" && st.Alerts[downKey].Fingerprint == before.DownOOM {
					before.DownDelivered = before.DownOOM
				}
				if plan != nil {
					before.Plan = plan
				}
				st.memoryOOM[oomKey] = before
			}
			return a.memoryContainerDown(target, down, downKey, oomKey, plannedStop, current, st)
		}
		path = strings.TrimPrefix(group, "/")
		goMemory = *container.GoMemory
	} else if raw, err := a.readCmd(ctx, "systemctl", "show", "--property=ActiveEnterTimestampMonotonic", "--value", target); err == nil {
		if started, err := strconv.ParseUint(strings.TrimSpace(string(raw)), 10, 64); err == nil && started > 0 {
			current.StartedAt = strconv.FormatUint(started, 10)
		}
	}
	dir := filepath.Join(a.cgroupRoot, path)
	group, err := os.OpenRoot(dir)
	if err != nil {
		return unreadableMemory(target, fmt.Errorf("cannot read %s: %w", filepath.Join(dir, "memory.max"), err))
	}
	defer group.Close()
	current.Inode, err = memoryGroupInode(group)
	if err != nil {
		return unreadableMemory(target, err)
	}
	kills, killErr := readMemoryCounter(group, "memory.events", "oom_kill")
	current.ObservedAt = a.now().UnixMicro()
	r, capBytes := a.checkMemoryUsage(group, dir, target, suffix, goMemory, kills)
	if killErr != nil {
		if r.Err != nil {
			return r
		}
		return unreadableMemory(target, fmt.Errorf("%w (cap %s)", killErr, memorySizeText(capBytes)))
	}
	current.Kills = uint64(kills)
	current.Group = "/" + path
	event, err := a.memoryEvent(ctx, target, oomKey, current, capBytes, plannedRestart, st.Alerts[downKey], st.memoryOOM)
	if event != nil {
		r.Findings = append(r.Findings, *event)
	}
	if err != nil && r.Err == nil {
		r.Err = unreadableMemory(target, err).Err
	}
	return r
}

func journalTimestamp(micros int64) string {
	return fmt.Sprintf("@%d.%06d", micros/1_000_000, micros%1_000_000)
}

func (a *app) kernelReportedOOM(ctx context.Context, since, until int64, groups ...string) (bool, error) {
	raw, err := a.readCmd(ctx, "journalctl", "-k", "--no-pager", "--output=json", "--output-fields=MESSAGE",
		"--since="+journalTimestamp(since), "--until="+journalTimestamp(until))
	if err != nil {
		return false, err
	}
	entries := json.NewDecoder(bytes.NewReader(raw))
	for {
		var entry struct {
			Message json.RawMessage `json:"MESSAGE"`
		}
		switch err := entries.Decode(&entry); {
		case errors.Is(err, io.EOF):
			return false, nil
		case err != nil:
			return false, fmt.Errorf("cannot parse the kernel journal: %w", err)
		}
		var message string
		if json.Unmarshal(entry.Message, &message) != nil || !strings.HasPrefix(message, "oom-kill:") {
			continue
		}
		// task_memcg identifies the victim. oom_memcg may name only the ancestor that ran out of memory.
		_, rest, _ := strings.Cut(message, ",task_memcg=")
		victim, _, ok := strings.Cut(rest, ",task=")
		if !ok {
			continue
		}
		for _, group := range groups {
			if group != "" && (victim == group || strings.HasPrefix(victim, group+"/")) {
				return true, nil
			}
		}
	}
}

// Project only the Compose labels and the event time from the Docker event.
const memoryEventFormat = `{"project":{{json (index .Actor.Attributes "com.docker.compose.project")}}` +
	`,"service":{{json (index .Actor.Attributes "com.docker.compose.service")}}` +
	`,"oneOff":{{json (index .Actor.Attributes "com.docker.compose.oneoff")}}` +
	`,"timeNano":{{json .TimeNano}}}`

func (a *app) composeReportedOOM(ctx context.Context, target string, since, until int64) (bool, error) {
	project, service, ok := strings.Cut(target, "/")
	if !ok || since >= until {
		return false, nil
	}
	raw, err := a.readCmd(ctx, "docker", "events", "--filter", "type=container", "--filter", "event=oom",
		"--filter", "label=com.docker.compose.project="+project, "--filter", "label=com.docker.compose.service="+service,
		"--since", time.UnixMicro(since).UTC().Format(time.RFC3339Nano),
		"--until", time.UnixMicro(until).UTC().Format(time.RFC3339Nano), "--format", memoryEventFormat)
	if err != nil {
		return false, err
	}
	events := json.NewDecoder(bytes.NewReader(raw))
	for {
		var event struct {
			Project, Service, OneOff string
			TimeNano                 int64
		}
		switch err := events.Decode(&event); {
		case errors.Is(err, io.EOF):
			return false, nil
		case err != nil:
			return false, fmt.Errorf("cannot parse Docker memory events: %w", err)
		}
		at := event.TimeNano / 1_000
		if event.Project == project && event.Service == service && event.OneOff != "True" && since < at && at <= until {
			return true, nil
		}
	}
}

func (a *app) memoryContainerDown(target, down, downKey, oomKey, plannedStop string, current memoryBaseline, st *alertState) checkResult {
	f := finding{Key: downKey, Fingerprint: "down", Read: "dendra-alert status",
		Text: fmt.Sprintf("%s has no running container (%s).", target, down)}
	if current.OOMKilled {
		before := st.memoryOOM[oomKey]
		f.Fingerprint = downOOMFingerprint(current)
		if before.DownDelivered != f.Fingerprint && st.Alerts[downKey].Fingerprint != f.Fingerprint {
			f.Text += " Docker reported an OOM kill."
			before.DownOOM = f.Fingerprint
			st.memoryOOM[oomKey] = before
			before.DownDelivered = f.Fingerprint
			// A later restart should only look for kills after the one Docker reported.
			before.ObservedAt = a.now().UnixMicro()
			f.memoryKey, f.memory = oomKey, &before
		}
	} else if plannedStop != "" {
		return checkResult{Note: plannedStop, paused: true}
	}
	return checkResult{Findings: []finding{f}}
}

func (a *app) checkMemoryUsage(group *os.Root, dir, target, suffix string, goMemory []string, kills int64) (checkResult, int64) {
	raw, err := group.ReadFile("memory.max")
	if err != nil {
		return unreadableMemory(target, err), 0
	}
	capBytes, err := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64)
	if err != nil || capBytes <= 0 {
		return unreadableMemory(target, fmt.Errorf("%s has no finite positive cap", filepath.Join(dir, "memory.max"))), 0
	}
	anon, err := readMemoryCounter(group, "memory.stat", "anon")
	if err != nil {
		return unreadableMemory(target, fmt.Errorf("%w (cap %s)", err, memorySizeText(capBytes))), capBytes
	}
	pct := int64(a.cfg.memPercent)
	// Compute the threshold in bytes without overflowing. The comparison is strict.
	threshold := capBytes/100*pct + capBytes%100*pct/100
	if err := checkGoMemoryLimit(goMemory, threshold); err != nil {
		return unreadableMemory(target, err), capBytes
	}
	usage := fmt.Sprintf("%s uses %s anonymous memory of its %s cap", target, memorySizeText(anon), memorySizeText(capBytes))
	r := checkResult{
		Note: fmt.Sprintf("%s (threshold %d%%, current cgroup oom_kill=%d)", usage, pct, kills),
		fig:  checkFigures{memMiB: anon / bytesPerMiB, memThresholdMiB: threshold / bytesPerMiB, memRead: true},
	}
	if anon > threshold {
		r.Findings = []finding{{
			Key: "chain-memory" + suffix, Fingerprint: "over",
			Text: fmt.Sprintf("%s, above the %d%% threshold.", usage, pct), Read: "dendra-alert status",
		}}
	}
	return r, capBytes
}

func downOOMFingerprint(sample memoryBaseline) string {
	return fmt.Sprintf("down-oom-%s-%d", sample.Container, sample.Restarts)
}

func (a *app) memoryEvent(ctx context.Context, target, oomKey string, current memoryBaseline, capBytes int64, planned bool, down alertRecord, baselines map[string]memoryBaseline) (*finding, error) {
	before, seen := baselines[oomKey]
	current.Sequence = before.Sequence
	from := before.Kills
	if before.RestartKills != nil {
		from = *before.RestartKills
	}

	// An observation made while Docker had no running process has no cgroup reading yet.
	measured := seen && (before.DownOOM == "" || before.Inode != 0)
	dockerOOM := current.OOMKilled && (!before.OOMKilled || current.Container != before.Container || current.Restarts > before.Restarts)
	inodeChanged := before.Inode != 0 && current.Inode != before.Inode
	startChanged := current.StartedAt != "" && before.StartedAt != "" && current.StartedAt != before.StartedAt
	instanceChanged := startChanged || before.Container != "" &&
		(current.Container != before.Container || current.Restarts > before.Restarts)
	restarted := measured && (current.Kills < from || inodeChanged || instanceChanged)
	increased := measured && current.Kills > from
	downDelivered := before.DownOOM != "" && (before.DownDelivered == before.DownOOM || down.Fingerprint == before.DownOOM)
	matchesDownFingerprint := downDelivered && before.DownOOM == downOOMFingerprint(current)
	if matchesDownFingerprint {
		// The flag and a single counter increment can still describe the kill already reported.
		dockerOOM = false
		if increased && current.Inode == before.Inode && current.Kills-from == 1 {
			increased = false
		}
	}
	dockerOOM = dockerOOM || before.OOMPending || before.DownOOM != "" && !downDelivered
	if current.Plan != nil {
		before.Plan = current.Plan
	}
	journalOOM := before.JournalOOM
	if restarted && !increased && !dockerOOM && !journalOOM && before.Group != "" && before.ObservedAt > 0 {
		var err error
		journalOOM, err = a.kernelReportedOOM(ctx, before.ObservedAt, current.ObservedAt, before.Group, current.Group)
		if !journalOOM && before.Container != current.Container {
			// A container created and removed between observations has neither sampled cgroup.
			var eventErr error
			dockerOOM, eventErr = a.composeReportedOOM(ctx, target, before.ObservedAt, current.ObservedAt)
			if err == nil || dockerOOM {
				err = eventErr
			}
		}
		if err != nil {
			baselines[oomKey] = before
			return nil, err
		}
	}
	// A reused restart count must still allow new journal evidence.
	restarted = before.RestartPending || restarted && (!matchesDownFingerprint || journalOOM)
	if !increased && !dockerOOM && !journalOOM && (!restarted || planned || current.Container == "") {
		baselines[oomKey] = current
		return nil, nil
	}

	capText := ""
	if capBytes > 0 {
		capText = " (" + memorySizeText(capBytes) + " cap)"
	}
	current.Sequence++
	key := "memory-restart-" + target
	fingerprint := fmt.Sprintf("restart-%d", current.Sequence)
	text := target + ":"
	if restarted {
		text = target + " restarted" + capText + "."
	}
	if increased || dockerOOM || journalOOM {
		key = oomKey
		fingerprint = fmt.Sprintf("oom-%d-%d", current.Sequence, current.Kills)
	}
	if increased {
		text = fmt.Sprintf("%s oom_kill rose from %d to %d%s.", target, from, current.Kills, capText)
	}
	if journalOOM {
		text += " The kernel journal reported an OOM kill in the watched cgroup."
	}
	if dockerOOM {
		text += " Docker reported an OOM kill."
	}
	if restarted {
		// Keep the restart and its low counter through a delivery failure.
		if current.Kills < from {
			before.RestartKills = &current.Kills
		}
		before.RestartPending = true
	}
	before.OOMPending = dockerOOM
	before.JournalOOM = journalOOM
	baselines[oomKey] = before
	return &finding{
		Key: key, Fingerprint: fingerprint, Text: text, Read: "dendra-alert status",
		memoryKey: oomKey, memory: &current,
	}, nil
}

func checkGoMemoryLimit(env []string, threshold int64) error {
	for _, entry := range env {
		raw, ok := strings.CutPrefix(entry, "GOMEMLIMIT=")
		if !ok {
			continue
		}
		if raw == "" || raw == "off" {
			return nil
		}
		goBytes, ok := parseGoMemorySize(raw)
		if !ok {
			return errors.New("invalid GOMEMLIMIT")
		}
		if threshold <= goBytes {
			return errors.New("the memory threshold would fire during normal garbage collection with the configured GOMEMLIMIT")
		}
		return nil
	}
	return nil
}

func unreadableMemory(target string, err error) checkResult {
	return checkResult{Err: fmt.Errorf("%s: not measured: %w", target, err)}
}

func readMemoryCounter(group *os.Root, file, name string) (int64, error) {
	raw, err := group.ReadFile(file)
	if err != nil {
		return 0, err
	}
	for _, line := range strings.Split(string(raw), "\n") {
		key, value, _ := strings.Cut(line, " ")
		if key != name {
			continue
		}
		n, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
		if err == nil && n >= 0 {
			return n, nil
		}
		return 0, fmt.Errorf("%s has an invalid %s value", filepath.Join(group.Name(), file), name)
	}
	return 0, fmt.Errorf("%s has no %s value", filepath.Join(group.Name(), file), name)
}

type containerMemory struct {
	ID           string `json:"Id"`
	Pid          *int
	Status       string
	RestartCount *uint64
	OOMKilled    *bool
	StartedAt    string
	GoMemory     *[]string
}

// Project only the fields the check uses. Docker filters the environment before it leaves inspect.
const memoryInspectFormat = `{"Id":{{json .Id}},"Pid":{{json .State.Pid}},"Status":{{json .State.Status}},"RestartCount":{{json .RestartCount}},"OOMKilled":{{json .State.OOMKilled}},"StartedAt":{{json .State.StartedAt}},"GoMemory":[{{$sep := ""}}{{range .Config.Env}}{{if eq (index (split . "=") 0) "GOMEMLIMIT"}}{{$sep}}{{json .}}{{$sep = ","}}{{end}}{{end}}]}`

func (a *app) composeMemoryGroup(ctx context.Context, project, service string) (group string, info containerMemory, down string, err error) {
	out, err := a.readCmd(ctx, "docker", "ps", "-q",
		"--filter", "label=com.docker.compose.project="+project,
		"--filter", "label=com.docker.compose.service="+service)
	if err != nil {
		return "", info, "", err
	}
	ids := strings.Fields(string(out))
	switch len(ids) {
	case 0:
		return "", info, "docker ps found 0", nil
	case 1:
	default:
		return "", info, "", fmt.Errorf("docker ps found %d running containers, expected one", len(ids))
	}
	out, err = a.readCmd(ctx, "docker", "inspect", "--format", memoryInspectFormat, ids[0])
	if err != nil {
		return "", info, "", err
	}
	if err := json.Unmarshal(out, &info); err != nil || info.ID == "" || info.Pid == nil || info.Status == "" ||
		info.RestartCount == nil || info.OOMKilled == nil || info.GoMemory == nil {
		return "", info, "", errors.New("docker inspect gave incomplete container memory data")
	}
	if info.Status != "running" || *info.Pid < 1 {
		return "", info, "docker inspect found no running process", nil
	}
	path := filepath.Join(a.procRoot, strconv.Itoa(*info.Pid), "cgroup")
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", info, "", err
	}
	for _, line := range strings.Split(string(raw), "\n") {
		group, ok := strings.CutPrefix(line, "0::")
		if ok && filepath.IsAbs(group) && group != "/" && filepath.Clean(group) == group {
			return group, info, "", nil
		}
	}
	return "", info, "", fmt.Errorf("%s has no cgroup v2 path for the container", path)
}

// ------------------------------------------------------------------------------------------ kit

const kitDeadlineLayout = "2006-01-02T15:04:05Z"

var kitMinRE = regexp.MustCompile(`^[1-9][0-9]{0,8}$`)

// readEnvKeys returns the last assignment of each wanted key in a compose .env file. A key with no
// line is absent from the map, which is different from a key set to an empty value.
func readEnvKeys(path string, keys ...string) (map[string]string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("cannot read %s: %v", path, plainErr(err))
	}
	want := map[string]bool{}
	for _, k := range keys {
		want[k] = true
	}
	out := map[string]string{}
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(strings.TrimRight(line, "\r"))
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimSpace(strings.TrimPrefix(line, "export "))
		name, val, ok := strings.Cut(line, "=")
		name = strings.TrimSpace(name)
		if !ok || !want[name] {
			continue
		}
		val = strings.TrimSpace(val)
		if val != "" && (val[0] == '"' || val[0] == '\'') {
			if end := strings.IndexByte(val[1:], val[0]); end >= 0 {
				val = val[1 : 1+end]
			}
		} else if i := strings.Index(val, " #"); i >= 0 {
			val = strings.TrimSpace(val[:i])
		}
		out[name] = val
	}
	return out, nil
}

// checkKit reads the floor and the deadline from the host .env, and inside the lead window before the
// deadline counts the proven live nodes whose declared kit is below the floor.
func (a *app) checkKit(ctx context.Context) checkResult {
	minKey, deadlineKey := "DENDRA_KIT_MIN", "DENDRA_KIT_DEADLINE"
	if a.cfg.mainnet {
		minKey, deadlineKey = "KIT_MIN", "KIT_DEADLINE"
	}
	env, err := readEnvKeys(a.cfg.envFile, minKey, deadlineKey)
	if err != nil {
		return checkResult{Err: err}
	}
	minRaw, deadRaw := env[minKey], env[deadlineKey]
	if minRaw == "" && deadRaw == "" {
		return checkResult{Note: "dormant: " + minKey + " and " + deadlineKey + " are both unset"}
	}
	bad := func(why string) checkResult {
		return checkResult{Findings: []finding{{
			Key: "kit-config", Fingerprint: clean(why, 120),
			Text: "The host kit settings are invalid: " + why + ".",
			Read: "Check " + minKey + " and " + deadlineKey + " in " + a.cfg.envFile,
		}}}
	}
	if minRaw == "" || deadRaw == "" {
		return bad(minKey + " and " + deadlineKey + " are set together or not at all")
	}
	if !kitMinRE.MatchString(minRaw) {
		return bad(minKey + " is not a positive whole number")
	}
	floor, _ := strconv.Atoi(minRaw)
	deadline, err := time.Parse(kitDeadlineLayout, deadRaw)
	if err != nil {
		return bad(deadlineKey + " does not read YYYY-MM-DDThh:mm:ssZ")
	}
	left := deadline.Sub(a.now())
	if left <= 0 {
		return checkResult{Note: fmt.Sprintf("floor %d, deadline %s has passed", floor, deadRaw)}
	}
	if left > time.Duration(a.cfg.kitLeadH)*time.Hour {
		return checkResult{Note: fmt.Sprintf("floor %d, deadline %s is %d h away (checks start %d h before)", floor, deadRaw, int(left.Hours()), a.cfg.kitLeadH)}
	}
	var doc struct {
		Verified *struct {
			Kits  *map[string]int `json:"kit_versions"`
			Nodes *int            `json:"live_nodes"`
		} `json:"verified"`
	}
	if err := a.getJSON(ctx, a.cfg.capacity, &doc); err != nil {
		return checkResult{Err: err}
	}
	if doc.Verified == nil || doc.Verified.Kits == nil || doc.Verified.Nodes == nil {
		return checkResult{Err: errors.New("the capacity answer lacks verified.kit_versions or verified.live_nodes")}
	}
	below := 0
	for k, n := range *doc.Verified.Kits {
		v, err := strconv.Atoi(k)
		if err != nil || v < 0 || n < 0 {
			return checkResult{Err: fmt.Errorf("verified.kit_versions holds the entry %q: %d", clean(k, 30), n)}
		}
		if v < floor {
			below += n
		}
	}
	note := fmt.Sprintf("floor %d, deadline in %d h: %d of %d proven live nodes below it (tolerated: %d)", floor, int(left.Hours()), below, *doc.Verified.Nodes, a.cfg.kitBelow)
	if below <= a.cfg.kitBelow {
		return checkResult{Note: note}
	}
	return checkResult{Note: note, Findings: []finding{{
		Key: "kit-adoption", Fingerprint: fmt.Sprintf("below=%d", below),
		Text: fmt.Sprintf("%d of %d proven live nodes still declare a kit below %d. The deadline %s is in %d h; from then the faucet and the relay refuse them.",
			below, *doc.Verified.Nodes, floor, deadRaw, int(left.Hours())),
		Read: fmt.Sprintf("curl -s %s (verified.kit_versions)", a.cfg.capacity),
	}}}
}

// -------------------------------------------------------------------------------------- grading

// readUngradedDays returns the ranked days that the public status lists without a grade, sorted and without
// repeats. A status without the field, or with a day that is not a whole number of at least 0, is an error:
// an absent list is not an empty one.
func (a *app) readUngradedDays(ctx context.Context) ([]int, error) {
	var doc struct {
		Days *[]int `json:"ungraded_ranked_days"`
	}
	if err := a.getJSON(ctx, a.cfg.programme+"/status", &doc); err != nil {
		return nil, err
	}
	if doc.Days == nil {
		return nil, errors.New("the status lacks ungraded_ranked_days")
	}
	return normalizeDays(*doc.Days)
}

// normalizeDays sorts a list of ranked days and drops the repeats. A day below 0 is an error.
func normalizeDays(list []int) ([]int, error) {
	seen := map[int]bool{}
	days := []int{}
	for _, d := range list {
		if d < 0 {
			return nil, fmt.Errorf("ungraded_ranked_days holds %d, which is not a day number", d)
		}
		if !seen[d] {
			seen[d] = true
			days = append(days, d)
		}
	}
	sort.Ints(days)
	return days, nil
}

// joinDays writes a list of days as the settings file and the messages show it: "0,1,6".
func joinDays(days []int) string {
	parts := make([]string, len(days))
	for i, d := range days {
		parts[i] = strconv.Itoa(d)
	}
	return strings.Join(parts, ",")
}

// checkGrading fires on a ranked day with sampled answers and no grade that the owner did not accept.
func (a *app) checkGrading(ctx context.Context) checkResult {
	days, err := a.readUngradedDays(ctx)
	if err != nil {
		return checkResult{Err: err}
	}
	var open []int
	for _, d := range days {
		if !a.cfg.accepted[d] {
			open = append(open, d)
		}
	}
	note := fmt.Sprintf("%d ranked day(s) with no grade, %d not accepted", len(days), len(open))
	if len(open) == 0 {
		return checkResult{Note: note}
	}
	list := joinDays(open)
	return checkResult{Note: note, Findings: []finding{{
		Key: "grading-ungraded", Fingerprint: "days=" + list,
		Text: fmt.Sprintf("Ranked day(s) %s have sampled answers and no grade. A ranked day is final: nothing can be graded there any more.", list),
		Read: fmt.Sprintf("curl -s %s/status (ungraded_ranked_days); the grading machine runs dendra_grade_daily.sh", a.cfg.programme),
	}}}
}

// --------------------------------------------------------------------------------------- payout

var payoutAlertRE = regexp.MustCompile(`^\S+ season payout: exit ([0-9]{1,3}): `)

// checkPayout reads what the season payout cron leaves: its alert file, and the age of its log.
func (a *app) checkPayout() checkResult {
	read := "bash " + filepath.Join(a.cfg.home, "dendra/dendra/onchain-staging/dendra_season_payout_cron.sh") + " status"
	var fs []finding
	alertPath := filepath.Join(a.cfg.payoutDir, "season-payout.alert")
	logPath := filepath.Join(a.cfg.payoutDir, "season-payout.log")
	note := ""
	b, err := os.ReadFile(alertPath)
	switch {
	case err == nil:
		first, _, _ := strings.Cut(string(b), "\n")
		fp, shown := "unparsed", "exit status unknown"
		if m := payoutAlertRE.FindStringSubmatch(strings.TrimRight(first, "\r")); m != nil {
			shown = "exit " + m[1]
			fp = shown
		}
		fs = append(fs, finding{Key: "payout-alert", Fingerprint: fp,
			Text: "The season payout cron raised its alert (" + shown + ").", Read: read})
		note = "alert file present"
	case errors.Is(err, os.ErrNotExist):
		note = "no alert file"
	default:
		return checkResult{Err: fmt.Errorf("cannot read %s: %v", alertPath, plainErr(err))}
	}
	fi, err := os.Stat(logPath)
	switch {
	case errors.Is(err, os.ErrNotExist):
		fs = append(fs, finding{Key: "payout-silent", Fingerprint: "no log",
			Text: "The season payout cron has no log: it has not run on this host.", Read: read})
		note += ", no log"
	case err != nil:
		return checkResult{Err: fmt.Errorf("cannot read %s: %v", logPath, plainErr(err))}
	default:
		age := a.now().Sub(fi.ModTime())
		note += fmt.Sprintf(", log %d min old (limit %d h)", int(age.Minutes()), a.cfg.silentH)
		if age >= time.Duration(a.cfg.silentH)*time.Hour {
			fs = append(fs, finding{Key: "payout-silent", Fingerprint: "silent",
				Text: fmt.Sprintf("The season payout cron wrote nothing for %d h (limit %d h): it is not running.", int(age.Hours()), a.cfg.silentH),
				Read: read})
		}
	}
	return checkResult{Findings: fs, Note: note}
}
