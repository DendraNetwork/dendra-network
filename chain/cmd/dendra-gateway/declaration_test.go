package main

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/workloadbudget"
)

type declarationTransport func(*http.Request) (*http.Response, error)

// verdictTxPath is the REST route of the one transaction the fake dendrad broadcasts.
var verdictTxPath = "/cosmos/tx/v1beta1/txs/" + strings.Repeat("A", 64)

// writeVerdictTx answers that route with what the fake dendrad's `query tx` prints for the same
// GW_TX mode (ledger_test.go::verdictScript), in the shape of the REST answer.
func writeVerdictTx(out http.ResponseWriter) {
	hash := strings.Repeat("A", 64)
	response := ""
	switch os.Getenv("GW_TX") {
	case "ok":
		response = `{"txhash":"` + hash + `","height":"9","code":0,"tx":{"auth_info":{"fee":{"amount":[{"denom":"udndr","amount":"612"}]}}}}`
	case "nofee":
		response = `{"txhash":"` + hash + `","height":"9","code":0,"tx":{"auth_info":{}}}`
	case "failed":
		response = `{"txhash":"` + hash + `","height":"9","code":7,"raw_log":"job exists","tx":{"auth_info":{"fee":{"amount":[{"denom":"udndr","amount":"555"}]}}}}`
	default:
		out.WriteHeader(http.StatusNotFound)
		return
	}
	fmt.Fprint(out, `{"tx":{},"tx_response":`+response+`}`)
}

