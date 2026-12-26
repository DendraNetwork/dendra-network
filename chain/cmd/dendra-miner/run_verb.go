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

// Exit codes of the verbs: three answers, never two (G73 section 1.2).
const (
	exitStopped  = 0 // stopped on request, or the check passed
	exitFailed   = 1 // a failure while running, or the check failed
	exitRefused  = 2 // refused at startup: a setting, a key, an identity
	exitUnproven = 3 // not measured, or not ported yet
)

// daemonWatchdog bounds the age of the daemon's last beat. One pass may hold an inference (OLLAMA_TIMEOUT,
// 600 s by default), an embedding split (120 s per call) and three anchoring attempts (each up to 24 reads
// of 2 s): 45 minutes is above any pass the daemon can make, and below a day of silence.
const daemonWatchdog = 45 * time.Minute

// statusEvery is how often the health task rewrites the state document; status.MaxAge is three of them.
const statusEvery = 30 * time.Second

// seatEvery is the turn of the judge's seat: miner.py::main runs JudgeSeat.turn once per loop pass,
// and the seat keeps its own clocks for the declaration and the epoch (internal/judgeseat/task.go).
const seatEvery = 10 * time.Second

// registeredReread is how often a registered miner reads its registry record again
// (miner.py::main rereads it every 1800 s, check_operator and check_enc_key).
const registeredReread = 1800 * time.Second

// The deployed values of what the settings file has no key for, read from the launcher by
// miner_equivalence/defaults_bench.py, which fails when one of them changes without its named difference.
const (
	// deployedEmbedMode is docker-compose.yml's DENDRA_EMBED_MODE; both readers fall back to "hash".
	deployedEmbedMode = "backend"
	// deployedEmbedModel is docker-compose.yml's DENDRA_EMBED_API_MODEL.
	deployedEmbedModel = "nomic-embed-text"
	// deployedRevealGrace is entrypoint-services.sh's --reveal-grace; both judge CLIs default to 5.
	deployedRevealGrace = 2
	// deployedAdjudicate is entrypoint-services.sh's --adjudicate, passed without a variable.
	deployedAdjudicate = true
	// revealPoll is reveal_worker.py's --poll default, which the launcher does not set.
	revealPoll = 4.0
)

// legacyEnv is how the settings reach the readers that still read the environment. Each port step moves
// one reader to the settings and removes its line here; the children never see these names (chaincli
// builds their environment from a closed list).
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
	// The hardware registry of the signed network file (hw_report_url, G107, R194), read by the hardware task.
	env[config.HWReportURLEnv] = n.HWReportURL
	// The minimum gas price of the signed network file (min_gas_price, G51), read by the daemon's paying
	// transactions (chaincli.GasPrice): the same variable config.NetworkEnv sets for the other verbs. None declared
	// sets none, which chaincli.GasPrice refuses outside the running testnet.
	if n.MinGasPrice != "" {
		env[chaincli.GasPriceEnv] = n.MinGasPrice
	}
	if len(s.Models) > 0 {
		env["OLLAMA_MODEL"] = s.Models[0]
		env["DENDRA_MODEL_ID"] = s.Models[0]
	}
	// judge=auto names the judge's engine too: the role is read after the process started, and the readers that
	// build their view of the engines once (models.ProcessGate) must find it when the role comes out on.
	if s.Judge != "off" {
		env["DENDRA_JUDGE_ENDPOINT"] = s.JudgeEngine
	}
	return env
}

// effectiveUID is the user `run` runs as; a variable so that a test can play root.
var effectiveUID = os.Geteuid

// rootRefusal is the refusal of a verb that opens the keys (`keys`, `judge`, `reveal`) when it runs as root, like
// `run` (G76 audit B2, kit-tls-s4); the second result is false when the user may go on.
func rootRefusal(verb string) (int, bool) {
	if effectiveUID() != 0 {
		return 0, false
	}
	fmt.Fprintf(os.Stderr, "%s refused: user: dendra-miner %s does not run as root (uid 0); run it as the image's user 65532\n", verb, verb)
	return exitRefused, true
}

var localNodeStatus = chaincli.LocalStatus

func minerNodes(remote, local, chainID string, log func(string)) *chaincli.NodeChoice {
	if local == "" {
		return nil
	}
	return &chaincli.NodeChoice{Local: local, Remote: remote, ChainID: chainID, Status: localNodeStatus, Log: log}
}

