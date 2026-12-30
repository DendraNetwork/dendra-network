package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRecordOwner(t *testing.T) {
	tc := newTwinChain(t)
	for _, field := range []string{`"job_id":"other",`, `"jobId":"job__other",`, "", `"jobId":"job__m1","job_id":"other",`} {
		tc.set("commit", twinFact{text: `{"commit":{` + field + `"result_commit":"abc"}}`})
		tc.set("beacon", twinFact{text: `{"beacon":{` + field + `"seed":"1234:5"}}`})
		for _, c := range []*chainClient{tc.cli, tc.rest} {
			if c.readCommit("job__m1") != readFailed {
				t.Errorf("accepted commit with %s", field)
			}
			if c.getBeacon("job") != "" {
				t.Errorf("accepted beacon with %s", field)
			}
		}
	}
}

func TestSignerAccountOwner(t *testing.T) {
	for _, raw := range []string{`{"address":"other","account_number":"2"}`, `{"account_number":1}`, aminoAccount("2", "1") + " 3"} {
		_, _, err := signerOnAccount(t, raw).accountNumberAndSequence(accountTestAddress)
		if err == nil {
			t.Errorf("accepted %s", raw)
		}
	}
}

func TestBlockNetwork(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"block":{"header":{"chain_id":"other","height":"17","time":"2026-01-01T00:00:00Z"}}}`)
	}))
	defer srv.Close()
	c := commandFixture(t, `{"node_info":{"network":"other"},"sync_info":{"latest_block_time":"2026-01-01T00:00:00Z"}}`)
	c.cfg.chainIDEnv = "local"
	if c.passed(time.Unix(1, 0)) {
		t.Error("accepted a foreign status")
	}
	c.cfg.chainRead = "rest"
	c.cfg.env = envReader(map[string]string{restURLEnv: srv.URL})
	if c.passed(time.Unix(1, 0)) {
		t.Error("accepted a foreign timestamp")
	}
	c.chainIDv, c.cfg.chainIDEnv = "local", ""
	_, err := c.latestHeight(t.Context())
	require.Error(t, err)
}

func TestGuardAnswer(t *testing.T) {
	for _, tc := range []struct {
		status  int
		body    string
		decided bool
	}{
		{200, `{"model":"guard","response":"safe"}`, true},
		{200, `{"model":"other","response":"safe"}`, false},
		{200, `{"response":"safe"}`, false},
		{503, `{"model":"guard","response":"safe"}`, false},
		{200, `{"model":"guard","response":""}`, false},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(tc.status); fmt.Fprint(w, tc.body) }))
		f := contentFilter{cfg: filterCfg{guardModel: "guard", guardEndpoint: srv.URL, guardMaxChars: 100}, http: srv.Client(), logf: t.Logf}
		_, decided, _ := f.screenGuard("hello")
		srv.Close()
		if decided != tc.decided {
			t.Errorf("status %d, %s gave decided=%t", tc.status, tc.body, decided)
		}
	}
}

func TestWholeNumbers(t *testing.T) {
	const raw = `{"balance":{"denom":"udndr","amount":9007199254740993},"in_tok":1.5,"out_tok":3,"height":3.00000000000000001}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, raw) }))
	defer srv.Close()
	c := commandFixture(t, raw)
	c.cfg.env = envReader(map[string]string{restURLEnv: srv.URL})
	for _, mode := range []string{"rest", "cli"} {
		c.cfg.chainRead = mode
		amount, err := c.balanceUdndr(accountTestAddress)
		require.NoError(t, err)
		assert.Equal(t, int64(9007199254740993), amount)
		assert.Zero(t, answerHeight(c.currentRegistry()))
	}
	n := networkJobs{relay: newRelayClient(srv.URL, "", nil)}
	in, out := n.jobTokens("job", []string{"m"})
	assert.Zero(t, in)
	assert.Zero(t, out)
	path := filepath.Join(t.TempDir(), "version")
	require.NoError(t, os.WriteFile(path, []byte("4\n9"), 0600))
	require.Nil(t, readKitVersion(envReader(map[string]string{"DENDRA_KIT_VERSION_FILE": path})))
}

