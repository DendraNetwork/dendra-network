package presence

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/status"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

const resumeChallenge = "ab12"

// notFound is how the chain CLI reports a hash the node's index does not hold (CometBFT rpc/core/tx.go).
func notFound(h string) Answer {
	return Answer{Ran: true, Code: 1, Err: "Error: RPC error -32603 - Internal error: tx (" + h + ") not found"}
}

// interrupted makes the next send leave no answer at all, as a dropped connection does.
func interrupted(f *fakeChain) {
	f.txOut = estimate + `Error: post failed: Post "https://rpc.example": EOF`
	f.height, f.ok = 0, false
}

// delivered makes the next send land with the given height.
func delivered(f *fakeChain) {
	f.txOut = `{"txhash":"` + hash + `","code":0}`
	f.height, f.ok = 42, true
}

// restarted is a new process over the same key directory: nothing but the receipt survives.
func restarted(p *Prover) *Prover {
	return &Prover{ID: p.ID, Dir: p.Dir, VSK: p.VSK, Chain: p.Chain, Probe: p.Probe, Prove: p.Prove, Log: p.Log}
}

func TestInterruptedSendIsSentAgainInTheSameEpoch(t *testing.T) {
	f, p, _ := world(t, resumeChallenge, 0, 100, 0, 42)
	t0 := time.Unix(10000, 0)
	interrupted(f)
	p.Once(t0, nil)
	if len(f.txs) != 1 || p.record()["state"] != "pending" || p.record()["txhash"] != nil {
		t.Fatalf("setup: %d sends, receipt %v", len(f.txs), p.record())
	}
	delivered(f)
	p = restarted(p)
	if got := p.Once(t0.Add(time.Hour), nil); got != resumeChallenge || len(f.txs) != 2 || p.record()["state"] != Proven {
		t.Fatalf("a receipt with no hash was not resumed: settled %q, %d sends, receipt %v", got, len(f.txs), p.record())
	}
}

func TestHashNeverIncludedIsSentAgainInTheSameEpoch(t *testing.T) {
	f, p, _ := world(t, resumeChallenge, 0, 100, 0, 42)
	t0 := time.Unix(10000, 0)
	f.height, f.ok = 0, false
	p.Once(t0, nil)
	if len(f.txs) != 1 || p.record()["txhash"] != hash {
		t.Fatalf("setup: %d sends, receipt %v", len(f.txs), p.record())
	}
	f.answers["query tx "+hash] = notFound(hash)
	delivered(f)
	p = restarted(p)
	if got := p.Once(t0.Add(time.Hour), nil); got != resumeChallenge || len(f.txs) != 2 || p.record()["state"] != Proven {
		t.Fatalf("a hash the chain does not know was not resumed: settled %q, %d sends, receipt %v", got, len(f.txs), p.record())
	}
}

func receiptBody(t *testing.T, p *Prover, body string, mtime time.Time) {
	t.Helper()
	path := filepath.Join(p.Dir, RecordName)
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, mtime, mtime); err != nil {
		t.Fatal(err)
	}
}

func TestReceiptWithoutTimeOrCountIsResumed(t *testing.T) {
	for _, tc := range []struct{ name, body string }{
		{"no hash", `{"challenge": "` + resumeChallenge + `", "state": "pending", "epoch": 0}` + "\n"},
		{"hash never included", `{"challenge": "` + resumeChallenge + `", "state": "pending", "epoch": 0, "txhash": "` + hash + `"}` + "\n"},
	} {
		f, p, _ := world(t, resumeChallenge, 0, 100, 0, 42)
		now := time.Now()
		receiptBody(t, p, tc.body, now.Add(-time.Hour))
		f.answers["query tx "+hash] = notFound(hash)
		delivered(f)
		p.Once(now, nil)
		if len(f.txs) != 1 || p.record()["state"] != Proven {
			t.Errorf("%s: %d sends, receipt %v", tc.name, len(f.txs), p.record())
		}
		for _, mark := range []string{"sent_at", "sends"} {
			if _, has := p.record()[mark]; has && p.record()["state"] == Proven {
				t.Errorf("%s: a proven receipt carries %s", tc.name, mark)
			}
		}
	}
}

// field is a receipt field as text, "<nil>" when absent.
func field(rec map[string]any, name string) string { return fmt.Sprint(rec[name]) }

// results collects the "result" of every note, in order.
func results(p *Prover) *[]string {
	var got []string
	p.Note = func(_ string, v map[string]any) { got = append(got, fmt.Sprint(v["result"])) }
	return &got
}

func TestRestartReportsTheAcceptedPresenceProof(t *testing.T) {
	f, p, _ := world(t, resumeChallenge, 0, 100, 0, 42)
	start := time.Unix(10000, 0)
	p.Once(start, nil)
	f.answers["query tx "+hash] = Answer{Ran: true, Out: `{"txhash":"` + hash + `","code":0,"height":"42"}`}
	p = restarted(p)
	var proofs [][2]uint64
	p.Accepted = func(epoch, height uint64) { proofs = append(proofs, [2]uint64{epoch, height}) }
	got := p.Once(start.Add(time.Minute), nil)
	if got != resumeChallenge || len(f.txs) != 1 || len(proofs) != 1 || proofs[0] != [2]uint64{0, 42} {
		t.Fatalf("after restart: settled %q, sends %d, proofs %v, receipt %v", got, len(f.txs), proofs, p.record()["state"])
	}
}

