package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gofrs/flock"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/identity"
)

// The settlement rule of the kit is read from the chain, not assumed: see
// docs/chantiers/kit-reglement/analyse.md (x/jobs/keeper/msg_server_settle_semantic.go::SettleSemantic).

// aged is the height the kit reads the commitment at: the fixture's chain stands at 1000.
var aged = strconv.Itoa(1000 - settlementDelayBlocks)

func TestMinerSettlesItsAgedAnswer(t *testing.T) {
	for _, worker := range []string{"primary", "accepted relay"} {
		t.Run(worker, func(t *testing.T) {
			override := ""
			if worker == "accepted relay" {
				override = `
case "$*" in
  "query jobs get-job"*) echo '{"job":{"job_id":"w123","state":"open","fee":"10000","relayMinerId":"m1"}}'; exit ;;
  "query jobs assigned-committee"*) echo '{"members":["m2"]}'; exit ;;
esac`
			}
			m, sent := settlementFixture(t, override)
			// The installed service runs the settlement as its own supervised task: one pass, then the context ends.
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			task := settlementTask(m)
			if task.Name != "settlement" {
				t.Fatalf("task name = %q", task.Name)
			}
			if err := task.Run(ctx, func() {}); err != nil {
				t.Fatal(err)
			}
			if got := callCount(t, sent); got != 1 {
				t.Fatalf("settlement broadcasts = %d, want 1", got)
			}
			args, err := os.ReadFile(filepath.Join(m.dir, "args"))
			want := "tx jobs settle-semantic --from m1 "
			// The simulation names the signer by address and asks the gas margin of the gateway's settlement
			// (cmd/dendra-gateway/gas.go::privateSettleGasAdjustment).
			dry, _ := os.ReadFile(filepath.Join(m.dir, "dryargs"))
			if !strings.Contains(string(dry), "--from dendra1operator ") || !strings.Contains(string(dry), "--gas-adjustment 1.10 ") {
				t.Fatalf("simulation arguments = %q", dry)
			}
			if err != nil || !strings.Contains(string(args), want) ||
				!strings.Contains(string(args), "--chain-id dendra ") ||
				!strings.Contains(string(args), "--gas 120000 --fees 300udndr --broadcast-mode sync -- w123 0 0") {
				t.Fatalf("settlement arguments = %q, err = %v", args, err)
			}
		})
	}
}

func TestSettlementSimulatesTheFeeDeduction(t *testing.T) {
	m, _ := settlementFixture(t, "")
	t.Setenv("DENDRA_MIN_GAS_PRICES", "0.0031udndr")
	m.settleAnswers(time.Now())
	code, err := os.ReadFile(filepath.Join(m.dir, "delivery-code"))
	if err != nil || string(code) != "0\n" {
		t.Fatalf("delivery code = %q, want one successful delivery: %v", code, err)
	}
	dry, err := os.ReadFile(filepath.Join(m.dir, "dryargs"))
	if err != nil || !strings.Contains(string(dry), "--gas-prices 0.0031udndr ") {
		t.Fatalf("simulation did not use the configured price: %q, %v", dry, err)
	}
}

func TestMinerSettlesAsTheRegisteredSigner(t *testing.T) {
	for _, field := range []string{"operator", "creator"} {
		t.Run(field, func(t *testing.T) {
			m, sent := settlementFixture(t, `
case "$*" in
  "query jobs get-commit"*) echo '{"commit":{"job_id":"w123__m1","creator":"dendra1other","result_commit":"`+deliveryHash+`"}}'; exit ;;
  "query jobs get-miner"*) echo '{"miner":{"miner_id":"m1","`+field+`":"dendra1operator"}}'; exit ;;
esac`)
			m.settleAnswers(time.Now())
			if got := callCount(t, sent); got != 1 {
				t.Fatalf("settlement broadcasts = %d, want 1", got)
			}
		})
	}
}

