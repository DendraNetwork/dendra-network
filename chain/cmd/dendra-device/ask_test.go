package main

import (
	"context"
	"fmt"
	"strings"
	"testing"

	jobstypes "github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

const testPrompt = "what is 2+2? my secret is blue-heron-4417"

func (r *rig) ask(t *testing.T, o options) (*outcome, error) {
	t.Helper()
	return r.d.ask(context.Background(), o)
}

// msgsOf lists the type of each message the fake chain accepted.
func msgsOf(f *fakeNet) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, tx := range f.broadcasts {
		for _, m := range tx.msgs {
			out = append(out, fmt.Sprintf("%T", m))
		}
	}
	return out
}

func TestAskEndToEndOptimistic(t *testing.T) {
	r := newRig(t, 10, nil)
	start := r.f.balance(r.d.addr)
	out, err := r.ask(t, fastOptions(testPrompt))
	if err != nil {
		t.Fatalf("ask: %v\nlog: %v", err, r.log)
	}
	if want := "answer from miner1 to: " + testPrompt; out.Answer != want {
		t.Fatalf("answer %q, want %q", out.Answer, want)
	}
	if !out.Settled || len(out.Verified) != 1 || out.Verified[0] != "miner1" {
		t.Fatalf("settled=%v verified=%v", out.Settled, out.Verified)
	}
	// What reached the chain: an escrow of the quoted price on the model, then the settlement.
	f := r.f
	if got := msgsOf(f); len(got) != 2 || !strings.HasSuffix(got[0], "MsgOpenJob") || !strings.HasSuffix(got[1], "MsgSettleSemantic") {
		t.Fatalf("messages broadcast: %v", got)
	}
	open := f.broadcasts[0].msgs[0].(*jobstypes.MsgOpenJob)
	if open.Creator != r.d.addr || open.JobId != out.JobID || open.ModelId != "fake-model" || open.Fee != 1000 {
		t.Fatalf("open-job = %+v", open)
	}
	// The balance moved by the escrow and the two fees, nothing else.
	spent := start - f.balance(r.d.addr)
	if spent != 1000+f.broadcasts[0].fee+f.broadcasts[1].fee || out.OpenFee != f.broadcasts[0].fee || out.SettleFee != f.broadcasts[1].fee {
		t.Fatalf("spent %d, escrow 1000 + fees %d + %d", spent, f.broadcasts[0].fee, f.broadcasts[1].fee)
	}
	if j := f.job(out.JobID); j == nil || !strings.HasSuffix(j.state, "+paid") {
		t.Fatalf("job after the run: %+v", j)
	}
	// The prompt was sealed: it is in no body the relay was given, nor in any transaction.
	if len(f.posts) != 1 {
		t.Fatalf("%d deposits, want 1", len(f.posts))
	}
	for _, p := range f.posts {
		if strings.Contains(string(p.body), "blue-heron") || strings.Contains(p.key, "blue-heron") {
			t.Fatal("the prompt reached the relay in the clear")
		}
	}
	for _, tx := range f.broadcasts {
		if strings.Contains(fmt.Sprint(tx.msgs), "blue-heron") {
			t.Fatal("the prompt reached the chain")
		}
	}
	// The key is the one anchored on chain: the relay's own announcement is never asked for.
	if f.relayPubAsked {
		t.Fatal("the client read a public key from the relay")
	}
	j := r.journalText()
	for _, step := range []string{" opening ", " opened ", " delivered ", " settled "} {
		if !strings.Contains(j, step) {
			t.Fatalf("journal lacks %q:\n%s", step, j)
		}
	}
	if strings.Contains(j, "blue-heron") {
		t.Fatal("the prompt is in the journal")
	}
}