// healthKit is the health task's reading of the network-info file the network declares (config_url): every
// kit.CheckEvery (miner.py::kit_status), the kit block of the state document, with the floor it holds this
// kit to (kit.Floor) and the banner of a kit behind, and the kit floor the answer digest follows
// (judge_hardening.go::judgeFloorNote). A network that declares a config_url arms that floor at once:
// until a first reading reaches the file, it is unread. A reading that did not reach a network-info file is retried
// after healthKitRetry, not after the hour: the juror abstains on every unbound reveal while the floor is unread.
type healthKit struct {
	url   string
	mine  *uint64
	fetch func(string) (string, error)
	next  time.Time

	search *webSearch // hears the text of each reading (search_network.go)
}

// healthKitRetry is the delay before a failed reading of the network-info file is made again (a chosen bound, not a
// measured one: a minute keeps an unread floor short without a tight loop on a server that is down).
const healthKitRetry = time.Minute

func newHealthKit(n *config.Network, mine *uint64) *healthKit {
	if n.ConfigURL != "" {
		judgeFloorArm()
	}
	return &healthKit{url: n.ConfigURL, mine: mine, fetch: kit.Fetch}
}

// read fetches the file, and lets the search hear what it says.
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

// servedWish is what the miner runs, which its declaration lists of what the registry accepts: the
// settings' work models, the embedder the kit computes with, and the judge when the role is on (judge=auto
// declares none until its role is read on, and keeps what the chain lists while it is unread: servedWishNow).
func servedWish(s *config.Settings) models.Wish { return servedWishFor(s, s.Judge == "on") }

// servedWishFor is servedWish for a judge role that may be read after the settings: judgeOn is the role now.
func servedWishFor(s *config.Settings, judgeOn bool) models.Wish {
	wish := models.Wish{Embedder: deployedEmbedModel, Judge: judgeOn}
	if !s.CPUJudgeOnly() {
		wish.Work = append([]string{}, s.Models...)
	}
	return wish
}

// servedWishNow is what the miner declares at this pass of the models: the judge when the setting is on, or when
// judge=auto has read its role on; none when that role is read off; and while it is unread, the judges the chain
// lists already, kept as they are (models.Wish.JudgeUnread), so that an unread role withdraws nothing.
func servedWishNow(s *config.Settings, roles *roleGate) models.Wish {
	role := roles.current()
	w := servedWishFor(s, s.Judge == "on" || role == judgerole.On)
	w.JudgeUnread = s.Judge == "auto" && role == judgerole.Unread
	return w
}

// serveGuard is the serve guard of the startup (serve_guard.py, run by entrypoint-services.sh before the
// daemon): the served model must sit on a GPU. A variable so the startup refusals can be tested without an
// engine.
var serveGuard = func(g selftest.Guard) int { return g.Decide(os.Stdout, nil) }

// pinnedChain is the chain id transactions are signed for: the network file names it, the node only
// confirms it (chaincli.PinChainID), read before any key is opened.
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

// every runs pass at once, then every period, until ctx is done; beat marks the task alive.
// revealStatePath is the reveal state of one identity, in the directory of the state document.
func revealStatePath(statusPath, id string) string {
	return filepath.Join(filepath.Dir(statusPath), "reveal-"+id+".json")
}

