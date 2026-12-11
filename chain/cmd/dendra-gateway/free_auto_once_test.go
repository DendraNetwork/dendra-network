package main

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

// An auto question that falls back across several openings uses its token allowance once: only
// what a broadcast really paid counts, whatever order the refusals come in, and a repeated
// question never counts a second time (items C4 and C6 of the API key follow-ups).
func TestFreeAutoChargesTokensOncePerQuestion(t *testing.T) {
	const (
		unpaid = "unpaid" // refused before any broadcast: nothing was paid
		failed = "failed" // refused in the block: its gas was paid
		answer = "answer" // opened and answered
	)
	tokens := promptTokens("User: hi\nAssistant:") + 32
	for _, tc := range []struct {
		name        string
		attempts    []string
		refusal     string
		wantStatus  int
		wantSpent   int64 // per question: the gas of each paid refusal, then the answered opening and its escrow
		wantCharged bool
	}{
		{"failed then failed then answered", []string{failed, failed, answer}, "no_covering_miner", 200, 3300, true},
		{"unpaid then failed then answered", []string{unpaid, failed, answer}, "no_covering_miner", 200, 3200, true},
		{"failed then unpaid then answered", []string{failed, unpaid, answer}, "no_covering_miner", 200, 3200, true},
		{"unpaid then unpaid then answered", []string{unpaid, unpaid, answer}, "no_covering_miner", 200, 3100, true},
		{"pool unavailable then failed then answered", []string{unpaid, failed, answer}, "work_pool_unavailable", 200, 3200, true},
		{"every opening unpaid", []string{unpaid, unpaid, unpaid}, "no_covering_miner", 502, 0, false},
		{"every opening failed", []string{failed, failed, failed}, "work_pool_unavailable", 502, 300, true},
		{"unpaid then every other failed", []string{unpaid, failed, failed}, "no_covering_miner", 502, 200, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The allowance holds exactly two questions: a double debit shows as a refusal of the second.
			g, stub := freeGateway(t, map[string]string{
				"DENDRA_FREE_MAX_FEE_UDNDR": "3000", "DENDRA_MAX_PROMPT_CHARS": "100",
				"DENDRA_FREE_TOK_IP": fmt.Sprint(2 * tokens),
			})
			stub.infos = []modelInfo{
				{id: "text-a", kind: "MODEL_KIND_TEXT", minFee: 3_000, priceIn: 1, priceOut: 1, priced: true},
				{id: "text-b", kind: "MODEL_KIND_TEXT", minFee: 3_000, priceIn: 1, priceOut: 1, priced: true},
				{id: "text-c", kind: "MODEL_KIND_TEXT", minFee: 3_000, priceIn: 1, priceOut: 1, priced: true},
			}
			var tried []string
			g.jobs = freeClientStub{stub, func(_, model string, _ int64, meter *txMeter) (*jobResult, error) {
				step := tc.attempts[len(tried)%len(tc.attempts)]
				tried = append(tried, model)
				switch step {
				case unpaid:
					meter.add(txRecord{sub: "open-job", class: txNotSent})
				case failed:
					meter.add(txRecord{sub: "open-job", class: txIncludedFailed, fee: 100})
				default:
					meter.add(txRecord{sub: "open-job", class: txIncludedOK, fee: 100})
					text := "answer of " + model
					return &jobResult{ServedModel: model, Answer: &text}, nil
				}
				return nil, &openJobRefusal{errors.New("opening refused"), tc.refusal, "opening refused"}
			}}
			key := takeFreeKey(t, g, freeTestAddress)
			credential, ok := g.checkFreeKey(key)
			if !ok {
				t.Fatal("the test key did not validate")
			}
			bucket, _ := addressBucket(freeTestAddress)
			body := strings.Replace(freeTestChat, "text-8gb", "auto", 1)
			var wantSpent, wantTokens int64
			for question := 1; question <= 2; question++ {
				tried = tried[:0]
				status, doc := freeBearer(g, key, freeTestAddress, body)
				wantSpent += tc.wantSpent
				if tc.wantCharged {
					wantTokens += tokens
				}
				if status != tc.wantStatus || len(tried) != len(tc.attempts) {
					t.Fatalf("question %d: status %d (%s), want %d, openings %v", question, status, errCode(doc), tc.wantStatus, tried)
				}
				// The order follows the speeds seen so far; every model is tried once.
				if distinct := map[string]bool{tried[0]: true, tried[1]: true, tried[2]: true}; len(distinct) != 3 {
					t.Fatalf("question %d tried %v, want three different models", question, tried)
				}
				spent, todayHeld, held, _ := g.quota.budgetState()
				if spent != wantSpent || todayHeld != 0 || held != 0 || g.quota.busyAll != 0 || len(g.quota.inflight) != 0 {
					t.Errorf("question %d: spent %d, want %d, held %d/%d, busy %d, in flight %d",
						question, spent, wantSpent, todayHeld, held, g.quota.busyAll, len(g.quota.inflight))
				}
				if byIP, byKey := g.quota.ip["ip:"+g.quota.privateKey(bucket)], g.quota.ip[credential]; byIP != wantTokens || byKey != wantTokens {
					t.Errorf("question %d: charged %d address tokens and %d key tokens, want %d each", question, byIP, byKey, wantTokens)
				}
			}
		})
	}
}
