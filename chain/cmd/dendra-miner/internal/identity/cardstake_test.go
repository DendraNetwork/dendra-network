package identity

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
)

// The stake a card allows (R227): the shared vectors of requiredStake, and the Registrar over the kit's fake CLI with
// an attestor that answers what each case says.

type vector struct {
	Name      string          `json:"name"`
	MinStake  string          `json:"min_stake"`
	OpenPhase json.RawMessage `json:"open_phase"`
	Now       string          `json:"now"`
	Want      string          `json:"want"`
}

// paramsOf is the params document of a vector, as `dendrad query jobs params --output json` writes it.
func paramsOf(v vector) []byte {
	doc := `{"params":{"min_stake":"` + v.MinStake + `"`
	if len(v.OpenPhase) > 0 {
		doc += `,"open_phase":` + string(v.OpenPhase)
	}
	return []byte(doc + `}}`)
}

func TestRequiredStakeVectors(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "required_stake_vectors.json"))
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Vectors []vector `json:"vectors"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil || len(doc.Vectors) < 20 {
		t.Fatalf("the vectors are not read: %v (%d)", err, len(doc.Vectors))
	}
	for _, v := range doc.Vectors {
		sp, ok := ParseStakeParams(paramsOf(v))
		if !ok {
			t.Fatalf("%s: the params are not read", v.Name)
		}
		now, err1 := strconv.ParseInt(v.Now, 10, 64)
		want, err2 := strconv.ParseUint(v.Want, 10, 64)
		if err1 != nil || err2 != nil {
			t.Fatalf("%s: a vector that does not parse", v.Name)
		}
		if got := RequiredStake(sp.MinStake, sp.Open, now); got != want {
			t.Errorf("%s: %d, the chain's rule says %d", v.Name, got, want)
		}
	}
}

// A params document that is not read is no open phase taken: ok false, and the stake stays min_stake.
func TestStakeParamsNotReadAreNotGuessed(t *testing.T) {
	for _, doc := range []string{``, `[]`, `{}`, `{"params":null}`, `{"params":{"min_stake":"abc"}}`,
		`{"params":{"min_stake":"-1"}}`, `{"params":{"min_stake":"30","open_phase":"on"}}`,
		`{"params":{"min_stake":"30","open_phase":{"enabled":"true"}}}`,
		`{"params":{"min_stake":"30","open_phase":{"enabled":true,"entry_stake_udndr":"-1"}}}`,
		`{"params":{"min_stake":"30","open_phase":{"enabled":true,"ramp_start_time":"1.5"}}}`,
		`{"params":{"min_stake":"30","open_phase":{"enabled":true,"ramp_end_time":true}}}`,
		`{"params":{"min_stake":"30","open_phase":{"enabled":true,"end_time":{"seconds":"9"}}}}`,
		`{"params":{"min_stake":"30","open_phase":{"enabled":true,"end_time":"99999999999999999999"}}}`} {
		if sp, ok := ParseStakeParams([]byte(doc)); ok {
			t.Errorf("%s was read as %+v", doc, sp)
		}
	}
	sp, ok := ParseStakeParams([]byte(`{"params":{"min_stake":"30","open_phase":{"enabled":true,"end_time":"9"}}}`))
	if !ok || sp.MinStake != 30 || !sp.Open.Enabled || sp.Open.EndAt != 9 || sp.Open.EntryStake != 0 {
		t.Fatalf("absent fields are the proto3 zero: %+v %v", sp, ok)
	}
}

type benchAttester struct {
	configured, answer bool
	asked              int
}

func (a *benchAttester) Configured() bool { return a.configured }
func (a *benchAttester) Attest() bool     { a.asked++; return a.answer }

// stakeChain is the kit's fake CLI for a registration: params (minStake, an open phase or none), the node's status at
// blockTime, a registry that holds the miner once a create-miner carried at least accept, and the stakes sent in
// stakes.log. status "down" or params "down" answer nothing; status "catching" is a node catching up.
type stakeChain struct {
	minStake, openPhase, status string
	blockTime                   int64
	accept                      int64
	registeredAt                int64 // > -1: the miner is registered at that stake from the start
}

func (sc stakeChain) start(t *testing.T) string {
	t.Helper()
	params := `echo '{"params":{"min_stake":"` + sc.minStake + `"` + sc.openPhase + `}}'`
	if sc.minStake == "down" {
		params = `echo "Error: rpc error: code = Unavailable desc = down" >&2; exit 1`
	}
	status := fmt.Sprintf(`echo '{"sync_info":{"latest_block_height":"40","latest_block_time":"%s","catching_up":%v}}'`,
		time.Unix(sc.blockTime, 0).UTC().Format(time.RFC3339Nano), sc.status == "catching")
	if sc.status == "down" {
		status = `echo "Error: down" >&2; exit 1`
	}
	dir := fake(t, `D=$(dirname "$0")
