package selftest

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/hwsend"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

type checkReply func() (int, string)

func (reply checkReply) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Body != nil {
		req.Body.Close()
	}
	status, body := reply()
	return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
}

func answerCheck(t *testing.T, reply checkReply) {
	t.Helper()
	old := noRedirect.Transport
	t.Cleanup(func() { noRedirect.Transport = old })
	noRedirect.Transport = reply
}

func TestHeightAndChallengeWindow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		height := 99
		answerCheck(t, func() (int, string) {
			height++
			return 200, fmt.Sprintf(`{"result":{"sync_info":{"latest_block_height":"%d","catching_up":false}}}`, height)
		})
		c := newCtx(Options{HeightWait: time.Second, ReferenceRPC: "http://reference.invalid"}, Env{"DENDRA_NODE": "http://localhost"}, time.Now)
		if got := c1RPC(t.Context(), c); got.State != OK {
			t.Fatal(got)
		}
		c.params = &reading{p: wire.Object{"avail_deadline_blocks": "2", "avail_epoch_blocks": "10"}}
		for _, tc := range []struct {
			lag  int
			want string
		}{{2, OK}, {3, KO}} {
			height = 100 + tc.lag
			if got := c2Sync(t.Context(), c); got.State != tc.want {
				t.Errorf("lag %d gave %+v, want %s", tc.lag, got, tc.want)
			}
		}
		c.params = &reading{why: "unread"}
		if got := c2Sync(t.Context(), c); got.State != Unmeasured {
			t.Errorf("unknown deadline gave %+v, want unmeasured", got)
		}
		c.setStatus(wire.Object{"sync_info": wire.Object{"catching_up": "false"}}, 101)
		if got := c2Sync(t.Context(), c); got.State != Unmeasured {
			t.Errorf("text flag gave %+v, want unmeasured", got)
		}
	})
}

func TestAvailabilityNeedsAnAcceptedProof(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	answerCheck(t, func() (int, string) {
		return 200, `{"result":{"sync_info":{"earliest_block_height":"10","latest_block_height":"25","catching_up":false}}}`
	})
	c := newCtx(Options{ID: "dm1mine", StatusPath: filepath.Join(dir, "status")}, Env{"DENDRA_NODE": "http://localhost"}, time.Now)
	c.miner = &minerReading{state: "ok"}
	c.params = &reading{p: wire.Object{"avail_epoch_blocks": "10"}}
	const proof = `{"code":0,"height":"20","tx":{"body":{"messages":[{"@type":"/dendra.jobs.v1.MsgProveAvailability","minerId":"dm1mine"}]}}}`
	for _, tc := range []struct{ page, want string }{
		{`{"total_count":"2","txs":[` + proof + `]}`, OK},
		{`{"total_count":"2","txs":[` + strings.Replace(proof, `"code":0`, `"code":5`, 1) + `]}`, KO},
		{`{"total_count":"2","txs":[` + strings.Replace(proof, "dm1mine", "dm1other", 1) + `]}`, KO},
		{`{"txs":[` + proof + `]}`, Unmeasured},
		{`{"total_count":"3","txs":[` + proof + `,false]}`, Unmeasured},
	} {
		script := `#!/bin/sh
case "$*" in
  *MsgCreateMiner*) echo '{"total_count":"0"}' ;;
  *"--page 1 "*) echo '{"total_count":"2","txs":[{"code":0,"height":"9"}]}' ;;
  *"--page 2 "*) echo '` + tc.page + `' ;;
  *) exit 1 ;;
esac
`
		if err := os.WriteFile(filepath.Join(dir, "dendrad"), []byte(script), 0700); err != nil {
			t.Fatal(err)
		}
		if got := c4Presence(t.Context(), c); got.State != tc.want {
			t.Errorf("page %s gave %+v, want %s", tc.page, got, tc.want)
		}
	}
}

