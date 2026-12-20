package main

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// setting is one named parameter. A value comes from the process environment first, then from the
// settings file in the state directory, then from def. "{home}" in def stands for $HOME.
type setting struct {
	name string
	def  string
	doc  string
}

const (
	setDir         = "DENDRA_ALERT_DIR"
	setRPC         = "DENDRA_ALERT_RPC_URL"
	setCapacity    = "DENDRA_ALERT_CAPACITY_URL"
	setProgramme   = "DENDRA_ALERT_PROGRAMME_URL"
	setEnvFile     = "DENDRA_ALERT_ENV_FILE"
	setPayoutDir   = "DENDRA_ALERT_PAYOUT_DIR"
	setProject     = "DENDRA_ALERT_COMPOSE_PROJECT"
	setService     = "DENDRA_ALERT_CHAIN_SERVICE"
	setExtraMemory = "DENDRA_ALERT_EXTRA_MEMORY_TARGETS"
	setStallS      = "DENDRA_ALERT_STALL_S"
	setMemPercent  = "DENDRA_ALERT_CHAIN_MEM_PERCENT"
	setKitLeadH    = "DENDRA_ALERT_KIT_LEAD_H"
	setKitBelowMax = "DENDRA_ALERT_KIT_BELOW_MAX"
	setSilentH     = "DENDRA_ALERT_PAYOUT_SILENT_H"
	setAccepted    = "DENDRA_ALERT_ACCEPTED_UNGRADED_DAYS"
	setUnknownN    = "DENDRA_ALERT_UNKNOWN_PASSES"
	setRepeatH     = "DENDRA_ALERT_REPEAT_H"
	setSkip        = "DENDRA_ALERT_SKIP_CHECKS"
	setReadS       = "DENDRA_ALERT_READ_TIMEOUT_S"
	setProof       = "DENDRA_ALERT_PROOF_URL"
	setBoardEvery  = "DENDRA_ALERT_BOARD_SUMMARY_EVERY_H"
	setBotProject  = "DENDRA_ALERT_BOT_PROJECT"
	setBotService  = "DENDRA_ALERT_BOT_SERVICE"
	setPlanHeight  = "DENDRA_ALERT_PLAN_HEIGHT"
	setPlanGraceH  = "DENDRA_ALERT_PLAN_GRACE_H"

	setProofMaxAgeS = "DENDRA_ALERT_PROOF_MAX_AGE_S"
	setSlashEvents  = "DENDRA_ALERT_SLASH_BURST_EVENTS"
	setSlashWindowH = "DENDRA_ALERT_SLASH_WINDOW_H"

	setIntervalBlocks = "DENDRA_ALERT_INTERVAL_WINDOW_BLOCKS"
	setBotExpected    = "DENDRA_ALERT_BOT_EXPECTED"
)

// maxSlashWindowH bounds the window of the slash burst alert: the samples it keeps live in state.json.
const maxSlashWindowH = 48

