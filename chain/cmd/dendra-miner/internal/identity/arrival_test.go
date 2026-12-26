package identity

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/account"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/status"
)

// The path of a newcomer (R273, R275, audit of the genesis B1 and B3): a fresh key, 0 DNDR, no account on the chain.
// The fake CLI is a chain that refuses a create-miner from a key it has no account for, as the SDK's ante handler does
// (x/auth/ante/fee.go, GetSignerAcc), and answers the required-stake query of x/jobs; the account service is an HTTP
// bench that opens the account the way the account service does, with a transfer of 1 udndr.

const wallet2 = "dendra1zg69v7ys40x77y352eufp27daufrg4nchjptq5"

// arrivalChain is the fake chain of an arrival. required is the query's answer for every role ("" leaves the stake
// out, the proto3 zero; "unknown" is a binary without the query), roleMin the role's minimum; balance is the machine
// key's udndr. The files of its directory are its state: account, registered (the stake), payout.
type arrivalChain struct {
	required, roleMin, balance string
	creator                    string
	account                    bool
	blockTime                  int64
	// rampStart and rampEnd, when rampEnd is set, make the chain's ramp of the welcome (entry stake 0): the query
	// answers the stake of the time it is asked for, as x/jobs/keeper/stake.go::requiredStake does, and the params
	// carry the same ramp. required is then not read.
	rampStart, rampEnd int64
	// cliff ends the open phase when the ramp ends (end_time = ramp_end_time), the shape decided for the mainnet,
	// where ramp_start_time = ramp_end_time = end_time = genesis + 30 days (app/genesis_mainnet_decided_table_test.go).
	cliff bool
}