func TestProofModel(t *testing.T) {
	c := commandFixture(t, `{"commit":{"job_id":"job__m","model_id":"other","result_commit":"abc"}}`)
	g := gateway{cfg: c.cfg, payer: c}
	r := jobResult{JID: "job", ServedModel: "asked", opened: &openedAnswer{miner: "m", salt: "salt"}}
	require.Equal(t, "pending", g.proofMeta(&r, "").State)
}

func TestPrimaryModel(t *testing.T) {
	c := newChainClient(&config{env: envReader(nil)}, t.Logf)
	c.http.Transport = fixtureTransport(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("x-cosmos-block-height", "7")
		switch r.URL.Path {
		case jobsPath + "job/job":
			fmt.Fprint(w, `{"job":{"job_id":"job","model_id":"asked","client":"owner","state":"open","fee":"9"}}`)
		case jobsPath + "assigned_committee/job":
			fmt.Fprint(w, `{"members":["m"]}`)
		case jobsPath + "commit/job__m":
			fmt.Fprint(w, `{"commit":{"job_id":"job__m","model_id":"other","result_commit":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}}`)
		}
	}))
	require.Error(t, c.unpaidPrimaryAt("job", "m", "owner", "asked", 9, 7))
}

func TestReservedModel(t *testing.T) {
	b := newLateBench(t)
	r := savedSettlementReceipt(t, filepath.Dir(b.root))
	r.Model = "different"
	_, err := b.g.payer.reserveSettlement(b.root, r, 43, nil)
	require.Error(t, err)
}

func TestPaymentModel(t *testing.T) {
	c := commandFixture(t, `{"commit":{"job_id":"job__m","model_id":"other","result_commit":"abc"}}`)
	got := c.commitsAnchored("job", []string{"m"}, &txMeter{quotedModel: "asked"})
	require.Zero(t, got)
}

func TestBenchHeight(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"result":{"node_info":{"network":"other"},"sync_info":{"latest_block_height":"21"}}}`)
	}))
	defer s.Close()
	o := ownChain{rpc: s.URL}
	require.Zero(t, o.head())
}

func TestBenchInclusion(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("QUERIED", filepath.Join(dir, "queried"))
	const script = `#!/bin/sh
hash=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
if [ "$1" = query ]; then
  [ -f "$QUERIED" ] || hash=bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb
  echo "$3" >> "$QUERIED"
fi
echo '{"height":"4","txhash":"'"$hash"'","code":0}'
`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "dendrad"), []byte(script), 0700))
	c := firstChain{t: t}
	c.send("create-miner")
	raw, err := os.ReadFile(os.Getenv("QUERIED"))
	require.NoError(t, err)
	require.Equal(t, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa\naaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa\n", string(raw))
}

func TestMissingRecord(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"code":5}{"code":13}`, 404)
	}))
	defer s.Close()
	require.Equal(t, readFailed, nodeOnly(s.URL).payer.readCommit("job__m"))
}

func TestRegistryOwner(t *testing.T) {
	for _, raw := range []string{
		`{"miner":[{"minerId":"m","miner_id":"other","enc_pubkey":"aa"}]}`,
		`{"miner":[{"miner_id":"m","enc_pubkey":"aa"},{"miner_id":"m","enc_pubkey":"bb"}]}`,
	} {
		c := commandFixture(t, raw)
		n := networkJobs{chain: c, logf: t.Logf}
		_, err := n.committeeKeys("job", []string{"m"})
		assert.Error(t, err)
	}
}

func TestBenchReceipts(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case jobsPath + "params":
			fmt.Fprint(w, `{"params":{"presence_service_required":"1"}}`)
		case "/abci_query":
			fmt.Fprint(w, `{"result":{"response":{"key":"eA==","code":0,"value":"GAE="}}}`)
		default:
			fmt.Fprint(w, `{"result":{"hash":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","tx":"eA==","code":0}}`)
		}
	}))
	defer s.Close()
	o := ownChain{rpc: s.URL}
	assert.Nil(t, o.bytesOf("bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"))
	code, _ := o.broadcast([]byte("x"))
	assert.Equal(t, int64(-1), code)
	c := firstChain{miner: "miner", node: s.URL, read: nodeOnly(s.URL).payer}
	_, _, err := c.serviceMark()
	assert.Error(t, err)
}
