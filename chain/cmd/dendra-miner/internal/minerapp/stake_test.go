//go:build linux

package minerapp

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
)

const stakeDoc = `{"schema":1,"miner_id":"dm1card-b","registered":true,"creator":%q,"machine_address":%q,"can_sign":%v,
"stake_udndr":500000000,"required_udndr":400000000,"role_min_udndr":1000000000,"required_at":1924992000,"balance_udndr":100000000,
"fee_reserve_udndr":20000,"add_cap_udndr":%s,"withdraw_cap_udndr":%s,"unbonding_seconds":1209600,"max_unbonding_entries":3,
"withdrawals":[{"amount_udndr":50000000,"tx":"AB","height":91,"requested_at":1924992000,"completes_at":1926201600}],"unread":[]}`

func slotDir(s *server) string { return filepath.Join(s.install.root, "gpu", "1") }

func putStake(t *testing.T, s *server, creator string, can bool, add, withdraw string) {
	t.Helper()
	put(t, slotDir(s), "stake-read", fmt.Sprintf(stakeDoc, creator, operator, can, add, withdraw))
}

func stakeCmd(verb, amount string) string {
	return fmt.Sprintf(`{"name":"card-b","cid":%q,"slot":1,"verb":%q,"amount":%q,"confirm":true}`, secondID, verb, amount)
}

func calls(t *testing.T, s *server) string {
	t.Helper()
	b, _ := os.ReadFile(filepath.Join(s.install.root, "stake-calls"))
	return string(b)
}

// The Stake page reads the figures from the miner, writes each amount in DNDR, and offers the two buttons with their
// caps only when this machine's key created the miner; an unread figure is "Not read", never 0.
func TestStakeView(t *testing.T) {
	s := rig(t)
	putStake(t, s, operator, true, "99980000", "500000000")
	body := exchange(s, "GET", "/?slot=1&view=stake", "", "", "", nil).Body.String()
	for _, want := range []string{"Stake held", "500 DNDR", "Stake the chain requires now", "400 DNDR", "Above the requirement by", "100 DNDR",
		"Minimum of the role", "1000 DNDR", "Balance of this machine&#39;s key", "100 DNDR", "14 days", "50 DNDR", "paid after 2031-01-15 00:00 UTC",
		`data-stake="add" data-cap="99980000"`, `data-stake="withdraw" data-cap="500000000"`, "99.98 DNDR", `id="stake-amount"`, `href="/?view=stake&amp;slot=1"`} {
		if !strings.Contains(body, want) {
			t.Fatalf("stake page misses %q: %s", want, body)
		}
	}
	if strings.Contains(body, "udndr") || strings.Contains(body, "500000000 ") {
		t.Fatal("the page shows udndr")
	}

	// the owner wallet created the miner: figures, no buttons
	putStake(t, s, owner, false, "0", "0")
	body = exchange(s, "GET", "/?slot=1&view=stake", "", "", "", nil).Body.String()
	_, controls, _ := strings.Cut(body, `id="stake-controls"`)
	if strings.Contains(body, "data-stake") || strings.Contains(body, `id="stake-amount"`) || !strings.Contains(controls, "signs stake changes, not this page") {
		t.Fatalf("an owner's miner offers a stake change: %s", body)
	}

	// nothing read: every figure is "Not read", no button
	put(t, slotDir(s), "stake-read", "{}")
	body = exchange(s, "GET", "/?slot=1&view=stake", "", "", "", nil).Body.String()
	if strings.Contains(body, "data-stake") || strings.Contains(body, "0 DNDR") || strings.Count(body, "<dd>Not read</dd>") < 6 {
		t.Fatalf("unread figures: %s", body)
	}

	// a shortfall is reported as a shortfall
	put(t, slotDir(s), "stake-read", strings.Replace(fmt.Sprintf(stakeDoc, operator, operator, true, "1", "1"), `"stake_udndr":500000000`, `"stake_udndr":300000000`, 1))
	body = exchange(s, "GET", "/?slot=1&view=stake", "", "", "", nil).Body.String()
	if !strings.Contains(body, "Short of the requirement by") || strings.Contains(body, "Above the requirement by") {
		t.Fatalf("shortfall: %s", body)
	}
}