func (ac arrivalChain) start(t *testing.T) string {
	t.Helper()
	if ac.creator == "" {
		ac.creator = address
	}
	// add-stake pays a fee (chaincli.WorkMessages does not exempt it): the kit refuses it without a declared price.
	t.Setenv(chaincli.GasPriceEnv, "0.025udndr")
	req := `echo '{"required_stake_udndr":"` + ac.required + `","role_min_stake_udndr":"` + ac.roleMin + `","at_time":"'"$at"'","open_phase_active":true}'`
	switch ac.required {
	case "":
		req = `echo '{"role_min_stake_udndr":"` + ac.roleMin + `","at_time":"'"$at"'","open_phase_active":true}'`
	case "unknown":
		req = `echo "Error: unknown command \"required-stake\" for \"dendrad query jobs\"" >&2; exit 1`
	}
	rampStart, rampEnd, endAt := ac.blockTime+86400, ac.blockTime+2*86400, ac.blockTime+2*86400
	if ac.rampEnd > 0 {
		rampStart, rampEnd, endAt = ac.rampStart, ac.rampEnd, ac.rampEnd+30*86400
		if ac.cliff {
			endAt = ac.rampEnd
		}
		req = fmt.Sprintf(`if [ "$at" -le %[1]d ]; then r=0; elif [ "$at" -ge %[2]d ]; then r=%[3]s; else r=$(( %[3]s * (at - %[1]d) / (%[2]d - %[1]d) )); fi
    echo '{"required_stake_udndr":"'"$r"'","role_min_stake_udndr":"%[3]s","at_time":"'"$at"'","open_phase_active":true}'`, rampStart, rampEnd, ac.roleMin)
	}
	status := fmt.Sprintf(`catching=false; [ -f "$D/catching-up" ] && catching=true
    echo '{"sync_info":{"latest_block_height":"'"$(cat "$D/height" 2>/dev/null || echo 40)"'","latest_block_time":"%s","catching_up":'"$catching"'}}'`,
		time.Unix(ac.blockTime, 0).UTC().Format(time.RFC3339Nano))
	dir := fake(t, `D=$(dirname "$0")
height=""; at=""; prev=""; stake=""; payout=""; seen=0; n=0
for a in "$@"; do
  [ "$prev" = "--height" ] && height="$a"
  [ "$prev" = "--at-time" ] && at="$a"; [ "$prev" = "--payout-address" ] && payout="$a"
  if [ "$seen" = 1 ]; then n=$((n+1)); [ "$n" = 2 ] && second="$a"; [ "$n" = 4 ] && stake="$a"; fi; [ "$a" = "--" ] && seen=1; prev="$a"
done
case "$*" in
  "query jobs get-miner"*) [ -f "$D/registry-unread" ] && exit 1
    if [ -n "$height" ] && [ -f "$D/registry-at" ] && [ "$height" -ne "$(cat "$D/registry-at")" ]; then exit 1; fi
    case "$*" in
      *"--height "*) record="$D/registered" ;;
      *) record="$D/registry-latest-stale"; [ -f "$record" ] || record="$D/registered" ;;
    esac
    if [ -f "$record" ]; then echo '{"miner":{"miner_id":"dm1x","creator":"`+ac.creator+`","operator":"`+address+`","region":"eu","stake":"'"$(cat "$record")"'","payout_address":"'"$(cat "$D/payout" 2>/dev/null)"'"}}'; else echo "Error: rpc error: code = NotFound desc = not found" >&2; exit 1; fi ;;
  "query auth account"*) if [ -f "$D/account" ]; then
    if [ -f "$D/block-add-marker" ]; then mkdir "$(cat "$D/block-add-marker")" || exit 1; fi
    if [ -f "$D/move-stake-dir" ]; then
      stake_dir=$(cat "$D/move-stake-dir")
      mv "$stake_dir" "$stake_dir-away" || exit 1
    fi
    seq=$(cat "$D/sequence" 2>/dev/null || echo 0)
    if [ "$seq" = "omitted" ]; then seq=""; else seq=',"sequence":"'"$seq"'"'; fi
    echo '{"account":{"type":"/cosmos.auth.v1beta1.BaseAccount","value":{"address":"`+address+`","account_number":"7"'"$seq"'}}}'
    else echo "Error: rpc error: code = NotFound desc = account `+address+` not found" >&2; exit 1; fi ;;
  "query jobs required-stake"*) [ -f "$D/role-unread" ] && exit 1; `+req+` ;;
  "query jobs params"*) [ -f "$D/role-unread" ] && exit 1; echo '{"params":{"min_stake":"20000000","open_phase":{"enabled":true,"ramp_start_time":"`+fmt.Sprint(rampStart)+`","ramp_end_time":"`+fmt.Sprint(rampEnd)+`","end_time":"`+fmt.Sprint(endAt)+`"}}}' ;;
  "status"*) `+status+` ;;
  "query bank balances"*) echo '{"balances":[{"denom":"udndr","amount":"`+ac.balance+`"}]}' ;;
  "query tx"*) [ -f "$D/tx-missing" ] && exit 1
    hash="`+strings.Repeat("AB", 32)+`"
    if [ -f "$D/query-old-tx-missing" ]; then
      [ "$3" = "$hash" ] && exit 1
      hash="`+strings.Repeat("CD", 32)+`"
    fi
    height=41; [ -f "$D/tx-height-zero" ] && height=0
    code=$(cat "$D/tx-code" 2>/dev/null || echo 0)
    if [ -f "$D/block-add-removal" ]; then
      marker=$(cat "$D/block-add-removal")
      rm "$marker" && mkdir "$marker" && touch "$marker/keep" || exit 1
    fi
    echo '{"txhash":"'"$hash"'","height":"'"$height"'","code":'"$code"'}' ;;
  "tx jobs create-miner"*|"tx jobs update-miner"*)
    if [ ! -f "$D/account" ]; then echo "Error: rpc error: code = NotFound desc = account `+address+` not found: key not found" >&2; exit 1; fi
    case "$*" in "tx jobs create-miner"*) echo "$stake" >> "$D/stakes.log"; echo "$stake" > "$D/registered" ;; esac
    [ -n "$payout" ] && printf '%s' "$payout" > "$D/payout"
    echo '{"txhash":"`+strings.Repeat("AB", 32)+`","code":0}' ;;
  "tx jobs add-stake"*) [ -f "$D/simulate-fail" ] && { echo "Error: rpc unavailable during simulation" >&2; exit 1; }
    echo "$second" >> "$D/added.log"
    [ -f "$D/add-refused" ] && { echo '{"txhash":"`+strings.Repeat("AB", 32)+`","code":5,"raw_log":"insufficient funds"}'; exit 0; }
    [ -f "$D/add-cached" ] && { echo '{"txhash":"`+strings.Repeat("AB", 32)+`","code":19,"codespace":"sdk"}'; exit 0; }
    if [ -f "$D/sequence-mismatch" ]; then
      rm "$D/sequence-mismatch"
      echo 5000000 > "$D/registered"
      echo '{"txhash":"`+strings.Repeat("AB", 32)+`","code":32,"codespace":"sdk","raw_log":"account sequence mismatch"}'
      exit 0
    fi
    [ -f "$D/lost-add-answer" ] && { echo "timed out waiting for tx to be included in a block" >&2; exit 1; }
    [ -f "$D/stale-stake" ] || echo $(( $(cat "$D/registered") + second )) > "$D/registered"
    hash="`+strings.Repeat("AB", 32)+`"
    [ -f "$D/query-old-tx-missing" ] && hash="`+strings.Repeat("CD", 32)+`"
    echo '{"txhash":"'"$hash"'","code":0}' ;;
  *) exit 9 ;;
esac`)
	if ac.account {
		touchFile(t, dir, "account")
	}
	return dir
}

