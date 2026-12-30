package main

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"math"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/account"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/capacity"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/cardattest"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/config"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/confine"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/fit"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/hostcmd"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/hwsend"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/identity"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/jobwalk"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/judgerole"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/judgeseat"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/kit"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/models"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/presence"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/relay"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/reveal"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/selftest"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/status"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/supervise"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/workmodel"
	"github.com/DendraNetwork/dendra-network/chain/internal/telemetry"
)

// Keep RPC health independent of the optional disk reading in the node's own container.
func init() { verbs["node-health-and-usage"] = nodeHealthAndUsage }

func nodeHealthAndUsage(args []string) int {
	health := verbs["node-health"](args)
	if health != exitStopped {
		return health
	}
	info, err := os.Stat("/run/dendra-observations/node-kib")
	if err != nil || time.Since(info.ModTime()) >= 5*time.Minute {
		ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
		defer cancel()
		if err := exec.CommandContext(ctx, "/usr/local/bin/dendra-miner", "node-disk-usage").Run(); err != nil {
			fmt.Fprintln(os.Stderr, "node disk usage unavailable")
		}
	}
	return health
}

// Distinguish a refusal from an incomplete check.
const (
	exitStopped  = 0 // stopped on request, or the check passed
	exitFailed   = 1 // a failure while running, or the check failed
	exitRefused  = 2 // refused at startup: a setting, a key, an identity
	exitUnproven = 3 // no measurement available
)

// daemonWatchdog allows for a held relay request and the work of one pass.
const daemonWatchdog = 45 * time.Minute

const statusEvery = 30 * time.Second

const seatEvery = 10 * time.Second

const registeredReread = 1800 * time.Second

// These settings are fixed by the kit. TestRunJudgeDefaults checks the values used by run.
const (
	// deployedEmbedMode is docker-compose.yml's DENDRA_EMBED_MODE; both readers fall back to "hash".
	deployedEmbedMode = "backend"
	// deployedEmbedModel is docker-compose.yml's DENDRA_EMBED_API_MODEL.
	deployedEmbedModel = "nomic-embed-text"
	// deployedRevealGrace is entrypoint-services.sh's --reveal-grace; both judge CLIs default to 5.
	deployedRevealGrace = 2
	// deployedAdjudicate is entrypoint-services.sh's --adjudicate, passed without a variable.
	deployedAdjudicate = true
	// revealPoll is the default delay between reveal checks.
	revealPoll = 4.0
)

// legacyEnv passes verified settings to readers that use environment variables.
func legacyEnv(s *config.Settings, n *config.Network) map[string]string {
	remote, _ := s.Nodes(n)
	env := map[string]string{
		config.ChainIDEnv:        n.ChainID,
		config.NodeEnv:           remote,
		config.RelayEnv:          n.Relay,
		"OLLAMA_ENDPOINT":        s.Engine,
		"DENDRA_EMBED_MODE":      deployedEmbedMode,
		"DENDRA_EMBED_API_MODEL": deployedEmbedModel,
	}
	env[config.CapacityURLEnv] = n.CapacityEndpoint()
	if n.ConfigURL != "" {
		env[config.ConfigURLEnv] = n.ConfigURL
	}
	// Use the hardware registry from the signed declaration.
	env[config.HWReportURLEnv] = n.HWReportURL
	// Preserve the signed network's gas price.
	if n.MinGasPrice != "" {
		env[chaincli.GasPriceEnv] = n.MinGasPrice
	}
	if len(s.Models) > 0 {
		env["OLLAMA_MODEL"] = s.Models[0]
		env["DENDRA_MODEL_ID"] = s.Models[0]
	}
	// Auto mode needs the judge engine before the role is known.
	if s.Judge != "off" {
		env["DENDRA_JUDGE_ENDPOINT"] = s.JudgeEngine
	}
	return env
}

var effectiveUID = os.Geteuid

// rootRefusal protects verbs that open identity keys.
func rootRefusal(verb string) (int, bool) {
	if effectiveUID() != 0 {
		return 0, false
	}
	fmt.Fprintf(os.Stderr, "%s refused: user: dendra-miner %s does not run as root (uid 0); run it as the image's user 65532\n", verb, verb)
	return exitRefused, true
}

var localNodeStatus = chaincli.LocalStatus

func readKitVote(height int64, read func(...string) (wire.Object, error), now time.Time) wire.Object {
	answer, err := read("query", "jobs", "params", "--height", strconv.FormatInt(height, 10), "--output", "json")
	if err != nil {
		return nil
	}
	return kit.VotedMinimum(wire.Obj(answer["params"]), height, now)
}

func minerNodes(remote, local, chainID string, log func(string)) *chaincli.NodeChoice {
	if local == "" {
		return nil
	}
	return &chaincli.NodeChoice{Local: local, Remote: remote, ChainID: chainID, Status: localNodeStatus, Log: log}
}

// Recheck failed floor readings promptly.
type healthKit struct {
	url   string
	mine  *uint64
	fetch func(string) (string, error)
	next  time.Time

	search *webSearch // hears the text of each reading (search_network.go)
}

const healthKitRetry = time.Minute

func newHealthKit(n *config.Network, mine *uint64) *healthKit {
	if n.ConfigURL != "" {
		judgeFloorArm()
	}
	return &healthKit{url: n.ConfigURL, mine: mine, fetch: kit.Fetch}
}

func (h *healthKit) read(url string) (string, error) {
	text, err := h.fetch(url)
	if err == nil {
		h.search.heard(text)
	}
	return text, err
}

func (h *healthKit) tick(board *status.Board, now time.Time, log func(string)) {
	if h.url == "" || now.Before(h.next) {
		return
	}
	st := kit.StatusOf(h.mine, h.url, h.read, now)
	if judgeFloorNote(st) {
		h.next = now.Add(kit.CheckEvery)
	} else {
		h.next = now.Add(healthKitRetry)
	}
	_ = board.Set("kit", map[string]any{"version": h.mine, "status": st, "floor": kit.Floor(st, now)})
	if line := kit.Banner(st, ""); line != "" {
		log(line)
	}
}

func servedWish(s *config.Settings) models.Wish { return servedWishFor(s, s.Judge == "on") }

