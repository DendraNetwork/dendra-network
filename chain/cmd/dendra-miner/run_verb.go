package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"math"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/account"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/capacity"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/cardattest"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/config"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/confine"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/hwsend"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/identity"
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
)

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
	env := map[string]string{
		config.ChainIDEnv:        n.ChainID,
		config.NodeEnv:           n.Node,
		config.RelayEnv:          n.Relay,
		"OLLAMA_ENDPOINT":        s.Engine,
		"DENDRA_EMBED_MODE":      deployedEmbedMode,
		"DENDRA_EMBED_API_MODEL": deployedEmbedModel,
	}
	if s.Node != "" {
		env[config.NodeEnv] = s.Node
	}
	if n.CapacityURL != "" {
		env[config.CapacityURLEnv] = n.CapacityURL
	}
	if n.ConfigURL != "" {
		env[config.ConfigURLEnv] = n.ConfigURL
	}
	// The hardware registry of the signed network file (hw_report_url, G107, R194), read by the hardware task.
	if n.HWReportURL != "" {
		env[config.HWReportURLEnv] = n.HWReportURL
	}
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

func (h *healthKit) tick(board *status.Board, now time.Time, log func(string)) {
	if h.url == "" || now.Before(h.next) {
		return
	}
	st := kit.StatusOf(h.mine, h.url, h.fetch, now)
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
	return models.Wish{Work: append([]string{}, s.Models...), Embedder: deployedEmbedModel, Judge: judgeOn}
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

func runCLI(args []string) int {
	flags := flag.NewFlagSet("dendra-miner run", flag.ContinueOnError)
	conf := flags.String("config", config.DefaultPath, "settings file")
	networks := flags.String("networks", config.NetworkDir, "directory of the kit's network files")
	statusPath := flags.String("status", status.DefaultPath, "state document")
	keydir := flags.String("keydir", identity.DefaultKeyDir, "identity keys directory")
	given := flags.String("id", "", "the miner's key name (join.sh's MINER_ID); a dm1 identity resolved earlier wins")
	if err := flags.Parse(args); err != nil || flags.NArg() != 0 {
		return exitRefused
	}
	refuse := func(why string, err error) int {
		fmt.Fprintf(os.Stderr, "run refused: %s: %v\n", why, err)
		return exitRefused
	}
	// G76 (audit B2): the daemon holds the keys; it never runs as root, whatever the compose file or the
	// `docker run --user` says. The image runs as 65532 (docker/Dockerfile.miner-go, USER nonroot).
	if effectiveUID() == 0 {
		return refuse("user", errors.New("dendra-miner run does not run as root (uid 0); run it as the image's user 65532"))
	}
	s, err := config.Load(*conf)
	if err != nil {
		return refuse("settings", err)
	}
	n, err := config.LoadNetwork(*networks, s.Network)
	if err != nil {
		return refuse("network", err)
	}
	if len(s.Models) == 0 {
		return refuse("models", errors.New("models=auto is not read yet; name the served model ids, as the registry knows them (dendrad query modelregistry current-models)"))
	}
	if *given != "" && !safeKey.MatchString(*given) {
		return refuse("identity", fmt.Errorf("%q is not a key name", *given))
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

	// The confinement comes before any secret is read (modea/confine.py::apply_process_confinement at the
	// daemon's start), and the serve guard before any key is created: a machine whose model runs on the
	// CPU must not create an identity it cannot mine with.
	confinement := confine.Apply(confine.MlockallRequested(os.Getenv))
	switch serveGuard(selftest.Guard{Backend: "ollama", Endpoint: s.Engine, Model: s.Models[0], JudgeOn: s.Judge == "on", Wait: selftest.GuardWait}) {
	case selftest.GuardOK:
	case selftest.GuardRefused:
		return refuse("serve guard", errors.New("the served model runs on the CPU"))
	default:
		fmt.Fprintln(os.Stderr, "run not measured: the serve guard could not place the served model")
		return exitUnproven
	}

	node := os.Getenv("DENDRA_NODE")
	// The node of this machine, when the settings name one (R274): every call that names the network's node goes to
	// it while it is synced, and to the network's node otherwise (chaincli.NodeChoice).
	if s.LocalNode != "" {
		chaincli.Choose(&chaincli.NodeChoice{Local: s.LocalNode, Remote: node, ChainID: n.ChainID, Log: func(l string) { fmt.Println(l) }})
	}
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
	// The owner mode waits for the owner's registration before it mines (miner.py::owner_wait).
	var registered atomic.Bool
	payout := payoutOf(s.Wallet, op.Owner, os.Stderr)
	if op.Owner != "" {
		w := &identity.OwnerWait{Chain: op.Chain, KeyDir: *keydir, ID: op.ID, Addr: op.Address, Owner: op.Owner, PayoutNamed: s.Wallet != "",
			EncPub: op.Enc.Pub, VRFPub: op.VRF.Pub, Payout: payout, StakeMax: ownerStakeCap(s), Log: os.Stderr}
		for {
			if ok, _, _ := w.Pass(time.Now()); ok {
				registered.Store(true)
				break
			}
			select {
			case <-ctx.Done():
				return exitStopped
			case <-time.After(identity.OwnerPoll):
			}
		}
	}

	m, err := openMiner(op.ID, n.Relay, *keydir, "ollama")
	if err != nil {
		return refuse("identity", err)
	}
	defer clear(m.sk)
	defer clear(m.vsk)

	board := status.NewBoard()
	// The notes of the seat and of the epoch reading are fields of a block: the judge's (judge_memory,
	// judge_declaration, as miner.py::_status_note writes them) or the presence's (chain_epoch,
	// kit_cli, predates_plan).
	note := noteInto(board)
	log := func(line string) { fmt.Println(line) }
	_ = board.Set("settings", s.Effective())
	_ = board.Set("identity", map[string]any{"id": m.id, "address": m.address, "owner": op.Owner})
	_ = board.Set("kit", map[string]any{"version": m.kit})
	_ = board.Set("confinement", confinement)
	judgeNote := map[string]any{"setting": s.Judge}
	if s.Judge == "auto" {
		judgeNote["unread"] = "the judge role is not read yet (internal/judgerole, join.sh's seat decision); no seat and no judge run"
	}
	_ = board.Set("judge", judgeNote)
	// A journal the daemon cannot read or write is jobs.journal_error until a read or a write of the same
	// kind succeeds (miner.py::_clear_journal_error); C9 of the self-test reads it.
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
	roles := newRoleGate()
	sup := supervise.New()
	tasks := []supervise.Task{
		{Name: "daemon", Core: true, Watchdog: daemonWatchdog, Run: func(ctx context.Context, beat func()) error {
			for {
				beat()
				// The bootstrap deposits wait for the registration (miner.py::_bootstrap_deposits).
				if now := time.Now(); bootstrapDue(registered.Load(), boot, now) {
					bootstrapRound(boot, m, op.Chain, op.Enc.Pub, bootSigner, now, log)
					_ = board.SetField("registration", "bootstrap_deposits", boot.Status())
				}
				if err := m.pass(); err != nil {
					fmt.Fprintln(os.Stderr, "miner pass:", err)
				}
				beat()
				select {
				case <-ctx.Done():
					return nil
				case <-time.After(3 * time.Second):
				}
			}
		}},
		{Name: "health", Run: func(ctx context.Context, beat func()) error {
			for {
				beat()
				hk.tick(board, time.Now(), log)
				d, err := board.Document(sup.States(), time.Now())
				if err == nil {
					err = status.Write(*statusPath, d)
				}
				if err != nil {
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
	// The reveal is owed for every job the miner served: entrypoint-services.sh starts reveal_worker.py by
	// default (DENDRA_MINER_REVEAL=1), with its default poll and epoch, and so does `run`.
	tasks = append(tasks, supervise.Task{Name: "reveal", Run: func(ctx context.Context, beat func()) error {
		w, err := openReveal(m.id, n.Relay, *keydir, reveal.EpochBlocksDefault, false, revealPoll)
		if err != nil {
			return fmt.Errorf("reveal startup: %w", err)
		}
		defer clear(w.SK)
		// G127: the reveal state lives beside the state document, in the data volume, so that a restart
		// between a dispute and its reveal neither seals a juror twice nor loses an epoch's marker; each round
		// is the reveal block of `status --json`.
		w.StatePath = revealStatePath(*statusPath, m.id)
		w.Publish = func(v map[string]any) { _ = board.Set("reveal", v) }
		return every(ctx, beat, time.Duration(revealPoll*float64(time.Second)), func() { w.Pass(time.Now()) })
	}})
	// The self-registration (miner.py::registration_step): at the start, then at its retry time; a
	// registered miner reads its record again every registeredReread. The owner registers in owner mode. The
	// Registrar asks the card attestor of DENDRA_CARD_ATTEST_URL (R227, cardattest_task.go renews the statement), and
	// the network's account service for a key the chain has no account for (R273 e). Once registered, the auto-stake
	// task keeps the stake at the stake the chain requires (identity.Registrar.TopUp).
	if op.Owner == "" {
		r := &identity.Registrar{Chain: op.Chain, ID: op.ID, Addr: op.Address, EncPub: op.Enc.Pub, VRFPub: op.VRF.Pub,
			Payout: payout, StakeMax: s.StakeMax, StakeAuto: s.StakeAuto, AutoStake: s.AutoStake, Role: registrationRole(s),
			Log: os.Stderr, Accounts: &account.Client{URL: n.AccountURL},
			Attest: cardattest.Open(environment(), op.Chain, op.Address, *keydir)}
		// The last auto-stake state and what it left missing (identity.Shortfall, null when nothing is), so that each
		// registration pass writes them back into the same block.
		var lastTopUp, lastShort atomic.Value
		lastShort.Store((*identity.Shortfall)(nil))
		tasks = append(tasks, supervise.Task{Name: "registration", Run: func(ctx context.Context, beat func()) error {
			for {
				beat()
				now := time.Now()
				doc := r.Step(now, m.drain())
				registered.Store(doc.State == identity.Registered)
				topUp, _ := lastTopUp.Load().(string)
				short, _ := lastShort.Load().(*identity.Shortfall)
				_ = board.Set("registration", map[string]any{"state": doc.State, "reason": doc.Reason, "retry_at": doc.RetryAt, "auto_stake": topUp, "auto_stake_shortfall": short})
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
	// The signed capacity report, one sender (capacity_sender.py, S3 of the audit); its last round is the
	// state document's capacity block.
	tasks = append(tasks, supervise.Task{Name: "capacity", Run: func(ctx context.Context, beat func()) error {
		d, err := capacityDeps(*keydir, "", "")
		if err != nil {
			return fmt.Errorf("capacity startup: %w", err)
		}
		snd := &capacity.Sender{Asked: m.id, Keydir: *keydir, Status: env(capacity.StatusFileEnv, capacity.StatusFileDefault),
			Env: environment(), Deps: d, Log: log}
		delay := snd.First()
		for {
			beat()
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(delay):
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
		snd := hwsend.Open(m.id, *keydir, &m.chain.Chain, m.address, environment(), log)
		delay := snd.First()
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
		seat, watcher := openJudgeSeat(judgeSeatOptions{id: m.id, dir: *keydir, chain: &m.chain.Chain, role: role,
			epoch: &presence.Epoch{Run: read, Note: note, Log: log}, cli: &presence.KitCLI{Run: runAnswer, Note: note, Log: log},
			memory: judgeMemory, judge: judge, note: note, log: log})
		p := judgeParts{start: seat.Start, pass: func(now time.Time, registered bool) { seat.Pass(now, registered) }}
		if watcher != nil {
			p.watch = watcher.Run
		}
		return p
	}
	runJudge := func(ctx context.Context, beat func()) error {
		w, err := openJudge(m.id, n.Relay, *keydir, judgeOptions{"", 0, deployedRevealGrace, 600, judgeDuration(60), judgeDuration(0), deployedAdjudicate})
		if err != nil {
			return fmt.Errorf("judge startup: %w", err)
		}
		defer clear(w.sk)
		judge.Started(w.model)
		defer judge.Stopped()
		judgeseat.WaitModel(s.JudgeEngine, w.model, m.id, func() bool { return ctx.Err() == nil }, time.Sleep, log)
		for {
			beat()
			if err := w.pass(); err != nil {
				fmt.Fprintln(os.Stderr, "judge pass:", err)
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
		return exitFailed
	}
	return exitStopped
}

func statusCLI(args []string) int {
	flags := flag.NewFlagSet("dendra-miner status", flag.ContinueOnError)
	path := flags.String("file", status.DefaultPath, "state document")
	asJSON := flags.Bool("json", false, "print the state document")
	health := flags.Bool("health", false, "exit 0 when the miner is healthy, 1 when not")
	if err := flags.Parse(args); err != nil || flags.NArg() != 0 || *asJSON == *health {
		fmt.Fprintln(os.Stderr, "status takes exactly one of --json or --health")
		return exitRefused
	}
	d, err := status.Read(*path)
	if *health {
		if err == nil {
			err = status.Healthy(d, time.Now())
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, "unhealthy:", err)
			return exitFailed
		}
		return exitStopped
	}
	if err != nil {
		b, _ := json.Marshal(map[string]any{"schema": status.Schema, "unread": err.Error()})
		fmt.Println(string(b))
		return exitUnproven
	}
	b, _ := json.MarshalIndent(d, "", "  ")
	fmt.Println(string(b))
	return exitStopped
}

// laterVerbs are the verbs of the design that this version does not have; they answer "not measured".
var laterVerbs = map[string]string{
	"exit": "deploy/testnet-miner/exit-miner.sh drains and deletes a miner", "observe": "the observer mode is not written",
}

// noteBlock is the block a note of the seat or of the epoch reading goes into, under its own name: judge_memory
// and judge_declaration into the judge block, where selftest.JudgeMemoryKey and selftest.JudgeDeclarationKey
// read them (C11, C12) as the host readers do, the rest (chain_epoch, kit_cli, predates_plan) into presence.
func noteInto(b *status.Board) func(string, map[string]any) {
	return func(name string, v map[string]any) { _ = b.SetField(noteBlock(name), name, v) }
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
// unless it differs from the key the chain anchors (identity.CheckEncKey), and the attestation is
// "unavailable": modea/confine.py::signed_attestation measures the Python code, and the measured hash of
// this binary is not defined yet, which the reference records as a build that cannot attest.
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
		log("[daemon] attestation unavailable (the measured hash of the Go miner is not defined yet) -> continuing (best-effort)")
		_ = b.Record("attest", "unavailable")
	}
	b.CloseRound(now)
	if !b.Complete() {
		log(fmt.Sprintf("[daemon] bootstrap deposits still refused (%s): tried again until the relay accepts them.", strings.Join(b.Pending(), ", ")))
	}
}

// registrationRole is the role the chain's required stake is read for: a miner, or a miner that is a judge as well
// (judge=on), which holds the stake of both (dendrad query jobs required-stake both).
func registrationRole(s *config.Settings) string {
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