func touchFile(t *testing.T, dir, name string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), nil, 0600); err != nil {
		t.Fatal(err)
	}
}

// accountBench is the account service: it answers status and body, and opens the account (the file account of the
// chain's directory) when it answers 200 and open is true.
func accountBench(t *testing.T, dir string, status int, body string, open bool, asked *int) *account.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*asked++
		b, _ := io.ReadAll(r.Body)
		if string(b) != `{"address":"`+address+`"}` {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":"bad_address"}`)
			return
		}
		if status == http.StatusOK && open {
			touchFile(t, dir, "account")
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return &account.Client{URL: srv.URL + "/account/v1/open", Now: func() time.Time { return time.Unix(arrivalAt, 0) }}
}

// arrivalAt is 21:15 UTC: the account service's daily cap starts again 2h45m later.
const arrivalAt = int64(1_796_159_700)

func arrivalRegistrar(log io.Writer, acc *account.Client) *Registrar {
	return &Registrar{Chain: &chaincli.Chain{ChainID: "bench-1", ID: "dm1x", Backend: "test"}, ID: "dm1x", Addr: address,
		EncPub: "aa", VRFPub: "bb", Payout: wallet2, StakeAuto: true, AutoStake: true, Accounts: acc, Log: log,
		Sleep: func(time.Duration) {}, Now: func() time.Time { return time.Unix(arrivalAt, 0) }}
}

var opened = `{"txhash":"` + strings.Repeat("CD", 32) + `","amount_udndr":1}`

// The newcomer of the first 30 days: no account, 0 DNDR, a chain that asks 0. The service opens the account, the
// miner registers at 0 with the default settings, and the chain pays this machine's key until the stake reaches the
// role's minimum (auto-stake).
func TestNewcomerRegistersAtZeroAfterTheServiceOpensItsAccount(t *testing.T) {
	var log bytes.Buffer
	ac := arrivalChain{required: "0", roleMin: "20000000", balance: "0", blockTime: arrivalAt}
	dir := ac.start(t)
	asked := 0
	r := arrivalRegistrar(&log, accountBench(t, dir, 200, opened, true, &asked))
	d := r.Step(time.Unix(arrivalAt, 0), false)
	if d.State != Registered || d.Reason != "" || d.RetryAt != 0 {
		t.Fatalf("%+v\n%s", d, log.String())
	}
	if asked != 1 {
		t.Fatalf("the account service was asked %d times", asked)
	}
	if got := stakesSent(t, dir); got != "0" {
		t.Fatalf("stakes sent %q", got)
	}
	c := calls(t, dir)
	if !strings.Contains(c, fmt.Sprintf("query jobs required-stake --at-time %d ", arrivalAt+LowStakeMargin)) || !strings.Contains(c, "-- miner") {
		t.Fatalf("the required stake was not read at the time the transaction lands:\n%s", c)
	}
	if strings.Contains(strings.Join(txCalls(t, dir, "create-miner"), "\n"), "--payout-address") {
		t.Fatal("the registration names the wallet while the stake is under the role's minimum")
	}
	if !strings.Contains(log.String(), "until the miner's stake reaches 20 DNDR (20000000 udndr), the minimum of a miner") ||
		!strings.Contains(log.String(), "registering at 0 DNDR") {
		t.Fatal(log.String())
	}
}