func TestRelayKeyAndCapacityReadings(t *testing.T) {
	c := newCtx(Options{ID: "dm1mine", NodeID: "card", CapacityURL: "https://registry.invalid"}, Env{"DENDRA_RELAY": "https://relay.invalid", capacityStatusEnv: filepath.Join(t.TempDir(), "round")}, time.Now)
	c.miner = &minerReading{state: "ok", rec: &minerRecord{EncPubkey: "aa"}}
	var body string
	var status int
	answerCheck(t, func() (int, string) { return status, body })
	for _, tc := range []struct {
		read        check
		status      int
		reply, want string
	}{
		{c6Write, 200, `{"pub":"AA"}`, OK}, {c6Write, 200, `{"pub":"bb"}`, KO}, {c6Write, 200, `{}`, KO},
		{c6Write, 404, "", OK}, {c6Write, 500, "", KO},
		{c8Capacity, 200, `{"nodes":[]}`, KO},
		{c8Capacity, 200, `{"nodes":[{"node_id":"card","registered_onchain":true,"stale":"false"}]}`, Unmeasured},
		{c8Capacity, 200, `{"nodes":[{"node_id":"card","registered_onchain":false,"stale":false}]}`, KO},
		{c8Capacity, 200, `{"nodes":[{"node_id":"card","registered_onchain":true,"stale":true}]}`, KO},
		{c8Capacity, 200, `{"nodes":[{"node_id":"card","registered_onchain":true,"stale":false}]}`, OK},
	} {
		status, body = tc.status, tc.reply
		if got := tc.read(t.Context(), c); got.State != tc.want {
			t.Errorf("HTTP %d %s gave %+v, want %s", status, body, got, tc.want)
		}
	}
}

func TestJudgeMemoryReadings(t *testing.T) {
	now := time.Now()
	jm := wire.Object{"at": now.Unix(), "mode": "on-demand", "resident": false}
	c := newCtx(Options{StatusPath: writeDoc(t, now, nil, wire.Object{JudgeMemoryKey: jm})}, Env{"DENDRA_MINER_JUDGE": "1"}, time.Now)
	for _, tc := range []struct{ ledger, want string }{
		{`{}`, "0"}, {`{"memory-guard":2}`, "2"}, {`{"memory-guard":true}`, "?"}, {`{"memory-guard":-1}`, "?"}, {`{"memory-guard":1.5}`, "?"}, {`[]`, "?"},
	} {
		state, err := wire.Parse([]byte(`{"counters":{"abstentions":` + tc.ledger + `}}`))
		if err != nil {
			t.Fatal(err)
		}
		mode, loaded, n, _ := judgeMemoryFacts(c, state)
		got := "?"
		if n != nil {
			got = fmt.Sprint(*n)
		}
		if mode != "on-demand" || loaded != "no" || got != tc.want {
			t.Errorf("%s gave %s %s %s, want on-demand no %s", tc.ledger, mode, loaded, got, tc.want)
		}
	}
}

func TestJudgeStateRejectsReusedPID(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "42"), 0700); err != nil {
		t.Fatal(err)
	}
	write := func(file, data string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(root, file), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("state", `{"pid":42,"starttime":123,"model":"judge","source":"chain"}`)
	write("42/cmdline", "/bin/dendra-miner\x00run")
	env := Env{"DENDRA_JUDGE_STATE_FILE": filepath.Join(root, "state")}
	for _, start := range []string{"123", "124"} {
		write("42/stat", "42 (dendra-miner) S "+strings.Repeat("0 ", 18)+start)
		model, source, why := judgeWorkerModel(env, root)
		if start == "123" && (model != "judge" || source != "chain") || start == "124" && (model != "" || why == "") {
			t.Errorf("start %s gave %q %q %q, want the recorded model only at 123", start, model, source, why)
		}
	}
}

func TestModelProbeHonorsOnlyAFreshGuardForItsEngine(t *testing.T) {
	t.Setenv("OLLAMA_TIMEOUT", "600")
	now := time.Now()
	for _, tc := range []struct {
		age            time.Duration
		endpoint, want string
	}{
		{0, "http://local.invalid/", "low memory"},
		{0, "http://other.invalid", ""},
		{24 * time.Hour, "http://local.invalid", ""},
	} {
		jm := wire.Object{"at": now.Add(-tc.age).Unix(), "gate": "closed", "gate_why": "low memory"}
		status := writeDoc(t, now, nil, wire.Object{JudgeMemoryKey: jm})
		c := newCtx(Options{StatusPath: status}, Env{"DENDRA_JUDGE_ENDPOINT": "http://local.invalid"}, func() time.Time { return now })
		if got := heldByGuard(c, tc.endpoint); got != tc.want {
			t.Errorf("guard age %s, engine %s gave %q, want %q", tc.age, tc.endpoint, got, tc.want)
		}
	}
}