// servedWishFor is servedWish for a judge role that may be read after the settings: judgeOn is the role now.
func servedWishFor(s *config.Settings, judgeOn bool) models.Wish {
	wish := models.Wish{Embedder: deployedEmbedModel, Judge: judgeOn}
	if !s.CPUJudgeOnly() {
		wish.Work = append([]string{}, s.Models...)
	}
	return wish
}

// servedWishNow accounts for the current judge role.
func servedWishNow(s *config.Settings, roles *roleGate) models.Wish {
	role := roles.current()
	w := servedWishFor(s, s.Judge == "on" || role == judgerole.On)
	w.JudgeUnread = s.Judge == "auto" && role == judgerole.Unread
	return w
}

// serveGuard requires GPU placement before mining. Tests can substitute it without running an engine.
var serveGuard = func(g selftest.Guard) int { return g.Decide(os.Stdout, nil) }

// pinnedChain requires the network's signing domain even when the node is unreachable.
func pinnedChain(configured, node string) (string, error) {
	runner, err := chaincli.NewRunner()
	if err != nil {
		return "", err
	}
	chaincli.Use(runner)
	c := &chaincli.Chain{Node: node}
	d, _ := c.Read("status")
	info := wire.Obj(d["node_info"])
	if info == nil {
		info = wire.Obj(d["NodeInfo"])
	}
	return chaincli.PinChainID(configured, wire.Text(info["network"]))
}

func revealStatePath(statusPath, id string) string {
	return filepath.Join(filepath.Dir(statusPath), "reveal-"+id+".json")
}

// every runs immediately and waits one period between passes.
func every(ctx context.Context, beat func(), period time.Duration, pass func()) error {
	for {
		beat()
		pass()
		if !waitMiner(ctx, period) {
			return nil
		}
	}
}

func readMeshStatus(path string, enabled bool, now time.Time) map[string]any {
	if !enabled {
		return map[string]any{"process": "disabled", "inbound_status": "not measured"}
	}
	data, err := os.ReadFile(path)
	var block map[string]any
	if err != nil || json.Unmarshal(data, &block) != nil {
		return map[string]any{"process": "awaiting node startup", "inbound_status": "not measured"}
	}
	checked, ok := block["checked_at"].(float64)
	if !ok || checked > float64(now.Unix()+15) || checked <= float64(now.Unix()-180) {
		return map[string]any{"process": "node report expired", "inbound_status": "not measured", "checked_at": checked}
	}
	if state, _ := block["inbound_status"].(string); state == "verified reachable" {
		until, ok := block["proof_expires"].(float64)
		if !ok || until <= float64(now.Unix()) {
			block["inbound_status"] = "proof expired"
		}
	}
	if _, tracked := block["announcement_status"]; tracked && block["address"] != nil {
		if until, ok := block["announcement_expires"].(float64); !ok || until <= float64(now.Unix()) {
			delete(block, "address")
			block["announcement_status"] = "saved announcement expired"
		}
	}
	return block
}

// adviceMemo prints advice once per persistent cause.
type adviceMemo struct{ cause string }

func (a *adviceMemo) tell(err error, advice string) {
	if err == nil {
		a.cause = ""
		return
	}
	if err.Error() == a.cause {
		return
	}
	a.cause = err.Error()
	fmt.Fprintln(os.Stderr, advice)
}

func startupHelp(why string) string {
	switch {
	case why == "user":
		return "A container user override can cause this. Remove it and check that id -u in the container prints 65532."
	case why == "serve guard":
		return "Work needs a model on the card. Check nvidia-smi and Docker GPU access, then run " + hostcmd.Miner("selftest --serve-guard") + "."
	case why == "key directory" || strings.HasPrefix(why, "identity"):
		return "A different volume or a second miner can block access. Check " + hostcmd.Docker("volume ls") + " and restore the original mount. Keep the existing keys."
	case why == "chain" || why == "network":
		return "A different network or a partial update can cause this. Check git status --short in the release folder and restore the verified network files."
	case why == "relay token":
		return "Check that the private token file is mounted for the image user. Run id -u in the container and check for 65532."
	default:
		return "A missing file or manual edit can cause this. Restore the installed settings and check the options with " + hostcmd.Stopped("run --help") + "."
	}
}

