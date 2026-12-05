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
)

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
	// Openings refused (by the gateway before broadcast, or failed or expired on chain, gas paid or not): not
	// questions, but attempts, so a model refused at every opening still
	// takes its turn in the rotation instead of staying a new class that wins every draw.
	Refused int `json:"refused,omitempty"`
}

func (u usage) attempts() int { return u.Turns + u.Refused }

type allocation struct {
	Limit   int64 `json:"limit_udndr"`
	Weight  int   `json:"weight"`
	Turns   int   `json:"attempts"`
	Charged int64 `json:"charged_udndr"`
}

// Reserve one affordable job per class first. Split the rest by distinct serving
// miners with weights capped at four. Within a class, visit its least tried model.
func choose(models []candidate, used map[string]usage, budget, gas int64, day string) (*candidate, map[string]*allocation) {
	shares := map[string]*allocation{}
	members := map[string]map[string]bool{}
	for _, m := range models {
		if m.Reason != "" || m.Fee > budget-gas {
			continue
		}
		a := shares[m.Class]
		if a == nil {
			a = &allocation{}
			shares[m.Class] = a
			members[m.Class] = map[string]bool{}
		}
		if a.Limit == 0 || m.Fee+gas < a.Limit {
			a.Limit = m.Fee + gas
		}
		for _, id := range m.Miners {
			members[m.Class][id] = true
		}
	}
	left := budget
	classes := make([]string, 0, len(shares))
	for class := range shares {
		classes = append(classes, class)
	}
	sort.Strings(classes)
	date, _ := time.Parse(time.DateOnly, day)
	weights := 0
	for i := range classes {
		class := classes[(i+date.YearDay())%len(classes)]
		a := shares[class]
		if a.Limit > left {
			a.Limit = 0
			continue
		}
		left -= a.Limit
		a.Weight = min(4, len(members[class]))
		weights += a.Weight
	}
	for _, a := range shares {
		if a.Weight == 0 {
			continue
		}
		n := new(big.Int).Mul(big.NewInt(left), big.NewInt(int64(a.Weight)))
		a.Limit += n.Quo(n, big.NewInt(int64(weights))).Int64()
	}
	for _, m := range models {
		if a := shares[m.Class]; a != nil {
			a.Turns += used[m.ID].attempts()
			a.Charged += used[m.ID].Reserved
		}
	}
	var best *candidate
	for i := range models {
		m := &models[i]
		a := shares[m.Class]
		if a == nil || m.Reason != "" || a.Charged > a.Limit || m.Fee+gas > a.Limit-a.Charged {
			continue
		}
		if best != nil {
			b := shares[best.Class]
			// Give a new class its first turn, then rotate in proportion to the bounded weights.
			if a.Turns != 0 && b.Turns == 0 {
				continue
			}
			if (a.Turns == 0) == (b.Turns == 0) {
				// Use reserved amounts for budget limits and attempt counts to rotate past refusals.
				lhs, rhs := a.Turns*b.Weight, b.Turns*a.Weight
				if lhs > rhs || lhs == rhs && used[m.ID].attempts() >= used[best.ID].attempts() {
					continue
				}
			}
		}
		best = m
	}
	return best, shares
}