var systemMemoryUnit = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.@-]*\.service$`)

var settingDefs = []setting{
	{setNetwork, "testnet", "host monitoring profile: testnet or mainnet"},
	{setExpectedServices, "", "expected Compose project/service pairs separated by spaces"},
	{setUpgradeInfo, "", "local upgrade-info.json written when the node reaches an upgrade halt"},
	{setReceiptFile, "", "private file where a successful host pass leaves its Unix timestamp"},
	{setWitnessFile, "", "read the host receipt here on an independent witness; use a separate state directory and RPC"},
	{setTolerance, "0", "allowed deviation from the target block interval in percent; zero reports the interval without alerting"},
	{setDir, "{home}/.dendra-alert", "state directory: webhook, board-webhook, settings, state.json, alert.log, run.lock"},
	{setRPC, "http://127.0.0.1:26657", "RPC of the chain node on this host"},
	{setCapacity, "http://127.0.0.1:8092/capacity", "capacity registry on this host (verified.kit_versions)"},
	{setProgramme, "https://testnet-api.dendranetwork.com/final-season/v1",
		"season programme API, as the grading cron reads it (status.ungraded_ranked_days)"},
	{setEnvFile, "{home}/dendra/.env", "compose .env that carries DENDRA_KIT_MIN and DENDRA_KIT_DEADLINE"},
	{setPayoutDir, "{home}/.dendra-season-payout", "directory of the season payout cron (season-payout.alert, season-payout.log)"},
	{setProject, "dendra", "compose project name of the chain host"},
	{setService, "chain", "compose service name of the node"},
	{setExtraMemory, "", "extra memory targets separated by spaces: Compose project/service pairs or systemd services in system.slice"},
	{setStallS, "900", "seconds the block height may stay still before the blocks alert fires"},
	// checks.go::checkMemoryTarget applies this percentage to the cgroup cap, and checks.go::checkMemory applies it to the testnet container cap.
	{setMemPercent, "90", "memory cap percentage for alerts (50 to 99): anonymous memory on cgroup targets, node resident memory plus swap on testnet without extra targets"},
	{setKitLeadH, "72", "hours before DENDRA_KIT_DEADLINE from which the adoption check runs"},
	{setKitBelowMax, "0", "verified live nodes below DENDRA_KIT_MIN tolerated before the adoption alert fires"},
	{setSilentH, "7", "hours without a line in season-payout.log before the payout cron counts as silent"},
	{setAccepted, "", "ranked days with no grade that the owner accepted (install writes the days the public status lists then), separated by commas or spaces"},
	{setUnknownN, "3", "consecutive passes a check may fail to read before an unreadable alert fires"},
	{setRepeatH, "12", "hours between two reminders of an alert that stays firing"},
	{setSkip, "", "checks to leave out, separated by commas: blocks, memory, kit, grading, payout, bot, proof, interval, balance, disk, front"},
	{setReadS, "20", "seconds a read of the node, a service or docker may take"},
	{setProof, "http://127.0.0.1:8090/proof", "proof feed on this host (jobs, audits, held funds, slashes), read by the proof check and for the board"},
	{setBoardEvery, "4", "hours between two board summaries; the periods start at 00:00 UTC (every 4: 00, 04, 08, 12, 16, 20)"},
	{setBotProject, "dendra-bot", "compose project name of the Discord bot, watched by the bot check"},
	{setBotService, "bot", "compose service name of the Discord bot"},
	{setBotExpected, "0", "1 once the Discord bot is reinstalled on this host: no container then fires bot-missing, and a running one with no health check fires bot-blind; 0 leaves both quiet"},
	{setPlanHeight, "0", "upgrade plan height as reported by /status at the halt; 0 means no plan"},
	{setPlanName, "", "name the host recorded with the voted plan height"},
	{setPlanGraceH, "6", "hours during which the halt at the plan height counts as planned"},
	{setProofMaxAgeS, "300", "seconds the snapshot the proof feed serves may be old before the proof alert fires (the feed refreshes about every 15 s)"},
	{setSlashEvents, "5", "slash events the proof feed may add within one window before the slash-burst alert fires"},
	{setSlashWindowH, "1", "hours of the window over which slash events are counted for the slash-burst alert (1 to 48)"},
	{setIntervalBlocks, "600", "blocks back from the latest one over which the interval check measures the time between blocks (the drift tolerance controls alerts)"},
	{setRESTURL, "http://127.0.0.1:1317", "REST of the chain node on this host, read by the balance check"},
	{setAccountsAddr, "", "dendra1 address of the key of the accounts service, watched by the balance check; set with DENDRA_ALERT_ACCOUNTS_MIN_UDNDR or not at all"},
	{setAccountsMin, "", "udndr balance under which the accounts key raises the balance alert (a whole number above zero); no default, set with DENDRA_ALERT_ACCOUNTS_ADDRESS"},
	{setWorkloadAddr, "", "dendra1 address of the client key of the project workload, watched by the balance check; set with DENDRA_ALERT_WORKLOAD_MIN_UDNDR or not at all"},
	{setWorkloadMin, "", "udndr balance under which the workload key raises the balance alert (a whole number above zero); no default, set with DENDRA_ALERT_WORKLOAD_ADDRESS"},
	{setDiskPath, nodeDiskRoot, "additional disk path and optional root of node homes, alongside the node homes and data directories discovered under /srv/dendra"},
	{setDiskMaxPct, "75", "percent of that file system used from which the disk alert fires (early: the same limit as check_disk of dendra_host.sh)"},
	{setDiskMinGiB, "10", "GiB free under which the disk alert fires as urgent (the same floor as check_disk of dendra_host.sh)"},
	{setFrontURL, "", "absolute https:// URL of the public front that the front check reads (a CometBFT /status, in practice https://api.dendranetwork.com/rpc/status); empty leaves the check off"},
}

// Every run logs a note for each retired setting it ignores.
var retiredSettings = map[string]string{
	"DENDRA_ALERT_BOARD_DAILY_HOUR_UTC": "is no longer read (" + setBoardEvery + " replaced it); remove its line",
	"DENDRA_ALERT_CHAIN_MEM_MIB":        "is ignored. The memory alert threshold comes from the container's limit.",
}

var checkNames = []string{"blocks", "memory", "kit", "grading", "payout", "bot", "proof", "interval", "balance", "disk", "front"}

type config struct {
	upgradeInfo              string
	services                 []string
	mainnet                  bool
	receiptFile, witnessFile string
	tolerancePct             int

	home           string
	dir            string
	rpcURL         string
	capacity       string
	programme      string
	envFile        string
	payoutDir      string
	project        string
	service        string
	memoryTargets  []string
	botProject     string
	botService     string
	botExpected    bool  // the bot must be on this host: its absence, or a health check it lacks, is a finding
	planHeight     int64 // 0: no upgrade plan written down
	planName       string
	planGraceH     int
	proofMaxS      int
	slashN         int // slash events within slashWinH hours that fire the burst alert
	slashWinH      int
	intervalBlocks int
	stallS         int
	memPercent     int
	kitLeadH       int
	kitBelow       int
	silentH        int
	accepted       map[int]bool
	unknownN       int
	repeatH        int
	skip           map[string]bool
	readS          int
	proof          string
	everyH         int // hours between two board summaries, a divisor of 24
	restURL        string
	balances       []balWatch // keys under watch: those whose address and threshold are both set
	diskPath       string
	diskMaxPct     uint64
	diskMinGiB     uint64
	frontURL       string // empty: the front check is off
	fromFile       map[string]string
	notes          []string // retired settings found in the environment or the settings file
}

// resolveHome returns $HOME. A missing or relative home is an error: the state directory has no
// sensible place to default to without it.
func resolveHome(getenv func(string) string) (string, error) {
	h := getenv("HOME")
	if h == "" || !filepath.IsAbs(h) {
		return "", fmt.Errorf("HOME is not set to an absolute path (read %q)", h)
	}
	return filepath.Clean(h), nil
}

// parseSettingsFile reads NAME=VALUE lines. A name that is not a setting is an error, so a typo is
// never taken for a value.
func parseSettingsFile(text string) (map[string]string, error) {
	known := map[string]bool{}
	for _, s := range settingDefs {
		known[s.name] = true
	}
	for name := range retiredSettings {
		known[name] = true
	}
	out := map[string]string{}
	sc := bufio.NewScanner(strings.NewReader(text))
	n := 0
	for sc.Scan() {
		n++
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		name, val, ok := strings.Cut(line, "=")
		name = strings.TrimSpace(name)
		if !ok || !known[name] {
			return nil, fmt.Errorf("settings line %d: %q is not NAME=VALUE with a known name", n, name)
		}
		if name == setDir {
			return nil, fmt.Errorf("settings line %d: %s cannot be set in the settings file it lives in", n, name)
		}
		val = strings.TrimSpace(val)
		if len(val) >= 2 && (val[0] == '"' || val[0] == '\'') && val[len(val)-1] == val[0] {
			val = val[1 : len(val)-1]
		}
		out[name] = val
	}
	return out, sc.Err()
}

func loadConfigFromEnv(lookupEnv func(string) (string, bool)) (config, error) {
	var c config
	home, err := resolveHome(func(name string) string {
		value, _ := lookupEnv(name)
		return value
	})
	if err != nil {
		return c, err
	}
	c.home = home
	dir, _ := lookupEnv(setDir)
	if dir == "" {
		dir = filepath.Join(home, ".dendra-alert")
	}
	if !filepath.IsAbs(dir) {
		return c, fmt.Errorf("%s must be an absolute path (read %q)", setDir, dir)
	}
	c.dir = filepath.Clean(dir)
	c.fromFile = map[string]string{}
	if b, err := os.ReadFile(filepath.Join(c.dir, "settings")); err == nil {
		m, perr := parseSettingsFile(string(b))
		if perr != nil {
			return c, fmt.Errorf("%s: %w", filepath.Join(c.dir, "settings"), perr)
		}
		c.fromFile = m
	} else if !os.IsNotExist(err) {
		return c, fmt.Errorf("cannot read settings: %w", err)
	}
	retired := make([]string, 0, len(retiredSettings))
	for old := range retiredSettings {
		retired = append(retired, old)
	}
	sort.Strings(retired)
	for _, old := range retired {
		_, inFile := c.fromFile[old]
		_, inEnv := lookupEnv(old)
		if inFile || inEnv {
			delete(c.fromFile, old)
			c.notes = append(c.notes, fmt.Sprintf("settings: %s %s",
				old, retiredSettings[old]))
		}
	}
	get := func(name string) string {
		if v, present := lookupEnv(name); v != "" || (present && name == setMemPercent) {
			return v
		}
		if v, ok := c.fromFile[name]; ok {
			return v
		}
		for _, s := range settingDefs {
			if s.name == name {
				return strings.ReplaceAll(s.def, "{home}", home)
			}
		}
		return ""
	}
	atLeast := func(name string, min int) (int, error) {
		raw := get(name)
		v, err := strconv.Atoi(raw)
		if err != nil || v < min {
			return 0, fmt.Errorf("%s must be a whole number of at least %d (read %q)", name, min, raw)
		}
		return v, nil
	}
	switch get(setNetwork) {
	case "mainnet":
		c.mainnet = true
	case "testnet":
	default:
		return c, fmt.Errorf("%s must be mainnet or testnet", setNetwork)
	}
	c.services = strings.Fields(get(setExpectedServices))
	for _, service := range c.services {
		if !composeService.MatchString(service) {
			return c, fmt.Errorf("%s expects Compose project/service pairs", setExpectedServices)
		}
	}
	c.upgradeInfo = get(setUpgradeInfo)
	c.planName = get(setPlanName)
	c.receiptFile, c.witnessFile = get(setReceiptFile), get(setWitnessFile)
	if c.receiptFile != "" && c.witnessFile != "" {
		return c, fmt.Errorf("set only one of %s and %s", setReceiptFile, setWitnessFile)
	}
	for _, path := range []string{c.receiptFile, c.witnessFile, c.upgradeInfo} {
		if path != "" && !filepath.IsAbs(path) {
			return c, fmt.Errorf("watch receipts and upgrade info require absolute paths")
		}
	}
	if c.tolerancePct, err = atLeast(setTolerance, 0); err != nil {
		return c, err
	}
	c.rpcURL = strings.TrimRight(get(setRPC), "/")
	c.capacity = get(setCapacity)
	c.programme = strings.TrimRight(get(setProgramme), "/")
	c.envFile = get(setEnvFile)
	c.payoutDir = get(setPayoutDir)
	c.project = get(setProject)
	c.service = get(setService)
	c.botProject = get(setBotProject)
	c.botService = get(setBotService)
	c.proof = get(setProof)
	for _, p := range []struct{ n, v string }{{setRPC, c.rpcURL}, {setCapacity, c.capacity}, {setProgramme, c.programme}, {setProof, c.proof}} {
		if !strings.HasPrefix(p.v, "http://") && !strings.HasPrefix(p.v, "https://") {
			return c, fmt.Errorf("%s must be an http or https URL (read %q)", p.n, p.v)
		}
	}
	for _, p := range []struct{ n, v string }{{setEnvFile, c.envFile}, {setPayoutDir, c.payoutDir}} {
		if !filepath.IsAbs(p.v) {
			return c, fmt.Errorf("%s must be an absolute path (read %q)", p.n, p.v)
		}
	}
	if c.project == "" || c.service == "" {
		return c, fmt.Errorf("%s and %s must not be empty", setProject, setService)
	}
	extraMemory := strings.Fields(get(setExtraMemory))
	if c.mainnet || len(extraMemory) > 0 {
		primary := c.project + "/" + c.service
		c.memoryTargets = []string{primary}
		seen := map[string]bool{primary: true}
		for _, target := range extraMemory {
			if seen[target] || (!composeService.MatchString(target) && !systemMemoryUnit.MatchString(target)) {
				return c, fmt.Errorf("%s expects distinct Compose project/service pairs or systemd services (read %q)", setExtraMemory, target)
			}
			seen[target] = true
			c.memoryTargets = append(c.memoryTargets, target)
		}
	}
	if c.botProject == "" || c.botService == "" {
		return c, fmt.Errorf("%s and %s must not be empty", setBotProject, setBotService)
	}
	if c.stallS, err = atLeast(setStallS, 1); err != nil {
		return c, err
	}
	if c.memPercent, err = atLeast(setMemPercent, 50); err != nil || c.memPercent > 99 {
		return c, fmt.Errorf("%s must be a whole number from 50 to 99 (read %q)", setMemPercent, get(setMemPercent))
	}
	if c.kitLeadH, err = atLeast(setKitLeadH, 1); err != nil {
		return c, err
	}
	if c.kitBelow, err = atLeast(setKitBelowMax, 0); err != nil {
		return c, err
	}
	if c.silentH, err = atLeast(setSilentH, 1); err != nil {
		return c, err
	}
	if c.unknownN, err = atLeast(setUnknownN, 1); err != nil {
		return c, err
	}
	if c.repeatH, err = atLeast(setRepeatH, 1); err != nil {
		return c, err
	}
	if c.readS, err = atLeast(setReadS, 1); err != nil {
		return c, err
	}
	if c.planGraceH, err = atLeast(setPlanGraceH, 1); err != nil {
		return c, err
	}
	if c.proofMaxS, err = atLeast(setProofMaxAgeS, 1); err != nil {
		return c, err
	}
	if c.slashN, err = atLeast(setSlashEvents, 1); err != nil {
		return c, err
	}
	if c.slashWinH, err = atLeast(setSlashWindowH, 1); err != nil || c.slashWinH > maxSlashWindowH {
		return c, fmt.Errorf("%s must be a whole number from 1 to %d (read %q)", setSlashWindowH, maxSlashWindowH, get(setSlashWindowH))
	}
	if c.intervalBlocks, err = atLeast(setIntervalBlocks, 1); err != nil {
		return c, err
	}
	switch raw := get(setBotExpected); raw {
	case "0":
	case "1":
		c.botExpected = true
	default:
		return c, fmt.Errorf("%s must be 0 or 1 (read %q)", setBotExpected, raw)
	}
	rawPlan := get(setPlanHeight)
	if c.planHeight, err = strconv.ParseInt(rawPlan, 10, 64); err != nil || c.planHeight < 0 || strconv.FormatInt(c.planHeight, 10) != rawPlan {
		return c, fmt.Errorf("%s must be 0 or a height written plainly, as a whole number (read %q)", setPlanHeight, rawPlan)
	}
	// A divisor of 24 keeps the periods of the summary on the same hours every UTC day.
	if c.everyH, err = atLeast(setBoardEvery, 1); err != nil || 24%c.everyH != 0 {
		return c, fmt.Errorf("%s must be one of 1, 2, 3, 4, 6, 8, 12 or 24, the whole numbers that divide 24 (read %q)",
			setBoardEvery, get(setBoardEvery))
	}
	c.accepted = map[int]bool{}
	for _, f := range strings.FieldsFunc(get(setAccepted), func(r rune) bool { return r == ',' || r == ' ' }) {
		d, err := strconv.Atoi(f)
		if err != nil || d < 0 {
			return c, fmt.Errorf("%s holds %q, which is not a day number", setAccepted, f)
		}
		c.accepted[d] = true
	}
	c.skip = map[string]bool{}
	valid := map[string]bool{}
	for _, n := range checkNames {
		valid[n] = true
	}
	for _, f := range strings.FieldsFunc(get(setSkip), func(r rune) bool { return r == ',' || r == ' ' }) {
		if !valid[f] {
			return c, fmt.Errorf("%s names %q, which is not a check (%s)", setSkip, f, strings.Join(checkNames, ", "))
		}
		c.skip[f] = true
	}
	if err := loadBalanceConfig(get, &c); err != nil {
		return c, err
	}
	if err := loadDiskConfig(get, &c); err != nil {
		return c, err
	}
	if err := loadFrontConfig(get, &c); err != nil {
		return c, err
	}
	return c, nil
}

// settingsHelp lists every parameter with its default, in the order of settingDefs.
func settingsHelp() string {
	var b strings.Builder
	for _, s := range settingDefs {
		def := strings.ReplaceAll(s.def, "{home}", "$HOME")
		if def == "" {
			def = "(empty)"
		}
		fmt.Fprintf(&b, "  %-38s %s\n      %s\n", s.name, def, s.doc)
	}
	return b.String()
}