func runCLI(args []string) int {
	flags := flag.NewFlagSet("dendra-miner run", flag.ContinueOnError)
	conf := flags.String("config", config.DefaultPath, "settings file")
	networks := flags.String("networks", config.NetworkDir, "directory of the kit's network files")
	statusPath := flags.String("status", status.DefaultPath, "state document")
	keydir := flags.String("keydir", identity.DefaultKeyDir, "identity keys directory")
	given := flags.String("id", "", "the miner's key name (MINER_ID). A previously resolved dm1 identity takes precedence")
	if err := flags.Parse(args); err != nil || flags.NArg() != 0 {
		if !errors.Is(err, flag.ErrHelp) {
			fmt.Fprintln(os.Stderr,
				"Invalid run options. Use named options only. Check "+hostcmd.Stopped("run --help")+" for the accepted names.")
		}
		return exitRefused
	}
	if effectiveUID() == 0 {
		return refuseRun("user", errors.New(hostcmd.Miner("run")+" does not run as root (uid 0); run it as the "+
			"image's user 65532"))
	}
	s, err := config.Load(*conf)
	if err != nil {
		return refuseRun("settings", err)
	}
	if err := judgerole.CheckRAMFloor(os.Getenv); err != nil {
		return refuseRun("judge memory", err)
	}
	n, err := config.LoadNetwork(*networks, s.Network)
	if err != nil {
		return refuseRun("network", err)
	}
	if len(s.Models) == 0 && n.ChainID == "dendra" {
		// Keep the unresolved setting visible to the work gate while the judge runs.
		s.Models = []string{"auto"}
	}
	if len(s.Models) == 0 {
		return refuseRun("models", errors.New("models=auto is not read yet; name the served model ids, as the "+
			"registry knows them ("+hostcmd.StoppedDendrad("query modelregistry current-models")+")"))
	}
	if *given != "" && !safeKey.MatchString(*given) {
		return refuseRun("identity", errors.New("--id is not a key name (value hidden)"))
	}
	for k, v := range legacyEnv(s, n) {
		if err := os.Setenv(k, v); err != nil {
			return refuseRun("environment", err)
		}
	}
	if _, ok := os.LookupEnv("DENDRA_KEYRING_DIR"); !ok {
		_ = os.Setenv("DENDRA_KEYRING_DIR", filepath.Join(*keydir, "cosmos"))
	}
	memory := identity.MigrateResolvedIdentity(*keydir)
	if name, _ := identity.Resume(memory, *given); name == "" {
		return refuseRun("identity", errors.New("no key name given (--id) and no identity resolved in "+*keydir))
	}

	if err := os.MkdirAll(*keydir, 0700); err != nil {
		return refuseRun("key directory", err)
	}
	service, err := beginMinerRun(*keydir)
	if err != nil {
		return refuseRun("key directory", err)
	}
	defer service.release()
	liveCapacityDir := env("DENDRA_LIVE_CAPACITY_DIR", *keydir)
	if scope, _, on := telemetryTarget(n); on {
		if err := refreshCapacity(scope, liveCapacityDir, s.Models[0]); err != nil {
			fmt.Fprintln(os.Stderr, "initial capacity inventory could not be written")
		}
	}

	// Apply confinement before opening secrets. Check placement before creating keys.
	confinement := confine.Apply(confine.MlockallRequested(os.Getenv))
	if *conf == config.DefaultPath && *networks == config.NetworkDir {
		if err := relay.ConfigureToken(relay.TokenFile, n.Relay); err != nil {
			return refuseRun("relay token", err)
		}
	}

	if code := checkPlacement(s, n); code != exitStopped {
		return code
	}
	node, local := s.Nodes(n)
	nodes := minerNodes(node, local, n.ChainID, func(l string) { fmt.Println(l) })
	chaincli.Choose(nodes)
	defer chaincli.Choose(nil)
	chainID, err := pinnedChain(n.ChainID, node)
	if err != nil {
		return refuseRun("chain", err)
	}
	op, err := identity.Open(identity.Options{KeyDir: *keydir, KeyringDir: os.Getenv("DENDRA_KEYRING_DIR"), Given: *given,
		Owner: s.Owner, Node: node, ChainID: chainID, Log: os.Stderr})
	if err != nil {
		var r *identity.Refusal
		if errors.As(err, &r) {
			return refuseRun("identity ("+r.Kind+")", r.Err)
		}
		return refuseRun("identity", err)
	}
	defer op.Clear()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	run := &runState{settings: s, network: n, op: op, keydir: *keydir, path: *statusPath,
		node: node, nodes: nodes, local: local, inventory: liveCapacityDir, board: status.NewBoard()}
	return run.serve(ctx, chainID, confinement, service)
}

func (run *runState) serve(ctx context.Context, chainID string, confinement confine.Report, service *minerRun) int {
	s, n, op := run.settings, run.network, run.op
	run.publishIdentity()
	payout := payoutOf(s.Wallet, op.Owner, os.Stderr)
	if op.Owner != "" && !run.waitForOwner(ctx, payout) {
		return exitStopped
	}
	m, err := openMinerForRole(op.ID, n.Relay, run.keydir, "ollama", s.CPUJudgeOnly())
	if err != nil {
		return refuseRun("identity", err)
	}
	defer clear(m.sk)
	defer clear(m.vsk)

	run.trackMiner(ctx, m, chainID, confinement)
	run.roles = newRoleGate()
	run.sup = supervise.New()
	run.localNode = run.local != "" && s.Slot == 0
	tasks := run.coreTasks(m)
	tasks = append(tasks, m.searchTasks()...)
	m.settlements.walks = jobwalk.NewShared()
	if m.mainnetWork {
		tasks = append(tasks, settlementTask(m))
	}
	tasks = append(tasks, run.revealTask(m))
	tasks = append(tasks, run.registrationTasks(m, payout)...)
	tasks = append(tasks, run.reportingTasks(m)...)
	tasks = append(tasks, run.judgeWorkers(m)...)
	if err := run.sup.Run(ctx, tasks); err != nil {
		fmt.Fprintln(os.Stderr, "miner stopped:", err)
		fmt.Fprintln(os.Stderr, "A required task stopped. Check "+hostcmd.Docker("ps -a")+" for a stopped service. "+
			"After restart, check "+hostcmd.Miner("status --health")+".")
		return exitFailed
	}
	service.acknowledgeStop()
	return exitStopped
}

func refuseRun(why string, err error) int {
	fmt.Fprintf(os.Stderr, "run refused: %s: %v\n", why, err)
	fmt.Fprintln(os.Stderr, startupHelp(why))
	return exitRefused
}

func checkPlacement(s *config.Settings, n *config.Network) int {
	guard := selftest.Guard{Backend: "ollama", Endpoint: s.Engine, Model: s.Models[0], JudgeOn: s.Judge == "on",
		Wait: selftest.GuardWait}
	if s.CPUJudgeOnly() {
		guard.JudgeModel = judgerole.DefaultModel
	} else if n.ChainID == "dendra" {
		guard.NumCtx = fit.ContextTokens
	}
	if n.ChainID == "dendra" && !s.CPUJudgeOnly() && !models.ProcessGate().CardVerdict(models.RoleWork, s.Models[0],
		s.Models[0]).Serve {
		models.ProcessGate().DeferredPlacement = func() bool { return serveGuard(guard) == selftest.GuardOK }
		return exitStopped
	}
	switch serveGuard(guard) {
	case selftest.GuardOK:
		return exitStopped
	case selftest.GuardRefused:
		return refuseRun("serve guard", errors.New("the served model runs on the CPU"))
	default:
		fmt.Fprintln(os.Stderr, "run not measured: the serve guard could not place the served model")
		fmt.Fprintln(os.Stderr, startupHelp("serve guard"))
		return exitUnproven
	}
}

// Each run owns one identity, one registration gate and one status file.
type runState struct {
	settings                             *config.Settings
	network                              *config.Network
	op                                   *identity.Opened
	keydir, path, node, local, inventory string
	nodes                                *chaincli.NodeChoice
	localNode                            bool
	board                                *status.Board
	roles                                *roleGate
	sup                                  *supervise.Supervisor
	registered                           atomic.Bool
	statusMu                             sync.Mutex
}

