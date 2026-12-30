package main

import (
	"fmt"
	"math"
	"math/rand/v2"
	"slices"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/workloadbudget"
	"github.com/DendraNetwork/dendra-network/chain/internal/workloadobs"
)

type dayFleet struct {
	gb, miners, answerPercent int
	p50, p90                  float64
	price, floor              int64
}

func TestPaidJobsAcrossADay(t *testing.T) {
	const dayBudget = 50_000_000
	const blockTime = 5040 * time.Millisecond
	const reserve = 20_000 * (1 + workloadbudget.PricedSettlements)
	const openGas, settleGas = 9480, 477
	const silence = 440 * blockTime
	day := time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC)
	fleet := []dayFleet{
		{8, 8, 89, 14, 28, 500_000, 500},
		{12, 3, 100, 9, 14, 1_000_000, 1000},
		{24, 1, 100, 15, 32, 2_000_000, 2000},
		{32, 12, 55, 0.6, 6, 2_000_000, 2000},
		{48, 1, 91, 16, 21, 3_000_000, 3000},
	}
	w := workload{cfg: config{dayBudget: dayBudget, total: 1_529_000_000, fee: 100_000, targetPercent: 50, jobsPerMiner: 168}}
	s := state{Day: day.Format(time.DateOnly), Use: map[string]usage{}, Slots: map[int]jobSlot{}}
	inventory, online, rng := dailyInventory(t, w.cfg, fleet)
	type result struct {
		at   time.Time
		paid bool
	}
	pending := map[int]result{}
	paid := map[string]int{}
	for now, draw := day, 0; now.Before(day.Add(24 * time.Hour)); now, draw = now.Add(5*blockTime), draw+1 {
		for worker, r := range pending {
			if r.at.After(now) {
				continue
			}
			s.worker, s.jobSlot = worker, s.Slots[worker]
			cost := int64(openGas)
			if r.paid {
				paid[s.Active.Class]++
				s.creditPayment(s.Day, s.Active.Class)
				cost += s.Active.Fee + settleGas
			}
			s.finishSlot(cost, false)
			s.DaySpent += cost
			s.Spent += cost
			s.jobSlot = jobSlot{}
			delete(s.Slots, worker)
			delete(pending, worker)
		}
		models := slices.Clone(inventory)
		weights := keepOnline(models, online)
		for i := range models {
			if models[i].Reason == "" {
				models[i].Reason = w.fundsAvailable(&s, 1_517_000_000, models[i].Fee+reserve)
			}
		}
		m, _ := choose(models, weights, &s, w.cfg.jobsPerMiner, now)
		if m == nil {
			continue
		}
		worker := 0
		for s.Slots[worker].Pending != "" {
			worker++
		}
		if worker >= min(32, len(online)) {
			continue
		}
		job := &workloadobs.Job{BudgetDay: s.Day, JobID: fmt.Sprint(draw), Class: m.Class, Model: m.ID, Fee: m.Fee}
		s.worker = worker
		s.jobSlot = jobSlot{Active: job, Pending: job.JobID, QuotaHeld: true, Reservation: m.Fee + reserve}
		u := s.Use[m.ID]
		s.recordClass(m.ID, m.Class)
		u.Reserved += s.Reservation
		s.Use[m.ID] = u
		// Treat every tenth signing opportunity as a transient refusal before broadcast.
		if draw%10 == 0 {
			s.finishSlot(0, true)
			s.coolModel(m.ID, now)
			s.jobSlot = jobSlot{}
			continue
		}
		card := fleet[slices.IndexFunc(inventory, func(c candidate) bool { return c.ID == m.ID })]
		answers := rng[m.ID].IntN(100) < card.answerPercent
		duration := silence
		if answers {
			speed := card.p50
			if rng[m.ID].IntN(10) == 0 {
				speed = card.p90
			}
			duration = time.Duration(math.Ceil(256/speed)) * time.Second
		}
		s.countQuestion()
		s.Slots[worker] = s.jobSlot
		s.jobSlot = jobSlot{}
		pending[worker] = result{now.Add(duration), answers}
	}
	checkDailyShares(t, fleet, inventory, paid, &s, w.cfg)
}

func dailyInventory(t *testing.T, cfg config, fleet []dayFleet) ([]candidate, map[string]bool, map[string]*rand.Rand) {
	t.Helper()
	var inventory []candidate
	online := map[string]bool{}
	rng := map[string]*rand.Rand{}
	for i, card := range fleet {
		class := fmt.Sprintf("text-%dgb", card.gb)
		m := candidate{ID: class, Class: class, Kind: "text", Floor: card.floor, priceIn: card.price, priceOut: card.price}
		var ok bool
		if m.Fee, ok = cfg.escrow(m, 100, 256); !ok {
			t.Fatal("invalid simulation quote", class)
		}
		for n := range card.miners {
			id := fmt.Sprintf("%s-%d", class, n)
			m.Miners = append(m.Miners, id)
			online[id] = true
		}
		inventory = append(inventory, m)
		rng[class] = rand.New(rand.NewPCG(uint64(i+1), 2))
	}

	return inventory, online, rng
}

func checkDailyShares(t *testing.T, fleet []dayFleet, inventory []candidate, paid map[string]int, s *state, cfg config) {
	t.Helper()
	for i, m := range inventory {
		miners := float64(fleet[i].miners)
		perMiner, opened := float64(paid[m.Class])/miners, float64(s.Use[m.ID].Turns)/miners
		t.Logf("%s: %.0f opened and %.2f paid per online miner", m.Class, opened, perMiner)
		// The 32 GB cards answer about 70 questions a day and leave the others their target.
		low := 140.0
		if m.Class == "text-32gb" {
			low = 35
		}
		if perMiner < low || perMiner > float64(cfg.jobsPerMiner) {
			t.Errorf("%s: %.2f paid jobs per online miner", m.Class, perMiner)
		}
	}
	t.Logf("daily spend: %d udndr", s.DaySpent)
	if s.DaySpent > cfg.dayBudget {
		t.Errorf("spent %d", s.DaySpent)
	}
}