func every(ctx context.Context, beat func(), period time.Duration, pass func()) error {
	for {
		beat()
		pass()
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(period):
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

// adviceMemo says a piece of advice once for each standing cause. The loops that retry every few seconds
// print their error each time, as they always did, and the advice only when the error is a new one.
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
			fmt.Fprintln(os.Stderr, "Invalid run options. Use named options only. Check "+hostcmd.Stopped("run --help")+" for the accepted names.")
		}
		return exitRefused
	}
	refuse := func(why string, err error) int {
		fmt.Fprintf(os.Stderr, "run refused: %s: %v\n", why, err)
		fmt.Fprintln(os.Stderr, startupHelp(why))
		return exitRefused
	}
	// G76 (audit B2): the daemon holds the keys; it never runs as root, whatever the compose file or the
	// `docker run --user` says. The image runs as 65532 (docker/Dockerfile.miner-go, USER nonroot).
	if effectiveUID() == 0 {
		return refuse("user", errors.New(hostcmd.Miner("run")+" does not run as root (uid 0); run it as the image's user 65532"))
	}
	s, err := config.Load(*conf)
	if err != nil {
		return refuse("settings", err)
	}
	n, err := config.LoadNetwork(*networks, s.Network)
	if err != nil {
		return refuse("network", err)
	}
	if len(s.Models) == 0 && n.ChainID == "dendra" {
		// Keep the unresolved setting visible to the work gate while the judge runs.
		s.Models = []string{"auto"}
	}
	if len(s.Models) == 0 {
		return refuse("models", errors.New("models=auto is not read yet; name the served model ids, as the registry knows them ("+hostcmd.StoppedDendrad("query modelregistry current-models")+")"))
	}
	if *given != "" && !safeKey.MatchString(*given) {
		return refuse("identity", errors.New("--id is not a key name (value hidden)"))
	}
	for k, v := range legacyEnv(s, n) {
		if err := os.Setenv(k, v); err != nil {
			return refuse("environment", err)
		}
	}
	if _, ok := os.LookupEnv("DENDRA_KEYRING_DIR"); !ok {
		_ = os.Setenv("DENDRA_KEYRING_DIR", filepath.Join(*keydir, "cosmos"))
	}
	memory := identity.MigrateResolvedIdentity(*keydir)
	if name, _ := identity.Resume(memory, *given); name == "" {
		return refuse("identity", errors.New("no key name given (--id) and no identity resolved in "+*keydir))
	}

	if err := os.MkdirAll(*keydir, 0700); err != nil {
		return refuse("key directory", err)
	}
	service, err := beginMinerRun(*keydir)
	if err != nil {
		return refuse("key directory", err)
	}
	defer service.release()
	liveCapacityDir := env("DENDRA_LIVE_CAPACITY_DIR", *keydir)
	if scope, _, on := telemetryTarget(n); on {
		if err := refreshCapacity(scope, liveCapacityDir, s.Models[0]); err != nil {
			fmt.Fprintln(os.Stderr, "initial capacity inventory could not be written")
		}
	}

	// The confinement comes before any secret is read (modea/confine.py::apply_process_confinement at the
	// daemon's start), and the serve guard before any key is created: a machine whose model runs on the
	// CPU must not create an identity it cannot mine with.
	confinement := confine.Apply(confine.MlockallRequested(os.Getenv))
	if *conf == config.DefaultPath && *networks == config.NetworkDir {
		if err := relay.ConfigureToken(relay.TokenFile, n.Relay); err != nil {
			return refuse("relay token", err)
		}
	}
	guard := selftest.Guard{Backend: "ollama", Endpoint: s.Engine, Model: s.Models[0], JudgeOn: s.Judge == "on", Wait: selftest.GuardWait}
	if s.CPUJudgeOnly() {
		guard.JudgeModel = judgerole.DefaultModel
	}
	if n.ChainID == "dendra" && !s.CPUJudgeOnly() && !models.ProcessGate().CardVerdict(models.RoleWork, s.Models[0], s.Models[0]).Serve {
		models.ProcessGate().DeferredPlacement = func() bool { return serveGuard(guard) == selftest.GuardOK }
	} else {
		switch serveGuard(guard) {
		case selftest.GuardOK:
		case selftest.GuardRefused:
			return refuse("serve guard", errors.New("the served model runs on the CPU"))
		default:
			fmt.Fprintln(os.Stderr, "run not measured: the serve guard could not place the served model")
			fmt.Fprintln(os.Stderr, startupHelp("serve guard"))
			return exitUnproven
		}
	}

	node, local := s.Nodes(n)
	nodes := minerNodes(node, local, n.ChainID, func(l string) { fmt.Println(l) })
	chaincli.Choose(nodes)
	defer chaincli.Choose(nil)
	chainID, err := pinnedChain(n.ChainID, node)
	if err != nil {
		return refuse("chain", err)
	}
	op, err := identity.Open(identity.Options{KeyDir: *keydir, KeyringDir: os.Getenv("DENDRA_KEYRING_DIR"), Given: *given,
		Owner: s.Owner, Node: node, ChainID: chainID, Log: os.Stderr})
	if err != nil {
		var r *identity.Refusal
		if errors.As(err, &r) {
			return refuse("identity ("+r.Kind+")", r.Err)
		}
		return refuse("identity", err)
	}
	defer op.Clear()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	board := status.NewBoard()
	if n.ChainID == "dendra" && !s.CPUJudgeOnly() {
		if why := models.ProcessGate().CardVerdict(models.RoleWork, s.Models[0], s.Models[0]).Why(); why != "" {
			_ = board.SetField("work_model", "message", why)
			fmt.Fprintln(os.Stderr, why)
		}
	}
	_ = board.Set("settings", s.Effective())
	_ = board.Set("identity", map[string]any{"id": op.ID, "address": op.Address, "owner": op.Owner, "network_node": node})
	publishNode := func() {
		active := node
		if nodes != nil {
			active = nodes.Node()
		}
		_ = board.SetField("identity", "active_node", active)
	}
	// The owner mode waits for the owner's registration before it mines (miner.py::owner_wait).
	var registered atomic.Bool
	payout := payoutOf(s.Wallet, op.Owner, os.Stderr)
	if op.Owner != "" {
		w := &identity.OwnerWait{Role: registrationRole(s), Chain: op.Chain, KeyDir: *keydir, ID: op.ID, Addr: op.Address, Owner: op.Owner, PayoutNamed: s.Wallet != "",
			EncPub: op.Enc.Pub, VRFPub: op.VRF.Pub, Payout: payout, StakeMax: ownerStakeCap(s), Log: os.Stderr}
		for {
			ok, reg, _ := w.Pass(time.Now())
			if ok {
				registered.Store(true)
				break
			}
			state := map[string]string{identity.RegistryPresent: "mismatch", identity.RegistryAbsent: "pending", identity.RegistryUnread: "unread"}[reg.State]
			_ = board.Set("registration", map[string]any{"state": state, "owner_wait": true})
			publishNode()
			doc, e := board.Document(nil, time.Now())
			if e == nil {
				e = status.Write(*statusPath, doc)
			}
			if e != nil {
				fmt.Fprintln(os.Stderr, "owner status not written:", e)
			}
			select {
			case <-ctx.Done():
				return exitStopped
			case <-time.After(identity.OwnerPoll):
			}
		}
	}

	m, err := openMinerForRole(op.ID, n.Relay, *keydir, "ollama", s.CPUJudgeOnly())
	if err != nil {
		return refuse("identity", err)
	}
	defer clear(m.sk)
	defer clear(m.vsk)

	// The notes of the seat and of the epoch reading are fields of a block: the judge's (judge_memory,
	// judge_declaration, as miner.py::_status_note writes them) or the presence's (chain_epoch,
	// kit_cli, predates_plan).
	note := noteInto(board)
	m.prover = m.newProver(note)
	m.prover.Accepted = board.NotePresenceProof
	m.prover.ReportStoredProof()
	if n.ChainID == "dendra" && !s.CPUJudgeOnly() {
		m.cardNote = func(reason string) { _ = board.SetField("work_model", "message", reason) }
	}
	log := func(line string) { fmt.Println(line) }
	m.restoreEpoch(filepath.Dir(*statusPath), chainID)
	presence.RestoreCommitEpoch(filepath.Dir(*statusPath), chainID, log)
	commitKit := func() ([]string, error) {
		flags, ready := presence.CommitKitReading(m.kit)
		if !ready {
			return nil, errCommitEpochUnread
		}
		return flags, nil
	}
	m.chain.CommitKit = commitKit
	_ = board.Set("kit", map[string]any{"version": m.kit})
	_ = board.Set("confinement", confinement)
	judgeNote := map[string]any{"setting": s.Judge}
	if s.Judge == "auto" {
		judgeNote["unread"] = "the miner is waiting for the judge role before declaring a seat or starting the judge"
	}
	_ = board.Set("judge", judgeNote)
	// A journal the daemon cannot read or write is jobs.journal_error until a read or a write of the same
	// kind succeeds (miner.py::_clear_journal_error); C9 of the self-test reads it.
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
			_ = board.SetField("jobs", selftest.JournalErrorKey, map[string]any{"at": time.Now().Unix(), "path": e.Path, "kind": e.Kind, "why": string(why)})
			return
		}
		if journalHeld == kind {
			journalHeld = ""
			_ = board.SetField("jobs", selftest.JournalErrorKey, nil)
		}
	}
	boot := status.NewBootstrapDeposits()
	bootSigner := &relay.Signer{Chain: &m.chain.Chain, Address: m.address, Dir: m.dir}

	hk := newHealthKit(n, m.kit)
	hk.search = m.search
	roles := newRoleGate()
	sup := supervise.New()
	// A daily account refusal must reach the same state file as the periodic heartbeat
	// before the registration task sleeps. Serialize both snapshots and their writes.
	var statusMu sync.Mutex
	writeStatus := func() error {
		statusMu.Lock()
		defer statusMu.Unlock()
		d, err := board.Document(sup.States(), time.Now())
		if err != nil {
			return err
		}
		return status.Write(*statusPath, d)
	}
	ownsLocalNode := local != "" && s.Slot == 0
	tasks := []supervise.Task{
		{Name: "peer-status", Run: func(ctx context.Context, beat func()) error {
			return every(ctx, beat, time.Minute, func() { _ = board.Set("p2p", readMeshStatus("/data/mesh/status.json", ownsLocalNode, time.Now())) })
		}},
		{Name: "hourly-health", Run: func(ctx context.Context, beat func()) error {
			opts := selftest.Options{ID: m.id, Keydir: *keydir, StatusPath: *statusPath,
				HeightWait: 30 * time.Second, Deadline: hourlyHealthPeriod / 2}
			return runHourlyHealth(ctx, beat, s, n, nodes, roles, opts, board, ownsLocalNode, log)
		}},
		{Name: "daemon", Core: true, Watchdog: daemonWatchdog, Run: func(ctx context.Context, beat func()) error {
			var told adviceMemo
			return m.poll(ctx, beat, func() error {
				// The bootstrap deposits wait for the registration (miner.py::_bootstrap_deposits).
				if now := time.Now(); bootstrapDue(registered.Load(), boot, now) {
					bootstrapRound(boot, m, op.Chain, op.Enc.Pub, bootSigner, now, log)
					_ = board.SetField("registration", "bootstrap_deposits", boot.Status())
				}
				if s.CPUJudgeOnly() {
					m.epochTick()
					m.presence()
					return nil
				}
				err := m.passHeld(ctx, pollWait)
				if err != nil {
					fmt.Fprintln(os.Stderr, "miner pass:", err)
					told.tell(err, "Check the node and engine with "+hostcmd.Miner("selftest")+" and look for a successful pass in "+hostcmd.Miner("status --json")+".")
				} else {
					told.tell(nil, "")
				}
				return err
			})
		}},
		{Name: "health", Run: func(ctx context.Context, beat func()) error {
			for {
				beat()
				hk.tick(board, time.Now(), log)
				publishNode()
				if err := writeStatus(); err != nil {
					return fmt.Errorf("state document not written: %w", err)
				}
				select {
				case <-ctx.Done():
					return nil
				case <-time.After(statusEvery):
				}
			}
		}},
	}
	tasks = append(tasks, m.searchTasks()...)
	// Share the job listing between settlement, the judge and the reveal worker.
	walks := &jobwalk.Shared{Fresh: jobwalk.FreshDefault}
	m.settlements.walks = walks
	if m.mainnetWork {
		tasks = append(tasks, settlementTask(m))
	}
	// The reveal is owed for every job the miner served: entrypoint-services.sh starts reveal_worker.py by
	// default (DENDRA_MINER_REVEAL=1), with its default poll and epoch, and so does `run`.
	tasks = append(tasks, supervise.Task{Name: "reveal", Run: func(ctx context.Context, beat func()) error {
		w, err := openReveal(m.id, n.Relay, *keydir, reveal.EpochBlocksDefault, false, revealPoll)
		if err != nil {
			return fmt.Errorf("reveal startup: %w", err)
		}
		defer clear(w.SK)
		w.Chain.CommitKit = commitKit
		// G127: the reveal state lives beside the state document, in the data volume, so that a restart
		// between a dispute and its reveal neither seals a juror twice nor loses an epoch's marker; each round
		// is the reveal block of `status --json`.
		w.StatePath = revealStatePath(*statusPath, m.id)
		w.Publish = func(v map[string]any) { _ = board.Set("reveal", v) }
		w.Jobs = walks
		return every(ctx, beat, time.Duration(revealPoll*float64(time.Second)), func() { w.Pass(time.Now()) })
	}})
	// The self-registration (miner.py::registration_step): at the start, then at its retry time; a
	// registered miner reads its record again every registeredReread. The owner registers in owner mode. The
	// Registrar asks the card attestor of DENDRA_CARD_ATTEST_URL (R227, cardattest_task.go renews the statement), and
	// the network's account service for a key the chain has no account for (R273 e). Once registered, the auto-stake
	// task keeps the stake at the stake the chain requires (identity.Registrar.TopUp).
	if op.Owner == "" {
		r := &identity.Registrar{Chain: op.Chain, ID: op.ID, Addr: op.Address, EncPub: op.Enc.Pub, VRFPub: op.VRF.Pub,
			Payout: payout, StakeMax: s.StakeMax, StakeAuto: s.StakeAuto, AutoStake: s.AutoStake, StakeDir: *keydir, Role: registrationRole(s),
			Log: os.Stderr, Accounts: &account.Client{URL: n.AccountURL},
			Attest: cardattest.Open(environment(), op.Chain, op.Address, *keydir)}
		// The last auto-stake state and what it left missing (identity.Shortfall, null when nothing is), so that each
		// registration pass writes them back into the same block.
		var lastTopUp, lastShort atomic.Value
		lastShort.Store((*identity.Shortfall)(nil))
		if n.ChainID == "dendra" && r.Accounts.Configured() {
			if wait := r.RestoreAccountWait(*statusPath, time.Now()); wait.RetryAt != 0 {
				_ = board.Set("registration", wait)
			}
		}
		tasks = append(tasks, supervise.Task{Name: "registration", Run: func(ctx context.Context, beat func()) error {
			for {
				beat()
				now := time.Now()
				doc := r.Step(now, m.drain())
				registered.Store(doc.State == identity.Registered)
				topUp, _ := lastTopUp.Load().(string)
				short, _ := lastShort.Load().(*identity.Shortfall)
				_ = board.Set("registration", map[string]any{"state": doc.State, "reason": doc.Reason, "retry_at": doc.RetryAt, "auto_stake": topUp, "auto_stake_shortfall": short})
				if n.ChainID == "dendra" && doc.Reason == "account_daily_cap" {
					if err := writeStatus(); err != nil {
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
				select {
				case <-ctx.Done():
					return nil
				case <-time.After(wait):
				}
			}
		}})
		tasks = append(tasks, cardAttestTasks(op.Owner, r, cardattest.Period)...)
		tasks = append(tasks, supervise.Task{Name: "auto-stake", Run: func(ctx context.Context, beat func()) error {
			return every(ctx, beat, identity.TopUpEvery, func() {
				if registered.Load() {
					st := r.TopUp()
					short := r.Shortfall
					lastTopUp.Store(st)
					lastShort.Store(short)
					_ = board.SetField("registration", "auto_stake", st)
					_ = board.SetField("registration", "auto_stake_shortfall", short)
				}
			})
		}})
	} else {
		_ = board.Set("registration", map[string]any{"state": identity.Registered, "reason": "owner mode", "retry_at": 0})
	}
	// The served models (G8): once registered, the miner keeps the chain's list of the models it serves equal
	// to what it runs and the registry accepts (internal/models::Declarer); its last pass is the models block.
	tasks = append(tasks, supervise.Task{Name: "models", Run: func(ctx context.Context, beat func()) error {
		d := &models.Declarer{Chain: &m.chain.Chain, ID: m.id, Wish: servedWish(s)}
		for {
			beat()
			wait := models.RetryEvery
			if registered.Load() {
				d.Wish = servedWishNow(s, roles)
				r := d.Pass(time.Now())
				_ = board.Set("models", r)
				wait = r.Next()
			}
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(wait):
			}
		}
	}})
	if _, _, on := telemetryTarget(n); on {
		m.engine.Telemetry = new(telemetry.Samples)
		endpoint := strings.TrimRight(m.engine.Endpoint, "/")
		pairedEngine := endpoint == "http://ollama:11434" ||
			(endpoint == "http://127.0.0.1:11434" && os.Getenv("DENDRA_INVENTORY_CLOUD_POD") == "yes")
		probe := processProbe{endpoint: m.engine.Endpoint, model: m.engine.Model,
			cardEngine: m.engine.Name == "ollama" && pairedEngine,
			source:     "miner_settings", version: m.kit, samples: m.engine.Telemetry, chainRPC: node, healthFile: hourlyHealthPath(*statusPath)}
		tasks = append(tasks, telemetryTask(n, *keydir, telemetry.Miner, operatorProof(&m.chain.Chain, m.address, *keydir), probe.collect, log))
		if ownsLocalNode && hasLocalTelemetryNode(local, n.Node) && os.Getenv("DENDRA_TELEMETRY_MACHINE_DIR") != "" {
			tasks = append(tasks, supervise.Task{Name: "node-enrollment", Run: func(ctx context.Context, beat func()) error {
				beat()
				enrollLocalObserver(ctx, n, *keydir, operatorProof(&m.chain.Chain, m.address, *keydir))
				return nil
			}})
		}
	}

	// The signed capacity report, one sender (capacity_sender.py, S3 of the audit); its last round is the
	// state document's capacity block.
	tasks = append(tasks, supervise.Task{Name: "capacity", Run: func(ctx context.Context, beat func()) error {
		d, err := capacityDeps(*keydir, "", "")
		if err != nil {
			return fmt.Errorf("capacity startup: %w", err)
		}
		if _, target, on := telemetryTarget(n); on {
			post := d.Post
			d.Post = func(_ string, body []byte, headers map[string]string) (int, string, string) {
				return post(target+telemetry.CapacityPath, body, headers)
			}
		}

		snd := &capacity.Sender{Asked: m.id, Keydir: *keydir, Status: env(capacity.StatusFileEnv, capacity.StatusFileDefault),
			Env: environment(), Deps: d, Log: log}
		delay := time.Duration(0)
		for {
			beat()
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(delay):
			}
			if scope, _, on := telemetryTarget(n); on {
				// The installed inventory stays read-only. Sign the current snapshot with the identity from the key volume.
				snd.Keydir = liveCapacityDir
				snd.Asked = capacity.Identity(*keydir, m.id)
				if err := refreshCapacity(scope, liveCapacityDir, s.Models[0]); err != nil {
					_ = board.Set("capacity", map[string]any{"outcome": "inventory-write-failed", "at": time.Now().Unix()})
					delay = time.Minute
					continue
				}
			}
			var res capacity.Result
			res, delay = snd.Round()
			_ = board.Set("capacity", map[string]any(res))
		}
	}})
	// The private hardware report (hw_sender.py), signed by the open identity at the node's height
	// (hwsend.Open). The reader, `probe --hw`, is a service of its own that holds no key (G67): this task
	// reads only the file it writes in DENDRA_HW_DIR. Its last round is the hardware block.
	tasks = append(tasks, supervise.Task{Name: "hardware", Run: func(ctx context.Context, beat func()) error {
		env := environment()
		env["DENDRA_NODE_ENABLED"] = strconv.FormatBool(ownsLocalNode)
		snd := hwsend.Open(m.id, *keydir, &m.chain.Chain, m.address, env, log)
		if n.ChainID == "dendra" && !s.CPUJudgeOnly() {
			snd.Deps.WorkPolicy = func() (string, string) { return models.ProcessGate().WorkReport(m.model) }
		}
		delay := time.Duration(0)
		for {
			beat()
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(delay):
			}
			var res hwsend.Result
			res, delay = snd.Round()
			_ = board.Set("hardware", map[string]any(res))
		}
	}})
	// The judge's seat (step 5): judge=on holds a declaration, judge=off withdraws one it reads; judge=auto
	// reads the role first (internal/judgerole), and runs no seat while it is unread, since an unread role taken as
	// off would withdraw a declaration. The role decided is recorded beside the state document, for judge=on and
	// judge=off as for judge=auto, as join.sh writes DENDRA_MINER_JUDGE at each pass.
	recordPath := judgerole.RecordPath(*statusPath, m.id)
	judge := &judgeseat.Judge{}
	judgeMemory := &judgeseat.Memory{}
	if s.Judge != "off" {
		// The memory decision channel is set before any task starts, so that no reader sees it change: under
		// judge=auto a judge that is not on never publishes into it, and an empty channel reads as no decision.
		judgeMemoryChannel = judgeMemory
	}
	read := presence.Reader(cliChain{&m.chain.Chain})
	open := func(role bool) judgeParts {
		seat, watcher := openJudgeSeat(judgeSeatOptions{id: m.id, dir: *keydir, relay: n.Relay, chain: &m.chain.Chain, role: role,
			epoch: &presence.Epoch{Run: read, Note: note, Log: log}, cli: &presence.KitCLI{Run: runAnswer, Note: note, Log: log},
			memory: judgeMemory, judge: judge, note: note, log: log})
		seat.HoldConfirmed = func(ticket string, height uint64) {
			_ = board.SetField("judge", "update_hold", map[string]any{"ticket": ticket, "height": height})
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
		// Install the presence memory gate before the daemon and the seat start concurrently.
		parts := open(true)
		open = func(bool) judgeParts { return parts }
	}
	runJudge := func(ctx context.Context, beat func()) error {
		w, err := openJudge(m.id, n.Relay, *keydir, judgeOptions{"", 0, deployedRevealGrace, 600, judgeDuration(60), judgeDuration(0), deployedAdjudicate})
		if err != nil {
			return fmt.Errorf("judge startup: %w", err)
		}
		defer w.close()
		w.chain.CommitKit = commitKit
		w.walks = walks
		judge.Started(w.model)
		defer judge.Stopped()
		defer startJudgeTelemetry(ctx, n, w, log)()
		w.waitForModel(s.JudgeEngine, func() bool { return ctx.Err() == nil }, time.Sleep, log)
		var told adviceMemo
		for {
			beat()
			if err := w.pass(); err != nil {
				fmt.Fprintln(os.Stderr, "judge pass:", err)
				told.tell(err, "Check the judge engine, role and memory with "+hostcmd.Miner("selftest --only C10,C11,C12")+".")
			} else {
				told.tell(nil, "")
			}
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(judgeDuration(4)):
			}
		}
	}
	switch s.Judge {
	case "on", "off":
		roles.decide(judgerole.Role(s.Judge))
		_ = board.Set("judge", judgeBlock(s.Judge, judgerole.Role(s.Judge), ""))
		if err := judgerole.WriteRecord(recordPath, judgerole.Role(s.Judge), time.Now()); err != nil {
			fmt.Fprintln(os.Stderr, "judge role record not written:", err)
		}
	default:
		rdr := &judgerole.Reader{Root: "/", Getenv: os.Getenv, RecordPath: recordPath,
			Engine: func() (bool, string) { return judgerole.EngineAnswers(s.JudgeEngine) }}
		tasks = append(tasks, supervise.Task{Name: "judge-role", Run: (&judgeRoleTask{read: rdr.Read, gate: roles, every: judgeRoleReread, log: log,
			record:  func(r judgerole.Role) error { return judgerole.WriteRecord(recordPath, r, time.Now()) },
			publish: func(role judgerole.Role, why string) { _ = board.Set("judge", judgeBlock(s.Judge, role, why)) }}).run})
	}
	tasks = append(tasks, judgeTasks(judgeTaskOptions{gate: roles, auto: s.Judge == "auto", open: open, runJudge: runJudge,
		registered: registered.Load})...)
	if err := sup.Run(ctx, tasks); err != nil {
		fmt.Fprintln(os.Stderr, "miner stopped:", err)
		fmt.Fprintln(os.Stderr, "A required task stopped. Check "+hostcmd.Docker("ps -a")+" for a stopped service. After restart, check "+hostcmd.Miner("status --health")+".")
		return exitFailed
	}
	service.acknowledgeStop()
	return exitStopped
}

