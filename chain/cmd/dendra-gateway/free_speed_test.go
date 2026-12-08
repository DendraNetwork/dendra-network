package main

import (
	"testing"
	"time"
)

func TestFreeSpeedEstimate(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	s := newFreeSpeed()
	s.now = func() time.Time { return now }
	if got := s.estimate("a"); got != freeSpeedPrior {
		t.Fatalf("unknown model: %v", got)
	}
	s.observe("a", 20*time.Second)
	if got := s.estimate("a"); got != 20 {
		t.Fatalf("first answer: %v", got)
	}
	s.observe("a", 240*time.Second)
	if got := s.estimate("a"); got != 130 {
		t.Fatalf("second answer: %v", got)
	}
	now = now.Add(freeSpeedMemory)
	if got := s.estimate("a"); got <= freeSpeedPrior || got >= 100 {
		t.Fatalf("an old wait is still worth %v", got)
	}
	now = now.Add(-2 * freeSpeedMemory)
	if got := s.estimate("a"); got != 130 {
		t.Fatalf("a clock set back gives %v", got)
	}
	var none *freeSpeed
	none.observe("a", time.Second)
	if got := none.estimate("a"); got != freeSpeedPrior {
		t.Fatalf("no memory: %v", got)
	}
}

// The automatic choice leaves the cheapest model once it made somebody wait without an answer, and
// keeps the one that answers; a named model is served whatever its speed.
func TestFreeAutoTakesTheFastestModel(t *testing.T) {
	g, stub := freeGateway(t, nil)
	var tried []string
	silent := true
	g.jobs = freeClientStub{stub, func(_, model string, _ int64, meter *txMeter) (*jobResult, error) {
		tried = append(tried, model)
		meter.add(txRecord{sub: "open-job", class: txIncludedOK, fee: 100})
		if silent {
			return &jobResult{ServedModel: model}, nil
		}
		answer := "ok"
		return &jobResult{ServedModel: model, Answer: &answer}, nil
	}}
	token := takeToken(t, g, freeTestAddress)
	ask := func(model string) int {
		status, _ := freeBearer(g, token, freeTestAddress, `{"model":"`+model+`","messages":[{"role":"user","content":"hi"}]}`)
		return status
	}
	if got := ask("auto"); got != 504 {
		t.Fatalf("silent miner: %d", got)
	}
	silent = false
	for range 2 {
		if got := ask("auto"); got != 200 {
			t.Fatalf("second model: %d", got)
		}
	}
	if got := ask("text-8gb"); got != 200 {
		t.Fatalf("named model: %d", got)
	}
	want := []string{"text-8gb", "text-48gb", "text-48gb", "text-8gb"}
	if len(tried) != len(want) {
		t.Fatalf("tried %v", tried)
	}
	for i := range want {
		if tried[i] != want[i] {
			t.Fatalf("tried %v, want %v", tried, want)
		}
	}
}

func TestFreeAutoBoundsTheFee(t *testing.T) {
	g, stub := freeGateway(t, nil)
	stub.infos = []modelInfo{
		{id: "dear", kind: "MODEL_KIND_TEXT", minFee: 1_000 * freeAutoFeeRatio, priceIn: 1, priceOut: 1, priced: true},
		{id: "cheap", kind: "MODEL_KIND_TEXT", minFee: 1_000, priceIn: 1, priceOut: 1, priced: true},
		{id: "near", kind: "MODEL_KIND_TEXT", minFee: 1_000*freeAutoFeeRatio - 1, priceIn: 1, priceOut: 1, priced: true},
	}
	for _, model := range []string{"dear", "near"} {
		g.speed.observe(model, time.Second)
	}
	g.speed.observe("dear", 0)
	prices, fail, _ := g.freePrices(stub, "auto", 10, 10)
	if fail != nil || len(prices) != 2 || prices[0].model != "near" || prices[1].model != "cheap" {
		t.Fatalf("automatic choice: %v %v", prices, fail)
	}
	if prices, fail, _ = g.freePrices(stub, "dear", 10, 10); fail != nil || len(prices) != 1 {
		t.Fatalf("named model: %v %v", prices, fail)
	}
}
