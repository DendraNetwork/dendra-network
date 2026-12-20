package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/workloadbudget"
)

// One reference output speed, in tokens per second, for every text class. The per-job target is then proportional
// to the registry's output price, so a class priced higher always pays more per job and a new class needs no entry
// here. The host build reads this constant for its escrow ceiling.
const workloadReferenceTPS = 17

func (c config) escrow(m candidate, input, limit int64) (int64, bool) {
	fee, ok := workloadbudget.QuestionFee(input, limit, m.Floor, m.priceIn, m.priceOut)
	if !ok {
		return 0, false
	}
	if m.Kind == "text" {
		numerator := new(big.Int).Mul(big.NewInt(workloadReferenceTPS*86400*c.targetPercent), big.NewInt(m.priceOut))
		divisor := 100 * 1_000_000 * c.jobsPerMiner
		numerator.Add(numerator, big.NewInt(divisor-1))
		target := numerator.Quo(numerator, big.NewInt(divisor))
		if !target.IsInt64() {
			return 0, false
		}
		fee = max(fee, target.Int64())
	}
	return fee, fee <= c.fee
}

type candidate struct {
	priceIn, priceOut int64
	ID                string   `json:"model"`
	Class             string   `json:"class"`
	Kind              string   `json:"kind"`
	Fee               int64    `json:"quoted_fee_udndr,omitempty"`
	Floor             int64    `json:"floor_udndr"`
	Miners            []string `json:"serving_miners"`
	Reason            string   `json:"reason,omitempty"`
}
type registryModel struct {
	PriceIn  json.Number `json:"price_in_per_mtok_udndr"`
	PriceOut json.Number `json:"price_out_per_mtok_udndr"`
	ID, Kind string
	Memory   json.Number `json:"min_mem_mb"`
	Fee      json.Number `json:"min_job_fee_udndr"`
}
type registryRow struct{ Model registryModel }
type servedMiner struct {
	ID     string `json:"miner_id"`
	Served []struct {
		Model string      `json:"model_id"`
		Since json.Number `json:"since_height"`
	}
}