func TestPendingReceiptKeepsTheLastAcceptedProof(t *testing.T) {
	f, p, _ := world(t, resumeChallenge, 0, 100, 0, 42)
	start := time.Unix(10000, 0)
	p.Once(start, nil)
	f.answers["query jobs get-avail-challenge"] = Answer{Ran: true, Out: `{"challenge":"cd34","epoch":"1","avail_epoch_blocks":"100"}`}
	f.answers["status"] = Answer{Ran: true, Out: `{"sync_info":{"latest_block_height":"110"}}`}
	interrupted(f)
	p.Once(start.Add(10*time.Minute), nil)
	p = restarted(p)
	rec := p.record()
	if rec["state"] != Pending || field(rec, "last_proven_epoch") != "0" || field(rec, "last_proven_height") != "42" {
		t.Fatalf("the pending receipt lost the previous accepted proof: %v", rec)
	}
	board := status.NewBoard()
	p.Accepted = board.NotePresenceProof
	p.ReportStoredProof()
	warned := func(now time.Time) bool {
		t.Helper()
		board.NotePresenceWindow(p.ReadPresenceWindow())
		board.NoteRelayPoll(0, errors.New("relay transport failed"), now)
		d, err := board.Document(nil, now)
		if err != nil {
			t.Fatal(err)
		}
		jobs, err := wire.Parse(d.Blocks["jobs"])
		if err != nil {
			t.Fatal(err)
		}
		return wire.Text(wire.Obj(jobs["relay_poll"])["warning"]) != ""
	}
	now := start.Add(11 * time.Minute)
	if warned(now) || !warned(now.Add(2*time.Minute)) {
		t.Fatal("the previous accepted proof did not enable the delayed warning after restart")
	}
	f.answers["status"] = Answer{Ran: true, Out: `{"sync_info":{"latest_block_height":"200"}}`}
	if warned(now.Add(3 * time.Minute)) {
		t.Fatal("the proof still counted after the last block of its window and the next")
	}
	f.answers["status"] = Answer{Ran: true, Out: `{"sync_info":{"latest_block_height":"110"}}`}
	f.answers["query jobs get-avail-challenge"] = Answer{Ran: true, Out: `{"challenge":"cd34","epoch":"1"}`}
	if warned(now.Add(4 * time.Minute)) {
		t.Fatal("the warning survived an unavailable window length")
	}
}

func TestResendWaitsForTheInclusion(t *testing.T) {
	for _, withHash := range []bool{false, true} {
		f, p, _ := world(t, resumeChallenge, 0, 100, 0, 42)
		t0 := time.Unix(10000, 0)
		if withHash {
			f.height, f.ok = 0, false
			f.answers["query tx "+hash] = notFound(hash)
		} else {
			interrupted(f)
		}
		p.Once(t0, nil)
		seen := results(p)
		p.Once(t0.Add(ResendAfter-time.Second), nil)
		if len(f.txs) != 1 || len(*seen) != 1 || (*seen)[0] != "waiting" {
			t.Fatalf("hash %v: sent again before the wait: %d sends, notes %v", withHash, len(f.txs), *seen)
		}
		p.Once(t0.Add(ResendAfter), nil)
		if len(f.txs) != 2 {
			t.Fatalf("hash %v: not sent again after the wait: %d sends", withHash, len(f.txs))
		}
	}
}

func TestReceiptKeepsTimeAndCount(t *testing.T) {
	f, p, _ := world(t, resumeChallenge, 0, 100, 0, 42)
	t0 := time.Unix(10000, 0)
	interrupted(f)
	p.Once(t0, nil)
	if r := p.record(); field(r, "sent_at") != "10000" || field(r, "sends") != "1" {
		t.Fatalf("first send: %v", r)
	}
	f.txOut = `{"txhash":"` + hash + `","code":0}`
	f.height, f.ok = 0, false
	p.Once(t0.Add(ResendAfter), nil)
	if r := p.record(); field(r, "sent_at") != "10120" || field(r, "sends") != "2" || r["txhash"] != hash {
		t.Fatalf("second send: %v", r)
	}
}

func TestLateInclusionIsNotSentAgain(t *testing.T) {
	f, p, _ := world(t, resumeChallenge, 0, 100, 0, 42)
	t0 := time.Unix(10000, 0)
	f.height, f.ok = 0, false
	p.Once(t0, nil)
	// The transaction lands after the wait has passed, before the next turn: it is read first.
	f.answers["query tx "+hash] = Answer{Ran: true, Out: `{"txhash":"` + hash + `","height":"57","code":0}`}
	if got := p.Once(t0.Add(time.Hour), nil); got != resumeChallenge || len(f.txs) != 1 || p.record()["state"] != Proven {
		t.Fatalf("a late inclusion was sent again: settled %q, %d sends, receipt %v", got, len(f.txs), p.record())
	}
	// And the one after a second send: the new hash lands late, no third send.
	f2, p2, _ := world(t, resumeChallenge, 0, 100, 0, 42)
	f2.height, f2.ok = 0, false
	f2.answers["query tx "+hash] = notFound(hash)
	p2.Once(t0, nil)
	p2.Once(t0.Add(ResendAfter), nil)
	f2.answers["query tx "+hash] = Answer{Ran: true, Out: `{"txhash":"` + hash + `","height":"58","code":0}`}
	p2.Once(t0.Add(2*ResendAfter), nil)
	if len(f2.txs) != 2 || p2.record()["state"] != Proven {
		t.Fatalf("after a resend: %d sends, receipt %v", len(f2.txs), p2.record())
	}
}

