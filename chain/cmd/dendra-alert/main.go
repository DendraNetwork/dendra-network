// Command dendra-alert sends the owner's alerts to a private chat channel through a webhook. It runs on
// the chain host from cron, one pass every few minutes, reads the node and the services on that host and
// posts a message when something needs the owner: the block height stops, the node process grows past a
// memory limit, nodes are still below the kit floor shortly before its deadline, a ranked day was left
// without a grade, or the season payout cron raised its alert or went silent. The proof feed serves a snapshot
// that is too old or whose slash counters burst, or the Discord bot, once reinstalled, is missing or cannot be
// watched. The mainnet host profile also reports deviations from the configured block interval tolerance.
//
// An alert is posted once when it starts, again when its content changes or after the reminder delay,
// and once more when it ends. What the last pass saw lives in state.json under the state directory
// (default $HOME/.dendra-alert), beside the webhook file, which is read without a default and never
// printed. Every threshold is a named setting; see "dendra-alert help".
//
// The board is optional: with a second webhook in the board-webhook file, every pass also rewrites one
// message with the state of the network, and posts one summary message every few hours (board.go).
//
// usage:
//
//	dendra-alert run      one pass: read, compare with the last pass, post what changed, update the board
//	dendra-alert status   read everything and print it, the board included; posts nothing and writes no state
//	dendra-alert network  print the state of the public testnet from public endpoints; needs no webhook and no state, posts nothing
//	dendra-alert dashboard [--listen 127.0.0.1:8787]
//	                      serve the same state as a page for the owner's browser, on a loopback address only; needs no webhook and no state
//	dendra-alert baseline print the ranked days with no grade that the public status lists now
//	dendra-alert test     post one test message to each webhook that is set
//	dendra-alert help
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// app holds everything a pass touches from outside, so that the tests can replace each piece.
type app struct {
	cfg           config
	now           func() time.Time
	client        *http.Client
	runCmd        func(ctx context.Context, name string, args ...string) ([]byte, error)
	procRoot      string
	cgroupRoot    string
	nodeRoot      string
	mountInfo     string
	statfs        func(path string) (diskStat, error)
	allowLoopback bool
	out           io.Writer
}

func newApp(cfg config, out io.Writer) *app {
	return &app{
		cfg: cfg,
		now: time.Now,
		client: &http.Client{
			Timeout: time.Duration(cfg.readS) * time.Second,
			// A redirect would carry the request to a host nobody checked.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		runCmd: func(ctx context.Context, name string, args ...string) ([]byte, error) {
			return exec.CommandContext(ctx, name, args...).Output()
		},
		procRoot:   "/proc",
		cgroupRoot: "/sys/fs/cgroup",
		nodeRoot:   nodeDiskRoot,
		mountInfo:  "/proc/self/mountinfo",
		statfs:     statfsPath,
		out:        out,
	}
}

func usage(w io.Writer) {
	fmt.Fprint(w, `usage: dendra-alert run | check-recipient | status | network | dashboard [--listen ADDR] | baseline | test | help

  run      one pass: read the node and the services, post the alerts that started, changed or ended,
           then rewrite the board message and post the summary when it is due
  check-recipient   validate the private alert destination without sending a message
  status   read everything and print it, the board as it would be sent now included; posts nothing
           and writes no state
  network  print the state of the public testnet read from public endpoints only: height, block
           interval, epoch, kit floor, capacity, proposals in their voting period, final season;
           needs no webhook, no state directory and no host service; exits 1 when a figure is "?"
  dashboard serve the state that network prints as a page and as JSON (/api/network) to your own browser,
           on a loopback address only (default 127.0.0.1:8787, option --listen); started by hand, stops
           on Ctrl-C, reads the public endpoints at most every 30 s, writes nothing
  baseline print the ranked days with no grade that the public status lists now, as
           ungraded_ranked_days=0,1,6 (nothing is written; install stores the list as the accepted days)
  test     post one test message to the webhook, and one to the board webhook when it is set

The webhook is read from the file "webhook" of the state directory (mode 600) and from nowhere else.
The board webhook is read from the file "board-webhook" by the same rules; without that file the
board is off and the alerts work as before.
Settings come from the environment first, then from the file "settings" of the state directory
(NAME=VALUE lines), then from the defaults below.

`)
	fmt.Fprint(w, settingsHelp())
	fmt.Fprint(w, `
The network command reads its settings from the environment, then from these defaults (and from
DENDRA_ALERT_PROGRAMME_URL and DENDRA_ALERT_READ_TIMEOUT_S above); it does not read the settings file.

`)
	fmt.Fprint(w, netHelp())
	fmt.Fprint(w, `
The dashboard command reads the settings above, from the environment only, and this one.

`)
	fmt.Fprint(w, dashSettingsHelp())
}