func (f declarationTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func declarationCLI(t *testing.T) {
	t.Helper()
	path := filepath.Join(filepath.Dir(os.Getenv("GW_LOG")), "dendrad")
	script := strings.Replace(verdictScript, "H=AAAA", `if [ "$1 $2 $3" = "tx simulate -" ]; then
  read -r draft || [ -n "$draft" ] || exit 1
  case "$draft" in *'"/dendra.jobs.v1.MsgDeclareUnserved"'*) ;; *) exit 1;; esac
  case "$GW_DECLARATION_SIM" in
    sequence) echo 'account sequence mismatch, expected 2, got 1: incorrect account sequence' >&2; exit 1;;
    text) echo 'gas estimate: 800000';;
    *) echo '{"gas_info":{"gas_used":"'${GW_DECLARATION_GAS:-625}'"}}';;
  esac
  exit 0
fi
H=AAAA`, 1)
	if err := os.WriteFile(path, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
}

func TestPublicDeclarationUsesOwnKeyAndReserve(t *testing.T) {
	for _, free := range []bool{false, true} {
		t.Run(fmt.Sprintf("free_%t", free), func(t *testing.T) {
			c := verdictFixture(t, "ok")
			declarationCLI(t)
			c.cfg.homeDir = t.TempDir()
			c.cfg.chainRead = "rest"
			c.cfg.paidClient = "payer"
			c.cfg.subsidyClient = "subsidy"
			signer := c.cfg.paidClient
			if free {
				signer = c.cfg.subsidyClient
			}
			address, err := c.fromAddress(signer)
			if err != nil {
				t.Fatal(err)
			}
			c.cfg.freeBudget = free
			c.cfg.freeMaxInflight = 2
			g := &gateway{cfg: c.cfg, payer: c, logf: c.logf,
				quota: newQuotaState("", 100, 100, c.logf)}
			g.quota.budgetDay = 2000
			var height int64 = 20
			committed, early := false, "0"
			c.http.Transport = declarationTransport(func(r *http.Request) (*http.Response, error) {
				out := httptest.NewRecorder()
				out.Header().Set("x-cosmos-block-height", r.Header.Get("x-cosmos-block-height"))
				switch r.URL.Path {
				case bankBalances + address + "/by_denom":
					fmt.Fprint(out, `{"balance":{"denom":"udndr","amount":"2000"}}`)
				case verdictTxPath:
					writeVerdictTx(out)
				case "/cosmos/base/tendermint/v1beta1/blocks/latest":
					fmt.Fprintf(out, `{"block":{"header":{"height":"%d"}}}`, height)
				case jobsPath + "params":
					fmt.Fprintf(out, `{"params":{"job_early_expiry_blocks":%q,"enforce_model_registry":false}}`, early)
				case "/abci_query":
					key, _ := hex.DecodeString(strings.TrimPrefix(r.URL.Query().Get("data"), "0x"))
					var anchor [8]byte
					binary.BigEndian.PutUint64(anchor[:], 10)
					fmt.Fprintf(out, `{"result":{"response":{"code":0,"log":"","height":"%d","key":%q,"value":%q}}}`, height, base64.StdEncoding.EncodeToString(key), base64.StdEncoding.EncodeToString(anchor[:]))
				case jobsPath + "job/job1", jobsPath + "job/job2", jobsPath + "job/job3":
					id := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
					fmt.Fprintf(out, `{"job":{"job_id":%q,"client":%q,"state":"open","fee":"1000"}}`, id, address)
				case jobsPath + "assigned_committee/job1", jobsPath + "assigned_committee/job2", jobsPath + "assigned_committee/job3":
					fmt.Fprint(out, `{"members":["primary","backup"]}`)
				case jobsPath + "commit":
					job := "job1"
					key, _ := base64.StdEncoding.DecodeString(r.URL.Query().Get("pagination.key"))
					if strings.HasPrefix(string(key), "job2") {
						job = "job2"
					}
					if committed && strings.HasSuffix(string(key), "__backup") {
						fmt.Fprintf(out, `{"commit":[{"job_id":%q}],"pagination":{}}`, job+"__backup")
					} else {
						fmt.Fprint(out, `{"commit":[],"pagination":{}}`)
					}
				default:
					t.Fatalf("unexpected chain request %s", r.URL)
				}
				return out.Result(), nil
			})
			if err := c.openJob("job1", 1000, signer, ""); err != nil {
				t.Fatal(err)
			}
			g.pollDeclarations(t.Context())
			height++
			g.pollDeclarations(t.Context()) // governed early expiry is disabled
			if got := declarationBroadcasts(t); len(got) != 0 {
				t.Fatalf("sent while disabled: %q", got)
			}
			committed, early = true, "10"
			g.pollDeclarations(t.Context()) // a backup's commit bars the declaration
			if got := declarationBroadcasts(t); len(got) != 0 {
				t.Fatalf("sent for served job: %q", got)
			}

			committed = false
			if err := c.openJob("job2", 1000, signer, ""); err != nil {
				t.Fatal(err)
			}
			t.Setenv("GW_DECLARATION_SIM", "text")
			g.pollDeclarations(t.Context())
			if got := declarationBroadcasts(t); len(got) != 0 {
				t.Fatalf("used text as a gas estimate: %q", got)
			}
			t.Setenv("GW_DECLARATION_SIM", "")
			height++
			t.Setenv("GW_DECLARATION_GAS", "500001")
			g.pollDeclarations(t.Context()) // one udndr above the reserve
			if got := declarationBroadcasts(t); len(got) != 0 {
				t.Fatalf("sent above the reserve: %q", got)
			}
			t.Setenv("GW_DECLARATION_GAS", "500000")
			g.pollDeclarations(t.Context())
			if got := declarationBroadcasts(t); len(got) != 0 {
				t.Fatalf("retried at the same height: %q", got)
			}
			height++
			if free {
				g.quota.budgetDay = 1999
				g.pollDeclarations(t.Context())
				if got := declarationBroadcasts(t); len(got) != 0 {
					t.Fatalf("exceeded the free ledger: %q", got)
				}
				g.quota.budgetDay = 2000
				height++
			}
			g.pollDeclarations(t.Context())
			if free && g.quota.spent != 612 {
				t.Fatalf("free ledger spent %d udndr, want the included fee 612", g.quota.spent)
			}
			restarted := newChainClient(c.cfg, c.logf)
			restarted.http, restarted.chainIDv = c.http, c.chainIDv
			g.payer = restarted
			height++
			g.pollDeclarations(t.Context())
			got := declarationBroadcasts(t)
			if len(got) != 1 || !strings.Contains(got[0], "--from "+signer+" ") || !strings.Contains(got[0], "--gas 800000 ") ||
				strings.Contains(got[0], "--unordered") || !strings.HasSuffix(got[0], "-- job2") {
				t.Fatalf("expected one ordered, fixed-gas declaration from the opening key after restart, got %q", got)
			}

			if err := restarted.openJob("job3", 1000, signer, ""); err != nil {
				t.Fatal(err)
			}
			t.Setenv("GW_DECLARATION_SIM", "text")
			raw, _ := os.ReadFile(os.Getenv("GW_LOG"))
			previous := strings.Count(string(raw), "tx simulate -")
			for range 5 {
				height++
				g.pollDeclarations(t.Context())
			}
			raw, _ = os.ReadFile(os.Getenv("GW_LOG"))
			if attempts := strings.Count(string(raw), "tx simulate -") - previous; attempts != 3 {
				t.Fatalf("refused declaration attempted %d times, want three", attempts)
			}
		})
	}
}

func TestPublicUnknownDeclarationChargesFreeLedger(t *testing.T) {
	c := verdictFixture(t, "garbage")
	declarationCLI(t)
	c.cfg.chainRead = "rest"
	c.cfg.subsidyClient = "subsidy"
	c.cfg.freeBudget = true
	c.cfg.freeMaxInflight = 1
	address, err := c.fromAddress(c.cfg.subsidyClient)
	if err != nil {
		t.Fatal(err)
	}
	c.http.Transport = declarationTransport(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path != bankBalances+address+"/by_denom" {
			t.Fatalf("unexpected chain request %s", req.URL)
		}
		out := httptest.NewRecorder()
		fmt.Fprint(out, `{"balance":{"denom":"udndr","amount":"2000"}}`)
		return out.Result(), nil
	})
	dir := t.TempDir()
	ledger := newLedgerBench(t, c.cfg.gasReserve, 100)
	g := &gateway{cfg: c.cfg, payer: c, logf: c.logf, quota: ledger.q}

	g.quota.busyAll = c.cfg.freeMaxInflight // the visitors have every seat

	// The CLI runs the broadcast command and loses its response.
	g.declarePublic(t.Context(), dir, "job1", publicDeclaration{Client: c.cfg.subsidyClient, Fee: 1000}, 21)
	if sent := declarationBroadcasts(t); len(sent) != 1 {
		t.Fatalf("expected one broadcast with an unknown outcome, got %q", sent)
	}
	if g.quota.spent != c.cfg.gasReserve || len(g.quota.inflight) != 0 {
		t.Fatalf("free ledger spent %d udndr with %d reservations left, want %d udndr and no reservations",
			g.quota.spent, len(g.quota.inflight), c.cfg.gasReserve)
	}
	if g.quota.busyAll != c.cfg.freeMaxInflight {
		t.Errorf("%d seats are taken after a declaration, want the %d of the visitors", g.quota.busyAll, c.cfg.freeMaxInflight)
	}
	reloaded := ledger.reopen()
	if err := reloaded.load(); err != nil {
		t.Fatal(err)
	}
	if reloaded.spent != c.cfg.gasReserve {
		t.Fatalf("reloaded free ledger spent %d udndr, want %d", reloaded.spent, c.cfg.gasReserve)
	}
}

func declarationBroadcasts(t *testing.T) []string {
	t.Helper()
	raw, err := os.ReadFile(os.Getenv("GW_LOG"))
	if err != nil {
		t.Fatal(err)
	}
	var sent []string
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.HasPrefix(line, "tx jobs declare-unserved") && !strings.Contains(line, "--dry-run") {
			sent = append(sent, line)
		}
	}
	return sent
}