// Inventory gives a candidate count. The priced opening simulation checks presence,
// vitality, card proof and Nash coverage at the node immediately before broadcast.
func (w *workload) catalog(ctx context.Context) ([]candidate, int64, error) {
	var registry struct {
		Height   json.Number
		Work     []registryRow
		Embedder registryRow
	}
	if err := w.getJSON(ctx, "/dendra/modelregistry/v1/current_models", &registry); err != nil {
		return nil, 0, err
	}
	height, err := registry.Height.Int64()
	if err != nil || height < 1 || len(registry.Work) > 0 && registry.Embedder.Model.ID == "" {
		return nil, 0, errors.New("incomplete active model registry")
	}
	var out []candidate
	ids := map[string]bool{}
	for _, row := range registry.Work {
		m := row.Model
		mb, err := m.Memory.Int64()
		if m.ID == "" || ids[m.ID] || err != nil || mb <= 0 || m.Kind == "" {
			return nil, 0, errors.New("invalid or duplicate active model")
		}
		ids[m.ID] = true
		kind := strings.ToLower(strings.TrimPrefix(m.Kind, "MODEL_KIND_"))
		class := fmt.Sprintf("%s-%dmb", kind, mb)
		if mb%1024 == 0 {
			class = fmt.Sprintf("%s-%dgb", kind, mb/1024)
		}
		fee, _ := m.Fee.Int64()
		pin, _ := m.PriceIn.Int64()
		pout, _ := m.PriceOut.Int64()
		out = append(out, candidate{priceIn: pin, priceOut: pout, ID: m.ID, Class: class, Kind: kind, Floor: fee})
	}
	seenKeys := map[string]bool{}
	seenMiners := map[string]bool{}
	for key := ""; ; {
		var page struct {
			Miner      []servedMiner
			Pagination *struct {
				Next string `json:"next_key"`
			}
		}
		q := url.Values{"pagination.limit": {"100"}}
		if key != "" {
			q.Set("pagination.key", key)
		}
		if err := w.getAt(ctx, "/dendra/jobs/v1/miner?"+q.Encode(), height, &page); err != nil {
			return nil, 0, err
		}
		if page.Pagination == nil || page.Miner == nil {
			return nil, 0, errors.New("incomplete miner page")
		}
		for _, miner := range page.Miner {
			if miner.ID == "" || seenMiners[miner.ID] {
				return nil, 0, errors.New("invalid or duplicate miner")
			}
			seenMiners[miner.ID] = true
			served := map[string]bool{}
			for _, s := range miner.Served {
				since, err := s.Since.Int64()
				if err == nil && since >= 0 && since <= height {
					served[s.Model] = true
				}
			}
			if !served[registry.Embedder.Model.ID] {
				continue
			}
			for i := range out {
				if served[out[i].ID] {
					out[i].Miners = append(out[i].Miners, miner.ID)
				}
			}
		}
		key = page.Pagination.Next
		if key == "" {
			break
		}
		if seenKeys[key] {
			return nil, 0, errors.New("repeated miner page")
		}
		seenKeys[key] = true
	}
	for i := range out {
		m := &out[i]
		switch {
		case len(m.Miners) == 0:
			m.Reason = "no serving miner"
		case adapters[m.Kind] == nil:
			m.Reason = "no gateway adapter for this work kind"
		case m.Floor <= 0 || m.Floor > w.cfg.fee:
			m.Reason = "registry floor unavailable or above configured escrow ceiling"
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, height, nil
}

type usage struct {
	Reserved int64 `json:"reserved_udndr"`
	Turns    int   `json:"turns"`
	Refused  int   `json:"refused,omitempty"`
}

const refusalCooldown = time.Minute

// paceWindow is how long a class takes to reach its target of the UTC day. The hours left after it catch up what
// refusals and slow answers delayed.
const paceWindow = 22 * time.Hour

// paced is the part of a class's daily target open at now: two jobs per miner at midnight, then an even flow. A class
// behind it is never held back.
func paced(jobsPerMiner int64, miners int, now time.Time) int64 {
	target := jobsPerMiner * int64(miners)
	now = now.UTC()
	since := now.Sub(now.Truncate(24 * time.Hour))
	return min(target, 2*int64(miners)+target*int64(since/time.Second)/int64(paceWindow/time.Second))
}

type allocation struct {
	Weight   int `json:"weight"`
	Opened   int `json:"opened"`
	Paid     int `json:"paid"`
	InFlight int `json:"in_flight"`
	active   int
	Charged  int64 `json:"charged_udndr"`
}

// choose gives the next available worker to the least served class per online miner.
// A dispatch that could still open a job holds a place under the daily opening limit.
func choose(models []candidate, weights map[string]int, s *state, jobsPerMiner int64, now time.Time) (*candidate, map[string]*allocation) {
	shares := make(map[string]*allocation, len(weights))
	for class, weight := range weights {
		a := &allocation{Weight: weight}
		if s.PaidDay == s.Day {
			a.Paid = s.Paid[class]
		}
		shares[class] = a
	}
	currentClass := make(map[string]string, len(models))
	for _, m := range models {
		currentClass[m.ID] = m.Class
	}
	for id, u := range s.Use {
		class := s.Rotation[id].Class
		if class == "" {
			class = currentClass[id] // Older checkpoints only recorded the model.
		}
		if a := shares[class]; a != nil {
			a.Opened += u.Turns
			a.Charged += u.Reserved
		}
	}
	for _, slot := range s.Slots {
		if slot.Pending == "" || slot.Active == nil {
			continue
		}
		if a := shares[slot.Active.Class]; a != nil {
			a.InFlight++
			a.active++
			if slot.QuotaHeld && admissionDay(slot.Active) == s.Day {
				a.Opened++
			}
		}
	}
	for class, a := range shares {
		a.InFlight += s.detachedLoad[class]
	}
	var best *candidate
	for i := range models {
		m := &models[i]
		a := shares[m.Class]
		if m.Reason != "" || len(m.Miners) == 0 || a == nil ||
			int64(a.Opened) >= 2*jobsPerMiner*int64(a.Weight) {
			continue
		}
		// A slow class must not take the workers of the others, nor a fast one more than its target, spread over the day.
		if a.active >= a.Weight || a.InFlight >= 2*a.Weight || int64(a.Paid+a.InFlight) >= paced(jobsPerMiner, a.Weight, now) {
			continue
		}
		if at := s.Rotation[m.ID].RefusedAt; at != 0 {
			since := now.Sub(time.UnixMilli(at))
			if since >= 0 && since < refusalCooldown {
				continue
			}
		}
		if best != nil {
			b := shares[best.Class]
			lhs, rhs := int64(a.Paid+a.InFlight)*int64(b.Weight), int64(b.Paid+b.InFlight)*int64(a.Weight)
			if lhs > rhs || lhs == rhs && s.Use[m.ID].Turns >= s.Use[best.ID].Turns {
				continue
			}
		}
		best = m
	}
	return best, shares
}