func main() {
	if len(os.Args) >= 2 && os.Args[1] == "dashboard" {
		// Like network, it loads no host configuration and keeps no state.
		os.Exit(cmdDashboard(os.Args[2:], os.Getenv, os.Stdout, os.Stderr))
	}
	if len(os.Args) != 2 {
		usage(os.Stderr)
		os.Exit(2)
	}
	if os.Args[1] == "help" || os.Args[1] == "-h" || os.Args[1] == "--help" {
		usage(os.Stdout)
		return
	}
	if os.Args[1] == "network" {
		// It reads no state directory and no host service, so it loads no host configuration.
		nc, err := loadNetConfig(os.Getenv)
		if err != nil {
			fmt.Fprintln(os.Stderr, "dendra-alert: not run:", err)
			os.Exit(2)
		}
		os.Exit(newApp(nc.appConfig(), os.Stdout).cmdNetwork(nc))
	}
	cfg, err := loadConfigFromEnv(os.LookupEnv)
	if err != nil {
		fmt.Fprintln(os.Stderr, "dendra-alert: not run:", err)
		os.Exit(2)
	}
	a := newApp(cfg, os.Stdout)
	var code int
	switch os.Args[1] {
	case "check-recipient":
		if _, err := readWebhook(cfg.dir, webhookFile, false); err != nil {
			fmt.Fprintln(os.Stderr, err)
			code = 2
		}
	case "run":
		code = a.cmdRun()
	case "status":
		code = a.cmdStatus()
	case "baseline":
		code = a.cmdBaseline()
	case "test":
		code = a.cmdTest()
	default:
		usage(os.Stderr)
		code = 2
	}
	os.Exit(code)
}