func (run *runState) publishIdentity() {
	s, n, op, board := run.settings, run.network, run.op, run.board
	if n.ChainID == "dendra" && !s.CPUJudgeOnly() {
		if why := models.ProcessGate().CardVerdict(models.RoleWork, s.Models[0], s.Models[0]).Why(); why != "" {
			board.NoteWorkModel(why)
			why = workmodel.Display(why)
			fmt.Fprintln(os.Stderr, why)
		}
	}
	_ = board.Set("settings", s.Effective())
	_ = board.Set("identity", map[string]any{"id": op.ID, "address": op.Address, "owner": op.Owner,
		"network_node": run.node})
}

func (run *runState) publishNode() {
	active := run.node
	if run.nodes != nil {
		active = run.nodes.Node()
	}
	_ = run.board.SetField("identity", "active_node", active)
}

func (run *runState) waitForOwner(ctx context.Context, payout string) bool {
	s, op := run.settings, run.op
	w := &identity.OwnerWait{Role: registrationRole(s), Chain: op.Chain, KeyDir: run.keydir, ID: op.ID,
		Addr: op.Address, Owner: op.Owner, PayoutNamed: s.Wallet != "",
		EncPub: op.Enc.Pub, VRFPub: op.VRF.Pub, Payout: payout, StakeMax: ownerStakeCap(s), Log: os.Stderr}
	for {
		ok, reg, _ := w.Pass(time.Now())
		if ok {
			run.registered.Store(true)
			return true
		}
		state := map[string]string{identity.RegistryPresent: "mismatch", identity.RegistryAbsent: "pending",
			identity.RegistryUnread: "unread"}[reg.State]
		_ = run.board.Set("registration", map[string]any{"state": state, "owner_wait": true})
		run.publishNode()
		doc, e := run.board.Document(nil, time.Now())
		if e == nil {
			e = status.Write(run.path, doc)
		}
		if e != nil {
			fmt.Fprintln(os.Stderr, "owner status not written:", e)
		}
		if !waitMiner(ctx, identity.OwnerPoll) {
			return false
		}
	}
}

func minerLog(line string) { fmt.Println(workmodel.Display(line)) }

func (run *runState) trackMiner(ctx context.Context, m *miner, chainID string, confinement confine.Report) {
	s, n, board := run.settings, run.network, run.board
	if m.mainnetWork && os.Getenv("DENDRA_TUNING_APPLY") != "" {
		line := m.startKitTuning(ctx)
		_ = board.SetField("settings", "tuning", line)
		if line != tuningOff {
			fmt.Fprintln(os.Stderr, "Engine tuning:", line)
		}
	}

	note := noteInto(board)
	m.prover = m.newProver(note)
	m.prover.Accepted = board.NotePresenceProof
	m.prover.ReportStoredProof()
	if n.ChainID == "dendra" && !s.CPUJudgeOnly() {
		m.cardNote = board.NoteWorkModel
	}
	m.restoreEpoch(filepath.Dir(run.path), chainID)
	presence.RestoreCommitEpoch(filepath.Dir(run.path), chainID, minerLog)
	m.chain.CommitKit = func() ([]string, error) {
		flags, ready := presence.CommitKitReading(m.kit)
		if !ready {
			return nil, errCommitEpochUnread
		}
		return flags, nil
	}

	_ = board.Set("kit", map[string]any{"version": m.kit})
	_ = board.Set("confinement", confinement)
	judgeNote := map[string]any{"setting": s.Judge}
	if s.Judge == "auto" {
		judgeNote["unread"] = "the miner is waiting for the judge role before declaring a seat or starting the judge"
	}
	_ = board.Set("judge", judgeNote)
	m.servedNote = func(f object) { _ = board.SetField("jobs", "served_work", f) }
	m.failureNote = func(f object) { _ = board.SetField("jobs", "last_failure", f) }
	var presenceReadAt time.Time
	m.listingNote = func(requests int, err error) {
		now := time.Now()
		if err != nil && now.Sub(presenceReadAt) >= presence.CheckEvery {
			board.NotePresenceWindow(m.prover.ReadPresenceWindow())
			presenceReadAt = time.Now()
		}
		board.NoteRelayPoll(requests, err, now)
	}
	journalHeld := ""
	m.journalNote = func(kind string, e *journalError) {
		if e != nil {
			journalHeld = kind
			why := []rune(e.Err.Error())
			if len(why) > 200 {
				why = why[:200]
			}
			_ = board.SetField("jobs", selftest.JournalErrorKey, map[string]any{"at": time.Now().Unix(), "path": e.Path,
				"kind": e.Kind, "why": string(why)})
			return
		}
		if journalHeld == kind {
			journalHeld = ""
			_ = board.SetField("jobs", selftest.JournalErrorKey, nil)
		}
	}
}

// Serialize the daily account retry record with the heartbeat.
func (run *runState) writeStatus() error {
	run.statusMu.Lock()
	defer run.statusMu.Unlock()
	d, err := run.board.Document(run.sup.States(), time.Now())
	if err != nil {
		return err
	}
	return status.Write(run.path, d)
}

func waitMiner(ctx context.Context, delay time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(delay):
		return true
	}
}

func (run *runState) coreTasks(m *miner) []supervise.Task {
	s, n, op := run.settings, run.network, run.op
	boot := status.NewBootstrapDeposits()
	bootSigner := &relay.Signer{Chain: &m.chain.Chain, Address: m.address, Dir: m.dir}

	hk := newHealthKit(n, m.kit)
	hk.search = m.search
	return []supervise.Task{
		{Name: "kit-vote", Run: func(ctx context.Context, beat func()) error {
			return every(ctx, beat, kit.VoteEvery, func() {
				height, err := m.chain.LiveHeight()
				var vote wire.Object
				if err == nil && height > 0 {
					vote = readKitVote(height, m.chain.Read, time.Now())
				}
				_ = run.board.SetField("kit", "vote", vote)
			})
		}},
		{Name: "peer-status", Run: func(ctx context.Context, beat func()) error {
			return every(ctx, beat, time.Minute, func() {
				_ = run.board.Set("p2p", readMeshStatus("/data/mesh/status.json",
					run.localNode, time.Now()))
			})
		}},
		{Name: "hourly-health", Run: func(ctx context.Context, beat func()) error {
			opts := selftest.Options{ID: m.id, Keydir: run.keydir, StatusPath: run.path,
				HeightWait: 30 * time.Second, Deadline: hourlyHealthPeriod / 2}
			return runHourlyHealth(ctx, beat, s, n, run.nodes, run.roles, opts, run.board, run.localNode, minerLog)
		}},
		{Name: "daemon", Core: true, Watchdog: daemonWatchdog, Run: func(ctx context.Context, beat func()) error {
			var told adviceMemo
			return m.poll(ctx, beat, func() error {
				if now := time.Now(); bootstrapDue(run.registered.Load(), boot, now) {
					bootstrapRound(boot, m, op.Chain, op.Enc.Pub, bootSigner, now, minerLog)
					_ = run.board.SetField("registration", "bootstrap_deposits", boot.Status())
				}
				if s.CPUJudgeOnly() {
					m.epochTick()
					m.presence()
					return nil
				}
				err := m.passHeld(ctx, pollWait)
				if err != nil {
					fmt.Fprintln(os.Stderr, "miner pass:", err)
					told.tell(err, "Check the node and engine with "+hostcmd.Miner("selftest")+" and look for a successful "+
						"pass in "+hostcmd.Miner("status --json")+".")
				} else {
					told.tell(nil, "")
				}
				return err
			})
		}},
		{Name: "health", Run: func(ctx context.Context, beat func()) error {
			for {
				beat()
				hk.tick(run.board, time.Now(), minerLog)
				run.publishNode()
				if err := run.writeStatus(); err != nil {
					return fmt.Errorf("state document not written: %w", err)
				}
				if !waitMiner(ctx, statusEvery) {
					return nil
				}
			}
		}},
	}
}