// Each answer of the account service has its own state, its own line and its own next attempt; none sends a
// transaction.
func TestNewcomerAccountServiceAnswers(t *testing.T) {
	cases := []struct {
		name, body   string
		status       int
		open         bool
		state, why   string
		retryAt      int64
		lineContains string
	}{
		{"daily cap", `{"error":"daily_cap"}`, 429, false, Deferred, "account_daily_cap", time.Unix(arrivalAt, 0).UTC().Truncate(24 * time.Hour).Add(24 * time.Hour).Unix(), "00:00 UTC, in 2h45m"},
		{"unavailable", `{"error":"unavailable"}`, 503, false, Deferred, "account_unavailable", arrivalAt + int64(account.RetryLater.Seconds()), "unavailable for now"},
		{"bad address", `{"error":"bad_address"}`, 400, false, Refused, "account_bad_address", arrivalAt + int64(RegisterRetry.Seconds()), "refused this machine's address"},
		{"opened, not shown yet", opened, 200, false, Deferred, "account_pending", arrivalAt + int64(AccountPendingRetry.Seconds()), "does not show the account yet"},
		{"no contract answer", `<html></html>`, 502, false, Deferred, "account_unavailable", arrivalAt + int64(account.RetryLater.Seconds()), "without the JSON"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var log bytes.Buffer
			dir := arrivalChain{required: "0", roleMin: "20000000", balance: "0", blockTime: arrivalAt}.start(t)
			asked := 0
			r := arrivalRegistrar(&log, accountBench(t, dir, c.status, c.body, c.open, &asked))
			d := r.Step(time.Unix(arrivalAt, 0), false)
			if d.State != c.state || d.Reason != c.why || d.RetryAt != c.retryAt || !strings.Contains(log.String(), c.lineContains) {
				t.Fatalf("%+v (want retry %d)\n%s", d, c.retryAt, log.String())
			}
			if strings.Contains(calls(t, dir), "tx jobs") {
				t.Fatal("a transaction was sent without an account")
			}
		})
	}
}

// An account the chain already has asks the service nothing; already_exists from the service registers too.
func TestNewcomerAccountAlreadyThere(t *testing.T) {
	dir := arrivalChain{required: "0", roleMin: "20000000", balance: "1", account: true, blockTime: arrivalAt}.start(t)
	asked := 0
	if st, why := arrivalRegistrar(io.Discard, accountBench(t, dir, 200, opened, true, &asked)).Attempt(); st != Registered || asked != 0 {
		t.Fatalf("%s %s, asked %d", st, why, asked)
	}
	dir = arrivalChain{required: "0", roleMin: "20000000", balance: "1", blockTime: arrivalAt}.start(t)
	bench := accountBench(t, dir, 409, `{"error":"already_exists"}`, false, &asked)
	touch := func(time.Duration) { touchFile(t, dir, "account") } // the node catches up with the account
	r := arrivalRegistrar(io.Discard, bench)
	r.Sleep = touch
	if st, why := r.Attempt(); st != Registered {
		t.Fatalf("%s %s", st, why)
	}
}