func TestRestartInTheWaitSendsNothingMore(t *testing.T) {
	f, p, _ := world(t, resumeChallenge, 0, 100, 0, 42)
	t0 := time.Unix(10000, 0)
	interrupted(f)
	p.Once(t0, nil)
	for n := 1; n <= 3; n++ {
		p = restarted(p)
		p.Once(t0.Add(time.Duration(n)*10*time.Second), nil)
	}
	if len(f.txs) != 1 {
		t.Fatalf("restarts inside the wait sent %d proofs", len(f.txs))
	}
	p = restarted(p)
	delivered(f)
	p.Once(t0.Add(ResendAfter), nil)
	if len(f.txs) != 2 || p.record()["state"] != Proven {
		t.Fatalf("after the wait: %d sends, receipt %v", len(f.txs), p.record())
	}
}

func TestWindowClosedDuringTheWaitEndsTheResend(t *testing.T) {
	f, p, _ := world(t, resumeChallenge, 0, 100, 10, 5)
	t0 := time.Unix(10000, 0)
	interrupted(f)
	p.Once(t0, nil)
	if len(f.txs) != 1 {
		t.Fatalf("setup: %d sends", len(f.txs))
	}
	f.answers["status"] = Answer{Ran: true, Out: `{"sync_info":{"latest_block_height":"60"}}`}
	delivered(f)
	got := p.Once(t0.Add(time.Hour), nil)
	if len(f.txs) != 1 || got != resumeChallenge || p.record()["state"] != WindowClosed {
		t.Fatalf("a closed window was sent into: %d sends, settled %q, receipt %v", len(f.txs), got, p.record())
	}
}

func TestUnreadChainNeverSendsAgain(t *testing.T) {
	t0 := time.Unix(10000, 0)
	unread := map[string]Answer{
		"node down":         {Ran: true, Code: 1, Err: "Error: post failed: dial tcp: connection refused"},
		"index disabled":    {Ran: true, Code: 1, Err: "Error: RPC error -32603 - Internal error: transaction indexing is disabled"},
		"another hash":      notFound(strings.Repeat("CD", 32)),
		"not started":       {},
		"not json":          {Ran: true, Out: "<html>"},
		"other transaction": {Ran: true, Out: `{"txhash":"` + strings.Repeat("CD", 32) + `","height":"5","code":0}`},
		"no height":         {Ran: true, Out: `{"txhash":"` + hash + `","code":0}`},
		"exit without json": {Ran: true, Code: 0, Out: ""},
	}
	for name, answer := range unread {
		for _, state := range []string{"pending", "proven"} {
			f, p, _ := world(t, resumeChallenge, 0, 100, 0, 42)
			receiptBody(t, p, `{"challenge": "`+resumeChallenge+`", "state": "`+state+`", "epoch": 0, "txhash": "`+hash+`"}`+"\n", t0.Add(-time.Hour))
			f.answers["query tx "+hash] = answer
			delivered(f)
			for n := 0; n < 5; n++ {
				p.Once(t0.Add(time.Duration(n)*time.Hour), nil)
			}
			if len(f.txs) != 0 {
				t.Errorf("%s, %s receipt: %d proofs sent on an unread chain", name, state, len(f.txs))
			}
		}
	}
	// No hash, and the window cannot be read: nothing is signed either.
	for _, query := range []string{"status", "query jobs params"} {
		f, p, _ := world(t, resumeChallenge, 0, 100, 0, 42)
		receiptBody(t, p, `{"challenge": "`+resumeChallenge+`", "state": "pending", "epoch": 0}`+"\n", t0.Add(-time.Hour))
		f.answers[query] = Answer{Ran: true, Code: 1, Err: "Error: down"}
		p.Once(t0, nil)
		if len(f.txs) != 0 {
			t.Errorf("%s unread: %d proofs sent", query, len(f.txs))
		}
	}
}

func TestProvenReceiptResendsOnlyWhenTheChainDeniesIt(t *testing.T) {
	t0 := time.Unix(10000, 0)
	f, p, _ := world(t, resumeChallenge, 0, 100, 0, 42)
	receiptBody(t, p, `{"challenge": "`+resumeChallenge+`", "state": "proven", "epoch": 0, "height": 42, "txhash": "`+hash+`"}`+"\n", t0.Add(-time.Hour))
	f.answers["query tx "+hash] = notFound(hash)
	delivered(f)
	p.Once(t0, nil)
	if len(f.txs) != 1 || p.record()["state"] != Proven || field(p.record(), "height") != "42" {
		t.Fatalf("a proven receipt the chain does not show was not proven again: %d sends, %v", len(f.txs), p.record())
	}
}