var appPublicDir = "/run/dendra-app"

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
			// Before the first report the verb stays silent: the HiveOS h-stats.sh of v1.0.4 to v1.0.6 reads
			// exit 3 with any text as an unreadable report and shows `health unread` instead of `health never`.
			if !os.IsNotExist(err) {
				fmt.Fprintln(os.Stderr, "hourly health report unreadable:", err)
				fmt.Fprintln(os.Stderr, "The report exists but could not be read. Check the miner state volume, then run "+hostcmd.Miner("status --hourly")+" again after the next report.")
			}
			return exitUnproven
		}
		fmt.Println(string(raw))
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
	d, err := status.Read(*path)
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
	if card := os.Getenv("DENDRA_CARD_LABEL"); card != "" {
		observations["card"], _ = json.Marshal(map[string]string{"label": card})
	}
	free, freeErr := strconv.ParseUint(os.Getenv("DENDRA_NODE_DISK_FREE_GIB"), 10, 64)
	need, needErr := strconv.ParseUint(os.Getenv("DENDRA_NODE_DISK_NEED_GIB"), 10, 64)
	if freeErr == nil && needErr == nil && free < need {
		message := fmt.Sprintf("Full node on g0 is off: %d GiB free, %d GiB needed. Free space on the node's disk and run the installer again. Mining uses the project's public RPC.", free, need)
		observations["local_node_budget"], _ = json.Marshal(map[string]any{"free_gib": free, "needed_gib": need, "message": message})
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
		fmt.Println(string(b))
		if !*asJSON {
			fmt.Fprintln(os.Stderr, "The miner status could not be read. Startup may still be in progress. Run "+hostcmd.Miner("status --health")+" and check that it exits successfully.")
		}
		return exitUnproven
	}
	b, _ := json.MarshalIndent(d, "", "  ")
	fmt.Println(string(b))
	return exitStopped
}