func TestMinerSkipsIneligibleSettlements(t *testing.T) {
	status := func(network string, height int, catching bool) string {
		return fmt.Sprintf(`status*) echo '{"node_info":{"network":"%s"},"sync_info":{"latest_block_height":"%d","catching_up":%t}}' ;;`, network, height, catching)
	}
	tests := map[string]string{
		"young answer":         `"query jobs get-commit"*"--height ` + aged + `"*) exit 1 ;;`,
		"unrelated commit":     `"query jobs get-commit"*) echo '{"commit":{"job_id":"w123__m2","creator":"dendra1operator","result_commit":"` + deliveryHash + `"}}' ;;`,
		"malformed commitment": `"query jobs get-commit"*) echo '{"commit":{"job_id":"w123__m1","creator":"dendra1operator","result_commit":"xyz"}}' ;;`,
		"other worker":         `"query jobs assigned-committee"*) echo '{"members":["m2","m1"]}' ;;`,
		"other accepted relay": `"query jobs get-job"*) echo '{"job":{"job_id":"w123","state":"open","fee":"10000","relay_miner_id":"m2"}}' ;;`,
		"unrelated signer": `"query jobs get-commit"*) echo '{"commit":{"job_id":"w123__m1","creator":"dendra1other","result_commit":"` + deliveryHash + `"}}'; exit ;;
"query jobs get-miner"*) echo '{"miner":{"miner_id":"m1","operator":"dendra1x","creator":"dendra1y"}}'; exit ;;`,
		"client settled":       `"query jobs get-job"*) echo '{"job":{"job_id":"w123","state":"open+paid+optimistic","fee":"10000"}}' ;;`,
		"job without escrow":   `"query jobs get-job"*) echo '{"job":{"job_id":"w123","state":"open","fee":"0"}}' ;;`,
		"another job read":     `"query jobs get-job"*) echo '{"job":{"job_id":"w999","state":"open","fee":"10000"}}' ;;`,
		"unknown mode":         `"query jobs params"*) echo '{"params":{}}' ;;`,
		"mode zero":            `"query jobs params"*) echo '{"params":{"verification_mode":"0","fee_burn_bps":"500","protocol_fee_bps":"1500"}}' ;;`,
		"node catching up":     status("dendra", 1000, true),
		"chain not past delay": status("dendra", settlementDelayBlocks, false),
		"other network":        status("dendra-testnet", 1000, false),
		"simulation refused":   `"tx jobs settle-semantic"*"--dry-run"*) echo 'gas estimate: 120000' >&2; exit 1 ;;`,
		"fee above cap":        `"tx jobs settle-semantic"*"--dry-run"*) echo 'gas estimate: 1000001' >&2 ;;`,
		"no gas estimate":      `"tx jobs settle-semantic"*"--dry-run"*) echo 'simulated' >&2 ;;`,
	}
	for name, branch := range tests {
		t.Run(name, func(t *testing.T) {
			m, sent := settlementFixture(t, "case \"$*\" in\n"+finishCase(branch)+"\nesac")
			m.settleAnswers(time.Now())
			if got := callCount(t, sent); got != 0 {
				t.Fatalf("ineligible settlement broadcast %d times", got)
			}
		})
	}
}

func TestMinerDoesNotSettleOutsideTheMainnet(t *testing.T) {
	m, sent := settlementFixture(t, `
case "$*" in
  status*) echo '{"node_info":{"network":"dendra-testnet"},"sync_info":{"latest_block_height":"1000","catching_up":false}}'; exit ;;
esac`)
	m.chain.ChainID = "dendra-testnet"
	m.settleAnswers(time.Now())
	if got := callCount(t, sent); got != 0 {
		t.Fatalf("settlement broadcast %d times on another chain", got)
	}
}