func TestResendsAreBoundedPerChallenge(t *testing.T) {
	f, p, logs := world(t, resumeChallenge, 0, 100, 0, 42)
	interrupted(f)
	seen := results(p)
	at := time.Unix(10000, 0)
	for turn := 0; turn < 12; turn++ {
		p.Once(at, nil)
		at = at.Add(ResendAfter)
	}
	if len(f.txs) != MaxSends {
		t.Fatalf("%d sends over twelve turns of one challenge, want %d", len(f.txs), MaxSends)
	}
	said := 0
	for _, l := range *logs {
		if strings.Contains(l, "no more is sent for this challenge") {
			said++
		}
	}
	limited := 0
	for _, r := range *seen {
		if r == "resend limit reached" {
			limited++
		}
	}
	if said != 1 || limited != 12-MaxSends {
		t.Fatalf("limit said %d times, noted %d times: %q", said, limited, *logs)
	}
	// A restart does not reset the count: it is in the receipt.
	p = restarted(p)
	p.Once(at.Add(time.Hour), nil)
	if len(f.txs) != MaxSends {
		t.Fatalf("a restart reset the limit: %d sends", len(f.txs))
	}
	// The next challenge starts again.
	f.answers["query jobs get-avail-challenge"] = Answer{Ran: true, Out: `{"challenge":"cd34","epoch":"1","avail_epoch_blocks":"100"}`}
	f.answers["status"] = Answer{Ran: true, Out: `{"sync_info":{"latest_block_height":"142"}}`}
	p.Once(at.Add(2*time.Hour), nil)
	if len(f.txs) != MaxSends+1 {
		t.Fatalf("the next challenge inherited the limit: %d sends", len(f.txs))
	}
}

func TestReceiptTimeAndCountOnDisk(t *testing.T) {
	t0 := time.Unix(10000, 0)
	cases := []struct {
		name, body string
		age        time.Duration
		sent       bool
	}{
		{"garbled count", `{"challenge": "ab12", "state": "pending", "epoch": 0, "sent_at": 1, "sends": "many"}`, time.Hour, false},
		{"zero count", `{"challenge": "ab12", "state": "pending", "epoch": 0, "sent_at": 1, "sends": 0}`, time.Hour, false},
		{"count at the limit", `{"challenge": "ab12", "state": "pending", "epoch": 0, "sent_at": 1, "sends": 3}`, time.Hour, false},
		{"count under the limit", `{"challenge": "ab12", "state": "pending", "epoch": 0, "sent_at": 1, "sends": 2}`, time.Hour, true},
		{"time in the future", `{"challenge": "ab12", "state": "pending", "epoch": 0, "sent_at": 99999999, "sends": 1}`, 0, true},
		{"recent time", `{"challenge": "ab12", "state": "pending", "epoch": 0, "sent_at": 9990, "sends": 1}`, time.Hour, false},
		{"garbled time falls back to the file", `{"challenge": "ab12", "state": "pending", "epoch": 0, "sent_at": "soon", "sends": 1}`, time.Hour, true},
		{"garbled time, fresh file", `{"challenge": "ab12", "state": "pending", "epoch": 0, "sent_at": "soon", "sends": 1}`, 0, false},
	}
	for _, tc := range cases {
		f, p, _ := world(t, resumeChallenge, 0, 100, 0, 42)
		receiptBody(t, p, tc.body+"\n", t0.Add(-tc.age))
		delivered(f)
		p.Once(t0, nil)
		if (len(f.txs) == 1) != tc.sent {
			t.Errorf("%s: %d sends, want sent=%v", tc.name, len(f.txs), tc.sent)
		}
	}
}

func TestLookupTxSaysThreeThings(t *testing.T) {
	other := strings.Repeat("CD", 32)
	for _, tc := range []struct {
		name string
		hash string
		a    Answer
		want TxLookup
	}{
		{"no hash", "", Answer{}, TxLookup{State: TxAbsent}},
		{"not a hash", "xyz", Answer{}, TxLookup{State: TxAbsent}},
		{"not found", hash, notFound(hash), TxLookup{State: TxAbsent}},
		{"not found, lower case", hash, notFound(strings.ToLower(hash)), TxLookup{State: TxAbsent}},
		{"not found on stdout", hash, Answer{Ran: true, Code: 1, Out: "tx (" + hash + ") not found"}, TxLookup{State: TxAbsent}},
		{"not found says exit 0", hash, Answer{Ran: true, Out: "tx (" + hash + ") not found"}, TxLookup{}},
		{"not found never ran", hash, Answer{Err: "tx (" + hash + ") not found"}, TxLookup{}},
		{"not found for another hash", hash, notFound(other), TxLookup{}},
		{"node down", hash, Answer{Ran: true, Code: 1, Err: "connection refused"}, TxLookup{}},
		{"included", hash, Answer{Ran: true, Out: `{"txhash":"` + hash + `","height":"9","code":0}`}, TxLookup{State: TxIncluded, Height: 9, Accepted: true, Hash: hash}},
		{"included, refused", hash, Answer{Ran: true, Out: `{"txhash":"` + hash + `","height":"9","code":7}`}, TxLookup{State: TxIncluded, Height: 9, Hash: hash}},
		{"included at height zero", hash, Answer{Ran: true, Out: `{"txhash":"` + hash + `","height":"0","code":0}`}, TxLookup{}},
		{"inclusion with a failing exit", hash, Answer{Ran: true, Code: 1, Out: `{"txhash":"` + hash + `","height":"9","code":0}`}, TxLookup{}},
	} {
		got := LookupTx(func(...string) Answer { return tc.a }, tc.hash)
		if got != tc.want {
			t.Errorf("%s: %+v, want %+v", tc.name, got, tc.want)
		}
	}
}