// Every stake action needs the session and the confirmation, an amount that is not whole udndr above 0 is refused
// before the miner is asked, a plan sends nothing, and an answer the miner does not vouch for is never a success.
func TestStakeActions(t *testing.T) {
	s := rig(t)
	c, tab := login(t, s)
	put(t, slotDir(s), "stake-reply", `{"schema":1,"ok":true,"sent":false,"plan":"add 1 DNDR to the stake","warning":"mind the minimum"}`)

	for _, verb := range []string{"stake-add-plan", "stake-add", "stake-withdraw-plan", "stake-withdraw"} {
		for _, pair := range [][2]string{{"", ""}, {c, ""}, {"", tab}, {c, "wrong"}} {
			if exchange(s, "POST", "/action", stakeCmd(verb, "1000000"), pair[0], pair[1], nil).Code != 403 {
				t.Fatal(verb, pair)
			}
		}
		if exchange(s, "POST", "/action", strings.Replace(stakeCmd(verb, "1000000"), "true", "false", 1), c, tab, nil).Code != 403 {
			t.Fatal("no confirmation", verb)
		}
	}
	s.posts = budget{} // 12 actions a minute is the page's limit; each phase below starts with a full allowance
	for _, bad := range []string{"", "0", "00", "01", "-5", "1.5", "1e6", " 5", "5 ", "18446744073709551616", "999999999999999999999", "٣"} {
		if r := exchange(s, "POST", "/action", stakeCmd("stake-add", bad), c, tab, nil); r.Code != 409 {
			t.Fatalf("amount %q: %d %s", bad, r.Code, r.Body)
		}
	}
	if calls(t, s) != "" {
		t.Fatalf("the miner was asked: %q", calls(t, s))
	}

	// a plan carries no --yes and shows the plan and its warning
	s.posts = budget{}
	r := exchange(s, "POST", "/action", stakeCmd("stake-add-plan", "1000000"), c, tab, nil)
	if r.Code != 200 || !strings.Contains(r.Body.String(), "add 1 DNDR to the stake") || !strings.Contains(r.Body.String(), "mind the minimum") {
		t.Fatalf("plan: %d %s", r.Code, r.Body)
	}
	if got := calls(t, s); !strings.Contains(got, "stake add 1000000") || strings.Contains(got, "--yes") {
		t.Fatalf("plan call: %q", got)
	}

	// a send carries --yes for the very amount, and shows what the miner says it recorded
	put(t, slotDir(s), "stake-reply", `{"schema":1,"ok":true,"sent":true,"plan":"withdraw 1 DNDR","result":"Recorded at height 91."}`)
	r = exchange(s, "POST", "/action", stakeCmd("stake-withdraw", "1000000"), c, tab, nil)
	if r.Code != 200 || !strings.Contains(r.Body.String(), "Recorded at height 91.") {
		t.Fatalf("send: %d %s", r.Code, r.Body)
	}
	if got := calls(t, s); !strings.Contains(got, "stake withdraw 1000000 --yes") {
		t.Fatalf("send call: %q", got)
	}

	// a send the miner does not say it sent is an error
	s.posts = budget{}
	put(t, slotDir(s), "stake-reply", `{"schema":1,"ok":true,"sent":false,"plan":"x"}`)
	if r = exchange(s, "POST", "/action", stakeCmd("stake-add", "1000000"), c, tab, nil); r.Code != 409 {
		t.Fatalf("unsent send: %d %s", r.Code, r.Body)
	}
	// a send that is not confirmed may have gone: it holds the next send until the stake page has read the stake again
	reread := func() {
		t.Helper()
		if body := exchange(s, "GET", "/?slot=1&view=stake", "", "", "", nil).Body.String(); !strings.Contains(body, "Stake held") {
			t.Fatalf("the stake page did not read: %s", body)
		}
	}
	if r = exchange(s, "POST", "/action", stakeCmd("stake-add", "1000000"), c, tab, nil); r.Code != 409 || !strings.Contains(r.Body.String(), "no answer yet") {
		t.Fatalf("a send held back after an unconfirmed one: %d %s", r.Code, r.Body)
	}
	putStake(t, s, operator, true, "99980000", "500000000")
	reread()
	// a refusal shows its reason, printable only; an answer without the schema, or not JSON, is refused
	put(t, slotDir(s), "stake-reply", "{\"schema\":1,\"ok\":false,\"why\":\"more than the key can add\\u001b[31m\\n\"}")
	r = exchange(s, "POST", "/action", stakeCmd("stake-add", "1000000"), c, tab, nil)
	if r.Code != 409 || !strings.Contains(r.Body.String(), "More than the key can add") || strings.ContainsRune(r.Body.String(), 0x1b) {
		t.Fatalf("refusal: %d %q", r.Code, r.Body)
	}
	s.posts = budget{}
	for _, raw := range []string{`{"ok":true,"sent":true,"result":"done"}`, `not json`, `{"schema":2,"ok":true,"sent":true}`, ``} {
		put(t, slotDir(s), "stake-reply", raw)
		if r = exchange(s, "POST", "/action", stakeCmd("stake-add", "1000000"), c, tab, nil); r.Code != 409 || strings.Contains(r.Body.String(), "no answer yet") {
			t.Fatalf("answer %q accepted or held: %d %s", raw, r.Code, r.Body)
		}
		reread()
	}
}

