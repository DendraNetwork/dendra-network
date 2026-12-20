package main

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode"

	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/workloadbudget"
)

// The price of one question, found without a setting. The escrow is the larger of two things the
// network publishes: the registry's price of the model for this question
// (workloadbudget.QuestionFee, the function the gateway's free tier prices with) and the relay's
// price of a signed request, which the relay checks against the escrow before it takes the
// request. Under a chain that does not enforce its model registry there is no model price: the
// user names the fee. The chain pays the whole escrow to the committee whatever the reward argument
// (see the gateway's quickMetered), so the escrow is what the question costs, plus the fees of the
// two transactions.

const (
	maxCostUdndr      = 1 << 62
	udndrPerDNDR      = 1_000_000
	defaultMaxTokens  = 512
	defaultCommitteeK = 3 // the gateway's default (DENDRA_COMMITTEE_K) when the chain is not optimistic
	// settleGasReserve is the gas budgeted for the settlement when the cost is bounded, before the
	// job exists to simulate it on. The gateway's optimistic settlement runs near 120000 gas; the
	// real fee is taken from the simulation at the time.
	settleGasReserve = 300_000
)

// formatDNDR writes an amount of udndr in DNDR, six decimals, trailing zeros dropped.
func formatDNDR(u uint64) string {
	whole, frac := u/udndrPerDNDR, u%udndrPerDNDR
	if frac == 0 {
		return strconv.FormatUint(whole, 10) + " DNDR"
	}
	f := strings.TrimRight(fmt.Sprintf("%06d", frac), "0")
	return strconv.FormatUint(whole, 10) + "." + f + " DNDR"
}

// parseDNDR reads an amount of DNDR: digits, at most six decimals, above zero.
func parseDNDR(s string) (uint64, error) {
	whole, frac, _ := strings.Cut(strings.TrimSpace(s), ".")
	if whole == "" || len(frac) > 6 {
		return 0, fmt.Errorf("%q is not an amount of DNDR with at most six decimals", s)
	}
	for _, part := range []string{whole, frac} {
		for _, c := range part {
			if c < '0' || c > '9' {
				return 0, fmt.Errorf("%q is not an amount of DNDR", s)
			}
		}
	}
	w, err := strconv.ParseUint(whole, 10, 64)
	if err != nil || w > maxCostUdndr/udndrPerDNDR {
		return 0, fmt.Errorf("%q is out of range", s)
	}
	f := uint64(0)
	if frac != "" {
		f, _ = strconv.ParseUint(frac+strings.Repeat("0", 6-len(frac)), 10, 64)
	}
	if w*udndrPerDNDR+f > maxCostUdndr {
		return 0, errors.New("the amount exceeds the device budget cap")
	}
	if w*udndrPerDNDR+f == 0 {
		return 0, errors.New("an amount of zero is not a price")
	}
	return w*udndrPerDNDR + f, nil
}

// quote is what one question costs and where it runs, decided before anything is spent.
type quote struct {
	ChainID     string
	Model       string // "" when the chain does not enforce its registry
	Optimistic  bool
	K           int    // committee members the prompt is sealed to
	InTokens    int64  // estimate: about four characters a token
	OutTokens   int64  // the cap asked of the miner
	Escrow      uint64 // udndr locked at opening, paid whole to the committee at settlement
	RegistryFee uint64
	RelayPrice  uint64
}

// chooseModel picks the model of a question under an enforced registry: the one named, else the
// only one in force. Several in force and none named is a refusal that lists them.
func chooseModel(named string, models []workModel) (workModel, error) {
	if named != "" {
		for _, m := range models {
			if m.ID == named {
				return m, nil
			}
		}
		return workModel{}, fmt.Errorf("the model %q is not a priced text model in force; in force: %s", named, listModels(models))
	}
	switch len(models) {
	case 0:
		return workModel{}, errors.New("the chain lists no priced text model in force")
	case 1:
		return models[0], nil
	}
	return workModel{}, fmt.Errorf("several models are in force, name one with --model: %s", listModels(models))
}

func listModels(models []workModel) string {
	ids := make([]string, 0, len(models))
	for i, m := range models {
		if i == 20 {
			ids = append(ids, "...")
			break
		}
		ids = append(ids, m.ID)
	}
	if len(ids) == 0 {
		return "none"
	}
	return strings.Join(ids, ", ")
}

// priceQuestion is the escrow of a question: the larger of the registry's price and the relay's
// request price, both read, neither guessed. explicit is the fee the user named, used only where
// the chain has no model price; under an enforced registry it may raise the escrow, never lower it.
func priceQuestion(prompt string, outTokens int64, params jobsParams, models []workModel, named string,
	relayPrice int64, netPrice int64, explicit uint64) (*quote, error) {
	if relayPrice <= 0 {
		return nil, errors.New("the relay publishes no request price: it would refuse a signed request, so nothing is escrowed")
	}
	if outTokens <= 0 || outTokens > 1<<20 {
		return nil, errors.New("the output cap must be between 1 and 1048576 tokens")
	}
	q := &quote{OutTokens: outTokens, InTokens: workloadbudget.PromptTokens(prompt), Optimistic: params.Optimistic}
	floor := relayPrice
	if netPrice > floor {
		floor = netPrice
	}
	q.RelayPrice = uint64(floor)
	if params.Enforced {
		m, err := chooseModel(named, models)
		if err != nil {
			return nil, err
		}
		fee, ok := workloadbudget.QuestionFee(q.InTokens, q.OutTokens, m.MinFee, m.PriceIn, m.PriceOut)
		if !ok || fee <= 0 {
			return nil, fmt.Errorf("the registry price of %s cannot be computed for this question", m.ID)
		}
		q.Model, q.RegistryFee = m.ID, uint64(fee)
		q.Escrow = q.RegistryFee
		if q.RelayPrice > q.Escrow {
			q.Escrow = q.RelayPrice
		}
		if explicit > q.Escrow {
			q.Escrow = explicit
		}
		return q, nil
	}
	if named != "" {
		return nil, errors.New("the chain does not enforce a model registry: it refuses a model id, drop --model")
	}
	if explicit == 0 {
		return nil, errors.New("the chain publishes no model price: name the escrow with --fee-dndr")
	}
	q.Escrow = explicit
	if q.RelayPrice > q.Escrow {
		return nil, fmt.Errorf("--fee-dndr is below the relay's request price (%s): the relay would refuse the request", formatDNDR(q.RelayPrice))
	}
	return q, nil
}

// safeText removes what could drive a terminal from text that came off the network: control
// characters other than newline and tab, which includes the escape character. It is applied to every string the
// client prints that a miner, a relay or a node chose.
func safeText(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r == '\n' || r == '\t' || !unicode.IsControl(r) {
			b.WriteRune(r)
		} else {
			b.WriteRune('�')
		}
	}
	return b.String()
}

func clipText(s string, n int) string {
	s = safeText(strings.TrimSpace(s))
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "..."
	}
	return s
}