stake=""; seen=0; n=0
for a in "$@"; do if [ "$seen" = 1 ]; then n=$((n+1)); [ "$n" = 4 ] && stake="$a"; fi; [ "$a" = "--" ] && seen=1; done
case "$*" in
  "query jobs get-miner"*) if [ -f "$D/registered" ]; then echo '{"miner":{"miner_id":"dm1x","operator":"`+address+`","creator":"`+address+`","stake":"'"$(cat "$D/registered")"'"}}'; else echo "Error: rpc error: code = NotFound desc = not found" >&2; exit 1; fi ;;
  "query jobs params"*) `+params+` ;;
  "status"*) `+status+` ;;
  "query bank balances"*) echo '{"balances":[{"denom":"udndr","amount":"100000000"}]}' ;;
  "query tx"*) echo '{"txhash":"`+strings.Repeat("AB", 32)+`","height":"41","code":0}' ;;
  "tx jobs create-miner"*) echo "$stake" >> "$D/stakes.log"; if [ "$stake" -ge `+strconv.FormatInt(sc.accept, 10)+` ]; then echo "$stake" > "$D/registered"; fi; echo '{"txhash":"`+strings.Repeat("AB", 32)+`","code":0}' ;;
  *) echo '{"txhash":"`+strings.Repeat("AB", 32)+`","code":0}' ;;