// gated holds the signing of one process until released, to put a second one next to it.
type gated struct {
	*fakeChain
	entered chan struct{}
	release chan struct{}
}

func (g gated) Tx(sub string, pos, flags []string) (string, error) {
	close(g.entered)
	<-g.release
	return g.fakeChain.Tx(sub, pos, flags)
}

func TestTwoProcessesSendOneProof(t *testing.T) {
	f, a, _ := world(t, resumeChallenge, 0, 100, 0, 42)
	g := gated{f, make(chan struct{}), make(chan struct{})}
	a.Chain = g
	b := restarted(a)
	b.Chain = f
	bLogs := []string{}
	b.Log = func(s string) { bLogs = append(bLogs, s) }
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		a.Once(time.Unix(10000, 0), nil)
	}()
	<-g.entered
	// The first process holds the lock and has reserved the proof; the second must neither read nor send.
	if r := a.record(); r["state"] != "pending" {
		t.Errorf("the proof was not reserved before it was sent: %v", r)
	}
	b.Once(time.Unix(10000+int64(time.Hour/time.Second), 0), nil)
	close(g.release)
	wg.Wait()
	if len(f.txs) != 1 || len(bLogs) != 1 || !strings.Contains(bLogs[0], "could not be locked") {
		t.Fatalf("%d sends, second process said %q", len(f.txs), bLogs)
	}
}

// The CLI's own words when the simulation of --gas auto is refused (the chain's refusal, as the shipped app
// answers it through the simulate service), and failures that come before any broadcast.
const (
	floorSimulation    = "Error: rpc error: code = Unknown desc = rpc error: code = Unknown desc = failed to execute message; message index: 0: this proof writes no presence, update the kit: kit version 16 is below min_kit_version 17: invalid request [x/jobs/keeper/msg_server_prove_availability.go:57] with gas used: '31490': unknown request"
	sequenceSimulation = "Error: rpc error: code = Unknown desc = rpc error: code = Unknown desc = account sequence mismatch, expected 12, got 11: incorrect account sequence [cosmos/cosmos-sdk@v0.54.4/x/auth/ante/sigverify.go:370] with gas used: '14506': unknown request"
	refusedConnection  = `Error: post failed: Post "https://rpc.example": dial tcp rpc.example:443: connect: connection refused`
	lockedKeyring      = "Error: too many failed passphrase attempts"
	// estimate is what the CLI writes once the simulation has answered, before it signs and broadcasts.
	estimate = "gas estimate: 94213\n"
)