func (run *runState) revealTask(m *miner) supervise.Task {
	return supervise.Task{Name: "reveal", Run: func(ctx context.Context, beat func()) error {
		w, err := openReveal(m.id, run.network.Relay, run.keydir, reveal.EpochBlocksDefault, false, revealPoll)
		if err != nil {
			return fmt.Errorf("reveal startup: %w", err)
		}
		defer clear(w.SK)
		w.Chain.CommitKit = m.chain.CommitKit
		w.StatePath = revealStatePath(run.path, m.id)
		w.Publish = func(v map[string]any) { _ = run.board.Set("reveal", v) }
		w.Jobs = m.settlements.walks
		return every(ctx, beat, time.Duration(revealPoll*float64(time.Second)), func() { w.Pass(time.Now()) })
	}}
}

func (run *runState) registrationTasks(m *miner, payout string) []supervise.Task {
	keydir := &run.keydir
	s, n, op := run.settings, run.network, run.op
	var tasks []supervise.Task
	if op.Owner == "" {
		r := &identity.Registrar{Chain: op.Chain, ID: op.ID, Addr: op.Address, EncPub: op.Enc.Pub, VRFPub: op.VRF.Pub,
			Payout: payout, StakeMax: s.StakeMax, StakeAuto: s.StakeAuto, AutoStake: s.AutoStake, StakeDir: *keydir,
			Role: registrationRole(s),
			Log:  os.Stderr, Accounts: &account.Client{URL: n.AccountURL},
			Attest: cardattest.Open(environment(), op.Chain, op.Address, *keydir)}
		var lastTopUp, lastShort atomic.Value
		lastShort.Store((*identity.Shortfall)(nil))
		if n.ChainID == "dendra" && r.Accounts.Configured() {
			if wait := r.RestoreAccountWait(run.path, time.Now()); wait.RetryAt != 0 {
				_ = run.board.Set("registration", wait)
			}
		}
		tasks = append(tasks, supervise.Task{Name: "registration", Run: func(ctx context.Context, beat func()) error {
			for {
				beat()
				now := time.Now()
				doc := r.Step(now, m.drain())
				run.registered.Store(doc.State == identity.Registered)
				topUp, _ := lastTopUp.Load().(string)
				short, _ := lastShort.Load().(*identity.Shortfall)
				_ = run.board.Set("registration", map[string]any{"state": doc.State, "reason": doc.Reason,
					"retry_at": doc.RetryAt, "auto_stake": topUp, "auto_stake_shortfall": short})
				if n.ChainID == "dendra" && doc.Reason == "account_daily_cap" {
					if err := run.writeStatus(); err != nil {
						fmt.Fprintf(os.Stderr, "account retry time could not be saved: %v\n", err)
					}
				}
				wait := registeredReread
				if doc.State != identity.Registered {
					wait = identity.RegisterRetry
					if doc.RetryAt > 0 {
						wait = max(time.Unix(doc.RetryAt, 0).Sub(now), time.Second)
					}
				}
				if !waitMiner(ctx, wait) {
					return nil
				}
			}
		}})
		tasks = append(tasks, cardAttestTasks(op.Owner, r, cardattest.Period)...)
		tasks = append(tasks, supervise.Task{Name: "auto-stake", Run: func(ctx context.Context, beat func()) error {
			return every(ctx, beat, identity.TopUpEvery, func() {
				if run.registered.Load() {
					st := r.TopUp()
					short := r.Shortfall
					lastTopUp.Store(st)
					lastShort.Store(short)
					_ = run.board.SetField("registration", "auto_stake", st)
					_ = run.board.SetField("registration", "auto_stake_shortfall", short)
				}
			})
		}})
	} else {
		_ = run.board.Set("registration", map[string]any{"state": identity.Registered, "reason": "owner mode", "retry_at": 0})
	}

	tasks = append(tasks, supervise.Task{Name: "models", Run: func(ctx context.Context, beat func()) error {
		d := &models.Declarer{Chain: &m.chain.Chain, ID: m.id, Wish: servedWish(s)}
		for {
			beat()
			wait := models.RetryEvery
			if run.registered.Load() {
				d.Wish = servedWishNow(s, run.roles)
				r := d.Pass(time.Now())
				_ = run.board.Set("models", r)
				wait = r.Next()
			}
			if !waitMiner(ctx, wait) {
				return nil
			}
		}
	}})
	return tasks
}