// The stake of the day, read from the chain: in the ramp, a stake the key does not hold defers and says so in DNDR;
// one above an explicit stake_max is refused; with the key funded the registration carries exactly the stake asked.
// A chain without the query is read through its params, the same rule; a proto3 answer that omits the stake is 0.
func TestNewcomerStakeOfTheDay(t *testing.T) {
	cases := []struct {
		name     string
		chain    arrivalChain
		auto     bool
		stakeMax uint64
		state    string
		why      string
		sent     string
		line     string
	}{
		{"in the ramp, unfunded", arrivalChain{required: "19333333", roleMin: "20000000", balance: "0"}, true, 0, Deferred, "stake_unfunded", "", "requires a stake of 19.333333 DNDR (19333333 udndr) to register a miner now, and this machine's key " + address + " holds 0 DNDR (0 udndr)"},
		{"in the ramp, funded", arrivalChain{required: "19333333", roleMin: "20000000", balance: "19333333"}, true, 0, Registered, "", "19333333", "registering at the stake the chain requires of a miner now, 19.333333 DNDR"},
		{"above an explicit stake_max", arrivalChain{required: "10000000", roleMin: "20000000", balance: "15000000"}, false, 5000000, Refused, "stake_above_cap", "", "above stake_max 5 DNDR (5000000 udndr): no registration was attempted. Raise stake_max to register. `bash deploy/mainnet-miner/install.sh --network mainnet --stake-max 10000000` shows the plan"},
		{"an explicit stake_max of 0 during the welcome", arrivalChain{required: "0", roleMin: "20000000", balance: "0"}, false, 0, Registered, "", "0", "registering at 0 DNDR"},
		{"the stake omitted is 0", arrivalChain{required: "", roleMin: "20000000", balance: "0"}, true, 0, Registered, "", "0", "registering at 0 DNDR"},
		{"a chain without the query", arrivalChain{required: "unknown", balance: "0"}, true, 0, Registered, "", "0", "registering at 0 DNDR"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var log bytes.Buffer
			c.chain.account, c.chain.blockTime = true, arrivalAt
			dir := c.chain.start(t)
			r := arrivalRegistrar(&log, nil)
			r.StakeAuto, r.StakeMax = c.auto, c.stakeMax
			st, why := r.Attempt()
			if st != c.state || why != c.why || stakesSent(t, dir) != c.sent || !strings.Contains(log.String(), c.line) {
				t.Fatalf("%s %s, sent %q\n%s", st, why, stakesSent(t, dir), log.String())
			}
		})
	}
}

// A miner that judges reads the stake of both roles; --no-auto-stake names the wallet from the first registration.
func TestNewcomerRoleAndNoAutoStake(t *testing.T) {
	dir := arrivalChain{required: "0", roleMin: "20000000", balance: "0", account: true, blockTime: arrivalAt}.start(t)
	r := arrivalRegistrar(io.Discard, nil)
	r.Role, r.AutoStake = RoleBoth, false
	if st, why := r.Attempt(); st != Registered {
		t.Fatalf("%s %s", st, why)
	}
	if !strings.Contains(calls(t, dir), "-- both") {
		t.Fatal(calls(t, dir))
	}
	sent := txCalls(t, dir, "create-miner")
	if len(sent) != 1 || !strings.Contains(sent[0], "--payout-address "+wallet2) {
		t.Fatalf("%q", sent)
	}
}

// The wallet is written once the stake reaches the role's minimum, and not before.
func TestAutoStakeWritesTheWalletAtTheRoleMinimum(t *testing.T) {
	dir := arrivalChain{required: "0", roleMin: "20000000", balance: "0", account: true, blockTime: arrivalAt}.start(t)
	r := arrivalRegistrar(io.Discard, nil)
	if st, _ := r.Attempt(); st != Registered {
		t.Fatal(st)
	}
	if got := txCalls(t, dir, "update-miner"); len(got) != 0 {
		t.Fatalf("the wallet was written under the minimum: %q", got)
	}
	if err := os.WriteFile(filepath.Join(dir, "registered"), []byte("20000000"), 0600); err != nil {
		t.Fatal(err)
	}
	if st, _ := r.Attempt(); st != Registered {
		t.Fatal(st)
	}
	if got := txCalls(t, dir, "update-miner"); len(got) != 1 || !strings.Contains(got[0], "--payout-address "+wallet2) {
		t.Fatalf("the wallet was not written at the minimum: %q", got)
	}
}

// A stake_max under the role's minimum is the stake the auto-stake stops at: the wallet is written once the stake
// reaches it, as the auto-stake and the sweep hold it (StakeHold), never left on this machine's key for good.
func TestAutoStakeWritesTheWalletAtStakeMax(t *testing.T) {
	dir := arrivalChain{required: "0", roleMin: "20000000", balance: "0", account: true, blockTime: arrivalAt}.start(t)
	r := arrivalRegistrar(io.Discard, nil)
	r.StakeAuto, r.StakeMax = false, 5000000
	if err := os.WriteFile(filepath.Join(dir, "registered"), []byte("4999999"), 0600); err != nil {
		t.Fatal(err)
	}
	if st, _ := r.Attempt(); st != Registered {
		t.Fatal(st)
	}
	if got := txCalls(t, dir, "update-miner"); len(got) != 0 {
		t.Fatalf("the wallet was written under stake_max: %q", got)
	}
	if err := os.WriteFile(filepath.Join(dir, "registered"), []byte("5000000"), 0600); err != nil {
		t.Fatal(err)
	}
	if st, _ := r.Attempt(); st != Registered {
		t.Fatal(st)
	}
	if got := txCalls(t, dir, "update-miner"); len(got) != 1 || !strings.Contains(got[0], "--payout-address "+wallet2) {
		t.Fatalf("the wallet was not written at stake_max: %q", got)
	}
}

