package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"testing"
)

// TestFreeLedgerOnChain: the free budget's ledger against a real chain. It is driven by
// dendra/onchain-staging/dendra_chat_gratuit_disposable_test.sh, which starts a disposable chain
// with a minimum gas price and points this test at it; without DENDRA_FREE_E2E_NODE it is skipped.
//
// For every transaction the free path sends (job.go::quickPriced: tx.go::openJobMetered and
// tx.go::settleMetered), the test sets what the ledger counts (ledger.go::questionSpend) beside
// what the chain debited from the paying key (its balance before and after). It prints one line,
// FREE_E2E_REPORT <json>, that the shell judges: the ledger never counts less than the debit, and
// counts exactly the debit whenever every outcome was read.
func TestFreeLedgerOnChain(t *testing.T) {
	node := os.Getenv("DENDRA_FREE_E2E_NODE")
	if node == "" {
		t.Skip("no node: run dendra/onchain-staging/dendra_chat_gratuit_disposable_test.sh")
	}
	reserve, err := strconv.ParseInt(os.Getenv("DENDRA_FREE_E2E_RESERVE"), 10, 64)
	if err != nil || reserve <= 0 {
		t.Fatalf("DENDRA_FREE_E2E_RESERVE=%q is not a gas reserve above zero", os.Getenv("DENDRA_FREE_E2E_RESERVE"))
	}
	mk := func(price string) *chainClient {
		env := map[string]string{
			"DENDRA_NODE": node, "DENDRA_CHAIN_ID": os.Getenv("DENDRA_FREE_E2E_CHAIN_ID"),
			"DENDRA_KEYRING_DIR": os.Getenv("DENDRA_FREE_E2E_KEYRING_DIR"), "DENDRA_CHAIN_READ": "cli",
			"DENDRA_SUBSIDY_CLIENT": "client", "DENDRA_CLIENT": "client", gasPriceEnv: price,
			"DENDRA_QUOTA_FILE": filepath.Join(t.TempDir(), "quota.json"),
			// As the free budget starts (freebudget.go::checkFreeBudget refuses a price without a
			// reserve): the transactions take the bounded path, a dry run then the gas fixed.
			"DENDRA_GAS_RESERVE_UDNDR": strconv.FormatInt(reserve, 10),
		}
		cfg, err := loadConfig(envReader(env))
		if err != nil {
			t.Fatal(err)
		}
		return newChainClient(cfg, t.Logf)
	}
	chain := mk(os.Getenv("DENDRA_FREE_E2E_PRICE"))
	addr, err := keyAddress(chain.cfg, "client")
	if err != nil {
		t.Fatalf("the paying key's address: %v", err)
	}
	balance := func() int64 {
		b, err := chain.balanceUdndr(addr)
		if err != nil {
			t.Fatalf("the balance of %s: %v", addr, err)
		}
		return b
	}
	report := map[string]any{"address": addr}
	defer func() {
		line, _ := json.Marshal(report)
		fmt.Printf("FREE_E2E_REPORT %s\n", line)
	}()

	enforced, err := chain.registryEnforced()
	report["registry_enforced"], report["registry_err"] = enforced, errString(err)
	infos, err := chain.workModelInfo()
	report["models_err"] = errString(err)
	var textA *modelInfo
	for i := range infos {
		if infos[i].id == "text-a" {
			textA = &infos[i]
		}
	}
	if textA == nil {
		t.Fatalf("text-a is not among the work models in force: %+v", infos)
	}
	report["text_a"] = map[string]any{"priced": textA.priced, "min": textA.minFee, "in": textA.priceIn, "out": textA.priceOut,
		"kind": textA.kind}
	fee, ok := questionFee(promptTokens("user: hi"), 2048, *textA)
	if !ok {
		t.Fatal("text-a has no free price")
	}
	report["fee"] = fee

	// run plays one broadcast with a meter and records its classes, the fees read, the chain's
	// debit and the ledger's count (the reservation being the free path's: the escrow and one
	// open-job and freeSettleTries settlements at the reserve).
	reservation := fee + reserve*(1+freeSettleTries)
	cases := map[string]any{}
	report["cases"] = cases
	run := func(name string, escrow int64, send func(*txMeter) error) {
		before := balance()
		meter := &txMeter{}
		err := send(meter)
		after := balance()
		recs := meter.records()
		classes, fees := []string{}, []int64{}
		for _, r := range recs {
			classes, fees = append(classes, className(r.class)), append(fees, r.fee)
		}
		spent, paid := questionSpend(recs, escrow, reserve, reservation)
		cases[name] = map[string]any{"classes": classes, "fees": fees, "debit": before - after, "ledger": spent, "paid": paid,
			"err": errString(err), "before_escrow": isBeforeEscrow(err)}
	}

	run("no_price", fee, func(m *txMeter) error { return mk("").openJobMetered("fe2e_noprice", fee, "client", "text-a", m) })
	run("price_below", fee, func(m *txMeter) error {
		return mk(os.Getenv("DENDRA_FREE_E2E_LOW_PRICE")).openJobMetered("fe2e_low", fee, "client", "text-a", m)
	})
	run("open", fee, func(m *txMeter) error { return chain.openJobMetered("fe2e_open", fee, "client", "text-a", m) })
	run("open_again", fee, func(m *txMeter) error { return chain.openJobMetered("fe2e_open", fee, "client", "text-a", m) })
	// A settlement the chain refuses is no error of the call: its reason is in the outcome, and
	// the shell reads it there, so that a dry run that fails for a reason of its own is not
	// taken for the chain's refusal.
	settleReason := func(out *settleOut, err error) error {
		if err == nil && out != nil && !out.Settled {
			return errors.New(out.Reason)
		}
		return err
	}
	run("settle_early", 0, func(m *txMeter) error {
		return settleReason(chain.settleMetered("fe2e_open", fee, "client", 7000, m))
	})
	run("settle_tries", 0, func(m *txMeter) error {
		return settleReason(chain.settleWhenReadyMetered("fe2e_open", fee, []string{}, "client", m, freeSettleTries))
	})
}

