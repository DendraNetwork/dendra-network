package identity

import (
	"bytes"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
)

// The kit knows no location and publishes none: every create-miner and update-miner it sends or prepares carries an
// empty region (NoRegion), a record that already holds one keeps it (UpdateMiner), and a command printed for a human
// shows the empty positional quoted so that it stays one valid shell command. The dendrad fakes log "$*", so an empty
// positional is a double space.

func staleRegionRecord(creator, payout string) string {
	return strings.Replace(record(creator, payout), `"region":"us"`, `"region":"eu"`, 1)
}

// create-miner of the daemon, and update-miner of the daemon over a record that holds "eu": neither sends a region.
func TestDaemonSendsNoRegion(t *testing.T) {
	var log bytes.Buffer
	dir := payoutChain(t, "")
	if st, why := payoutRegistrar("", &log).Attempt(); st != Registered {
		t.Fatal(st, why, log.String())
	}
	create := txCalls(t, dir, "create-miner")
	tail := regexp.MustCompile(`-- dm1x ` + address + `  [0-9]+ aa$`)
	if len(create) != 1 || !tail.MatchString(create[0]) || strings.Contains(create[0], " eu ") {
		t.Fatalf("create-miner carries a region: %q", create)
	}

	log.Reset()
	dir = payoutChain(t, staleRegionRecord(address, "dendra1"+strings.Repeat("x", 38)))
	if st, why := payoutRegistrar(wallet, &log).Attempt(); st != Registered {
		t.Fatal(st, why, log.String())
	}
	update := txCalls(t, dir, "update-miner")
	if len(update) != 1 || !strings.HasSuffix(update[0], "-- dm1x "+address+"  0") || strings.Contains(update[0], " eu ") {
		t.Fatalf("update-miner carries a region: %q", update)
	}
}

// The line that names the key able to change the payout is a command to paste: the empty region is quoted.
func TestCreatorLineShowsTheEmptyRegionQuoted(t *testing.T) {
	var log bytes.Buffer
	other := "dendra1" + strings.Repeat("y", 38)
	payoutChain(t, staleRegionRecord(other, ""))
	payoutRegistrar(wallet, &log).Attempt()
	want := "update-miner dm1x " + address + " '' 0 --payout-address " + wallet + " --from <that key>"
	if !strings.Contains(log.String(), want) || strings.Contains(log.String(), " eu ") {
		t.Fatalf("want %q in:\n%s", want, log.String())
	}
}

// The identity mismatch notice prints an update-miner too: a quoted empty region, not a placeholder the shell reads as a
// redirection.
func TestMismatchNoticeShowsTheEmptyRegionQuoted(t *testing.T) {
	text := IdentityMismatchText("dm1x", "dendra1other", address, "0", "dendra1creator")
	if !strings.Contains(text, "update-miner dm1x "+address+" '' 0 --from <that key>") || strings.Contains(text, "<its region>") {
		t.Fatal(text)
	}
}

// The owner mode: the create-miner it prepares for a machine with no record, and the update-miner it prepares for a
// record that holds "eu" under another operator, carry no region, in the unsigned draft and in the printed procedure.
func TestOwnerModeSendsNoRegion(t *testing.T) {
	t.Setenv(chaincli.GasPriceEnv, "0.025udndr")
	for _, tc := range []struct{ name, sub, msg, registry string }{
		{"create", "create-miner", "MsgCreateMiner", `echo "Error: rpc error: code = NotFound desc = not found" >&2; exit 1`},
		{"update", "update-miner", "MsgUpdateMiner", `echo '` + staleRegionRecord(wallet, "") + `' | sed 's/"operator":"[^"]*"/"operator":"dendra1other"/'`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := fake(t, `case "$*" in
  "query jobs get-miner"*) `+tc.registry+` ;;
  "query jobs params"*) echo '{"params":{"min_stake":"1000"}}' ;;
  "query bank balances"*) echo '{"balances":[{"denom":"udndr","amount":"5"}]}' ;;
  "tx simulate"*) echo '{"gas_info":{"gas_used":"1000"}}' ;;
  "tx jobs `+tc.sub+`"*) echo '{"body":{"messages":[{"@type":"/dendra.jobs.v1.`+tc.msg+`","creator":"`+wallet+`","miner_id":"dm1x"}]},"signatures":[]}' ;;
  "query auth account"*) echo '{"account":{"address":"`+wallet+`","account_number":"5","sequence":"2"}}' ;;
  *) exit 9 ;;
esac`)
			var log bytes.Buffer
			w := &OwnerWait{Chain: &chaincli.Chain{ChainID: "bench-1", ID: "dm1x", Backend: "test"}, KeyDir: t.TempDir(), ID: "dm1x",
				Addr: address, Owner: wallet, EncPub: "aa", StakeMax: 1000, Log: &log}
			if ok, _, _ := w.Pass(time.Unix(100, 0)); ok || w.Prepared == nil || !*w.Prepared {
				t.Fatal(log.String())
			}
			gen := txCalls(t, dir, tc.sub)
			if len(gen) != 2 {
				t.Fatalf("%d %s produced", len(gen), tc.sub)
			}
			for _, g := range gen {
				if !strings.Contains(g, "-- dm1x "+address+"  ") || strings.Contains(g, " eu ") {
					t.Fatalf("the draft carries a region: %q", g)
				}
			}
			if !strings.Contains(log.String(), "-- dm1x "+address+" '' ") || strings.Contains(log.String(), " eu ") {
				t.Fatalf("the printed command does not show the empty region as '':\n%s", log.String())
			}
		})
	}
}
