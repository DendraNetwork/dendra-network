package main

import (
	"bufio"
	"bytes"
	"io"
	"io/fs"
	"net/http"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/recorded"
)

func alertReply(t *testing.T, name string) []byte {
	t.Helper()
	z := recorded.Read(t, "testdata/dendrad.txt")
	b, err := fs.ReadFile(z, name)
	if err != nil {
		t.Fatal(err)
	}
	if strings.HasSuffix(name, ".http") {
		// The replies were recorded on a disposable chain: only its name and the length of the body change.
		b = bytes.ReplaceAll(b, []byte("dendra-testnet"), []byte(chainID))
		b = regexp.MustCompile(`(?i)content-length: \d+\r\n`).ReplaceAll(b, nil)
	}
	return b
}

func TestCometCatchUp(t *testing.T) {
	const base = "http://node.invalid"
	status := "starting"
	a := newApp(config{rpcURL: base, frontURL: base + "/status", stallS: 120}, io.Discard)
	a.client.Transport = boardWorkloadTransport(func(r *http.Request) (*http.Response, error) {
		name := status
		if r.URL.RequestURI() == "/block?height=1" {
			name = "initial-block"
		} else if r.URL.Path != "/status" {
			t.Fatal(r.URL)
		}
		return http.ReadResponse(bufio.NewReader(bytes.NewReader(alertReply(t, name+".http"))), r)
	})
	dir := t.TempDir()
	const saved = `{"blocks":{"height":41,"moved_at":1712345600,"seen":true},"unknown":{},"alerts":{"blocks-stalled":{"check":"blocks","fingerprint":"stalled","since":1712345720,"last_sent":1712345721}}}`
	if err := os.WriteFile(statePath(dir), []byte(saved), 0600); err != nil {
		t.Fatal(err)
	}
	st, note, err := loadState(dir, time.Now())
	if err != nil || note != "" || st.Blocks.Height != 41 || st.Alerts["blocks-stalled"].LastSent != 1712345721 {
		t.Fatalf("previous state: %+v, %s, %v", st, note, err)
	}
	old := st.Blocks
	clock := time.Unix(old.MovedAt+119, 0)
	a.now = func() time.Time { return clock }
	first := a.checkBlocks(t.Context(), &st)
	if first.Err != nil || !first.paused || first.fig.catchingUp || st.Blocks != old || a.checkFront(t.Context()).Err != nil {
		t.Errorf("before sync: %+v, saved %+v", first, st.Blocks)
	}
	// A node that lost its data answers height 0 as a new chain does: the pause ends with the stall limit.
	clock = clock.Add(time.Second)
	if lost := a.checkBlocks(t.Context(), &st); lost.Err == nil || lost.paused || st.Blocks != old {
		t.Errorf("height 0 after height 41, past the limit: %+v, saved %+v", lost, st.Blocks)
	}
	clock = clock.Add(-time.Second)
	status = "ready"
	if c := a.readChain(t.Context(), 1); len(c.Errs) != 0 || c.Height.n != 2 || c.Interval != 86593994*time.Nanosecond {
		t.Errorf("first interval: %+v", c)
	}

	// A single validator starts without a peer sync. Exercise that branch separately.
	f := newNetFake(t)
	a = &app{cfg: config{rpcURL: f.srv.URL + "/rpc", frontURL: f.srv.URL + "/rpc/status", stallS: 120}, client: f.srv.Client(), now: a.now}
	f.body("/rpc/status", `{"jsonrpc":"2.0","id":-1,"result":{"node_info":{"network":"dendra"},"sync_info":{"latest_block_height":"0","latest_block_time":"1970-01-01T00:00:00Z","earliest_block_height":"0","catching_up":true}}}`)
	got := a.checkBlocks(t.Context(), &st)
	if got.Err != nil || !got.paused || len(got.Findings) != 0 || !got.fig.catchingUp || got.fig.height != 0 || st.Blocks != old {
		t.Errorf("before the first block: %+v, saved %+v", got, st.Blocks)
	}
	if c := a.readChain(t.Context(), 1); c.Height.ok || c.Interval != 0 {
		t.Errorf("measured a block before the first commit: %+v", c)
	}
	f.body("/rpc/status", `{"jsonrpc":"2.0","id":-1,"result":{"node_info":{"network":"dendra"},"sync_info":{"latest_block_height":"42","latest_block_time":"2026-10-24T05:59:55.123456789Z","earliest_block_height":"39","catching_up":true}}}`)
	f.body("/rpc/block", `{"jsonrpc":"2.0","id":-1,"result":{"block":{"header":{"chain_id":"dendra","height":"41","time":"2026-10-24T05:59:50.123456789Z"}}}}`)
	got = a.checkBlocks(t.Context(), &st)
	if got.Err != nil || !got.fig.catchingUp || st.Blocks.Height != 42 || a.checkFront(t.Context()).Err != nil {
		t.Errorf("syncing: %+v, saved %+v", got, st.Blocks)
	}
	if c := a.readChain(t.Context(), 1); len(c.Errs) != 0 || c.Interval != 5*time.Second {
		t.Errorf("retained interval: %+v", c)
	}
}