func TestJudgePinAfterStartup(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	for _, tc := range []struct {
		source, reply string
		want          bool
	}{
		{"cli", `{"judge":{"model":{"id":"other"}}}`, true},
		{"chain", `{"judge":{"model":{"id":"judge"}}}`, true},
		{"chain", `{"judge":{"model":{"id":"other"}}}`, false},
		{"chain", `{}`, false},
		{"chain", "unread", true},
		{"env", "unread", false},
		{"env", `{"judge":{"model":{"id":3}}}`, false},
	} {
		script := "#!/bin/sh\necho '" + tc.reply + "'\n"
		if err := os.WriteFile(filepath.Join(dir, "dendrad"), []byte(script), 0700); err != nil {
			t.Fatal(err)
		}
		if ok, why := pinReading(Env{}, "judge", tc.source); ok != tc.want {
			t.Errorf("%s and %s gave %v (%s), want %v", tc.source, tc.reply, ok, why, tc.want)
		}
	}
}

func TestNewcomerNeedsReadableHistory(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	c := newCtx(Options{ID: "dm1mine", StatusPath: filepath.Join(dir, "status")}, Env{"DENDRA_NODE": "http://localhost"}, time.Now)
	c.miner = &minerReading{state: "ok"}
	c.params = &reading{p: wire.Object{"avail_epoch_blocks": "10"}}
	var first int
	answerCheck(t, func() (int, string) {
		return 200, fmt.Sprintf(`{"result":{"sync_info":{"earliest_block_height":"%d","latest_block_height":"25","catching_up":false}}}`, first)
	})
	for _, tc := range []struct {
		earliest, created, code int
		want                    string
	}{
		{10, 10, 0, OK},
		{10, 9, 0, KO},
		{10, 10, 4, KO},
		{11, 20, 0, OK},
		{11, 9, 0, Unmeasured},
		{0, 20, 0, Unmeasured},
	} {
		first = tc.earliest
		script := fmt.Sprintf(`#!/bin/sh
case "$*" in
  *MsgProveAvailability*) echo '{"total_count":"0"}' ;;
  *MsgCreateMiner*) echo '{"total_count":"1","txs":[{"height":"%d","code":%d,"tx":{"body":{"messages":[{"@type":"/dendra.jobs.v1.MsgCreateMiner","miner_id":"dm1mine"}]}}}]}' ;;
  *) exit 1 ;;
esac
`, tc.created, tc.code)
		if err := os.WriteFile(filepath.Join(dir, "dendrad"), []byte(script), 0700); err != nil {
			t.Fatal(err)
		}
		if got := c4Presence(t.Context(), c); got.State != tc.want {
			t.Errorf("history from %d, creation at %d with code %d gave %+v, want %s", first, tc.created, tc.code, got, tc.want)
		}
	}
}

func TestModelProbeNeedsBothAnswers(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(hwsend.SpeedFileEnv, filepath.Join(dir, "speed"))
	old := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = old })
	for _, tc := range []struct {
		generation, embedding, want string
		calls                       int
	}{
		{`{"response":"seven"}`, `{"embedding":[1]}`, OK, 2},
		{`{"response":""}`, "", KO, 1},
		{`{}`, "", KO, 1},
		{`{"response":"seven","eval_count":"bad"}`, "", KO, 1},
		{`{"response":"seven"}`, `{"embedding":[]}`, KO, 2},
		{`{"response":"seven"}`, `{}`, KO, 2},
	} {
		calls := 0
		http.DefaultTransport = checkReply(func() (int, string) {
			calls++
			if calls == 1 {
				return 200, tc.generation
			}
			return 200, tc.embedding
		})
		c := newCtx(Options{StatusPath: filepath.Join(dir, "status")}, Env{"OLLAMA_ENDPOINT": "http://engine.invalid", "DENDRA_EMBED_API_MODEL": "embed"}, time.Now)
		if got := c7Model(t.Context(), c); got.State != tc.want || calls != tc.calls {
			t.Errorf("generation %s, embedding %s gave %+v after %d calls, want %s after %d", tc.generation, tc.embedding, got, calls, tc.want, tc.calls)
		}
	}
}