// A registration whose stake reaches a stake_max under the role's minimum carries the wallet as its payout.
func TestRegistrationAtStakeMaxCarriesTheWallet(t *testing.T) {
	for _, c := range []struct {
		required string
		want     bool
	}{{"5000000", true}, {"4000000", false}} {
		dir := arrivalChain{required: c.required, roleMin: "20000000", balance: "6000000", account: true, blockTime: arrivalAt}.start(t)
		r := arrivalRegistrar(io.Discard, nil)
		r.StakeAuto, r.StakeMax = false, 5000000
		if st, why := r.Attempt(); st != Registered {
			t.Fatal(c.required, st, why)
		}
		got := txCalls(t, dir, "create-miner")
		if len(got) != 1 || strings.Contains(got[0], "--payout-address "+wallet2) != c.want {
			t.Fatalf("required %s: create-miner %q, wallet expected %v", c.required, got, c.want)
		}
	}
}

func TestStakeHold(t *testing.T) {
	for _, c := range []struct {
		roleMin, stakeMax uint64
		auto              bool
		want              uint64
	}{{20, 5, true, 20}, {20, 5, false, 5}, {20, 50, false, 20}, {20, 0, false, 0}, {0, 5, false, 0}} {
		if got := StakeHold(c.roleMin, c.stakeMax, c.auto); got != c.want {
			t.Errorf("StakeHold(%d, %d, %v) = %d, want %d", c.roleMin, c.stakeMax, c.auto, got, c.want)
		}
	}
}

func TestParseRoleStake(t *testing.T) {
	for _, doc := range []string{``, `{}`, `{"required_stake_udndr":"0"}`, `{"at_time":"99"}`,
		`{"at_time":"100","required_stake_udndr":"-1"}`, `{"at_time":"100","role_min_stake_udndr":"x"}`,
		`{"at_time":"100","open_phase_active":"yes"}`} {
		if rs, ok := ParseRoleStake([]byte(doc), 100); ok {
			t.Errorf("%q read as %+v", doc, rs)
		}
	}
	rs, ok := ParseRoleStake([]byte(`{"at_time":"100","role_min_stake_udndr":"20000000"}`), 100)
	if !ok || rs.Required != 0 || rs.RoleMin != 20000000 || rs.Source != "query" {
		t.Fatalf("%+v %v", rs, ok)
	}
	if s, why := ArrivalStake(0, 0); s != 0 || why != "" {
		t.Fatal(s, why)
	}
	if _, why := ArrivalStake(1, 0); why != "stake_above_cap" {
		t.Fatal(why)
	}
}