// The chain settles in verification_mode 1 only, with one primary: a chain that draws a larger
// committee is served by its first member, and the settlement is verified on the chain's record.
func TestAskUsesOnlyThePrimaryOfALargerCommittee(t *testing.T) {
	r := newRig(t, 10, func(f *fakeNet) { f.committeeK = 3 })
	out, err := r.ask(t, fastOptions("q"))
	if err != nil {
		t.Fatalf("ask: %v", err)
	}
	if len(out.Committee) != 1 || out.Committee[0] != "miner1" || !out.Settled {
		t.Fatalf("committee %v settled %v", out.Committee, out.Settled)
	}
	if j := r.f.job(out.JobID); j == nil || !strings.HasSuffix(j.state, "+paid") {
		t.Fatalf("job %+v", j)
	}
	if len(r.f.posts) != 1 {
		t.Fatalf("%d deposits, want 1", len(r.f.posts))
	}
}

// In verification_mode 0 the chain refuses the settlement this client asks for: the escrow would sit
// until it expires, so the question is refused before it is escrowed.
func TestAskRefusesAChainThatCannotSettle(t *testing.T) {
	r := newRig(t, 10, func(f *fakeNet) { f.optimistic = false })
	start := r.f.balance(r.d.addr)
	_, err := r.ask(t, fastOptions("q"))
	if err == nil || !strings.Contains(err.Error(), "verification_mode 1") {
		t.Fatalf("err = %v", err)
	}
	assertNothingSpent(t, r, start)
}

func TestAskWaitsForTheCommitteeSeed(t *testing.T) {
	r := newRig(t, 10, func(f *fakeNet) { f.notReadyPolls = 4 })
	if _, err := r.ask(t, fastOptions("q")); err != nil {
		t.Fatalf("ask: %v", err)
	}
}

// A broadcast whose answer was lost on the way back may be in a block: the job's own record decides,
// and the run goes on with the escrow that exists rather than leaving it.
func TestAskGoesOnWhenTheOpeningReplyIsLostButTheJobIsOnChain(t *testing.T) {
	r := newRig(t, 10, func(f *fakeNet) { f.dropReply = true })
	out, err := r.ask(t, fastOptions("q"))
	if err != nil {
		t.Fatalf("ask: %v", err)
	}
	if !out.Settled {
		t.Fatal("not settled")
	}
}

// ---- refusals before any spend: nothing was broadcast, the balance is intact

func assertNothingSpent(t *testing.T, r *rig, start uint64) {
	t.Helper()
	if n := len(r.f.broadcasts); n != 0 {
		t.Fatalf("%d transaction(s) were broadcast, want none: %v", n, msgsOf(r.f))
	}
	if got := r.f.balance(r.d.addr); got != start {
		t.Fatalf("balance %d, want %d", got, start)
	}
}

func TestAskRefusesANodeOfAnotherChain(t *testing.T) {
	r := newRig(t, 10, func(f *fakeNet) { f.nodeChain = "some-other-chain" })
	start := r.f.balance(r.d.addr)
	_, err := r.ask(t, fastOptions("q"))
	if err == nil || !strings.Contains(err.Error(), "some-other-chain") {
		t.Fatalf("err = %v", err)
	}
	assertNothingSpent(t, r, start)
}

func TestAskRefusesAboveTheBound(t *testing.T) {
	r := newRig(t, 10, nil)
	start := r.f.balance(r.d.addr)
	o := fastOptions("q")
	o.MaxCost = 1000 // the escrow alone is 1000 and the fees come on top
	_, err := r.ask(t, o)
	if err == nil || !strings.Contains(err.Error(), "the question costs about") || !strings.Contains(err.Error(), "--max-dndr") {
		t.Fatalf("err = %v", err)
	}
	assertNothingSpent(t, r, start)
	o.MaxCost = 0
	if _, err := r.ask(t, o); err == nil {
		t.Fatal("a question without a bound was accepted")
	}
	assertNothingSpent(t, r, start)
}