esac`)
	if sc.registeredAt >= 0 {
		if err := os.WriteFile(filepath.Join(dir, "registered"), []byte(strconv.FormatInt(sc.registeredAt, 10)), 0600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func stakesSent(t *testing.T, dir string) string {
	b, _ := os.ReadFile(filepath.Join(dir, "stakes.log"))
	return strings.Join(strings.Fields(string(b)), " ")
}

func benchRegistrar(a Attester, stakeMax uint64) *Registrar {
	return &Registrar{Chain: &chaincli.Chain{ChainID: "bench-1", ID: "dm1x", Backend: "test"}, ID: "dm1x", Addr: address,
		EncPub: "aa", VRFPub: "bb", StakeMax: stakeMax, Sleep: func(time.Duration) {}, Attest: a}
}

const (
	blockAt  = int64(1_800_000_000)
	minStake = "30000000"
)

// openRamp is an open phase whose entry stake rises from 0 to min_stake over 10000 s, 1000 s of it gone at blockAt:
// the chain requires 30000000 x 1300 / 10000 = 3900000 at blockAt + LowStakeMargin.
func openRamp() string {
	return fmt.Sprintf(`,"open_phase":{"enabled":true,"ramp_start_time":"%d","ramp_end_time":"%d","end_time":"%d"}`,
		blockAt-1000, blockAt+9000, blockAt+20000)
}

// openWelcome is an open phase whose entry stake is 0 for the whole of it (R189's launch schedule).
func openWelcome() string {
	return fmt.Sprintf(`,"open_phase":{"enabled":true,"ramp_start_time":"%d","ramp_end_time":"%d","end_time":"%d"}`,
		blockAt+10*86400, blockAt+20*86400, blockAt+30*86400)
}

// Since R273 every registration carries the stake the chain requires at the time it lands, card or not: the card
// only keeps the registration out of the cap (x/jobs/keeper/msg_server_open_phase.go::admitRegistration), so the
// attestor is asked under min_stake and its answer never changes the stake. This fake chain has no required-stake
// query: the kit applies the miner's rule to the params (ReadRoleStake). A block time it cannot read, or a node
// catching up, leaves the stake unread and nothing is sent: the stake is the chain's answer, never a guess.
func TestRegistrarStakeOfEachAnswer(t *testing.T) {
	cases := []struct {
		name          string
		chain         stakeChain
		attester      *benchAttester
		nilAttester   bool
		stakeMax      uint64
		state, reason string
		sent          string
		asked         int
	}{
		{"no attestor", stakeChain{minStake: minStake, openPhase: openWelcome()}, nil, true, 40000000, Registered, "", "0", 0},
		{"an attestor not configured", stakeChain{minStake: minStake, openPhase: openWelcome()}, &benchAttester{answer: true}, false, 40000000, Registered, "", "0", 0},
		{"no statement read", stakeChain{minStake: minStake, openPhase: openWelcome()}, &benchAttester{configured: true}, false, 40000000, Registered, "", "0", 1},
		{"a statement, entry 0", stakeChain{minStake: minStake, openPhase: openWelcome()}, &benchAttester{configured: true, answer: true}, false, 40000000, Registered, "", "0", 1},
		{"a statement, in the ramp", stakeChain{minStake: minStake, openPhase: openRamp()}, &benchAttester{configured: true, answer: true}, false, 40000000, Registered, "", "3900000", 1},
		{"no statement, in the ramp", stakeChain{minStake: minStake, openPhase: openRamp()}, &benchAttester{configured: true}, false, 5000000, Registered, "", "3900000", 1},
		{"a statement, no open phase", stakeChain{minStake: minStake}, &benchAttester{configured: true, answer: true}, false, 40000000, Registered, "", minStake, 0},
		{"a statement, the phase over", stakeChain{minStake: minStake, openPhase: fmt.Sprintf(`,"open_phase":{"enabled":true,"end_time":"%d"}`, blockAt-1)}, &benchAttester{configured: true, answer: true}, false, 40000000, Registered, "", minStake, 0},
		{"the open phase not read", stakeChain{minStake: minStake, openPhase: `,"open_phase":"on"`}, &benchAttester{configured: true, answer: true}, false, 40000000, Unread, "params_unread", "", 0},
		{"the block time not read", stakeChain{minStake: minStake, openPhase: openWelcome(), status: "down"}, &benchAttester{configured: true, answer: true}, false, 40000000, Unread, "params_unread", "", 0},
		{"the node catching up", stakeChain{minStake: minStake, openPhase: openWelcome(), status: "catching"}, &benchAttester{configured: true, answer: true}, false, 40000000, Unread, "params_unread", "", 0},
		{"stake_max below the required stake", stakeChain{minStake: minStake, openPhase: openRamp()}, &benchAttester{configured: true, answer: true}, false, 3000000, Refused, "stake_above_cap", "", 0},
		{"stake_max between the required stake and min_stake", stakeChain{minStake: minStake, openPhase: openRamp()}, &benchAttester{configured: true, answer: true}, false, 5000000, Registered, "", "3900000", 1},
		{"min_stake 0", stakeChain{minStake: "0", openPhase: openWelcome()}, &benchAttester{configured: true, answer: true}, false, 40000000, Registered, "", "0", 0},
		{"the params not read", stakeChain{minStake: "down"}, &benchAttester{configured: true, answer: true}, false, 40000000, Unread, "params_unread", "", 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			c.chain.blockTime, c.chain.accept, c.chain.registeredAt = blockAt, 0, -1
			dir := c.chain.start(t)
			var a Attester
			if !c.nilAttester {
				a = c.attester
			}
			r := benchRegistrar(a, c.stakeMax)
			st, why := r.Attempt()
			if st != c.state || why != c.reason {
				t.Fatalf("%s %s", st, why)
			}
			if got := stakesSent(t, dir); got != c.sent {
				t.Fatalf("stakes sent %q, want %q", got, c.sent)
			}
			if c.attester != nil && c.attester.asked != c.asked {
				t.Fatalf("the attestor was asked %d times, want %d", c.attester.asked, c.asked)
			}
		})
	}
}

// A registration the chain does not take is never sent again at a stake the kit guesses: before R273 the kit fell
// back to min_stake, which a newcomer at 0 DNDR cannot pay. The next attempt reads the chain again and sends what it
// requires, the same stake while the chain asks the same.
func TestRegistrarRefusedRegistrationKeepsTheRequiredStake(t *testing.T) {
	sc := stakeChain{minStake: minStake, openPhase: openWelcome(), blockTime: blockAt, accept: 30000000, registeredAt: -1}
	dir := sc.start(t)
	a := &benchAttester{configured: true, answer: true}
	r := benchRegistrar(a, 40000000)
	if st, why := r.Attempt(); st != Refused || why != "chain_refused" {
		t.Fatalf("the registration refused: %s %s", st, why)
	}
	if got := stakesSent(t, dir); got != "0 0 0" {
		t.Fatalf("first attempt sent %q", got)
	}
	if st, why := r.Attempt(); st != Refused || why != "chain_refused" {
		t.Fatalf("the next attempt: %s %s", st, why)
	}
	if got := stakesSent(t, dir); got != "0 0 0 0 0 0" {
		t.Fatalf("the next attempt sent %q, a stake the chain does not require", got)
	}
}

func TestRegistrarRenewsTheCardOnlyUnderMinStake(t *testing.T) {
	cases := []struct {
		name       string
		chain      stakeChain
		configured bool
		asked      int
	}{
		{"registered at 0", stakeChain{minStake: minStake, registeredAt: 0}, true, 1},
		{"registered under min_stake", stakeChain{minStake: minStake, registeredAt: 29999999}, true, 1},
		{"registered at min_stake", stakeChain{minStake: minStake, registeredAt: 30000000}, true, 0},
		{"registered above min_stake", stakeChain{minStake: minStake, registeredAt: 50000000}, true, 0},
		{"not registered", stakeChain{minStake: minStake, registeredAt: -1}, true, 0},
		{"min_stake not read", stakeChain{minStake: "down", registeredAt: 0}, true, 0},
		{"no attestor", stakeChain{minStake: minStake, registeredAt: 0}, false, 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			c.chain.blockTime = blockAt
			c.chain.start(t)
			a := &benchAttester{configured: c.configured, answer: true}
			r := benchRegistrar(a, 40000000)
			if asked := r.RenewCard(); asked != (c.asked == 1) || a.asked != c.asked {
				t.Fatalf("asked=%v, the attestor %d times, want %d", asked, a.asked, c.asked)
			}
		})
	}
	// No attester at all asks nothing.
	if benchRegistrar(nil, 40000000).RenewCard() {
		t.Fatal("a Registrar without an attestor asked")
	}
}