func setupPrivateDeclaration(t *testing.T) (*gateway, *signerIndex, string, func(int)) {
	t.Helper()
	g := deliveryGateway(t, t.TempDir())
	c := verdictFixture(t, "ok")
	declarationCLI(t)
	c.cfg = g.cfg
	g.payer = c
	index, indexHandler := signerIndexFixture(t, c)
	dir := filepath.Join(g.cfg.homeDir, "workload-receipts")
	generation, err := journalGeneration(dir)
	if err != nil {
		t.Fatal(err)
	}
	jobDir := filepath.Join(dir, deliveryID)
	if err := os.Mkdir(jobDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := storeReply(jobDir, waitingReply()); err != nil {
		t.Fatal(err)
	}
	if err := storeJournalJSON(dir, "budget", reservationBook{Version: 5, Jobs: map[string]signerReservation{}}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(os.Getenv("GW_LOG"), []byte("tx jobs open-job\n"), 0600); err != nil {
		t.Fatal(err)
	}
	index.height = 51
	c.http.Transport = declarationTransport(func(req *http.Request) (*http.Response, error) {
		out := httptest.NewRecorder()
		out.Header().Set("x-cosmos-block-height", req.Header.Get("x-cosmos-block-height"))
		switch req.URL.Path {
		case jobsPath + "params":
			fmt.Fprint(out, `{"params":{"job_early_expiry_blocks":"10"}}`)
		case "/abci_query":
			key, _ := hex.DecodeString(strings.TrimPrefix(req.URL.Query().Get("data"), "0x"))
			var anchor [8]byte
			binary.BigEndian.PutUint64(anchor[:], 40)
			fmt.Fprintf(out, `{"result":{"response":{"height":"%d","key":%q,"value":%q}}}`, index.height,
				base64.StdEncoding.EncodeToString(key), base64.StdEncoding.EncodeToString(anchor[:]))
		case jobsPath + "commit":
			fmt.Fprint(out, `{"commit":[],"pagination":{}}`)
		case verdictTxPath:
			writeVerdictTx(out)
		default:
			indexHandler.ServeHTTP(out, req)
		}
		return out.Result(), nil
	})
	call := func(want int) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/internal/workload/declare", nil)
		req.Header.Set("Authorization", "Bearer "+g.cfg.apiKey)
		req.Header.Set("X-Dendra-Gas", "10")
		req.Header.Set("X-Dendra-Height", fmt.Sprint(index.height))
		req.Header.Set("X-Dendra-Journal", generation)
		req.Header.Set("X-Dendra-Job", deliveryID)
		res := httptest.NewRecorder()
		g.ServeHTTP(res, req)
		if res.Code != want {
			t.Errorf("height %d: HTTP %d, want %d, body %s", index.height, res.Code, want, res.Body)
		}
	}
	return g, index, dir, call
}

func TestPrivateDeclarationSharesSignerBudget(t *testing.T) {
	g, index, dir, call := setupPrivateDeclaration(t)
	c := g.payer
	t.Setenv("GW_DECLARATION_GAS", "625")
	g.cfg.dayBudget = 110
	call(http.StatusAccepted)
	if lines := declarationBroadcasts(t); len(lines) != 0 {
		t.Fatalf("declaration exceeded the private daily budget: %q", lines)
	}
	g.cfg.dayBudget = 111
	index.height++
	call(http.StatusOK)
	restarted := newChainClient(c.cfg, c.logf)
	restarted.http, restarted.chainIDv = c.http, c.chainIDv
	g.payer = restarted
	index.height++
	call(http.StatusOK)
	if lines := declarationBroadcasts(t); len(lines) != 1 || !strings.Contains(lines[0], "--timeout-height 55 ") {
		t.Fatalf("wrong broadcasts or signing lifetime: %q", lines)
	}
	record, err := readJobReservation(dir, deliveryID)
	if err != nil || record.Gas != 10 || record.Until != 55 {
		t.Fatalf("declaration gas was not reserved durably: %+v %v", record, err)
	}
}

func TestPrivateDeclarationRespectsSettlementWindow(t *testing.T) {
	g, index, root, call := setupPrivateDeclaration(t)
	g.cfg.dayBudget = 111
	intent := acknowledgedSettlement{Hash: strings.Repeat("A", 64), Fee: 100, Cutoff: 40, Attempts: 1, Until: index.height}
	dir := filepath.Join(root, deliveryID)
	if err := storeJournalJSON(dir, "acknowledged-settlement", intent); err != nil {
		t.Fatal(err)
	}
	call(http.StatusAccepted)
	if attempt, err := readDeclaration(dir); err != nil || attempt.Height != 0 {
		t.Fatalf("declaration wrote an intent during the settlement window: %+v, %v", attempt, err)
	}
	index.height++
	call(http.StatusOK)
	if got := declarationBroadcasts(t); len(got) != 1 {
		t.Fatalf("want one declaration after the deadline, got %q", got)
	}
}

func TestPrivateDeclarationStopsAfterThreeSimulations(t *testing.T) {
	g, index, _, call := setupPrivateDeclaration(t)
	t.Setenv("GW_DECLARATION_SIM", "text")
	g.cfg.dayBudget = 111
	for range 3 {
		call(http.StatusConflict)
		index.height++
	}
	for range 3 {
		call(http.StatusAccepted)
		index.height++
	}
	raw, err := os.ReadFile(os.Getenv("GW_LOG"))
	if err != nil {
		t.Fatal(err)
	}
	if count := strings.Count(string(raw), "tx simulate -"); count != 3 {
		t.Fatalf("ran %d simulations for six requests, want three", count)
	}
	if sent := declarationBroadcasts(t); len(sent) != 0 {
		t.Fatalf("broadcast despite unreadable simulation: %q", sent)
	}
}

func TestPrivateDeclarationKeepsAffirmativeChainRefusalFinal(t *testing.T) {
	for _, tc := range []struct {
		name string
		mode string
	}{{"check_tx_refused", "check"}, {"included_failure", "failed"}} {
		t.Run(tc.name, func(t *testing.T) {
			g, index, _, call := setupPrivateDeclaration(t)
			t.Setenv("GW_TX", tc.mode)
			g.cfg.dayBudget = 111
			call(http.StatusUnprocessableEntity)
			index.height += 4
			call(http.StatusOK)
			if sent := declarationBroadcasts(t); len(sent) != 1 {
				t.Fatalf("expected one broadcast after a definitive chain refusal, got %q", sent)
			}
		})
	}
}

func TestPrivateDeclarationDefersSequenceMismatch(t *testing.T) {
	g, index, _, call := setupPrivateDeclaration(t)
	g.cfg.dayBudget = 111
	t.Setenv("GW_DECLARATION_SIM", "sequence")
	for range 4 {
		call(http.StatusAccepted)
		index.height++
	}
	t.Setenv("GW_DECLARATION_SIM", "")
	call(http.StatusOK)
	if got := declarationBroadcasts(t); len(got) != 1 {
		t.Fatalf("sequence deferrals consumed the signing attempts: %q", got)
	}
}

func TestPrivateDeclarationDefersExpiredSignerWindow(t *testing.T) {
	g, index, _, _ := setupPrivateDeclaration(t)
	t.Setenv("GW_DECLARATION_SIM", "text")
	authorized := false
	// A waiting request enters txFrom after its last valid height.
	rec, err := g.payer.declareUnserved(deliveryID, g.cfg.paidClient, index.height, func(string, int64) error {
		authorized = true
		return nil
	})
	raw, readErr := os.ReadFile(os.Getenv("GW_LOG"))
	if !errors.Is(err, errDeclarationDeferred) || rec.class != txNotSent || authorized ||
		readErr != nil || strings.Contains(string(raw), "tx simulate -") {
		t.Fatalf("expired request reached simulation or authorization: %+v %v, %q %v", rec, err, raw, readErr)
	}
}

func TestPrivateDeclarationDefersWhenSignerStops(t *testing.T) {
	g, _, _, call := setupPrivateDeclaration(t)
	g.cfg.dayBudget = 111
	ctx, cancel := context.WithCancel(t.Context())
	g.payer.stopping = ctx
	cancel()
	call(http.StatusAccepted)
	if got := declarationBroadcasts(t); len(got) != 0 {
		t.Fatalf("signed a declaration after approval was withdrawn: %q", got)
	}
}

func TestPrivateDeclarationRetriesAnExpiredIntent(t *testing.T) {
	g, index, root, call := setupPrivateDeclaration(t)
	g.cfg.dayBudget = 111
	saved := (workloadbudget.DeclarationAttempt{}).Start(index.height)
	if err := storeJournalJSON(filepath.Join(root, deliveryID), "declaration", saved); err != nil {
		t.Fatal(err)
	}
	index.height += workloadbudget.DeclarationWindow
	call(http.StatusOK)
	if got := declarationBroadcasts(t); len(got) != 0 {
		t.Fatalf("signed over an outstanding declaration intent: %q", got)
	}
	index.height++
	call(http.StatusOK)
	if got := declarationBroadcasts(t); len(got) != 1 {
		t.Fatalf("expired intent did not allow the remaining declaration attempt: %q", got)
	}
}