func (run *runState) reportingTasks(m *miner) []supervise.Task {
	s, n, node, local := run.settings, run.network, run.node, run.local
	var tasks []supervise.Task
	if _, _, on := telemetryTarget(n); on {
		m.engine.Telemetry = new(telemetry.Samples)
		endpoint := strings.TrimRight(m.engine.Endpoint, "/")
		pairedEngine := endpoint == "http://ollama:11434" ||
			(endpoint == "http://127.0.0.1:11434" && os.Getenv("DENDRA_INVENTORY_CLOUD_POD") == "yes")
		probe := processProbe{endpoint: m.engine.Endpoint, model: m.engine.Model,
			cardEngine: m.engine.Name == "ollama" && pairedEngine,
			source:     "miner_settings", version: m.kit, samples: m.engine.Telemetry, chainRPC: node, chainID: n.ChainID,
			healthFile: hourlyHealthPath(run.path)}
		tasks = append(tasks, telemetryTask(n, run.keydir, telemetry.Miner, operatorProof(&m.chain.Chain, m.address,
			run.keydir), probe.collect, minerLog))
		if run.localNode && hasLocalTelemetryNode(local, n.Node) && os.Getenv("DENDRA_TELEMETRY_MACHINE_DIR") != "" {
			tasks = append(tasks, supervise.Task{Name: "node-enrollment", Run: func(ctx context.Context, beat func()) error {
				beat()
				enrollLocalObserver(ctx, n, run.keydir, operatorProof(&m.chain.Chain, m.address, run.keydir))
				return nil
			}})
		}
	}

	tasks = append(tasks, supervise.Task{Name: "capacity", Run: func(ctx context.Context, beat func()) error {
		d, err := capacityDeps(run.keydir, "")
		if err != nil {
			return fmt.Errorf("capacity startup: %w", err)
		}
		if _, target, on := telemetryTarget(n); on {
			post := d.Post
			d.Post = func(_ string, body []byte, headers map[string]string) (int, string, string) {
				return post(target+telemetry.CapacityPath, body, headers)
			}
		}

		snd := &capacity.Sender{Asked: m.id, Keydir: run.keydir, Status: env(capacity.StatusFileEnv,
			capacity.StatusFileDefault),
			Env: environment(), Deps: d, Log: minerLog}
		delay := time.Duration(0)
		for {
			beat()
			if !waitMiner(ctx, delay) {
				return nil
			}
			if scope, _, on := telemetryTarget(n); on {
				snd.Keydir = run.inventory
				snd.Asked = capacity.Identity(run.keydir, m.id)
				if err := refreshCapacity(scope, run.inventory, s.Models[0]); err != nil {
					_ = run.board.Set("capacity", map[string]any{"outcome": "inventory-write-failed", "at": time.Now().Unix()})
					delay = time.Minute
					continue
				}
			}
			var res capacity.Result
			res, delay = snd.Round()
			_ = run.board.Set("capacity", map[string]any(res))
		}
	}})

	tasks = append(tasks, supervise.Task{Name: "hardware", Run: func(ctx context.Context, beat func()) error {
		env := environment()
		env["DENDRA_NODE_ENABLED"] = strconv.FormatBool(run.localNode)
		snd := hwsend.Open(m.id, run.keydir, &m.chain.Chain, m.address, env, minerLog)
		if n.ChainID == "dendra" && !s.CPUJudgeOnly() {
			snd.Deps.WorkPolicy = func() (string, string) { return models.ProcessGate().WorkReport(m.model) }
		}
		delay := time.Duration(0)
		for {
			beat()
			if !waitMiner(ctx, delay) {
				return nil
			}
			var res hwsend.Result
			res, delay = snd.Round()
			_ = run.board.Set("hardware", map[string]any(res))
		}
	}})
	return tasks
}

func (run *runState) judgeWorkers(m *miner) []supervise.Task {
	s, n := run.settings, run.network
	var tasks []supervise.Task
	recordPath := judgerole.RecordPath(run.path, m.id)
	judge := &judgeseat.Judge{}
	judgeMemory := &judgeseat.Memory{}
	if s.Judge != "off" {
		judgeMemoryChannel = judgeMemory
	}
	read := presence.Reader(cliChain{&m.chain.Chain})
	note := noteInto(run.board)
	open := func(role bool) judgeParts {
		seat, watcher := openJudgeSeat(judgeSeatOptions{id: m.id, dir: run.keydir, relay: n.Relay, chain: &m.chain.Chain,
			role:  role,
			epoch: &presence.Epoch{Run: read, Note: note, Log: minerLog}, cli: &presence.KitCLI{Run: runAnswer, Note: note,
				Log: minerLog},
			memory: judgeMemory, judge: judge, note: note, log: minerLog})
		seat.HoldConfirmed = func(ticket string, height uint64) {
			_ = run.board.SetField("judge", "update_hold", map[string]any{"ticket": ticket, "height": height})
		}
		withdraw := judgeWithdrawal{dir: os.TempDir(), read: func(id string) bool {
			state, _, _ := judgeseat.ReadDeclaration(runAnswer, &presence.KitCLI{Run: runAnswer}, m.chain.NodeFlags(), id)
			return state == judgeseat.Declared || state == judgeseat.NotDeclared
		}}
		p := judgeParts{start: seat.Start, pass: func(now time.Time, registered, roleOn bool) {
			if seat.Role != roleOn {
				seat.Role = roleOn
				seat.Seat.Wake()
			}
			if withdraw.turn(m.id, registered, &m.chain.Chain) {
				return
			}
			seat.Pass(now, registered)
		}}
		if watcher != nil {
			p.watch = watcher.Run
			if s.CPUJudgeOnly() {
				m.prover.Probe = judgeseat.Gated(m.prover.Probe, watcher.LoadGate)
			}
		}
		return p
	}
	if s.CPUJudgeOnly() {
		parts := open(true)
		open = func(bool) judgeParts { return parts }
	}
	runJudge := func(ctx context.Context, beat func()) error {
		w, err := openJudge(m.id, n.Relay, run.keydir, judgeOptions{"", 0, deployedRevealGrace, 600, judgeDuration(60),
			judgeDuration(0), deployedAdjudicate})
		if err != nil {
			return fmt.Errorf("judge startup: %w", err)
		}
		defer w.close()
		w.chain.CommitKit = m.chain.CommitKit
		w.walks = m.settlements.walks
		judge.Started(w.model)
		defer judge.Stopped()
		defer startJudgeTelemetry(ctx, n, w, minerLog)()
		w.waitForModel(s.JudgeEngine, func() bool { return ctx.Err() == nil }, time.Sleep, minerLog)
		var told adviceMemo
		for {
			beat()
			if err := w.pass(); err != nil {
				fmt.Fprintln(os.Stderr, "judge pass:", err)
				told.tell(err, "Check the judge engine, role and memory with "+hostcmd.Miner("selftest --only C10,C11,C12")+".")
			} else {
				told.tell(nil, "")
			}
			if !waitMiner(ctx, judgeDuration(4)) {
				return nil
			}
		}
	}
	switch s.Judge {
	case "on", "off":
		run.roles.decide(judgerole.Role(s.Judge))
		_ = run.board.Set("judge", judgeBlock(s.Judge, judgerole.Role(s.Judge), ""))
		if err := judgerole.WriteRecord(recordPath, judgerole.Role(s.Judge), time.Now()); err != nil {
			fmt.Fprintln(os.Stderr, "judge role record not written:", err)
		}
	default:
		rdr := &judgerole.Reader{Root: "/", Getenv: os.Getenv, RecordPath: recordPath,
			Engine: func() (bool, string) { return judgerole.EngineAnswers(s.JudgeEngine) }}
		tasks = append(tasks, supervise.Task{Name: "judge-role", Run: (&judgeRoleTask{read: rdr.Read, gate: run.roles,
			every: judgeRoleReread, log: minerLog,
			record:  func(r judgerole.Role) error { return judgerole.WriteRecord(recordPath, r, time.Now()) },
			publish: func(role judgerole.Role, why string) { _ = run.board.Set("judge", judgeBlock(s.Judge, role, why)) }}).run})
	}
	tasks = append(tasks, judgeTasks(judgeTaskOptions{gate: run.roles, auto: s.Judge == "auto", open: open,
		runJudge:   runJudge,
		registered: run.registered.Load})...)
	return tasks
}

