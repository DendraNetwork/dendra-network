//go:build linux

package minerapp

import (
	"context"
	"regexp"
	"slices"
	"strings"
	"time"
)

type logEntry struct {
	Time, Why, Raw       string
	Warning, Job, Update bool
}

var (
	privateLog = regexp.MustCompile(`(?i)(pwd|auth[=:]|session|cookie|pass(word|phrase|wd)?\b|mnemonic|recovery|seed|secret|sensitive|private|credential|authorization|bearer|token|key|signature|webhook|https?://|[[:alnum:]_+/=-]{20}|[^ -~])`)
	warningLog = regexp.MustCompile(`(?i)\b(warn(ing)?|error|failed|failure|refused|panic|fatal|unreadable|unavailable|aborted|denied|timed? out|not proven|not confirmed|could not)\b`)
	jobLog     = regexp.MustCompile(`(?i)\b(jobs?|commit|delivery|inference)\b`)
	updateLog  = regexp.MustCompile(`(?i)\b(kit-update|update[sd]?|upgrade|min_kit_version)\b`)
)

func explain(msg string) logEntry {
	e := logEntry{Raw: msg, Warning: warningLog.MatchString(msg), Job: jobLog.MatchString(msg), Update: updateLog.MatchString(msg)}
	switch {
	case strings.HasPrefix(msg, "job ") && strings.Contains(msg, " counted failures:"):
		e.Why = "The miner stopped retrying this job after repeated failures."
	case strings.Contains(msg, "availability not proven"):
		e.Why = "The miner could not prove availability. Check the engine and model."
	case strings.Contains(msg, "availability proof refused"):
		e.Why = "The chain rejected the presence proof. Check the kit version and registration."
	case strings.Contains(msg, "Consensus epoch could not be read"):
		e.Why = "The miner will retry reading the network rules."
	case strings.HasPrefix(msg, "[node]"):
		e.Why = "Node selection. The miner is checking which node to use."
	case strings.HasPrefix(msg, "[judge]"):
		e.Why = "Judge activity. The miner is checking its judging duties."
	case strings.HasPrefix(msg, "[presence]"):
		e.Why = "Presence check. The miner is checking its availability."
	case strings.HasPrefix(msg, "[registration]"):
		e.Why = "Registration. The miner is checking its on-chain identity."
	case strings.HasPrefix(msg, "[kit-update]"):
		e.Why = "Kit update. Check Updates for the last verified result."
	case strings.HasPrefix(msg, "[daemon]"):
		e.Why = "Miner activity. See the card for the latest status."
	case strings.HasPrefix(msg, "panic:"):
		e.Why = "The service stopped unexpectedly."
	case strings.HasPrefix(msg, "job "):
		e.Why = "The miner reported a problem processing a job."
	case e.Warning:
		e.Why = "Service error or warning. Check the card for a diagnosis."
	}
	if len(msg) > 240 || len(strings.Fields(msg)) >= 12 {
		e.Raw = "[private or long line withheld]"
	}
	return e
}

func (i *installation) logs(ctx context.Context, t target, service string) []logEntry {
	if t.CID == "" {
		return nil
	}
	id := t.CID
	switch service {
	case "miner":
	case "node", "ollama", "ollama-cpu":
		var err error
		id, err = i.service(ctx, t.Project, service)
		if err != nil {
			return nil
		}
	default:
		return nil
	}
	raw, err := i.run(ctx, "logs", "--timestamps", "--tail", "40", id)
	if err != nil {
		return nil
	}
	entries := make([]logEntry, 0, 40)
	private := false
	for line := range strings.SplitSeq(string(raw), "\n") {
		ts, msg, ok := strings.Cut(line, " ")
		stamp, err := time.Parse(time.RFC3339Nano, ts)
		if !ok || err != nil {
			continue
		}
		e := explain(msg)
		if e.Why != "" && strings.HasPrefix(msg, "[") {
			private = false
		}
		if private || privateLog.MatchString(msg) {
			e.Raw = "[private or long line withheld]"
			private = true
		}
		e.Time = stamp.UTC().Format("2006-01-02 15:04:05 UTC")
		entries = append(entries, e)
		if len(entries) == 40 {
			break
		}
	}
	slices.Reverse(entries)
	return entries
}

func (p *page) filterLog(filter string) {
	p.Filter = filter
	p.Log = slices.DeleteFunc(p.Log, func(e logEntry) bool {
		return filter == "warnings" && !e.Warning || filter == "jobs" && !e.Job || filter == "updates" && !e.Update
	})
}