func TestProofNeedsExplicitResultAndMiner(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	for _, row := range []string{
		`{"height":"7","tx":{"body":{"messages":[{"@type":"/dendra.jobs.v1.MsgProveAvailability","miner_id":"m"}]}}}`,
		`{"height":"7","code":4294967296}`,
		`{"height":"7","code":0,"tx":{"body":{"messages":[{"@type":"/dendra.jobs.v1.MsgProveAvailability","miner_id":1}]}}}`,
		`{"height":"7","code":0,"tx":{"body":{"messages":[{"@type":"/dendra.jobs.v1.MsgCreateMiner","miner_id":false}]}}}`,
	} {
		script := "#!/bin/sh\necho '{\"total_count\":\"1\",\"txs\":[" + row + "]}'\n"
		if err := os.WriteFile(filepath.Join(dir, "dendrad"), []byte(script), 0700); err != nil {
			t.Fatal(err)
		}
		action := availAction
		if strings.Contains(row, "MsgCreateMiner") {
			action = createAction
		}
		if _, err := searchTxs("http://localhost", action, "m", 1, 9); err == nil {
			t.Errorf("accepted %s", row)
		}
	}
}

func TestProofCountAgreesWithSearch(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	const script = `#!/bin/sh
echo '{"total_count":"0","txs":[{"code":0,"height":"7","tx":{"body":{"messages":[{"@type":"/dendra.jobs.v1.MsgProveAvailability","miner_id":"m"}]}}}]}'
`
	if err := os.WriteFile(filepath.Join(dir, "dendrad"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := searchTxs("http://localhost", availAction, "m", 1, 9); err == nil {
		t.Fatal("accepted a proof from an empty search")
	}
}

func TestNodeStartsAtZero(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newCtx(Options{HeightWait: 3 * time.Second}, Env{"DENDRA_NODE": "http://localhost"}, time.Now)
		first := true
		answerCheck(t, func() (int, string) {
			if first {
				first = false
				return 200, `{"jsonrpc":"2.0","id":1,"result":{"sync_info":{"latest_block_height":"0","earliest_block_height":"0","catching_up":true}}}`
			}
			return 200, `{"jsonrpc":"2.0","id":1,"result":{"sync_info":{"latest_block_height":"1","earliest_block_height":"1","catching_up":false}}}`
		})
		if got := c1RPC(t.Context(), c); got.State != OK {
			t.Fatal(got)
		}
		if _, height := c.readStatus(); height == nil || *height != 1 {
			t.Fatal("missing first block")
		}
	})
}