func TestMinerDoesNotSettleWhileDraining(t *testing.T) {
	m, sent := settlementFixture(t, "")
	if err := os.WriteFile(filepath.Join(m.dir, "drain"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	m.settleAnswers(time.Now())
	if got := callCount(t, sent); got != 0 {
		t.Fatalf("settlement broadcast %d times while draining", got)
	}
}

func TestMinerDoesNotSettleWithoutADeclaredGasPrice(t *testing.T) {
	m, sent := settlementFixture(t, "")
	t.Setenv("DENDRA_MIN_GAS_PRICES", "")
	m.settleAnswers(time.Now())
	if got := callCount(t, sent); got != 0 {
		t.Fatalf("settlement broadcast %d times without a gas price", got)
	}
}

func TestSettlementFeeIsTheCeilingOfGasTimesPrice(t *testing.T) {
	// 0.0025 udndr per unit of gas: 1001 gas is 2.5025, paid as 3; the cap of 2500 is allowed, 1000001 gas is not.
	for gas, fee := range map[string]string{"1001": "3udndr", "1000000": "2500udndr"} {
		t.Run(gas, func(t *testing.T) {
			m, sent := settlementFixture(t, `
case "$*" in
  "tx jobs settle-semantic"*"--dry-run"*) echo 'gas estimate: `+gas+`' >&2; exit ;;
esac`)
			m.settleAnswers(time.Now())
			args, err := os.ReadFile(filepath.Join(m.dir, "args"))
			if got := callCount(t, sent); got != 1 || err != nil ||
				!strings.Contains(string(args), "--gas "+gas+" --fees "+fee+" --broadcast-mode") {
				t.Fatalf("broadcasts = %d, arguments = %q, err = %v", got, args, err)
			}
		})
	}
}

func TestMinerDoesNotRepeatAnUnclearBroadcastAfterRestart(t *testing.T) {
	m, sent := settlementFixture(t, `
case "$*" in
  "tx jobs settle-semantic"*"--dry-run"*) echo x >> "$MINER_WORLD/dry" ;;
  "tx jobs settle-semantic"*) echo w123 >> "$MINER_WORLD/sent"; exit 1 ;;
esac`)
	m.settleAnswers(time.Now())
	restarted := &miner{id: m.id, address: m.address, dir: m.dir, chain: m.chain}
	restarted.settleAnswers(time.Now())
	if got := callCount(t, sent); got != 1 {
		t.Fatalf("settlement broadcasts across restart = %d, want 1", got)
	}
	// The marker is read before the simulation too, so a restarted miner asks the node for nothing more.
	if got := callCount(t, filepath.Join(m.dir, "dry")); got != 1 {
		t.Fatalf("simulations across restart = %d, want 1", got)
	}
}

func TestSettlementMarkerAllowsOneClaim(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "attempt")
	start := make(chan struct{})
	results := make(chan error, 2)
	for range 2 {
		go func() {
			<-start
			results <- claimSettlement(marker)
		}()
	}
	close(start)
	first, second := <-results, <-results
	if !((first == nil && errors.Is(second, os.ErrExist)) || (second == nil && errors.Is(first, os.ErrExist))) {
		t.Fatalf("want one claim and one existing marker, got %v and %v", first, second)
	}
}

func TestSettlementMarkerNamesChainMinerAndJob(t *testing.T) {
	dir := t.TempDir()
	base := settlementMarker(dir, "dendra", "m1", "w123")
	for _, other := range []string{
		settlementMarker(dir, "dendra-testnet", "m1", "w123"),
		settlementMarker(dir, "dendra", "m2", "w123"),
		settlementMarker(dir, "dendra", "m1", "w124"),
	} {
		if other == base {
			t.Fatalf("two settlements share the marker %s", base)
		}
	}
	if filepath.Dir(base) != dir || base != settlementMarker(dir, "dendra", "m1", "w123") {
		t.Fatalf("marker %s is not stable under %s", base, dir)
	}
}

// A transient refusal returns the attempt. A definitive refusal or an unknown outcome keeps its marker.
func TestMinerSettlesAgainOnlyAfterAFreeRefusal(t *testing.T) {
	tests := map[string]struct {
		answer string
		want   int
	}{
		"stale sequence":     {`{"txhash":"` + deliveryHash + `","code":32,"codespace":"sdk"}`, 2},
		"insufficient funds": {`{"txhash":"` + deliveryHash + `","code":5,"codespace":"sdk","raw_log":"insufficient funds"}`, 2},
		"insufficient fee":   {`{"txhash":"` + deliveryHash + `","code":13,"codespace":"sdk"}`, 2},
		"other module":       {`{"txhash":"` + deliveryHash + `","code":32,"codespace":"jobs"}`, 1},
		"out of gas":         {`{"txhash":"` + deliveryHash + `","code":11,"codespace":"sdk"}`, 1},
		"unreadable":         {`not json`, 1},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			m, sent := settlementFixture(t, `
case "$*" in
  "tx jobs settle-semantic"*"--dry-run"*) ;;
  "tx jobs settle-semantic"*)
    echo w123 >> "$MINER_WORLD/sent"
    if [ "$(wc -l < "$MINER_WORLD/sent")" -le 1 ]; then echo '`+tc.answer+`'; else echo '{"txhash":"`+deliveryHash+`"}'; fi
    exit ;;
esac`)
			now := time.Now()
			for turn := 0; turn < 3; turn++ {
				m.settleAnswers(now.Add(time.Duration(turn) * settlementPoll))
			}
			if got := callCount(t, sent); got != tc.want {
				t.Fatalf("settlement broadcasts over three turns = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestMinerBoundsSettlementBroadcastsPerTurn(t *testing.T) {
	m, sent := settlementFixture(t, `
case "$*" in
  "query jobs list-job"*) echo '{"job":[{"job_id":"w123","state":"open"},{"job_id":"w124","state":"open"}]}'; exit ;;
  "query jobs get-job"*"w124") echo '{"job":{"job_id":"w124","state":"open","fee":"10000"}}'; exit ;;
  "query jobs get-commit"*"--height `+aged+`"*"w124__m1") echo '{"commit":{"job_id":"w124__m1","creator":"dendra1operator","result_commit":"`+deliveryHash+`"}}'; exit ;;
esac`)
	now := time.Now()
	m.settleAnswers(now)
	m.settleAnswers(now)
	if got := callCount(t, sent); got != 1 {
		t.Fatalf("settlement broadcasts in one interval = %d, want 1", got)
	}
	m.settleAnswers(now.Add(settlementPoll))
	got, err := os.ReadFile(sent)
	if err != nil || string(got) != "w123\nw124\n" {
		t.Fatalf("settlement broadcasts in two intervals = %q, err = %v", got, err)
	}
}

// Old open jobs that this miner did not serve must not starve the ones it did: a turn inspects a bounded number of
// jobs and the next turn resumes after the last one looked at.
func TestMinerInspectsABoundedWindowAndMovesOn(t *testing.T) {
	var list []string
	for i := 1; i <= 12; i++ {
		list = append(list, fmt.Sprintf(`{"job_id":"w%d","state":"open"}`, 100+i))
	}
	m, sent := settlementFixture(t, `
case "$*" in
  "query jobs list-job"*) echo '{"job":[`+strings.Join(list, ",")+`]}'; exit ;;
  "query jobs get-job"*) echo '{"job":{"job_id":"w112","state":"open","fee":"10000"}}'; exit ;;
  "query jobs get-commit"*)
    echo "$*" >> "$MINER_WORLD/commits"
    case "$*" in
      *w112__m1) echo '{"commit":{"job_id":"w112__m1","creator":"dendra1operator","result_commit":"`+deliveryHash+`"}}' ;;
      *) exit 1 ;;
    esac
    exit ;;
esac`)
	commits := filepath.Join(m.dir, "commits")
	lines := func() int {
		data, _ := os.ReadFile(commits)
		return strings.Count(string(data), "\n")
	}
	now := time.Now()
	m.settleAnswers(now)
	if got, n := callCount(t, sent), lines(); got != 0 || n != settlementChecks {
		t.Fatalf("first turn: broadcasts = %d, inspections = %d, want 0 and %d", got, n, settlementChecks)
	}
	m.settleAnswers(now.Add(settlementPoll))
	got, err := os.ReadFile(sent)
	if err != nil || string(got) != "w112\n" {
		t.Fatalf("second turn broadcasts = %q, err = %v, want w112 only", got, err)
	}
}

// The service wires the settlement task for the mainnet kit only: the miner itself decides on its chain and role.
func TestRunVerbStartsTheSettlementTaskOnTheMainnetOnly(t *testing.T) {
	src, err := os.ReadFile("run_verb.go")
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`if m\.mainnetWork \{\s*tasks = append\(tasks, settlementTask\(m\)\)\s*\}`).Match(src) {
		t.Fatal("run_verb.go does not start settlementTask(m) under m.mainnetWork")
	}
}

// A free refusal that repeats is not asked again at the poll rate: each refusal doubles the wait of the whole task.
func TestMinerBacksOffWhileTheNodeRefusesForFree(t *testing.T) {
	m, sent := settlementFixture(t, `
case "$*" in
  "tx jobs settle-semantic"*"--dry-run"*) ;;
  "tx jobs settle-semantic"*)
    echo w123 >> "$MINER_WORLD/sent"
    echo '{"txhash":"`+deliveryHash+`","code":13,"codespace":"sdk"}'
    exit ;;
esac`)
	now := time.Now()
	for turn := 0; turn < 20; turn++ { // ten minutes at the poll rate
		m.settleAnswers(now.Add(time.Duration(turn) * settlementPoll))
	}
	// Waits of 60, 120, 240 and 480 seconds: attempts at 0, 60, 180 and 420 seconds.
	if got := callCount(t, sent); got != 4 {
		t.Fatalf("attempts in ten minutes of free refusals = %d, want 4", got)
	}
}

// R1 of the money review. The SDK refuses a key name under --dry-run (client/context.go::GetFromFields: a valid
// bech32 address must be provided in simulation mode), so the simulation names the signer by its address, as the
// gateway does (cmd/dendra-gateway/tx.go::dryFrom). The fake answers like the SDK.
func TestMinerSimulatesTheSettlementByTheSignersAddress(t *testing.T) {
	m, sent := settlementFixture(t, "")
	m.settleAnswers(time.Now())
	if got := callCount(t, sent); got != 1 {
		t.Fatalf("settlement broadcasts = %d, want 1: the simulation must name the signer by address, not by key name %q", got, m.chain.ID)
	}
}

// R2 of the money review. Fees come out of this machine's key, the balance that identity.FeeReserve keeps for the
// kit's other paying messages: a settlement leaves the key at the reserve plus its own fee at least.
func TestMinerKeepsTheFeeReserve(t *testing.T) {
	balance := func(udndr uint64) string {
		return fmt.Sprintf(`
case "$*" in
  "query bank balances"*) echo '{"balances":[{"denom":"udndr","amount":"%d"}]}'; exit ;;
esac`, udndr)
	}
	tests := map[string]struct {
		override string
		want     int
	}{
		"exactly the reserve and the fee": {balance(identity.FeeReserve + 300), 1},
		"one unit short":                  {balance(identity.FeeReserve + 299), 0},
		"empty key":                       {balance(0), 0},
		"balance unreadable":              {"case \"$*\" in\n  \"query bank balances\"*) exit 1 ;;\nesac", 0},
		"balance malformed":               {"case \"$*\" in\n  \"query bank balances\"*) echo '{\"balances\":7}'; exit ;;\nesac", 0},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			m, sent := settlementFixture(t, tc.override)
			m.settleAnswers(time.Now())
			if got := callCount(t, sent); got != tc.want {
				t.Fatalf("settlement broadcasts = %d, want %d", got, tc.want)
			}
		})
	}
}

// R2 of the money review, the cumulative side: ten jobs at the per-send cap in ten turns spent 25 000 udndr, more than
// the whole reserve. The kit spends at most settlementHourlyFeeCap in any hour.
func TestMinerCapsTheFeesItSpendsPerHour(t *testing.T) {
	var list []string
	for i := 1; i <= 10; i++ {
		list = append(list, fmt.Sprintf(`{"job_id":"w%d","state":"open"}`, 200+i))
	}
	m, sent := settlementFixture(t, `
for a in "$@"; do last="$a"; done
case "$*" in
  "query jobs list-job"*) echo '{"job":[`+strings.Join(list, ",")+`]}'; exit ;;
  "query jobs get-job"*) echo "{\"job\":{\"job_id\":\"$last\",\"state\":\"open\",\"fee\":\"100000\"}}"; exit ;;
  "query jobs get-commit"*) echo "{\"commit\":{\"job_id\":\"$last\",\"creator\":\"dendra1operator\",\"result_commit\":\"`+deliveryHash+`\"}}"; exit ;;
  "tx jobs settle-semantic"*"--dry-run"*) echo 'gas estimate: 1000000' >&2; exit ;;
esac`)
	now := time.Now()
	for turn := 0; turn < 10; turn++ {
		m.settleAnswers(now.Add(time.Duration(turn) * settlementPoll))
	}
	args, _ := os.ReadFile(filepath.Join(m.dir, "args"))
	paid := 2500 * strings.Count(string(args), "--fees 2500udndr")
	if paid > settlementHourlyFeeCap || paid <= settlementHourlyFeeCap-2500 {
		t.Fatalf("%d settlements paid %d udndr in ten turns, want the hourly cap %d to be reached and kept", callCount(t, sent), paid, settlementHourlyFeeCap)
	}
	before := callCount(t, sent)
	m.settleAnswers(now.Add(time.Hour + time.Minute))
	if got := callCount(t, sent); got != before+1 {
		t.Fatalf("settlement broadcasts an hour later = %d, want %d: the budget is a sliding hour", got, before+1)
	}
}

// R3 of the money review. The kit never pays more in fees than the settlement earns the miner on that job, read from
// the chain: the fee less the burn, the protocol cut and the judges' share
// (x/jobs/keeper/msg_server_settle_semantic.go::settleOptimistic). The fixture's shares leave 75 % of the fee.
func TestMinerDoesNotSettleForMoreThanItEarns(t *testing.T) {
	tests := map[string]struct {
		escrow string
		params string
		want   int
	}{
		"earns exactly the fee":    {"400", `{"verification_mode":"1","fee_burn_bps":"500","protocol_fee_bps":"1500","judge_share_bps":"500"}`, 1},
		"earns one unit less":      {"396", `{"verification_mode":"1","fee_burn_bps":"500","protocol_fee_bps":"1500","judge_share_bps":"500"}`, 0},
		"minimum job, usual gas":   {"1000", `{"verification_mode":"1","fee_burn_bps":"500","protocol_fee_bps":"1500","judge_share_bps":"500"}`, 1},
		"burn unreadable":          {"10000", `{"verification_mode":"1","protocol_fee_bps":"1500"}`, 0},
		"cut unreadable":           {"10000", `{"verification_mode":"1","fee_burn_bps":"500"}`, 0},
		"shares above the escrow":  {"10000", `{"verification_mode":"1","fee_burn_bps":"6000","protocol_fee_bps":"3000","judge_share_bps":"2000"}`, 0},
		"no judges share declared": {"400", `{"verification_mode":"1","fee_burn_bps":"500","protocol_fee_bps":"1500"}`, 1},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			m, sent := settlementFixture(t, `
case "$*" in
  "query jobs params"*) echo '{"params":`+tc.params+`}'; exit ;;
  "query jobs get-job"*) echo '{"job":{"job_id":"w123","state":"open","fee":"`+tc.escrow+`"}}'; exit ;;
esac`)
			m.settleAnswers(time.Now())
			if got := callCount(t, sent); got != tc.want {
				t.Fatalf("settlement broadcasts = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestMinerDoesNotPayMoreThanTheEscrowInGas(t *testing.T) {
	m, sent := settlementFixture(t, `
case "$*" in
  "query jobs get-job"*) echo '{"job":{"job_id":"w123","state":"open","fee":"1000"}}'; exit ;;
  "tx jobs settle-semantic"*"--dry-run"*) echo 'gas estimate: 1000000' >&2; exit ;;
esac`)
	m.settleAnswers(time.Now())
	if got := callCount(t, sent); got != 0 {
		t.Fatalf("settlement broadcasts = %d: 2500 udndr of fee paid to release a 1000 udndr escrow", got)
	}
}

// R4 of the money review: a CheckTx refusal for the fee payer's funds took no fee and sent nothing; the job is not
// lost to it once the key is refunded.
func TestMinerGivesBackTheAttemptOnInsufficientFunds(t *testing.T) {
	m, sent := settlementFixture(t, `
case "$*" in
  "tx jobs settle-semantic"*"--dry-run"*) echo 'gas estimate: 120000' >&2; exit ;;
  "tx jobs settle-semantic"*)
    echo w123 >> "$MINER_WORLD/sent"
    if [ "$(wc -l < "$MINER_WORLD/sent")" -le 1 ]; then echo '{"txhash":"`+deliveryHash+`","code":5,"codespace":"sdk","raw_log":"insufficient funds"}'; else echo '{"txhash":"`+deliveryHash+`"}'; fi
    exit ;;
esac`)
	now := time.Now()
	for turn := 0; turn < 3; turn++ {
		m.settleAnswers(now.Add(time.Duration(turn) * settlementPoll))
	}
	if got := callCount(t, sent); got != 2 {
		t.Fatalf("settlement broadcasts over three turns = %d, want 2", got)
	}
}

const freeRefusalShell = `
case "$*" in
  "tx jobs settle-semantic"*"--dry-run"*) ;;
  "tx jobs settle-semantic"*)
    echo w123 >> "$MINER_WORLD/sent"
    echo '{"txhash":"` + deliveryHash + `","code":13,"codespace":"sdk"}'
    exit ;;
esac`

// However many refusals came before, the wait is an hour at most.
func TestMinerBackOffIsAtMostAnHour(t *testing.T) {
	m, _ := settlementFixture(t, freeRefusalShell)
	m.settlements.refusals = 30
	now := time.Now()
	m.settleAnswers(now)
	if !m.settlements.pause.Equal(now.Add(time.Hour)) {
		t.Fatalf("pause = %v, want exactly an hour", m.settlements.pause.Sub(now))
	}
}

// A settlement the node accepts ends the series of refusals: the next one starts again at the shortest wait.
func TestMinerBackOffRestartsAfterASuccess(t *testing.T) {
	m, sent := settlementFixture(t, "")
	m.settlements.refusals = 3
	m.settleAnswers(time.Now())
	if got := callCount(t, sent); got != 1 || m.settlements.refusals != 0 {
		t.Fatalf("broadcasts = %d, refusals = %d, want 1 and 0", got, m.settlements.refusals)
	}
}

func finishCase(branch string) string {
	return strings.Replace(branch, " ;;", "; exit ;;", 1)
}

func settlementFixture(t *testing.T, override string) (*miner, string) {
	t.Helper()
	dir := t.TempDir()
	sent := filepath.Join(dir, "sent")
	t.Setenv("MINER_WORLD", dir)
	t.Setenv("DENDRA_MIN_GAS_PRICES", "0.0025udndr")
	fakeCLI(t, override+`
gas=0; price=""; from=""; prev=""
for arg in "$@"; do
  case "$prev" in
    --gas) gas="$arg" ;;
    --gas-prices) price="$arg" ;;
    --from) from="$arg" ;;
  esac
  prev="$arg"
done
case "$*" in
  status*) echo '{"node_info":{"network":"dendra"},"sync_info":{"latest_block_height":"1000","catching_up":false}}' ;;
  "query jobs params"*) echo '{"params":{"verification_mode":"1","fee_burn_bps":"500","protocol_fee_bps":"1500","judge_share_bps":"500"}}' ;;
  "query bank balances"*) echo '{"balances":[{"denom":"udndr","amount":"1000000"}]}' ;;
  "query jobs list-job"*) echo '{"job":[{"job_id":"w123","state":"open"}]}' ;;
  "query jobs get-job"*) echo '{"job":{"job_id":"w123","state":"open","fee":"10000"}}' ;;
  "query jobs get-commit"*"w123__m1") echo '{"commit":{"job_id":"w123__m1","creator":"dendra1operator","result_commit":"`+deliveryHash+`"}}' ;;
  "query jobs assigned-committee"*) echo '{"members":["m1"]}' ;;
  "tx jobs settle-semantic"*"--dry-run"*)
    echo "$*" >> "$MINER_WORLD/dryargs"
    case "$from" in
      dendra1*) ;;
      *) echo 'Error: a valid bech32 address must be provided in simulation mode' >&2; exit 1 ;;
    esac
    if [ "$gas" = auto ]; then echo 'no key name or address provided; have you forgotten the --from flag?' >&2; exit 1; fi
    if [ -n "$price" ]; then echo 'gas estimate: 120000' >&2; else echo 'gas estimate: 89727' >&2; fi ;;
  "tx jobs settle-semantic"*)
    echo "$*" >> "$MINER_WORLD/args"
    if [ "$gas" -ge 97808 ]; then echo 0; else echo 11; fi >> "$MINER_WORLD/delivery-code"
    while [ "$1" != "--" ] && [ "$#" -gt 0 ]; do shift; done
    echo "$2" >> "$MINER_WORLD/sent"
    echo '{"txhash":"`+deliveryHash+`"}' ;;
  *) exit 1 ;;
esac`)
	m := &miner{id: "m1", address: "dendra1operator", dir: dir, epochAt: time.Now(), done: map[string]bool{}, mainnetWork: true}
	m.chain.ChainID = "dendra"
	m.chain.ID = m.id
	return m, sent
}

// Each later job costs a quarter of the hourly cap. The number admitted after restart
// measures the reservation left by the first broadcast, including a lost reply.
func TestSettlementBudgetAfterBroadcast(t *testing.T) {
	for _, tc := range []struct {
		name, response string
		retry, reserve bool
	}{
		{"mempool full", `echo '{"txhash":"` + deliveryHash + `","codespace":"sdk","code":20}'`, true, false},
		{"too large", `echo '{"txhash":"` + deliveryHash + `","codespace":"sdk","code":21}'`, false, false},
		{"ante gas", `echo '{"txhash":"` + deliveryHash + `","codespace":"sdk","code":11}'`, false, false},
		{"module refusal", `echo '{"txhash":"` + deliveryHash + `","codespace":"jobs","code":32}'`, false, false},
		{"unauthorized", `echo '{"txhash":"` + deliveryHash + `","codespace":"sdk","code":4}'`, false, false},
		{"already in cache", `echo '{"txhash":"` + deliveryHash + `","codespace":"sdk","code":19}'`, false, true},
		{"dns", `echo 'post failed: Post "http://nonexistent-host.invalid:26657": dial tcp: lookup nonexistent-host.invalid on 192.0.2.53:53: no such host' >&2; exit 1`, true, false},
		{"temporary dns", `echo 'post failed: Post "http://node": dial tcp: lookup node: Temporary failure in name resolution' >&2; exit 1`, true, false},
		{"resolver timeout", `echo 'post failed: Post "http://node": dial tcp: lookup node on 127.0.0.53:53: i/o timeout' >&2; exit 1`, true, false},
		{"resolver read timeout", `echo 'post failed: Post "http://node": dial tcp: lookup node on 127.0.0.53:53: read udp 127.0.0.1:42->127.0.0.53:53: i/o timeout' >&2; exit 1`, true, false},
		{"resolver failure", `echo 'post failed: Post "http://node": dial tcp: lookup node on 127.0.0.53:53: server misbehaving' >&2; exit 1`, true, false},
		{"connect timeout", `echo 'post failed: Post "http://node": dial tcp 127.0.0.1:1: connect: connection timed out' >&2; exit 1`, true, false},
		{"reply timeout", `echo 'post failed: Post "http://node": read tcp 127.0.0.1:42->127.0.0.1:1: i/o timeout' >&2; exit 1`, false, true},
		{"reply lost after a key warning", `printf 'post failed: unexpected EOF\nError: key with name m1 not found\n' >&2; exit 1`, false, true},
		{"dial refused", `echo 'Error: post failed: Post "http://localhost:26657": dial tcp 127.0.0.1:26657: connect: connection refused' >&2; exit 1`, true, false},
		{"plain dial refusal", `echo 'post failed: Post "http://localhost:26657": dial tcp 127.0.0.1:26657: connect: connection refused' >&2; exit 1`, true, false},
		{"reply lost", `echo 'Error: post failed: unexpected EOF' >&2; exit 1`, false, true},
		{"accepted", `echo '{"txhash":"` + deliveryHash + `"}'`, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, sent := settlementFixture(t, `
job=$(cat "$MINER_WORLD/current")
case "$*" in
  "query jobs list-job"*) printf '{"job":[{"job_id":"%s","state":"open"}]}' "$job"; exit ;;
  "query jobs get-job"*) printf '{"job":{"job_id":"%s","state":"open","fee":"10000"}}' "$job"; exit ;;
  "query jobs get-commit"*) printf '{"commit":{"job_id":"%s__m1","creator":"dendra1operator","result_commit":"`+deliveryHash+`"}}' "$job"; exit ;;
  "tx jobs settle-semantic"*"--dry-run"*) echo 'gas estimate: 1000000' >&2; exit ;;
  "tx jobs settle-semantic"*"-- w0 "*) echo "$job" >> "$MINER_WORLD/sent"; `+tc.response+`; exit ;;
esac`)
			now := time.Now()
			turn := func(job int, at time.Time) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(m.dir, "current"), []byte(fmt.Sprintf("w%d", job)), 0600); err != nil {
					t.Fatal(err)
				}
				m.settleAnswers(at)
			}
			log := stderrOf(t, func() { turn(0, now) })
			if got := callCount(t, sent); got != 1 {
				t.Fatalf("initial broadcasts = %d", got)
			}
			_, err := os.Stat(settlementMarker(m.dir, m.chain.ChainID, m.id, "w0"))
			if tc.retry && !errors.Is(err, os.ErrNotExist) || !tc.retry && err != nil {
				t.Errorf("retry %t, marker stat %v", tc.retry, err)
			}
			if !tc.retry && tc.name != "accepted" {
				marker := settlementMarker(m.dir, m.chain.ChainID, m.id, "w0")
				if !strings.Contains(log, marker) || !strings.Contains(log, "check") {
					t.Errorf("missing reconciliation instructions: %q", log)
				}
				turn(1, now.Add(settlementPoll))
				if got := callCount(t, sent); got != 1 {
					t.Errorf("broadcasts during pause: %d", got)
				}
			}
			if tc.retry {
				turn(0, now.Add(settlementPoll))
				if got := callCount(t, sent); got != 1 {
					t.Errorf("broadcasts during backoff = %d", got)
				}
				turn(0, now.Add(2*settlementPoll))
				if got := callCount(t, sent); got != 2 {
					t.Errorf("broadcasts after backoff = %d", got)
				}
			}
			before := callCount(t, sent)
			want := 4
			if tc.reserve {
				want--
			}
			for i := 1; i <= 4; i++ {
				turn(i, now.Add(time.Duration(i+2)*time.Minute))
			}
			if got := callCount(t, sent) - before; got != want {
				t.Errorf("further admissions before restart = %d, want %d", got, want)
			}
			m = &miner{id: m.id, address: m.address, dir: m.dir, chain: m.chain}
			turn(5, now.Add(7*time.Minute))
			if got := callCount(t, sent) - before; got != want {
				t.Fatalf("further admissions across restarts = %d, want %d", got, want)
			}
			turn(6, now.Add(2*time.Hour))
			if got := callCount(t, sent) - before; got != want+1 {
				t.Fatalf("admissions after expiry = %d, want %d", got, want+1)
			}
		})
	}
}

func TestSettlementRefusesUnreadableBudget(t *testing.T) {
	m, sent := settlementFixture(t, "")
	if err := os.WriteFile(filepath.Join(m.dir, "settlement-budget.json"), []byte("null"), 0600); err != nil {
		t.Fatal(err)
	}
	m.settleAnswers(time.Now())
	if got := callCount(t, sent); got != 0 {
		t.Fatalf("broadcasts with an unreadable budget = %d", got)
	}
}

func TestSettlementWaitsOutLegacyAttempts(t *testing.T) {
	m, sent := settlementFixture(t, "")
	old := settlementMarker(m.dir, m.chain.ChainID, m.id, "legacy")
	if err := claimSettlement(old); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	m.settleAnswers(now)
	if got := callCount(t, sent); got != 0 {
		t.Fatalf("broadcasts with an unpriced recent marker = %d", got)
	}
	m.settleAnswers(now.Add(time.Hour + settlementPoll))
	if got := callCount(t, sent); got != 1 {
		t.Fatalf("broadcasts after the legacy hour = %d", got)
	}
}

func TestSettlementRetriesAfterKeyringRepair(t *testing.T) {
	for name, diagnostic := range map[string]string{
		"missing key":       "Error: key with name m1 not found",
		"missing record":    "m1.info: key not found",
		"passphrase":        "incorrect passphrase\nEOF\ntoo many failed passphrase attempts",
		"keyring":           "error retrieving key from keyring: permission denied",
		"SDK signer lookup": "failed to convert address field to address: m1.info: key not found",
		"SDK backend open":  `couldn't open keyring for "cosmos": Specified keyring backend not available`,
	} {
		t.Run(name, func(t *testing.T) {
			m, sent := settlementFixture(t, `
case "$*" in
  "tx jobs settle-semantic"*"--dry-run"*) ;;
  "tx jobs settle-semantic"*) if [ -f "$MINER_WORLD/unavailable" ]; then cat "$MINER_WORLD/unavailable" >&2; exit 1; fi ;;
esac`)
			path := filepath.Join(m.dir, "unavailable")
			if err := os.WriteFile(path, []byte(diagnostic), 0600); err != nil {
				t.Fatal(err)
			}
			now := time.Now()
			log := stderrOf(t, func() { m.settleAnswers(now) })
			for _, part := range []string{"m1", "keyring", "check", "retry", now.Add(2 * settlementPoll).UTC().Format(time.RFC3339Nano)} {
				if !strings.Contains(log, part) {
					t.Errorf("missing %q in %q", part, log)
				}
			}
			budget, err := os.ReadFile(filepath.Join(m.dir, "settlement-budget.json"))
			if err != nil || string(budget) != "[]" {
				t.Errorf("unreleased budget: %q, %v", budget, err)
			}
			if _, err := os.Stat(settlementMarker(m.dir, "dendra", m.id, "w123")); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("unsent job still claimed: %v", err)
			}
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			m.settleAnswers(now.Add(settlementPoll))
			if got := callCount(t, sent); got != 0 {
				t.Errorf("broadcasts during pause: %d", got)
			}
			m.settleAnswers(now.Add(2 * settlementPoll))
			if got := callCount(t, sent); got != 1 {
				t.Fatalf("broadcasts after repair: %d", got)
			}
		})
	}
}

