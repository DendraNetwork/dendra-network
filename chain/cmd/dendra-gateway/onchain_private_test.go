package main

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/workloadbudget"
	registry "github.com/DendraNetwork/dendra-network/chain/x/modelregistry/types"
	"github.com/stretchr/testify/require"
)

// ownRegistry arms the model registry on the chain of a bench, as on the network: a private opening names its model
// and the chain draws among the miners that serve it. The weights of a model are the bytes "weights-of-<id>".
func ownRegistry(state map[string]any) {
	compute := map[string]any{"engine": ownCompute.Engine, "kv_cache_type": ownCompute.KvCacheType, "speculative": false,
		"parallel_slots": ownCompute.ParallelSlots, "context_tokens": ownCompute.ContextTokens}
	var models []any
	for _, m := range [][2]string{{ownModel, "MODEL_KIND_TEXT"}, {ownJudge, "MODEL_KIND_JUDGE"}, {ownEmbedder, "MODEL_KIND_EMBEDDING"}} {
		weights := []byte("weights-of-" + m[0])
		chunk := sha256.Sum256(append([]byte{0}, weights...)) // the merkle root of a file of one chunk
		model := map[string]any{"id": m[0], "kind": m[1], "param_count": "8000000000", "min_mem_mb": "8192", "activate_height": "1",
			"engines": []string{ownCompute.Engine}, "license": "apache-2.0", "compute": compute,
			"artifacts": []any{map[string]any{"path": "model.gguf", "sha256": ownWeights(m[0]), "size_bytes": strconv.Itoa(len(weights)),
				"hf_repo": "org/model", "hf_revision": strings.Repeat("a", 40), "role": "ARTIFACT_ROLE_WEIGHTS", "format": "gguf",
				"merkle_root": hex.EncodeToString(chunk[:])}}}
		if m[0] == ownModel {
			model["min_job_fee_udndr"], model["price_out_per_mtok_udndr"], model["price_in_per_mtok_udndr"] = "100", "2000", "500"
		}
		models = append(models, model)
	}
	doc := state["modelregistry"].(map[string]any)
	doc["params"] = map[string]any{"min_announce_blocks": "5", "min_transition_blocks": "5"}
	doc["models"] = models
	params := state["jobs"].(map[string]any)["params"].(map[string]any)
	for name, value := range map[string]any{"enforce_model_registry": true, "max_served_models": "8", "min_model_pool": "1",
		"min_kit_version": "1", "sealed_verdicts": true, "verdict_commit_blocks": "30", "verdict_reveal_blocks": "20", "audit_max_rounds": "1"} {
		params[name] = value
	}
}

const (
	ownModel    = "text-a"
	ownJudge    = "judge-1"
	ownEmbedder = "nomic-embed-text"
)

var ownCompute = registry.ComputeConfig{Engine: "ollama-0.34.4", KvCacheType: "q8_0", ParallelSlots: 4, ContextTokens: 8192}

func ownWeights(id string) string {
	sum := sha256.Sum256([]byte("weights-of-" + id))
	return hex.EncodeToString(sum[:])
}