func TestNeverBroadcastNamesOnlyCertainFailures(t *testing.T) {
	for _, tc := range []struct {
		name, out string
		want      bool
	}{
		{"simulation, kit floor", floorSimulation, true},
		{"simulation, sequence", sequenceSimulation, true},
		{"old simulation text", "Error: failed to simulate tx: below min_kit_version", true},
		{"connection refused", refusedConnection, true},
		{"key missing", "Error: key not found", true},
		{"keyring locked", lockedKeyring, true},
		{"dropped connection", estimate + `Error: post failed: Post "https://rpc.example": EOF`, false},
		{"timeout", estimate + `Error: post failed: Post "https://rpc.example": i/o timeout`, false},
		{"reset after the request", estimate + "Error: read tcp: connection reset by peer", false},
		{"timeout before the estimate", `Error: post failed: Post "https://rpc.example": net/http: TLS handshake timeout`, true},
		{"rate limit before the estimate", "Error: rpc error: code = Unknown desc = HTTP 429 Too Many Requests", true},
		{"i/o timeout before the estimate", "gas estimate missing\nError: read tcp: i/o timeout", true},
		{"output that is no error", "Killed", false},
		{"estimate then a failure to sign", estimate + "Error: signing failed", false},
		{"no answer", "", false},
		{"a broadcast with the words", `{"txhash":"` + hash + `","code":0,"raw_log":"failed to simulate tx: connection refused"}`, false},
	} {
		_, _, broadcast := chaincliTransaction(tc.out)
		if got := neverBroadcast(tc.out, broadcast); got != tc.want {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestFailuresBeforeBroadcastCostNoSend(t *testing.T) {
	for _, out := range []string{floorSimulation, sequenceSimulation, refusedConnection, lockedKeyring} {
		f, p, _ := world(t, "ee", 0, 1000, 120, 5)
		t0 := time.Unix(10000, 0)
		f.txOut, f.height, f.ok = out, 0, false
		kit := []string{"--kit-version", "17"}
		for s := 0; s <= 240; s += 30 {
			p.Once(t0.Add(time.Duration(s)*time.Second), kit)
			if _, err := os.Stat(filepath.Join(p.Dir, RecordName)); err == nil && p.record()["state"] == Pending {
				t.Fatalf("%.50s: a pending receipt after a failure that went nowhere: %v", out, p.record())
			}
		}
		if out != floorSimulation {
			if len(f.txs) < 3 || len(f.txs) > 5 {
				t.Errorf("%.50s: %d tries in 240 s, want one per pause (%d s)", out, len(f.txs), int(SendRetry.Seconds()))
			}
		}
		// The cause goes away (a node back, a key opened, a kit updated and restarted): the proof goes out at once.
		p = restarted(p)
		delivered(f)
		p.Once(t0.Add(270*time.Second), kit)
		if p.record()["state"] != Proven || p.Last != "ee" {
			t.Errorf("%.50s: stranded after the cause went away: %v", out, p.record())
		}
	}
}

func TestFloorRefusalOfTheRealSimulationSettlesAndResumesAfterTheUpdate(t *testing.T) {
	f, p, logs := world(t, "ee", 0, 1000, 120, 5)
	t0 := time.Unix(10000, 0)
	f.txOut, f.height, f.ok = floorSimulation, 0, false
	if got := p.Once(t0, []string{"--kit-version", "16"}); got != "ee" || p.record()["state"] != KitBelowFloor {
		t.Fatalf("not settled as a floor refusal: %q %v", got, p.record())
	}
	if field(p.record(), "sends") != "0" {
		t.Fatalf("a refusal that sent nothing was counted: %v", p.record())
	}
	if len(*logs) == 0 || !strings.Contains((*logs)[len(*logs)-1], "Update the kit") {
		t.Fatalf("the update was not asked for: %q", *logs)
	}
	p = restarted(p)
	delivered(f)
	p.Once(t0.Add(time.Hour), []string{"--kit-version", "17"})
	if p.record()["state"] != Proven {
		t.Fatalf("not proven by the updated kit: %v", p.record())
	}
}

func TestUncertainFailuresStillCountAsSends(t *testing.T) {
	for _, out := range []string{estimate + `Error: post failed: Post "https://rpc.example": EOF`, estimate + `Error: read tcp: connection reset by peer`, estimate + `Error: rpc error: code = DeadlineExceeded`} {
		f, p, _ := world(t, "ee", 0, 1000, 120, 5)
		f.txOut, f.height, f.ok = out, 0, false
		t0 := time.Unix(10000, 0)
		for s := 0; s <= 900; s += 30 {
			p.Once(t0.Add(time.Duration(s)*time.Second), nil)
		}
		if len(f.txs) != MaxSends || p.record()["state"] != Pending || field(p.record(), "sends") != "3" {
			t.Errorf("%.50s: %d sends, receipt %v", out, len(f.txs), p.record())
		}
	}
}

func TestPauseAfterAFailureIsForTheSameChallengeOnly(t *testing.T) {
	f, p, _ := world(t, "ee", 0, 1000, 120, 5)
	t0 := time.Unix(10000, 0)
	f.txOut, f.height, f.ok = sequenceSimulation, 0, false
	p.Once(t0, nil)
	p.Once(t0.Add(SendRetry-time.Second), nil)
	if len(f.txs) != 1 {
		t.Fatalf("tried again inside the pause: %d", len(f.txs))
	}
	f.answers["query jobs get-avail-challenge"] = Answer{Ran: true, Out: `{"challenge":"cd34","epoch":"1","avail_epoch_blocks":"1000"}`}
	f.answers["status"] = Answer{Ran: true, Out: `{"sync_info":{"latest_block_height":"1005"}}`}
	p.Once(t0.Add(SendRetry-time.Second), nil)
	if len(f.txs) != 2 {
		t.Fatalf("the next challenge waited for the pause: %d", len(f.txs))
	}
}

func TestIncludedRefusalKeepsTheCount(t *testing.T) {
	f, p, _ := world(t, "ee", 0, 1000, 120, 5)
	t0 := time.Unix(10000, 0)
	f.height, f.ok = 42, false
	f.answers["query tx "+hash] = Answer{Ran: true, Out: `{"txhash":"` + hash + `","height":"42","code":7}`}
	for s := 0; s < 588; s += 30 {
		if s == 300 {
			p = restarted(p)
		}
		p.Once(t0.Add(time.Duration(s)*time.Second), nil)
	}
	if len(f.txs) != MaxSends || field(p.record(), "sends") != "3" {
		t.Fatalf("%d proofs included and refused in one window, limit %d; receipt %v", len(f.txs), MaxSends, p.record())
	}
}

func TestRefusalsDoNotForgetSendsOfUnknownFate(t *testing.T) {
	f, p, _ := world(t, "ee", 0, 1000, 120, 5)
	t0 := time.Unix(10000, 0)
	unknown := 0
	for s, n := 0, 0; s < 588; n++ {
		before := len(f.txs)
		if n%2 == 0 {
			interrupted(f)
		} else {
			f.txOut = `{"txhash":"` + hash + `","code":32,"codespace":"sdk","raw_log":"account sequence mismatch, expected 13, got 12"}`
			f.height, f.ok = 0, false
		}
		p.Once(t0.Add(time.Duration(s)*time.Second), nil)
		if n%2 == 0 && len(f.txs) > before {
			unknown++
		}
		s += 45
	}
	if unknown > MaxSends {
		t.Fatalf("%d sends of unknown fate in one window, limit %d; receipt %v", unknown, MaxSends, p.record())
	}
}

func TestLateInclusionOfAnEarlierSendIsSeen(t *testing.T) {
	f, p, logs := world(t, "ee", 0, 1000, 120, 5)
	t0 := time.Unix(10000, 0)
	f.height, f.ok = 0, false
	p.Once(t0, nil)
	f.answers["query tx "+hash] = notFound(hash)
	interrupted(f)
	p.Once(t0.Add(ResendAfter), nil)
	if r := p.record(); r["txhash"] != nil || len(receiptHashes(r)) != 1 {
		t.Fatalf("the first hash was not kept: %v", r)
	}
	f.answers["query tx "+hash] = Answer{Ran: true, Out: `{"txhash":"` + hash + `","height":"57","code":0}`}
	for s := 150; s < 588; s += 30 {
		p.Once(t0.Add(time.Duration(s)*time.Second), nil)
	}
	if p.Last != "ee" || len(f.txs) != 2 || p.record()["state"] != Proven || p.record()["txhash"] != hash {
		t.Fatalf("presence on chain at block 57: %d sends, receipt %v, log %q", len(f.txs), p.record(), *logs)
	}
	for _, l := range *logs {
		if strings.Contains(l, "not on the chain") {
			t.Errorf("a false absence was reported: %q", l)
		}
	}
}

func TestEarlierHashThatCannotBeReadHoldsTheResend(t *testing.T) {
	f, p, _ := world(t, "ee", 0, 1000, 120, 5)
	t0 := time.Unix(10000, 0)
	other := strings.Repeat("CD", 32)
	receiptBody(t, p, `{"challenge": "ee", "state": "pending", "epoch": 0, "txhash": "`+hash+`", "earlier": ["`+other+`"], "sent_at": 1, "sends": 2}`+"\n", t0.Add(-time.Hour))
	f.answers["query tx "+hash] = notFound(hash)
	f.answers["query tx "+other] = Answer{Ran: true, Code: 1, Err: "Error: connection refused"}
	delivered(f)
	p.Once(t0, nil)
	if len(f.txs) != 0 {
		t.Fatalf("sent while an earlier hash could not be read: %d", len(f.txs))
	}
	f.answers["query tx "+other] = notFound(other)
	p.Once(t0.Add(time.Minute), nil)
	if len(f.txs) != 1 || p.record()["state"] != Proven {
		t.Fatalf("%d sends, receipt %v", len(f.txs), p.record())
	}
}

func TestProvenReceiptIsNotRewrittenAsAClosedWindow(t *testing.T) {
	f, p, logs := world(t, "ee", 0, 1000, 120, 5)
	p.Once(time.Unix(10000, 0), nil)
	if p.record()["state"] != Proven {
		t.Fatal("setup")
	}
	before := len(*logs)
	p = restarted(p)
	p.Log = func(s string) { *logs = append(*logs, s) }
	f.answers["query tx "+hash] = notFound(hash)
	f.answers["status"] = Answer{Ran: true, Out: `{"sync_info":{"latest_block_height":"400"}}`}
	got := p.Once(time.Unix(12000, 0), nil)
	if got != "ee" || p.record()["state"] != Proven || len(f.txs) != 1 || len(*logs) != before {
		t.Fatalf("settled %q, receipt %v, %d sends, log %q", got, p.record(), len(f.txs), (*logs)[before:])
	}
}

func chaincliTransaction(out string) (map[string]any, uint64, bool) { return chaincli.Transaction(out) }

func TestFailureBeforeBroadcastOfAResendRestoresTheReceipt(t *testing.T) {
	f, p, _ := world(t, "ee", 0, 1000, 120, 5)
	t0 := time.Unix(10000, 0)
	f.height, f.ok = 0, false
	p.Once(t0, nil)
	prior := p.record()
	f.answers["query tx "+hash] = notFound(hash)
	f.txOut = sequenceSimulation
	for s := 120; s <= 420; s += 60 {
		p.Once(t0.Add(time.Duration(s)*time.Second), nil)
	}
	got := p.record()
	if len(f.txs) < 3 || field(got, "sends") != "1" || got["txhash"] != hash || field(got, "sent_at") != field(prior, "sent_at") || got["earlier"] != nil {
		t.Fatalf("%d tries; receipt was %v, is %v", len(f.txs), prior, got)
	}
}

func TestLateInclusionOfTheFirstSendWhenTheSecondHasAHash(t *testing.T) {
	f, p, _ := world(t, "ee", 0, 1000, 120, 5)
	t0 := time.Unix(10000, 0)
	second := strings.Repeat("CD", 32)
	f.height, f.ok = 0, false
	p.Once(t0, nil)
	f.answers["query tx "+hash] = notFound(hash)
	f.answers["query tx "+second] = notFound(second)
	f.txOut = `{"txhash":"` + second + `","code":0}`
	p.Once(t0.Add(ResendAfter), nil)
	if len(f.txs) != 2 || p.record()["txhash"] != second || len(receiptHashes(p.record())) != 2 {
		t.Fatalf("second send: %d sends, receipt %v", len(f.txs), p.record())
	}
	f.answers["query tx "+hash] = Answer{Ran: true, Out: `{"txhash":"` + hash + `","height":"57","code":0}`}
	p = restarted(p)
	p.Once(t0.Add(ResendAfter+time.Minute), nil)
	if len(f.txs) != 2 || p.record()["state"] != Proven || p.record()["txhash"] != hash {
		t.Fatalf("the first hash was lost: %d sends, receipt %v", len(f.txs), p.record())
	}
}

func TestFailuresBeforeTheGasEstimateCostNoSend(t *testing.T) {
	for _, out := range []string{
		`Error: post failed: Post "https://rpc.example": net/http: TLS handshake timeout`,
		"Error: rpc error: code = Unknown desc = HTTP 429 Too Many Requests",
		"Error: read tcp: i/o timeout",
	} {
		f, p, _ := world(t, "ee", 0, 1000, 120, 5)
		f.txOut, f.height, f.ok = out, 0, false
		t0 := time.Unix(10000, 0)
		for s := 0; s <= 900; s += 30 {
			p.Once(t0.Add(time.Duration(s)*time.Second), nil)
		}
		if len(f.txs) <= MaxSends {
			t.Errorf("%.40s: %d tries in 900 s, want more than the %d counted ones", out, len(f.txs), MaxSends)
		}
		delivered(f)
		p = restarted(p)
		p.Once(t0.Add(time.Hour), nil)
		if p.record()["state"] != Proven {
			t.Errorf("%.40s: stranded: %v", out, p.record())
		}
	}
}

func TestFloorReceiptKeepsTheHashesOfTheSendsOnTheirWay(t *testing.T) {
	f, p, _ := world(t, "ee", 0, 1000, 120, 5)
	t0 := time.Unix(10000, 0)
	f.height, f.ok = 0, false
	p.Once(t0, nil)
	f.answers["query tx "+hash] = notFound(hash)
	f.txOut = floorSimulation
	p.Once(t0.Add(ResendAfter), []string{"--kit-version", "16"})
	rec := p.record()
	if rec["state"] != KitBelowFloor || len(receiptHashes(rec)) != 1 || field(rec, "sends") != "1" {
		t.Fatalf("floor receipt: %v", rec)
	}
	// The first send lands; the kit is updated and restarted: the challenge is seen proven, nothing is sent.
	f.answers["query tx "+hash] = Answer{Ran: true, Out: `{"txhash":"` + hash + `","height":"57","code":0}`}
	p = restarted(p)
	delivered(f)
	n := len(f.txs)
	p.Once(t0.Add(time.Hour), []string{"--kit-version", "17"})
	if len(f.txs) != n || p.record()["state"] != Proven || p.record()["txhash"] != hash {
		t.Fatalf("a send went out for a proven challenge: %d sends, receipt %v", len(f.txs)-n, p.record())
	}
	// Without the landing, the updated kit sends at once, with no wait after the floor receipt.
	f2, p2, _ := world(t, "ee", 0, 1000, 120, 5)
	f2.height, f2.ok = 0, false
	p2.Once(t0, nil)
	f2.answers["query tx "+hash] = notFound(hash)
	f2.txOut = floorSimulation
	p2.Once(t0.Add(ResendAfter), []string{"--kit-version", "16"})
	p2 = restarted(p2)
	delivered(f2)
	p2.Once(t0.Add(ResendAfter+time.Second), []string{"--kit-version", "17"})
	if len(f2.txs) != 3 || p2.record()["state"] != Proven {
		t.Fatalf("the updated kit waited or did not send: %d sends, receipt %v", len(f2.txs), p2.record())
	}
}

func TestRefusedEarlierSendDoesNotEndTheWaitOfTheLastOne(t *testing.T) {
	f, p, _ := world(t, "ee", 0, 1000, 120, 5)
	t0 := time.Unix(10000, 0)
	second := strings.Repeat("CD", 32)
	f.height, f.ok = 0, false
	p.Once(t0, nil)
	f.answers["query tx "+hash] = notFound(hash)
	f.txOut = `{"txhash":"` + second + `","code":0}`
	p.Once(t0.Add(ResendAfter), nil)
	if len(f.txs) != 2 {
		t.Fatalf("setup: %d sends", len(f.txs))
	}
	f.answers["query tx "+hash] = Answer{Ran: true, Out: `{"txhash":"` + hash + `","height":"57","code":7}`}
	f.answers["query tx "+second] = notFound(second)
	p.Once(t0.Add(ResendAfter+30*time.Second), nil)
	if len(f.txs) != 2 {
		t.Fatalf("sent again before the last send was given its wait: %d sends", len(f.txs))
	}
	p.Once(t0.Add(2*ResendAfter), nil)
	if len(f.txs) != 3 {
		t.Fatalf("not sent after the wait: %d sends", len(f.txs))
	}
}