// A stake action is for the container that is verified and running, and carries an amount only for the stake verbs.
func TestStakeActionNeedsARunningVerifiedMiner(t *testing.T) {
	s := rig(t)
	c, tab := login(t, s)
	put(t, slotDir(s), "stake-reply", `{"schema":1,"ok":true,"sent":true,"result":"x"}`)
	put(t, slotDir(s), "state", "exited")
	if r := exchange(s, "POST", "/action", stakeCmd("stake-add", "1000000"), c, tab, nil); r.Code != 409 {
		t.Fatalf("stopped miner: %d", r.Code)
	}
	put(t, slotDir(s), "state", "running")
	if r := exchange(s, "POST", "/action", strings.Replace(stakeCmd("stake-add", "1000000"), secondID, firstID, 1), c, tab, nil); r.Code != 409 {
		t.Fatalf("stale container: %d", r.Code)
	}
	if r := exchange(s, "POST", "/action", strings.Replace(stakeCmd("restart", "1000000"), `"verb":"restart"`, `"verb":"restart"`, 1), c, tab, nil); r.Code != 409 {
		t.Fatalf("an amount on another verb: %d", r.Code)
	}
	if calls(t, s) != "" {
		t.Fatalf("the miner was asked: %q", calls(t, s))
	}
}

// The page's script runs against a simulated browser document: the miner controls (controls.cjs) and the stake buttons (stake.cjs),
// the refresh of the readings (refresh.cjs) and the notice notifications (notice.cjs).
func TestBrowserScripts(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	for _, script := range []string{"controls.cjs", "stake.cjs", "refresh.cjs", "notice.cjs"} {
		out, err := exec.Command(node, filepath.Join("testdata", script)).CombinedOutput()
		if err != nil || !strings.Contains(string(out), "passed") {
			t.Fatalf("%s: %v %s", script, err, out)
		}
	}
}

// A creator address has no space to break at, so the paragraph that names it must wrap anywhere: at 390 px the owner's
// stake page was 497 px wide before the rule (measured in a browser, see the fiche).
func TestStakeParagraphsWrapLongAddresses(t *testing.T) {
	css, err := assets.ReadFile("ui/app.css")
	if err != nil {
		t.Fatal(err)
	}
	_, rule, ok := strings.Cut(string(css), "#stake-controls p {")
	rule, _, _ = strings.Cut(rule, "}")
	if !ok || !strings.Contains(rule, "overflow-wrap: anywhere") {
		t.Fatalf("no wrapping rule for the stake paragraphs: %q", rule)
	}
}

// The app waits for the verb for longer than the verb's own budget (broadcast with its retries, then the wait for the
// block), and its action deadline is longer than the wait for the container: the verb always answers first.
func TestStakeSendLimitsOutlastTheVerb(t *testing.T) {
	if stakeDockerLimit <= chaincli.StakeSendBudget {
		t.Fatalf("the container wait %v does not outlast the verb budget %v", stakeDockerLimit, chaincli.StakeSendBudget)
	}
	if stakeActionLimit <= stakeDockerLimit {
		t.Fatalf("the action deadline %v does not outlast the container wait %v", stakeActionLimit, stakeDockerLimit)
	}
}

// holdReply makes the fake miner's answer a pipe: the stake verb hangs until feed writes its reply.
func holdReply(t *testing.T, s *server) {
	t.Helper()
	p := filepath.Join(slotDir(s), "stake-reply")
	_ = os.Remove(p)
	if err := syscall.Mkfifo(p, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { feed(s, "") })
}