func checkProofSearch(t *testing.T, status, script, want string) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	answerCheck(t, func() (int, string) { return 200, status })
	c := newCtx(Options{ID: "dm1mine"}, Env{"DENDRA_NODE": "http://localhost"}, time.Now)
	c.miner = &minerReading{state: "ok"}
	c.params = &reading{p: wire.Object{"avail_epoch_blocks": "10"}}
	if err := os.WriteFile(filepath.Join(dir, "dendrad"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	if got := c4Presence(t.Context(), c); got.State != want {
		t.Fatalf("presence = %+v, want %s", got, want)
	}
}

func TestIncompleteSearchCannotProveAbsence(t *testing.T) {
	const empty = `#!/bin/sh
echo '{"total_count":"0","count":"0","page_number":"1","page_total":"0","limit":"100","txs":[]}'
`
	checkProofSearch(t, `{"result":{"sync_info":{"latest_block_height":"25","earliest_block_height":"15","catching_up":false}}}`, empty, Unmeasured)
	checkProofSearch(t, `{"result":{"sync_info":{"latest_block_height":"25","earliest_block_height":"1","catching_up":true}}}`, empty, Unmeasured)
}

func TestProofOnRetainedBlocks(t *testing.T) {
	const script = `#!/bin/sh
case "$*" in
  *"tx.height>=15"*) echo '{"total_count":"1","count":"1","page_number":"1","page_total":"1","limit":"100","txs":[{"height":"20","code":0,"tx":{"body":{"messages":[{"@type":"/dendra.jobs.v1.MsgProveAvailability","miner_id":"dm1mine"}]}}}]}' ;;
  *) exit 1 ;;
esac
`
	checkProofSearch(t, `{"result":{"sync_info":{"latest_block_height":"25","earliest_block_height":"15","catching_up":false}}}`, script, OK)
}

func TestLateProofIndex(t *testing.T) {
	const script = `#!/bin/sh
case "$*" in
  *MsgProveAvailability*)
    if [ -f "$0.ready" ]; then
      echo '{"total_count":"1","count":"1","page_number":"1","page_total":"1","limit":"100","txs":[{"height":"25","txhash":"ABABABABABABABABABABABABABABABABABABABABABABABABABABABABABABABAB","codespace":"","code":0,"data":"","raw_log":"","logs":[],"info":"","gas_wanted":"1601","gas_used":"1000","tx":{"@type":"/cosmos.tx.v1beta1.Tx","body":{"messages":[{"@type":"/dendra.jobs.v1.MsgProveAvailability","creator":"dendra1qypqxpq9qcrsszg2pvxq6rs0zqg3yyc599hjs2","miner_id":"dm1mine","challenge":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","vrf_proof":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","kit_version":"17"}],"memo":"","timeout_height":"0","unordered":false,"timeout_timestamp":null,"extension_options":[],"non_critical_extension_options":[]},"auth_info":{"signer_infos":[],"fee":{"amount":[],"gas_limit":"1601","payer":"","granter":""},"tip":null},"signatures":[]},"timestamp":"2026-01-02T03:04:05Z","events":[]}]}'
      exit
    fi
    : > "$0.ready" ;;
esac
echo '{"total_count":"0","count":"0","page_number":"1","page_total":"0","limit":"100","txs":[]}'
`
	checkProofSearch(t, `{"result":{"sync_info":{"latest_block_height":"25","earliest_block_height":"1","catching_up":false}}}`, script, OK)
}

func TestIndexGrowsBetweenPages(t *testing.T) {
	const script = `#!/bin/sh
case "$*" in
  *"--page 1 "*) echo '{"total_count":"2","count":"1","page_number":"1","txs":[{"height":"13","code":5}]}' ;;
  *"--page 2 "*) echo '{"total_count":"3","count":"1","page_number":"2","txs":[{"height":"17","code":4}]}' ;;
  *"--page 3 "*) echo '{"total_count":"3","count":"1","page_number":"3","txs":[{"height":"24","code":0,"tx":{"body":{"messages":[{"@type":"/dendra.jobs.v1.MsgProveAvailability","miner_id":"dm1mine"}]}}}]}' ;;
  *) exit 1 ;;
esac
`
	checkProofSearch(t, `{"result":{"sync_info":{"earliest_block_height":"1","latest_block_height":"25","catching_up":false}}}`, script, OK)
}

func TestRegistrationAtGenesis(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	const script = `#!/bin/sh
case "$*" in
  *get-miner*) echo '{"miner":{"miner_id":"dm1mine","operator":"dendra1qypqxpq9qcrsszg2pvxq6rs0zqg3yyc599hjs2","creator":"dendra1qypqxpq9qcrsszg2pvxq6rs0zqg3yyc599hjs2","enc_pubkey":"0900000000000000000000000000000000000000000000000000000000000000"}}' ;;
  *"query txs"*) echo '{"total_count":"0","count":"0","page_number":"1","page_total":"0","limit":"100","txs":[]}' ;;
  *) exit 1 ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "dendrad"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ status, want string }{
		{`{"result":{"sync_info":{"latest_block_height":"19","earliest_block_height":"1","catching_up":false}}}`, OK},
		{`{"result":{"sync_info":{"latest_block_height":"20","earliest_block_height":"1","catching_up":false}}}`, KO},
	} {
		answerCheck(t, func() (int, string) { return 200, tc.status })
		c := newCtx(Options{ID: "dm1mine"}, Env{"DENDRA_NODE": "http://localhost"}, time.Now)
		c.params = &reading{p: wire.Object{"avail_epoch_blocks": "10"}}
		if got := c4Presence(t.Context(), c); got.State != tc.want {
			t.Fatalf("presence = %+v, want %s", got, tc.want)
		}
	}
}