// TestPrivateSequenceOnChain: the generator's key puts several transactions in one block of a chain of its own,
// signed and sent by the real dendrad and judged by the node. workload_blocks_test.go counts the blocks with the
// application in memory and a stand-in for the command: it cannot say that dendrad accepts a number given by hand,
// nor that the REST route of a node prices the draft. DENDRA_UNORDERED_DENDRAD names the binary, as for
// TestUnorderedSettlementOnChain.
//
// The key signs private transactions only, so its whole history is numbered: the balance, the ledger of the gateway
// and the fees read in the blocks have to agree to the udndr at the end.
func TestPrivateSequenceOnChain(t *testing.T) {
	dendrad := os.Getenv("DENDRA_UNORDERED_DENDRAD")
	if dendrad == "" {
		t.Skip("no chain: DENDRA_UNORDERED_DENDRAD is not set")
	}
	o := newOwnChain(t, dendrad, ownRegistry)
	c := newFirstChain(t)
	o.firstChain = c
	c.send("set-served-models", c.miner, ownModel, ownJudge, ownEmbedder)
	chain := c.read
	chain.cfg.workloadGate, chain.cfg.homeDir, chain.cfg.paidClient = true, t.TempDir(), "client"
	chain.cfg.dayBudget, chain.cfg.totalBudget = workloadbudget.DailyLimit, workloadbudget.LifetimeLimit
	chain.stopping = t.Context()
	t.Setenv("DENDRA_WORKLOAD_AUDIT_SOCKET", "")
	start := o.look(t)
	var debit int64
	var paid, opened int

	open := func(t *testing.T) privateTx {
		t.Helper()
		id := fmt.Sprintf("w%032x", opened)
		opened++
		return o.openPrivate(t, id)
	}
	// oneBlock reads the verdict of each transaction, counts what it cost, and says whether they share a block.
	oneBlock := func(t *testing.T, all ...privateTx) bool {
		t.Helper()
		heights := map[int64]bool{}
		for _, s := range all {
			rec, why := chain.txVerdict(s.out, 24)
			rec.sub = s.op
			s.meter.add(rec)
			t.Logf("%s of %s in block %d, fee %d: %s", s.op, s.meter.workloadID[29:], rec.height, rec.fee, why)
			if rec.class != txIncludedOK || rec.fee <= 0 {
				t.Fatalf("%s: %+v, %s; want it accepted with its fee", s.op, rec, why)
			}
			heights[rec.height] = true
			debit += rec.fee
			paid++
			if s.op == "open-job" {
				debit += ownFee
			}
		}
		return len(heights) == 1
	}
	var jobs []privateTx
	t.Run("three openings in one block", func(t *testing.T) {
		o.tryBlock(t, func() bool {
			a, b, d := open(t), open(t), open(t)
			jobs = append(jobs, a, b, d)
			return oneBlock(t, a, b, d)
		})
	})
	t.Run("two settlements and an opening in one block", func(t *testing.T) {
		if len(jobs) < 3 {
			t.Fatal("no open job to settle")
		}
		o.tryBlock(t, func() bool {
			if len(jobs) < 2 {
				a, b := open(t), open(t)
				oneBlock(t, a, b)
				jobs = append(jobs, a, b)
			}
			o.commitPrivate(t, jobs[:2]...)
			o.nextBlock()
			a, b, d := o.settlePrivate(t, jobs[0].meter), o.settlePrivate(t, jobs[1].meter), open(t)
			for _, s := range jobs[:2] {
				defer func() {
					if state := chain.jobState(s.meter.workloadID); !jobPaid(state) {
						t.Errorf("job %s reads %q, want it paid", s.meter.workloadID, state)
					}
				}()
			}
			jobs = append(jobs[2:], d)
			return oneBlock(t, a, b, d)
		})
	})
	// What waits in the mempool of a node dies with it, and the number given by hand with it: the next
	// transaction takes the number of the chain again, and leaves no gap that would hold the key.
	t.Run("a node that lost two of them", func(t *testing.T) {
		for try := 1; ; try++ {
			o.nextBlock()
			lost := []privateTx{open(t), open(t)}
			o.kill()
			o.start()
			for range privateOpeningBlocks + 1 { // past the height they were signed for
				o.nextBlock()
			}
			var there []privateTx
			for _, s := range lost {
				if rec, _ := chain.txVerdict(s.out, 1); rec.class != txUnknown {
					there = append(there, s)
				}
			}
			if len(there) == 0 {
				break
			}
			t.Logf("%d of them in a block before the stop: played again", len(there))
			oneBlock(t, there...)
			if try == 5 {
				t.Fatal("five tries, and the node never stopped before its block")
			}
		}
		o.tryBlock(t, func() bool { return oneBlock(t, open(t), open(t)) })
	})

	o.checkPrivateDebits(t, start, debit, paid)
}