func TestGatewayKitVote(t *testing.T) {
	a := newApp(config{}, io.Discard)
	for _, tc := range []struct {
		headers http.Header
		body    string
		want    int64
	}{
		{nil, string(alertReply(t, "cli-params.json")), 0},
		{http.Header{"Grpc-Metadata-X-Cosmos-Block-Height": {"99"}}, `{"params":{"min_kit_version":"12","next_min_kit_version":"13","next_min_kit_version_height":"100"}}`, 12},
		{http.Header{"X-Cosmos-Block-Height": {"100"}, "Grpc-Metadata-X-Cosmos-Block-Height": {"100"}}, `{"params":{"min_kit_version":"12","next_min_kit_version":"13","next_min_kit_version_height":"100"}}`, 13},
		{http.Header{"Grpc-Metadata-X-Cosmos-Block-Height": {"100", "99"}}, `{"params":{"next_min_kit_version":"13","next_min_kit_version_height":"100"}}`, -1},
	} {
		a.client.Transport = boardWorkloadTransport(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 200, Header: tc.headers, Body: io.NopCloser(strings.NewReader(tc.body))}, nil
		})
		p := a.readJobsParams(t.Context(), "http://node.invalid")
		if tc.want < 0 {
			if p.MinKitVersion.ok || len(p.Errs) == 0 {
				t.Error("disputed height changed the floor")
			}
		} else if !p.MinKitVersion.ok || p.MinKitVersion.n != tc.want || len(p.Errs) != 0 {
			t.Errorf("%v: got %+v, want %d", tc.headers, p, tc.want)
		}
	}
}

func TestUnanchoredOperatorReply(t *testing.T) {
	f := newNetFake(t)
	a := &app{client: f.srv.Client()}
	nc := netConfig{vrfOperator: vrfTestOperator, rest: f.srv.URL + "/rest"}
	f.body(vrfPath, `{"operator":"dendra1qpzry9x8gf2tvdw0s3jn54khce6mua7lqpzry9"}`)
	v := a.readVRFKey(t.Context(), nc)
	if !v.Read || v.Anchored || len(v.Errs) != 0 {
		t.Errorf("omitted anchored field: %+v", v)
	}
}

func TestRecordedGateway(t *testing.T) {
	const base = "http://node.invalid"
	const addr = "dendra1mwh2a3elk5jn40zkm38qz67hmxe5xyuk7flkft"
	a := newApp(config{restURL: base}, io.Discard)
	a.client.Transport = boardWorkloadTransport(func(r *http.Request) (*http.Response, error) {
		name := map[string]string{
			"/dendra/jobs/v1/params":                    "params",
			"/dendra/jobs/v1/validator_vrf_key/" + addr: "vrf",
			"/dendra/jobs/v1/committee_seed_health":     "seed",
			"/cosmos/gov/v1/proposals?proposal_status=PROPOSAL_STATUS_VOTING_PERIOD&pagination.limit=100": "gov",
			"/cosmos/bank/v1beta1/balances/" + addr + "/by_denom?denom=udndr":                             "balance",
		}[r.URL.RequestURI()]
		return http.ReadResponse(bufio.NewReader(bytes.NewReader(alertReply(t, name+".http"))), r)
	})
	ctx := t.Context()
	if p := a.readJobsParams(ctx, base); len(p.Errs) != 0 || !p.MinKitVersion.ok || p.MinKitVersion.n != 0 {
		t.Errorf("kit floor: %+v", p)
	}
	if v := a.readVRFKey(ctx, netConfig{rest: base, vrfOperator: addr}); !v.Read || v.Anchored || len(v.Errs) != 0 {
		t.Errorf("operator: %+v", v)
	}
	if s := a.readSeed(ctx, base); !s.Read || s.HasRecent || s.CurrentHeight != 21 || len(s.Errs) != 0 {
		t.Errorf("seed: %+v", s)
	}
	if p := a.readProposals(ctx, base); len(p.Errs) != 0 || len(p.Voting) != 0 {
		t.Errorf("proposals: %+v", p)
	}
	if b, err := a.readUdndr(ctx, addr); err != nil || b.String() != "99984999900" {
		t.Errorf("balance: %v, %v", b, err)
	}
}

func TestInstalledNetworkInfo(t *testing.T) {
	f := newNetFake(t)
	a := &app{client: f.srv.Client()}
	f.body("/network-info.txt", "CHAIN_ID=dendra\nCONSENSUS_EPOCH=16\nKIT_VERSION=12\n")
	got := a.readInfo(t.Context(), f.srv.URL+"/network-info.txt")
	if len(got.Errs) != 0 || got.Epoch.n != 16 || got.KitVersion.n != 12 {
		t.Errorf("network info: %+v", got)
	}
}