func TestSettlementPausesAfterApprovalRefusal(t *testing.T) {
	m, sent := settlementFixture(t, `
for arg in "$@"; do last="$arg"; done
case "$*" in
  "query jobs list-job"*) echo '{"job":[{"job_id":"w123","state":"open"},{"job_id":"w124","state":"open"}]}'; exit ;;
  "query jobs get-job"*) printf '{"job":{"job_id":"%s","state":"open","fee":"10000"}}' "$last"; exit ;;
  "query jobs get-commit"*) printf '{"commit":{"job_id":"%s","creator":"dendra1operator","result_commit":"`+deliveryHash+`"}}' "$last"; exit ;;
  "query bank balances"*) echo '{"balances":[{"denom":"udndr","amount":"20299"}]}'; exit ;;
esac`)
	now := time.Now()
	log := stderrOf(t, func() { m.settleAnswers(now); m.settleAnswers(now.Add(settlementPoll)) })
	for _, part := range []string{"20299", "20000", "300", "fund"} {
		if !strings.Contains(log, part) {
			t.Errorf("missing %q in %q", part, log)
		}
	}
	dry, err := os.ReadFile(filepath.Join(m.dir, "dryargs"))
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Count(string(dry), "\n"); got != 1 || callCount(t, sent) != 0 {
		t.Fatalf("simulations = %d, want one and no broadcast", got)
	}
}