// The auto-stake completes the stake of the day out of the machine's balance, keeps the fees, never passes the role's
// minimum, and writes the wallet once the minimum is reached; off, it sends nothing and says why there is no work.
func TestAutoStakeCompletesTheStakeOfTheDay(t *testing.T) {
	cases := []struct {
		name, required, balance, registered string
		auto, autoStake                     bool
		stakeMax                            uint64
		state, added, line                  string
	}{
		{"in the ramp, funded", "10000000", "15000000", "0", true, true, 0, TopUpStaked, "10000000", "adding 10 DNDR (10000000 udndr)"},
		{"in the ramp, part funded", "10000000", "4020000", "0", true, true, 0, TopUpUnfunded, "4000000", "balance covered 4 DNDR"},
		{"after a conviction, at the minimum", "20000000", "30000000", "4000000", true, true, 0, TopUpStaked, "16000000", "adding 16 DNDR"},
		{"a required stake above the role's minimum: the minimum and no more", "30000000", "50000000", "0", true, true, 0, TopUpStaked, "20000000", "adding 20 DNDR"},
		{"the fees only", "10000000", "20000", "0", true, true, 0, TopUpUnfunded, "", "less than the fees it keeps"},
		{"already held", "10000000", "15000000", "10000000", true, true, 0, TopUpHeld, "", ""},
		{"within stake_max", "10000000", "15000000", "0", false, true, 3000000, TopUpStaked, "3000000", "adding 3 DNDR"},
		{"at stake_max", "10000000", "15000000", "3000000", false, true, 3000000, TopUpCapped, "", "above stake_max 3 DNDR"},
		{"auto-stake off", "10000000", "15000000", "0", true, false, 0, TopUpBelow, "", "it is out of the work draws now, and receives no work until 10 DNDR (10000000 udndr) more is staked. The welcome's ramp starts at"},
		{"auto-stake off, held", "0", "0", "0", true, false, 0, TopUpOff, "", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var log bytes.Buffer
			dir := arrivalChain{required: c.required, roleMin: "20000000", balance: c.balance, account: true, blockTime: arrivalAt}.start(t)
			if err := os.WriteFile(filepath.Join(dir, "registered"), []byte(c.registered), 0600); err != nil {
				t.Fatal(err)
			}
			r := arrivalRegistrar(&log, nil)
			r.StakeAuto, r.AutoStake, r.StakeMax = c.auto, c.autoStake, c.stakeMax
			st := r.TopUp()
			b, _ := os.ReadFile(filepath.Join(dir, "added.log"))
			if st != c.state || strings.TrimSpace(string(b)) != c.added || !strings.Contains(log.String(), c.line) {
				t.Fatalf("%s, added %q\n%s", st, b, log.String())
			}
			// The params' ramp starts a day after the block: the stake read is the one of its start, 48 hours on.
			if !strings.Contains(calls(t, dir), fmt.Sprintf("--at-time %d ", arrivalAt+86400+int64(TopUpAhead.Seconds()))) {
				t.Fatal("the required stake was not read 48 hours after the start of the ramp")
			}
			if st != TopUpStaked && c.line != "" {
				if again := r.TopUp(); again != st || strings.Count(log.String(), c.line) != 1 {
					t.Fatalf("a second pass: %s, the line said %d times\n%s", again, strings.Count(log.String(), c.line), log.String())
				}
			}
		})
	}
}

func TestDailyCapSurvivesRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "status.json")
	const id = "dm1fixture"
	const addr = wallet2
	at := time.Unix(arrivalAt, 0).UTC()
	next := account.NextUTCDay(at).Unix()
	for _, tc := range []struct {
		name, miner, address, reason string
		retry                        int64
		now                          time.Time
		want                         int64
	}{
		{"same slot", id, addr, "account_daily_cap", next, at.Add(time.Hour), next},
		{"different miner", "dm1other", addr, "account_daily_cap", next, at, 0},
		{"different address", id, "different", "account_daily_cap", next, at, 0},
		{"midnight", id, addr, "account_daily_cap", next, time.Unix(next, 0), 0},
		{"unread", id, addr, "account_unread", next, at, 0},
		{"invalid deadline", id, addr, "account_daily_cap", next + 86400, at, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := status.NewBoard()
			if err := b.Set("identity", map[string]string{"id": tc.miner, "address": tc.address}); err != nil {
				t.Fatal(err)
			}
			if err := b.Set("registration", map[string]any{"state": "deferred", "reason": tc.reason, "retry_at": tc.retry}); err != nil {
				t.Fatal(err)
			}
			doc, err := b.Document(nil, at)
			if err != nil {
				t.Fatal(err)
			}
			if err := status.Write(path, doc); err != nil {
				t.Fatal(err)
			}
			dir := fake(t, "exit 1")
			r := &Registrar{ID: id, Addr: addr, Chain: &chaincli.Chain{}}
			restored := r.RestoreAccountWait(path, tc.now)
			if got := restored.RetryAt; got != tc.want {
				t.Fatalf("got retry %d, want %d", got, tc.want)
			}
			state := r.Step(tc.now, false)
			if (calls(t, dir) == "") != (tc.want != 0) || (tc.want != 0 && state != restored) {
				t.Fatalf("registration step returned %+v after %q", state, calls(t, dir))
			}
		})
	}
}