// TestFreeGatewayOnChain: the whole gateway, started as main starts it (bootFreeBudget reads the
// chain id, checks the gas price, reads the paying key's address and holds the quota file), asked
// over HTTP with a trial token, its engine the real one on the disposable chain. Each case sets
// the HTTP answer beside the paying key's debit and the ledger's count, in one line,
// FREE_E2E_HTTP_REPORT <json>, that the shell judges: an unregistered model, the quota, the day
// budget and an empty balance refuse before any transaction; a question the network takes
// costs what the ledger counts at least.
func TestFreeGatewayOnChain(t *testing.T) {
	node := os.Getenv("DENDRA_FREE_E2E_NODE")
	if node == "" {
		t.Skip("no node: run dendra/onchain-staging/dendra_chat_gratuit_disposable_test.sh")
	}
	reserve := os.Getenv("DENDRA_FREE_E2E_RESERVE")
	report := map[string]any{}
	defer func() {
		line, _ := json.Marshal(report)
		fmt.Printf("FREE_E2E_HTTP_REPORT %s\n", line)
	}()
	start := func(key string, over map[string]string) *gateway {
		env := map[string]string{
			"DENDRA_NODE": node, "DENDRA_CHAIN_ID": os.Getenv("DENDRA_FREE_E2E_CHAIN_ID"),
			"DENDRA_KEYRING_DIR": os.Getenv("DENDRA_FREE_E2E_KEYRING_DIR"), "DENDRA_CHAIN_READ": "cli",
			gasPriceEnv: os.Getenv("DENDRA_FREE_E2E_PRICE"), "DENDRA_SUBSIDY_CLIENT": key, "DENDRA_CLIENT": key,
			"DENDRA_FREE_TIER": "1", "DENDRA_FREE_UDNDR_DAY": "100000000", "DENDRA_FREE_MAX_FEE_UDNDR": "1000000",
			"DENDRA_GAS_RESERVE_UDNDR": reserve, "DENDRA_FREE_POW_BITS": "8", "DENDRA_OUT_ALLOW": "2048",
			"DENDRA_TIMEOUT": "6", "DENDRA_QUOTA_FILE": filepath.Join(t.TempDir(), "quota.json"),
		}
		for k, v := range over {
			env[k] = v
		}
		cfg, err := loadConfig(envReader(env))
		if err != nil {
			t.Fatal(err)
		}
		g := newGateway(cfg, t.Logf)
		g.filter = nil // the content filter asks a classifier: not this bench's subject
		if code, msg := bootFreeBudget(cfg, g, t.Logf); code != 0 {
			t.Fatalf("the gateway refuses to start on the disposable chain: %s", msg)
		}
		g.quota.load()
		return g
	}
	balanceOf := func(g *gateway) int64 {
		b, err := g.jobs.(*networkJobs).chain.balanceUdndr(g.gwAddr)
		if err != nil {
			t.Fatalf("the balance of %s: %v", g.gwAddr, err)
		}
		return b
	}
	const ip = "203.0.113.7:4000"
	play := func(name string, g *gateway, model string) {
		tok := takeToken(t, g, ip)
		before := balanceOf(g)
		code, doc := askFree(g, tok, model, ip)
		after := balanceOf(g)
		spent, todayHeld, held, _ := g.quota.budgetState()
		report[name] = map[string]any{"status": code, "code": errCode(doc), "debit": before - after, "ledger": spent,
			"held": satAdd(todayHeld, held), "model": doc["model"]}
	}

	g := start("client", nil)
	code, doc := serveFree(g, "GET", "/v1/models", "", ip, nil)
	models := map[string]any{"status": code}
	if rows, ok := doc["data"].([]any); ok {
		for _, row := range rows {
			e, _ := row.(map[string]any)
			if e["id"] == "text-a" {
				models["text_a_free"], models["text_a_min"] = e["free"], e["min_job_fee_udndr"]
			}
			models["count"] = len(rows)
		}
	}
	report["models"] = models
	play("unregistered", g, "text-z")
	play("alias", g, modelID)
	play("quota", start("client", map[string]string{"DENDRA_FREE_TOK_IP": "10"}), "text-a")
	play("day_budget", start("client", map[string]string{"DENDRA_FREE_UDNDR_DAY": "1000", "DENDRA_FREE_MAX_FEE_UDNDR": "1000"}), "text-a")
	play("balance_empty", start("poor", nil), "text-a")
	play("question", g, "text-a")
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func isBeforeEscrow(err error) bool {
	var before *beforeEscrowError
	return errors.As(err, &before)
}

func className(c txClass) string {
	switch c {
	case txNotSent:
		return "not_sent"
	case txCheckRefused:
		return "check_refused"
	case txIncludedFailed:
		return "included_failed"
	case txIncludedOK:
		return "included_ok"
	case txUnknown:
		return "unknown"
	}
	return "?"
}