func TestSettlementNamesTheHeldBudgetLock(t *testing.T) {
	m, sent := settlementFixture(t, "")
	path := filepath.Join(m.dir, "settlement-budget.json.lock")
	lock := flock.New(path)
	if err := lock.Lock(); err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	log := stderrOf(t, func() { m.settleAnswers(time.Now()) })
	if callCount(t, sent) != 0 || !strings.Contains(log, path) || !strings.Contains(log, "held") || !strings.Contains(log, "wait") {
		t.Fatalf("expected a refusal naming the held lock and when to retry: %q", log)
	}
}

func TestSettlementBackoffAfterIdle(t *testing.T) {
	m, _ := settlementFixture(t, freeRefusalShell)
	now := time.Now()
	m.settlements.pause = now.Add(-24 * time.Hour)
	m.settlements.refusals = 7
	m.settleAnswers(now)
	if !m.settlements.pause.Equal(now.Add(2 * settlementPoll)) {
		t.Fatalf("first refusal after an idle day paused for %v", m.settlements.pause.Sub(now))
	}
}

func TestSettlementEndsRefusalStreakOnAnEmptyTurn(t *testing.T) {
	m, _ := settlementFixture(t, `
case "$*" in
  "query jobs list-job"*) echo '{"job":[]}'; exit ;;
esac`)
	now := time.Now()
	m.settlements.pause = now.Add(-time.Second)
	m.settlements.refusals = 3
	m.settleAnswers(now)
	if m.settlements.refusals != 0 {
		t.Fatalf("refusals after an empty turn = %d", m.settlements.refusals)
	}
}

func TestSettlementReleasesAnIncompleteClaim(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "attempt")
	if err := os.Chmod(dir, 0300); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0700) })
	if f, err := os.Open(dir); err == nil {
		f.Close()
		t.Skip("the current user can read a write-only directory")
	}
	if err := claimSettlement(marker); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("want directory sync failure, got %v", err)
	}
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := claimSettlement(marker); err != nil {
		t.Fatalf("claim after repair: %v", err)
	}
}