// logf writes a line to stdout and to alert.log (rotated at 1 MiB) with a UTC timestamp.
func (a *app) logf(format string, args ...any) {
	line := a.now().UTC().Format("2006-01-02T15:04:05Z") + " " + fmt.Sprintf(format, args...)
	fmt.Fprintln(a.out, line)
	p := filepath.Join(a.cfg.dir, "alert.log")
	if fi, err := os.Stat(p); err == nil && fi.Size() > 1<<20 {
		if err := os.Rename(p, p+".1"); err != nil {
			fmt.Fprintf(a.out, "dendra-alert: cannot rotate alert.log: %v\n", err)
			return
		}
	}
	f, err := os.OpenFile(p, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	fmt.Fprintln(f, line)
}

type namedResult struct {
	name string
	res  checkResult
}

// evaluate runs the checks that are not skipped, in a fixed order. st.Blocks is updated.
func (a *app) evaluate(ctx context.Context, st *alertState) []namedResult {
	if a.cfg.witnessFile != "" {
		return []namedResult{{"watch", a.checkWatchReceipt(ctx, st)}}
	}
	var out []namedResult
	var blocks checkResult
	view := viewOf(st)
	if a.cfg.skip["proof"] {
		st.Slashes = nil // the readings of a check that no longer runs go with it
	}
	if a.cfg.skip["memory"] {
		st.memoryOOM = nil
	}
	for _, name := range checkNames {
		if a.cfg.skip[name] || (a.cfg.mainnet && name == "grading") {
			continue
		}
		var r checkResult
		switch name {
		case "blocks":
			r = a.checkBlocks(ctx, st)
			blocks = r
			view = a.haltView(st)
		case "memory":
			if len(a.cfg.memoryTargets) > 0 {
				out = append(out, a.checkCgroupMemory(ctx, st, view)...)
				continue
			}
			r = a.checkMemory(ctx)
		case "kit":
			r = a.checkKit(ctx)
		case "grading":
			r = a.checkGrading(ctx)
		case "payout":
			if a.cfg.mainnet {
				if a.cfg.skip["blocks"] {
					blocks = a.checkBlocks(ctx, st)
					view = a.haltView(st)
				}
				if planned, why := a.stopPlanned(view); planned {
					r = checkResult{paused: true, Note: why}
					break
				}
				r = a.checkEpochPayout(ctx, blocks)
			} else {
				r = a.checkPayout()
			}
		case "bot":
			r = a.checkBot(ctx)
		case "proof":
			r = a.checkProof(ctx, st, view)
		case "interval":
			r = a.checkInterval(ctx, view)
		case "balance":
			r = a.checkBalances(ctx)
		case "disk":
			r = a.checkDisk()
		case "front":
			r = a.checkFront(ctx)
		}
		if planned, why := a.stopPlanned(view); a.cfg.mainnet && planned && expectedDuringStop(name, r) {
			r = checkResult{Note: why, paused: true, fig: r.fig}
		}
		out = append(out, namedResult{name, r})
	}
	return append(out, a.checkServices(ctx, view)...)
}

func (a *app) cmdTest() int {
	if err := os.MkdirAll(a.cfg.dir, 0o700); err != nil {
		fmt.Fprintln(os.Stderr, "dendra-alert: not run:", err)
		return 2
	}
	hook, err := readWebhook(a.cfg.dir, webhookFile, a.allowLoopback)
	if err != nil {
		fmt.Fprintln(os.Stderr, "dendra-alert: not run:", err)
		return 2
	}
	at := a.now().UTC().Format("2006-01-02 15:04:05")
	post := func(hook, text string) error {
		ctx, cancel := context.WithTimeout(context.Background(), time.Duration(a.cfg.readS)*time.Second)
		defer cancel()
		return a.send(ctx, hook, text)
	}
	code := 0
	if err := post(hook, "[dendra-alert] test message sent at "+at+" UTC. If you read this, the webhook works."); err != nil {
		a.logf("test: %v", err)
		code = 1
	} else {
		a.logf("test: message delivered")
	}
	// Every webhook that is set must deliver; a board that is off is not a failure.
	board, err := readWebhook(a.cfg.dir, boardWebhookFile, a.allowLoopback)
	switch {
	case errors.Is(err, errNoWebhookFile):
		a.logf("test: board: off (no board-webhook file)")
	case err != nil:
		a.logf("test: board: %v", err)
		code = 1
	default:
		if err := post(board, "[dendra-alert] board test message sent at "+at+" UTC. If you read this, the board webhook works."); err != nil {
			a.logf("test: board: %v", err)
			code = 1
		} else {
			a.logf("test: board: message delivered")
		}
	}
	return code
}

// cmdBaseline prints the ranked days with no grade that the public status lists now. install stores them as the
// accepted days, so that only a day that appears later raises the grading alert. It writes nothing.
func (a *app) cmdBaseline() int {
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(a.cfg.readS)*time.Second)
	defer cancel()
	days, err := a.readUngradedDays(ctx)
	if err != nil {
		fmt.Fprintln(os.Stderr, "dendra-alert: baseline not read:", err)
		return 1
	}
	fmt.Fprintln(a.out, "ungraded_ranked_days="+joinDays(days))
	return 0
}

// acceptedLine shows the accepted days in effect, for the status command.
func (a *app) acceptedLine() string {
	days := make([]int, 0, len(a.cfg.accepted))
	for d := range a.cfg.accepted {
		days = append(days, d)
	}
	sort.Ints(days)
	if len(days) == 0 {
		return "none (every ranked day with no grade raises the grading alert)"
	}
	return joinDays(days)
}