var appPublicDir = "/run/dendra-app"

func diskBudget() json.RawMessage {
	free, freeErr := strconv.ParseUint(os.Getenv("DENDRA_NODE_DISK_FREE_GIB"), 10, 64)
	need, needErr := strconv.ParseUint(os.Getenv("DENDRA_NODE_DISK_NEED_GIB"), 10, 64)
	if freeErr == nil && needErr == nil && free < need {
		message := fmt.Sprintf("At installation, the full node on g0 was left off: %d GiB free, %d GiB needed. Free space on the node's disk and run the installer again with %s. Mining uses the project's public RPC.", free, need, hostcmd.Reinstall("--yes"))
		budget, _ := json.Marshal(map[string]any{"free_gib": free, "needed_gib": need, "message": message})
		return budget
	}
	if os.Getenv("DENDRA_NODE_WHY") == "disk" && (freeErr != nil || needErr != nil || need == 0) {
		available, required := "free space unavailable", "required space unavailable"
		if freeErr == nil {
			available = fmt.Sprintf("%d GiB free", free)
		}
		if needErr == nil && need > 0 {
			required = fmt.Sprintf("%d GiB needed", need)
		}
		message := fmt.Sprintf("At installation, the disk check kept the full node on g0 off: %s, %s. Run %s to check the space again.", available, required, hostcmd.Reinstall(""))
		budget, _ := json.Marshal(map[string]string{"message": message})
		return budget
	}
	return nil
}

// The last report can predate the update that hid the webhook address.
func readMinerStatus(path string) (*status.Document, error) {
	d, err := status.Read(path)
	if err != nil {
		return nil, err
	}
	if raw, ok := d.Blocks["settings"]; ok {
		var settings []config.Setting
		if json.Unmarshal(raw, &settings) == nil {
			for k := range settings {
				settings[k].HideAlertURL()
			}
			d.Blocks["settings"], _ = json.Marshal(settings)
		} else {
			d.Blocks["settings"], _ = json.Marshal(status.Unread{Unread: "settings unavailable"})
		}
	}
	return d, nil
}

func cardMemoryNotice() hwsend.MemoryResult {
	dir := os.Getenv("DENDRA_MEMTEST_DIR")
	if dir == "" {
		dir = filepath.Join(env(hwsend.DetailDirEnv, hwsend.DetailDirDefault), "memory")
	}
	return hwsend.MemoryNotice(dir, kit.Version(env("DENDRA_KIT_VERSION_FILE", kit.VersionFile)), time.Now())
}