// laterVerbs are the verbs of the design that this version does not have; they answer "not measured".
var laterVerbs = map[string]string{
	"observe": "the observer mode is not written",
}

// noteBlock is the block a note of the seat or of the epoch reading goes into, under its own name: judge_memory
// and judge_declaration into the judge block, where selftest.JudgeMemoryKey and selftest.JudgeDeclarationKey
// read them (C11, C12) as the host readers do, the rest (chain_epoch, kit_cli, predates_plan) into presence.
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

// bootstrapDue says whether a bootstrap round is owed: never before the registration, since a deposit is
// signed by the account the registration funds (miner.py::_bootstrap_deposits).
func bootstrapDue(registered bool, b *status.BootstrapDeposits, now time.Time) bool {
	return registered && b.Due(now)
}

// bootstrapRound is one round of miner.py::_bootstrap_deposits: the encryption key goes to the relay
// unless it differs from the key the chain anchors. The same operator signs the running
// executable's digest and the relay's single-use challenge in a separate admission request.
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

// registrationRole selects the chain's stake requirement for this identity.
func registrationRole(s *config.Settings) string {
	if s.CPUJudgeOnly() {
		return identity.RoleJudge
	}
	if s.Judge == "on" {
		return identity.RoleBoth
	}
	return identity.RoleMiner
}

// ownerStakeCap is the stake cap an owner's registration reads (identity.Stake): stake_max, or with stake_max auto
// no cap below the chain's min_stake, the stake an owner's registration carries.
func ownerStakeCap(s *config.Settings) uint64 {
	if s.StakeAuto {
		return math.MaxUint64
	}
	return s.StakeMax
}