func TestAskRefusesWhenTheRelayPublishesNoPrice(t *testing.T) {
	r := newRig(t, 10, func(f *fakeNet) { f.relayPrice = nil })
	start := r.f.balance(r.d.addr)
	_, err := r.ask(t, fastOptions("q"))
	if err == nil || !strings.Contains(err.Error(), "request price") {
		t.Fatalf("err = %v", err)
	}
	assertNothingSpent(t, r, start)
}

func TestAskRefusesWhenTheBalanceDoesNotCover(t *testing.T) {
	r := newRig(t, 0, nil)
	r.f.fund(r.d.addr, 1500) // the escrow (1000) fits, the escrow and the fees do not
	_, err := r.ask(t, fastOptions("q"))
	if err == nil || !strings.Contains(err.Error(), "fund") {
		t.Fatalf("err = %v", err)
	}
	assertNothingSpent(t, r, 1500)
}

func TestAskRefusesAnUnfundedAccount(t *testing.T) {
	r := newRig(t, 0, nil)
	_, err := r.ask(t, fastOptions("q"))
	if err == nil || !strings.Contains(err.Error(), r.d.addr) {
		t.Fatalf("err = %v", err)
	}
	assertNothingSpent(t, r, 0)
}

func TestAskRefusesWhenTooFewMinersAnchorAKey(t *testing.T) {
	r := newRig(t, 10, func(f *fakeNet) {
		f.miners[0].pub, f.miners[1].pub, f.miners[2].pub = "", "", ""
	})
	start := r.f.balance(r.d.addr)
	_, err := r.ask(t, fastOptions("q"))
	if err == nil || !strings.Contains(err.Error(), "anchor") {
		t.Fatalf("err = %v", err)
	}
	assertNothingSpent(t, r, start)
}

func TestAskRefusesAGasPriceOfZeroOutsideTheTestnet(t *testing.T) {
	r := newRig(t, 10, func(f *fakeNet) { f.minGas = "0udndr" })
	start := r.f.balance(r.d.addr)
	if _, err := r.ask(t, fastOptions("q")); err == nil {
		t.Fatal("a zero gas price was accepted on a chain that is not the testnet")
	}
	assertNothingSpent(t, r, start)
}

// ---- after the escrow: the client does not settle what it cannot verify

func escrowedButNotSettled(t *testing.T, r *rig, out *outcome, err error) {
	t.Helper()
	if err == nil {
		t.Fatalf("no error; answer %q", out.Answer)
	}
	if out == nil || out.JobID == "" || !strings.Contains(err.Error(), out.JobID) {
		t.Fatalf("the error does not name the job: %v", err)
	}
	if got := msgsOf(r.f); len(got) != 1 || !strings.HasSuffix(got[0], "MsgOpenJob") {
		t.Fatalf("messages broadcast: %v (only the escrow was expected)", got)
	}
	if out.Answer != "" || out.Settled {
		t.Fatalf("an unverified answer was returned or settled: %+v", out)
	}
	if j := r.f.job(out.JobID); j == nil || strings.Contains(j.state, "paid") {
		t.Fatalf("job %+v", j)
	}
}

func TestAskDropsAnAnswerThatDoesNotOpenUnderTheSessionKey(t *testing.T) {
	r := newRig(t, 10, func(f *fakeNet) { f.answerMode = "wrongkey" })
	out, err := r.ask(t, fastOptions("q"))
	escrowedButNotSettled(t, r, out, err)
}

// The relay hands the deposited prompt back as the result; prompt and answer are sealed under one
// key and one associated data, so only the nonce tells them apart. The commitment is there: nothing
// else stands between the prompt and a verified answer.
func TestAskDropsThePromptHandedBackAsTheAnswer(t *testing.T) {
	r := newRig(t, 10, func(f *fakeNet) { f.answerMode = "reflect" })
	out, err := r.ask(t, fastOptions("my private question 42"))
	escrowedButNotSettled(t, r, out, err)
	if strings.Contains(fmt.Sprint(out), "private question") {
		t.Fatalf("the prompt came back as the answer: %+v", out)
	}
}