func (a *app) cmdStatus() int {
	bad := false
	for _, n := range a.cfg.notes {
		fmt.Fprintln(a.out, n)
	}
	if _, err := readWebhook(a.cfg.dir, webhookFile, a.allowLoopback); err != nil {
		fmt.Fprintln(a.out, "webhook: not ready:", err)
		bad = true
	} else {
		fmt.Fprintln(a.out, "webhook: ready")
	}
	_, err := readWebhook(a.cfg.dir, boardWebhookFile, a.allowLoopback)
	boardOn := false
	switch {
	case errors.Is(err, errNoWebhookFile):
		fmt.Fprintln(a.out, "board webhook: off (no board-webhook file)")
	case err != nil:
		fmt.Fprintln(a.out, "board webhook: not ready:", err)
		bad = true
	default:
		fmt.Fprintln(a.out, "board webhook: ready")
		boardOn = true
	}
	st, note, err := peekState(a.cfg.dir)
	if err != nil {
		fmt.Fprintln(a.out, "state: not readable:", err)
		bad = true
	}
	if note != "" {
		fmt.Fprintln(a.out, "state:", note)
		bad = true
	}
	for _, line := range boardStatusLines(st.Board) {
		fmt.Fprintln(a.out, line)
	}
	fmt.Fprintf(a.out, "baseline  accepted ranked days with no grade: %s\n", a.acceptedLine())
	ctx := context.Background()
	results := a.evaluate(ctx, &st)
	for _, nr := range results {
		if nr.res.Err != nil {
			fmt.Fprintf(a.out, "%-8s unreadable  %v\n", nr.name, nr.res.Err)
			bad = true
		} else if len(nr.res.Findings) == 0 {
			fmt.Fprintf(a.out, "%-8s ok          %s\n", nr.name, nr.res.Note)
		}
		for _, f := range nr.res.Findings {
			fmt.Fprintf(a.out, "%-8s firing      %s\n", nr.name, f.Text)
			fmt.Fprintf(a.out, "%-8s read        %s\n", "", f.Read)
			bad = true
		}
	}
	keys := make([]string, 0, len(st.Alerts))
	for k := range st.Alerts {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		r := st.Alerts[k]
		fmt.Fprintf(a.out, "posted   %s since %s, last message %s\n", k,
			time.Unix(r.Since, 0).UTC().Format("2006-01-02 15:04"), time.Unix(r.LastSent, 0).UTC().Format("2006-01-02 15:04"))
	}
	if a.cfg.witnessFile == "" {
		// The board as it would be sent now, whether its webhook is set or not, so that it can be read
		// first. The alerts it names count each failed read as the next run would, this one included.
		unknown := map[string]int{}
		for _, nr := range results {
			if nr.res.Err != nil {
				unknown[nr.name] = st.Unknown[nr.name] + 1
			}
		}
		b := a.composeBoard(ctx, firingKeys(&st, results, unknown, a.cfg.unknownN), results)
		a.printBoard(b)
		// Its sources are judged only when the board is on: a board that is off is not a finding.
		if boardOn && (len(b.errs) > 0 || len(b.stale) > 0) {
			bad = true
		}
	}
	if bad {
		return 1
	}
	return 0
}

// peekState reads the state without setting a damaged file aside: status changes nothing.
func peekState(dir string) (alertState, string, error) {
	b, err := os.ReadFile(statePath(dir))
	if err != nil && !os.IsNotExist(err) {
		return newState(), "", err
	}
	st := newState()
	var note string
	if err == nil {
		if err := decodeState(b, &st); err != nil {
			st = newState()
			note = "state.json does not parse (" + err.Error() + "); the next run sets it aside"
		}
	}
	note = strings.TrimSpace(note + "\n" + readMemoryState(dir, &st))
	return st, note, nil
}

func (a *app) cmdRun() int {
	if err := os.MkdirAll(a.cfg.dir, 0o700); err != nil {
		fmt.Fprintln(os.Stderr, "dendra-alert: not run:", err)
		return 2
	}
	hook, err := readWebhook(a.cfg.dir, webhookFile, a.allowLoopback)
	if err != nil {
		a.logf("not run: %v", err)
		return 2
	}
	unlock, err := lockDir(a.cfg.dir)
	if err != nil {
		if err == errLocked {
			a.logf("another pass holds the lock: this one stops")
			return 0
		}
		a.logf("not run: %v", err)
		return 2
	}
	defer unlock()
	for _, n := range a.cfg.notes {
		a.logf("%s", n)
	}
	st, note, err := loadState(a.cfg.dir, a.now())
	if err != nil {
		a.logf("not run: %v", err)
		return 2
	}
	if note != "" {
		a.logf("%s", note)
	}
	ctx := context.Background()
	results := a.evaluate(ctx, &st)
	failed := a.reconcile(ctx, hook, &st, results)
	if err := saveState(a.cfg.dir, st); err != nil {
		a.logf("cannot save the state: %v", err)
		return 2
	}
	// The board comes once the alerts and their state are safe, so that it never delays or blocks one.
	if a.cfg.witnessFile == "" && a.runBoard(ctx, &st, results) {
		failed = true
	}
	if err := saveState(a.cfg.dir, st); err != nil {
		a.logf("cannot save the state: %v", err)
		return 2
	}
	if failed {
		return 1
	}
	if a.cfg.receiptFile != "" {
		if err := a.writeWatchReceipt(); err != nil {
			a.logf("cannot write the completed pass: %v", err)
			return 2
		}
	}
	return 0
}