func (o *ownChain) checkPrivateDebits(t *testing.T, start sightings, debit int64, paid int) {
	t.Helper()
	chain := o.read
	o.nextBlock()
	now := o.look(t)
	if got := start.client - now.client; got != debit || now.paid-start.paid != paid {
		t.Errorf("the key was debited %d udndr by %d transactions, the blocks say %d by %d", got, now.paid-start.paid, debit, paid)
	}
	address, err := chain.fromAddress("client")
	require.NoError(t, err)
	// Like the program, this check reads again after a refused read. It logs the reason for each refusal.
	var h workloadbudget.History
	refused := ""
	o.gatewayUntil(t, "the ledger of the gateway", time.Minute, func() bool {
		if h, err = chain.budgetSnapshot(address, ""); err != nil && err.Error() != refused {
			refused = err.Error()
			t.Logf("the ledger refused a read: %s", refused)
		}
		return err == nil
	})
	if h.Total != debit {
		t.Errorf("the ledger of the gateway counts %d udndr, the blocks %d", h.Total, debit)
	}
	t.Logf("%d transactions, %d udndr debited, the same in the balance, the ledger and the blocks", paid, debit)
}

type privateTx struct {
	meter   *txMeter
	op, out string
}

func (o *ownChain) openPrivate(t *testing.T, id string) privateTx {
	chain := o.read
	root := filepath.Join(chain.cfg.homeDir, "workload-receipts")
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Join(root, id), 0700))
	lockPrivateBenchJob(o.t, root, id)
	m := &txMeter{workloadID: id, openingQuote: func() (int64, error) { return o.head() + privateOpeningBlocks, nil }}
	o.askAgain(t, "the reservation of "+id, func() error { return chain.reserveWorkload(m, ownFee) })
	var out string
	o.askAgain(t, "opening "+id, func() (err error) {
		out, err = chain.txFrom("client", "open-job", []string{id, strconv.FormatInt(ownFee, 10)}, []string{"--model-id", ownModel}, m)
		return err
	})
	return privateTx{m, "open-job", out}
}

// askAgain plays ask until it succeeds. Right after a block, a busy node refuses a read of the history now and then
// (HTTP 500), or its index still lacks a receipt: the generator asks again at its next turn, and so does the bench.
// That read comes before anything is saved or sent. A refusal that lasts a minute, or any other error, is final.
func (o *ownChain) askAgain(t *testing.T, what string, ask func() error) {
	t.Helper()
	o.gatewayUntil(t, what, time.Minute, func() bool {
		err := ask()
		if err == nil {
			return true
		}
		var unsent *notSentError
		var before *beforeEscrowError
		nothingSent := strings.HasPrefix(what, "the reservation") || errors.As(err, &unsent) || errors.As(err, &before)
		busy := strings.Contains(err.Error(), "history query returned HTTP 5") ||
			strings.Contains(err.Error(), "incomplete indexed workload history")
		if !nothingSent || !busy {
			t.Fatalf("%s: %v", what, err)
		}
		t.Logf("%s: %v, asked again", what, err)
		return false
	})
}
func (o *ownChain) settlePrivate(t *testing.T, m *txMeter) privateTx {
	chain := o.read
	t.Helper()
	m.delivery = &privateDelivery{Answer: "42"}
	var out string
	o.askAgain(t, "settlement of "+m.workloadID, func() (err error) {
		out, err = chain.txFrom("client", "settle-semantic", settleArgs(m.workloadID), nil, m)
		return err
	})
	return privateTx{m, "settle-semantic", out}
}
func (o *ownChain) commitPrivate(t *testing.T, all ...privateTx) {
	t.Helper()
	for range 2 { // the draw of the miner is revealed one block after the opening
		o.nextBlock()
	}
	for _, s := range all {
		o.send("create-commit", s.meter.workloadID+"__"+o.miner, strings.Repeat("ab", 32), strings.Repeat("cd", 32), "semantic",
			"--model-id", ownModel, "--weights-hash", ownWeights(ownModel), "--config-hash", ownCompute.Digest(), "--kit-version", "1",
			"--answer-hash", strings.Repeat("ef", 32))
	}
}

// A block can come between two signatures, often on a busy machine: eight tries, and the money is counted for each.
func (o *ownChain) tryBlock(t *testing.T, play func() bool) {
	t.Helper()
	for range 8 {
		o.nextBlock()
		if play() {
			return
		}
	}
	t.Fatal("eight tries, and never all of them in one block")
}