func TestAskDoesNotSettleWithoutTheMinersCommitment(t *testing.T) {
	r := newRig(t, 10, func(f *fakeNet) { f.answerMode = "nocommit" })
	out, err := r.ask(t, fastOptions("q"))
	escrowedButNotSettled(t, r, out, err)
	if !strings.Contains(err.Error(), "no commitment") {
		t.Fatalf("err = %v", err)
	}
}

func TestAskDoesNotSettleOnAMalformedAnswerHash(t *testing.T) {
	r := newRig(t, 10, func(f *fakeNet) { f.answerMode = "badhash" })
	out, err := r.ask(t, fastOptions("q"))
	escrowedButNotSettled(t, r, out, err)
}

func TestAskDoesNotSettleWhenTheMinerCommittedToAnotherModel(t *testing.T) {
	r := newRig(t, 10, func(f *fakeNet) { f.answerMode = "othermodel" })
	out, err := r.ask(t, fastOptions("q"))
	escrowedButNotSettled(t, r, out, err)
}

func TestAskReportsARefusedDepositWithItsReasonAndTheJob(t *testing.T) {
	r := newRig(t, 10, func(f *fakeNet) { f.relayRefuse = "UNDERPAID" })
	out, err := r.ask(t, fastOptions("q"))
	if err == nil || !strings.Contains(err.Error(), "UNDERPAID") || !strings.Contains(err.Error(), out.JobID) {
		t.Fatalf("err = %v", err)
	}
	if got := msgsOf(r.f); len(got) != 1 {
		t.Fatalf("messages broadcast: %v", got)
	}
}

func TestAskFailsClosedWhenAMemberHasNoAnchoredKeyAndSealsNothing(t *testing.T) {
	r := newRig(t, 10, func(f *fakeNet) { f.miners[0].pub = "" })
	out, err := r.ask(t, fastOptions("q"))
	if err == nil || !strings.Contains(err.Error(), out.JobID) {
		t.Fatalf("err = %v", err)
	}
	if len(r.f.posts) != 0 {
		t.Fatal("something was deposited at the relay for a miner with no anchored key")
	}
}

// The relay's price is the floor of the escrow: above the registry's, the escrow follows it,
// otherwise the relay would refuse a request whose escrow was already locked.
func TestAskEscrowsTheRelayPriceWhenItExceedsTheRegistryPrice(t *testing.T) {
	r := newRig(t, 10, func(f *fakeNet) { p := int64(5000); f.relayPrice = &p })
	out, err := r.ask(t, fastOptions("q"))
	if err != nil {
		t.Fatalf("ask: %v", err)
	}
	if out.Escrow != 5000 || r.f.job(out.JobID).fee != 5000 {
		t.Fatalf("escrow %d, job fee %d", out.Escrow, r.f.job(out.JobID).fee)
	}
}

// The signed deposit names the payer and the exact body: a body re-serialised after signing is
// refused by the relay, and the fake relay says so for a flipped byte.
func TestRelayRefusesABodyChangedAfterSigning(t *testing.T) {
	r := newRig(t, 10, nil)
	out, err := r.ask(t, fastOptions("q"))
	if err != nil {
		t.Fatal(err)
	}
	p := r.f.posts[0]
	r.f.mu.Lock()
	defer r.f.mu.Unlock()
	r.f.jobs[out.JobID].state = "open" // the check is of the signature, not of the job's state now
	if why := r.f.checkSignedRequest(p.key, p.body, p.headers); why != "" {
		t.Fatalf("the signed deposit is not accepted: %s", why)
	}
	tampered := append([]byte(nil), p.body...)
	tampered[len(tampered)/2] ^= 1
	if why := r.f.checkSignedRequest(p.key, tampered, p.headers); why != "INVALID_SIGNATURE" {
		t.Fatalf("a tampered body was accepted: %q", why)
	}
}