// reconcile compares what the checks found with the alerts on record, posts the differences and
// updates st. A message that could not be delivered leaves its record as it was, so that the next
// pass tries again. It reports whether any delivery failed.
func (a *app) reconcile(ctx context.Context, hook string, st *alertState, results []namedResult) bool {
	failed := false
	now := a.now().Unix()
	repeat := int64(a.cfg.repeatH) * 3600
	post := func(text string) bool {
		c, cancel := context.WithTimeout(ctx, time.Duration(a.cfg.readS)*time.Second)
		defer cancel()
		if err := a.send(c, hook, text); err != nil {
			a.logf("%v", err)
			failed = true
			return false
		}
		return true
	}
	ran := map[string]bool{}
	for _, nr := range results {
		ran[nr.name] = true
		r := nr.res
		if r.paused {
			a.logf("%s: %s", nr.name, r.Note)
			continue
		}
		// A disk alert stored under one of the aliases moves to the disk's current key, unless that key already has one.
		for old, key := range r.diskAliases {
			if rec, ok := st.Alerts[old]; ok && rec.Check == "disk" && old != key {
				if _, exists := st.Alerts[key]; !exists {
					st.Alerts[key] = rec
				}
				delete(st.Alerts, old)
			}
		}
		firing := map[string]finding{}
		if r.Err != nil {
			st.Unknown[nr.name]++
			a.logf("%s: cannot read: %v (%d of %d passes)", nr.name, r.Err, st.Unknown[nr.name], a.cfg.unknownN)
			if st.Unknown[nr.name] >= a.cfg.unknownN {
				k := nr.name + "-unreadable"
				message := fmt.Sprintf("The %s check could not read its source for %d passes in a row.", nr.name, st.Unknown[nr.name])
				var status httpStatus
				if errors.As(r.Err, &status) {
					message += " " + status.Error() + "."
				}
				// The local checks read no URL, so their error names the cause without exposing a credential.
				if nr.name == "memory" || nr.name == "disk" {
					message += " Cause: " + clean(r.Err.Error(), 300)
				}
				firing[k] = finding{Key: k, Fingerprint: "unreadable",
					Text: message,
					Read: "dendra-alert status"}
			}
		} else {
			st.Unknown[nr.name] = 0
			a.logf("%s: %s", nr.name, firstNonEmpty(r.Note, "ok"))
		}
		for _, f := range r.Findings {
			firing[f.Key] = f
		}
		keys := make([]string, 0, len(firing))
		for k := range firing {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			f := firing[k]
			rec, known := st.Alerts[k]
			var prefix string
			switch {
			case !known:
				prefix = "firing"
			case rec.Fingerprint != f.Fingerprint:
				prefix = "changed"
			case now-rec.LastSent >= repeat:
				prefix = "still firing"
			default:
				continue
			}
			if post(fmt.Sprintf("[dendra-alert] %s %s\n%s\nRead: %s", prefix, k, f.Text, alertRead(nr.name, f.Read))) {
				if !known {
					rec = alertRecord{Check: nr.name, Since: now}
				}
				rec.Fingerprint, rec.LastSent = f.Fingerprint, now
				st.Alerts[k] = rec
				if f.memory != nil {
					st.memoryOOM[f.memoryKey] = *f.memory
				}
				a.logf("%s %s", strings.ToLower(prefix), k)
			}
		}
		if r.Err != nil {
			continue // an unreadable check leaves the alerts it raised before as they are
		}
		var ended []string
		for k, rec := range st.Alerts {
			if rec.Check == nr.name {
				if _, still := firing[k]; !still {
					ended = append(ended, k)
				}
			}
		}
		sort.Strings(ended)
		for _, k := range ended {
			if post(fmt.Sprintf("[dendra-alert] resolved %s\nThe condition no longer holds.", k)) {
				delete(st.Alerts, k)
				a.logf("resolved %s", k)
			}
		}
	}
	// A check the owner left out no longer speaks: its records go without a message.
	for k, rec := range st.Alerts {
		if !ran[rec.Check] {
			delete(st.Alerts, k)
			a.logf("dropped %s: the %s check is left out", k, rec.Check)
		}
	}
	return failed
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}