func statusCLI(args []string) int {
	flags := flag.NewFlagSet("dendra-miner status", flag.ContinueOnError)
	path := flags.String("file", status.DefaultPath, "state document")
	asJSON := flags.Bool("json", false, "print the state document")
	health := flags.Bool("health", false, "exit 0 when the miner is healthy, 1 when not")
	hourly := flags.Bool("hourly", false, "print the last hourly health report")
	if err := flags.Parse(args); err != nil || flags.NArg() != 0 || (*asJSON && *health) || (*hourly && (*asJSON || *health)) {
		fmt.Fprintln(os.Stderr, "status accepts one of --json, --health or --hourly. Remove extra options and run "+hostcmd.Miner("status --health"))
		return exitRefused
	}
	if *hourly {
		raw, err := os.ReadFile(hourlyHealthPath(*path))
		if err != nil {
			// Stay silent until a report exists for the host reader.
			if !os.IsNotExist(err) {
				fmt.Fprintln(os.Stderr, "hourly health report unreadable:", err)
				fmt.Fprintln(os.Stderr, "The report exists but could not be read. Check the miner state volume, then run "+hostcmd.Miner("status --hourly")+" again after the next report.")
			}
			return exitUnproven
		}
		fmt.Println(workmodel.Display(string(raw)))
		return exitStopped
	}
	if !*asJSON && !*health {
		if _, err := os.Stat(appPublicDir); err == nil {
			fmt.Println("Project notice:", status.Notice(appPublicDir))
			fmt.Println("Kit updates:", kitUpdateLine(appPublicDir, time.Now()))
		}
		if raw, err := os.ReadFile(filepath.Join(appPublicDir, "url")); err == nil {
			fmt.Printf("Miner app: %s\n", strings.TrimSpace(string(raw)))
		}
	}
	d, err := readMinerStatus(*path)
	if *health {
		if err == nil {
			err = status.Healthy(d, time.Now())
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, "unhealthy:", err)
			fmt.Fprintf(os.Stderr, "The miner needs a running core task and a report within %s of this clock. Check the service and clock with date -u, then run "+hostcmd.Miner("status --health")+" again.\n", status.MaxAge)
			return exitFailed
		}
		return exitStopped
	}
	delivery := telemetry.ReadDelivery(env("DENDRA_TELEMETRY_STATUS_DIR", os.Getenv("DENDRA_TELEMETRY_MACHINE_DIR")))
	observations := map[string]json.RawMessage{}
	if path := os.Getenv("DENDRA_NODE_PROGRESS"); path != "" {
		observations["local_node_sync"], _ = json.Marshal(telemetry.ReadNodeProgress(path, time.Now()))
	} else if why := os.Getenv("DENDRA_NODE_WHY"); why != "" {
		observations["local_node_sync"], _ = json.Marshal(map[string]string{"node_why": telemetry.NodeReason(why)})
	}
	if notice := cardMemoryNotice(); notice.Message != "" {
		observations["card_memory"], _ = json.Marshal(notice)
	}
	if card := os.Getenv("DENDRA_CARD_LABEL"); card != "" {
		observations["card"], _ = json.Marshal(map[string]string{"label": card})
	}
	if budget := diskBudget(); budget != nil {
		observations["local_node_budget"] = budget
	}
	if len(delivery) > 0 {
		observations["telemetry"], _ = json.Marshal(delivery)
	}
	pod := os.Getenv("DENDRA_INVENTORY_CLOUD_POD") == "yes"
	if pod {
		for block, file := range map[string]string{"capacity": env(capacity.StatusFileEnv, capacity.StatusFileDefault), "hardware": env(hwsend.StatusFileEnv, hwsend.StatusFileDefault)} {
			if b, readErr := os.ReadFile(file); readErr == nil && json.Valid(b) {
				observations[block] = b
			}
		}
	}
	if len(observations) > 0 {
		if d == nil {
			d = &status.Document{Schema: status.Schema}
		}
		if d.Blocks == nil {
			d.Blocks = map[string]json.RawMessage{}
		}
		for name, block := range observations {
			d.Blocks[name] = block
		}
		if pod {
			err = nil
		}
	}
	if err != nil {
		unread := map[string]any{"schema": status.Schema, "unread": err.Error()}
		if len(observations) > 0 {
			unread["blocks"] = observations
		}
		b, _ := json.Marshal(unread)
		if *asJSON {
			fmt.Println(string(b))
		} else {
			fmt.Println(workmodel.Display(string(b)))
		}
		if !*asJSON {
			fmt.Fprintln(os.Stderr, "The miner status could not be read. Startup may still be in progress. Run "+hostcmd.Miner("status --health")+" and check that it exits successfully.")
		}
		return exitUnproven
	}
	if !*asJSON {
		line, _, _ := kit.VoteNotice(docBlock(d, "kit"), time.Now())
		fmt.Println(line)
	}
	b, _ := json.MarshalIndent(d, "", "  ")
	if *asJSON {
		fmt.Println(string(b))
	} else {
		fmt.Println(workmodel.Display(string(b)))
	}
	return exitStopped
}

func noteInto(b *status.Board) func(string, map[string]any) {
	return func(name string, v map[string]any) {
		if name == "presence" {
			_ = b.Set("presence", v)
			return
		}
		_ = b.SetField(noteBlock(name), name, v)
	}
}

func noteBlock(name string) string {
	if strings.HasPrefix(name, "judge_") {
		return "judge"
	}
	return "presence"
}

// Bootstrap deposits require a registered, funded identity.
func bootstrapDue(registered bool, b *status.BootstrapDeposits, now time.Time) bool {
	return registered && b.Due(now)
}

// bootstrapRound checks the anchored key before deposit and signs the admission challenge separately.
func bootstrapRound(b *status.BootstrapDeposits, m *miner, c *chaincli.Chain, pub string, s *relay.Signer, now time.Time, log func(string)) {
	pending := b.Pending()
	if slices.Contains(pending, "pub") {
		if enc, _ := identity.CheckEncKey(identity.Registry(c, m.id), m.id, pub, "", "", nil); enc == identity.EncMismatch {
			log(fmt.Sprintf("[daemon] the encryption pubkey is not deposited at the relay for %s: it differs from the one anchored on chain (the mismatch notice says how to fix it).", m.id))
			_ = b.Record("pub", "skipped")
		} else {
			got := m.relayClient().PutStatus("pub", m.id, wire.Object{"pub": pub}, m.kit, s)
			_ = b.Record("pub", got)
			if got == relay.Stored || got == relay.Exists {
				log(fmt.Sprintf("[daemon] encryption pubkey published to the relay for %s", m.id))
			} else {
				log(fmt.Sprintf("[daemon] the relay refused the pubkey deposit for %s. Mining is not blocked -- the key anchored on chain is what peers use -- but the relay copy is missing until a retry is accepted.", m.id))
			}
		}
	}
	if slices.Contains(pending, "attest") {
		got, err := attestExecutable(m, s)
		_ = b.Record("attest", got)
		if err != nil {
			log(fmt.Sprintf("[daemon] executable attestation for %s: %v", m.id, err))
		} else {
			log(fmt.Sprintf("[daemon] relay verified the executable measurement for %s", m.id))
		}
	}
	b.CloseRound(now)
	if !b.Complete() {
		log(fmt.Sprintf("[daemon] bootstrap deposits still refused (%s): tried again until the relay accepts them.", strings.Join(b.Pending(), ", ")))
	}
}

func attestExecutable(m *miner, s *relay.Signer) (string, error) {
	client := m.relayClient()
	challenge := client.GetKind("admission", m.id)
	session := wire.Text(challenge["session"])
	nonce, err := hex.DecodeString(session)
	if err != nil || len(nonce) != 32 {
		return relay.Refused, fmt.Errorf("the relay did not return a valid session challenge")
	}
	hash, err := confine.ExecutableSHA256()
	if err != nil {
		return relay.Refused, err
	}
	body := wire.Object{"session": session, "sha256": hash}
	if client.PutStatus("admission", m.id, body, m.kit, s) != relay.Stored {
		return relay.Refused, fmt.Errorf("the relay did not accept the signed measurement")
	}
	return relay.Stored, nil
}

func registrationRole(s *config.Settings) string {
	if s.CPUJudgeOnly() {
		return identity.RoleJudge
	}
	if s.Judge == "on" {
		return identity.RoleBoth
	}
	return identity.RoleMiner
}

// ownerStakeCap applies the configured limit to an owner's registration.
func ownerStakeCap(s *config.Settings) uint64 {
	if s.StakeAuto {
		return math.MaxUint64
	}
	return s.StakeMax
}