// feed writes the held answer (it may be empty) and gives the slot a plain reply file again.
func feed(s *server, reply string) {
	p := filepath.Join(slotDir(s), "stake-reply")
	done := make(chan struct{})
	go func() {
		if f, err := os.OpenFile(p, os.O_WRONLY, 0); err == nil {
			_, _ = f.WriteString(reply)
			f.Close()
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
	}
	_ = os.Remove(p)
}

// sendStarted waits until the fake miner has been asked to send.
func sendStarted(t *testing.T, s *server) {
	t.Helper()
	for i := 0; i < 100; i++ {
		if strings.Contains(calls(t, s), "--yes") {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("the send never reached the miner")
}

type answer struct {
	code int
	body string
}

func startSend(s *server, c, tab string, mutate func(*http.Request)) chan answer {
	ch := make(chan answer, 1)
	go func() {
		r := exchange(s, "POST", "/action", stakeCmd("stake-add", "1000000"), c, tab, mutate)
		ch <- answer{r.Code, r.Body.String()}
	}()
	return ch
}

const sendReply = `{"schema":1,"ok":true,"sent":true,"plan":"add 1 DNDR","result":"Recorded at height 92."}`

// A send the miner does not answer in time may have reached the chain: the page is told so, the verb ran once, and no
// second send is accepted until the stake page has read the stake again.
func TestStakeSendPastTheLimitSaysItMayHaveBeenSentAndBlocksAnotherSend(t *testing.T) {
	oldDocker, oldAction := stakeDockerLimit, stakeActionLimit
	t.Cleanup(func() { stakeDockerLimit, stakeActionLimit = oldDocker, oldAction })
	stakeDockerLimit, stakeActionLimit = 600*time.Millisecond, 4*time.Second
	s := rig(t)
	putStake(t, s, operator, true, "99980000", "500000000")
	c, tab := login(t, s)
	holdReply(t, s)
	start := time.Now()
	r := exchange(s, "POST", "/action", stakeCmd("stake-add", "1000000"), c, tab, nil)
	// the container wait (600 ms, plus the second the pipes are given) ends it, well before the action deadline
	if took := time.Since(start); took < 500*time.Millisecond || took > 3200*time.Millisecond {
		t.Fatalf("the send ended after %v: the container wait is not the stake limit", took)
	}
	if r.Code != http.StatusConflict || !strings.Contains(r.Body.String(), "may have been sent") || !strings.Contains(r.Body.String(), "Read the stake again") {
		t.Fatalf("a send with no answer: %d %q", r.Code, r.Body.String())
	}
	feed(s, "")
	put(t, slotDir(s), "stake-reply", sendReply)
	r = exchange(s, "POST", "/action", stakeCmd("stake-add", "1000000"), c, tab, nil)
	if r.Code != http.StatusConflict || !strings.Contains(r.Body.String(), "no answer yet") || strings.Count(calls(t, s), "--yes") != 1 {
		t.Fatalf("a second send before the stake was read: %d %q, %d sends", r.Code, r.Body.String(), strings.Count(calls(t, s), "--yes"))
	}
	// a plan is only a plan: it is not held back
	if r = exchange(s, "POST", "/action", stakeCmd("stake-add-plan", "1000000"), c, tab, nil); strings.Contains(r.Body.String(), "no answer yet") {
		t.Fatalf("a plan was refused: %d %q", r.Code, r.Body.String())
	}
	// the page reads the stake again, and the next send goes through
	exchange(s, "GET", "/?slot=1&view=stake", "", "", "", nil)
	r = exchange(s, "POST", "/action", stakeCmd("stake-add", "1000000"), c, tab, nil)
	if r.Code != http.StatusOK || !strings.Contains(r.Body.String(), "Recorded at height 92") || strings.Count(calls(t, s), "--yes") != 2 {
		t.Fatalf("a send after the stake was read: %d %q", r.Code, r.Body.String())
	}
}

// An answer the verb flags as unknown (the chain did not prove the fate) holds the next send too, whatever its words.
func TestStakeUnknownOutcomeFromTheVerbHoldsTheNextSend(t *testing.T) {
	s := rig(t)
	putStake(t, s, operator, true, "99980000", "500000000")
	c, tab := login(t, s)
	put(t, slotDir(s), "stake-reply", `{"schema":1,"ok":false,"sent":false,"unknown":true,"why":"the transaction is not recorded as executed (x): read the stake again before you send it again"}`)
	r := exchange(s, "POST", "/action", stakeCmd("stake-add", "1000000"), c, tab, nil)
	if r.Code != http.StatusConflict || !strings.Contains(r.Body.String(), "read the stake again") {
		t.Fatalf("an unknown outcome: %d %q", r.Code, r.Body.String())
	}
	put(t, slotDir(s), "stake-reply", sendReply)
	if r = exchange(s, "POST", "/action", stakeCmd("stake-add", "1000000"), c, tab, nil); r.Code != http.StatusConflict || strings.Count(calls(t, s), "--yes") != 1 {
		t.Fatalf("a send after an unknown outcome: %d %q", r.Code, r.Body.String())
	}
	// a refusal before signing is not unknown: the next send is not held
	put(t, slotDir(s), "stake-reply", `{"schema":1,"ok":false,"sent":false,"why":"the amount is more than this key can add"}`)
	exchange(s, "GET", "/?slot=1&view=stake", "", "", "", nil)
	if r = exchange(s, "POST", "/action", stakeCmd("stake-add", "1000000"), c, tab, nil); !strings.Contains(r.Body.String(), "more than this key") {
		t.Fatalf("a refusal: %d %q", r.Code, r.Body.String())
	}
	if r = exchange(s, "POST", "/action", stakeCmd("stake-add", "1000000"), c, tab, nil); strings.Contains(r.Body.String(), "no answer yet") {
		t.Fatalf("a refusal before signing held the next send: %q", r.Body.String())
	}
}

// Stop cannot cancel a stake send that is in flight (that would leave the send's fate unread with the slot free for
// another): it is refused until the send has its answer, and the send is not touched.
func TestStakeStopDoesNotCancelASend(t *testing.T) {
	s := rig(t)
	putStake(t, s, operator, true, "99980000", "500000000")
	c, tab := login(t, s)
	holdReply(t, s)
	first := startSend(s, c, tab, nil)
	sendStarted(t, s)
	for _, verb := range []string{"stop", "gpu-off"} {
		r := exchange(s, "POST", "/action", cmd(verb), c, tab, nil)
		if r.Code != http.StatusConflict || !strings.Contains(r.Body.String(), "stake change is being sent") {
			t.Fatalf("%s during a send: %d %q", verb, r.Code, r.Body.String())
		}
	}
	feed(s, sendReply)
	got := <-first
	if got.code != http.StatusOK || !strings.Contains(got.body, "Recorded at height 92") {
		t.Fatalf("the send was disturbed: %d %q", got.code, got.body)
	}
	if b, _ := os.ReadFile(filepath.Join(s.install.root, "actions")); strings.Contains(string(b), "stop") {
		t.Fatalf("the miner was stopped during a send: %q", b)
	}
	// once it has its answer, Stop works again
	if r := exchange(s, "POST", "/action", cmd("stop"), c, tab, nil); r.Code != http.StatusNoContent {
		t.Fatalf("stop after the send: %d %q", r.Code, r.Body.String())
	}
}

// The action deadline is the stake one for a send, not the 50 seconds of the other actions.
func TestStakeActionDeadlineIsTheStakeLimit(t *testing.T) {
	oldDocker, oldAction := stakeDockerLimit, stakeActionLimit
	t.Cleanup(func() { stakeDockerLimit, stakeActionLimit = oldDocker, oldAction })
	// reversed on purpose: here the action deadline is the one that ends the wait
	stakeDockerLimit, stakeActionLimit = 20*time.Second, 600*time.Millisecond
	s := rig(t)
	putStake(t, s, operator, true, "99980000", "500000000")
	c, tab := login(t, s)
	holdReply(t, s)
	start := time.Now()
	r := exchange(s, "POST", "/action", stakeCmd("stake-add", "1000000"), c, tab, nil)
	if took := time.Since(start); took > 3200*time.Millisecond || !strings.Contains(r.Body.String(), "may have been sent") {
		t.Fatalf("the send ended after %v with %d %q", took, r.Code, r.Body.String())
	}
}

// A stake read that lands while a send is in flight does not settle it: the send has not ended.
func TestStakeReadDuringASendDoesNotSettleIt(t *testing.T) {
	s := rig(t)
	putStake(t, s, operator, true, "99980000", "500000000")
	a := &s.install.actions[1]
	a.mu.Lock()
	a.sending, a.unresolved = true, true
	a.mu.Unlock()
	exchange(s, "GET", "/?slot=1&view=stake", "", "", "", nil)
	a.mu.Lock()
	held := a.unresolved
	a.mu.Unlock()
	if !held {
		t.Fatal("a read during a send settled it")
	}
}

// A page closed during a send does not abandon it: the wait goes on and the answer is the verb's.
func TestStakeSendOutlivesTheRequest(t *testing.T) {
	s := rig(t)
	putStake(t, s, operator, true, "99980000", "500000000")
	c, tab := login(t, s)
	holdReply(t, s)
	ctx, cancel := context.WithCancel(context.Background())
	first := startSend(s, c, tab, func(r *http.Request) { *r = *r.WithContext(ctx) })
	sendStarted(t, s)
	cancel()
	time.Sleep(1500 * time.Millisecond) // longer than the second the pipes are given after a kill
	feed(s, sendReply)
	got := <-first
	if !strings.Contains(got.body, "Recorded at height 92") {
		t.Fatalf("a closed page abandoned the send: %d %q", got.code, got.body)
	}
}
