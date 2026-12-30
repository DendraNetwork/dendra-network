package main

import (
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/identity"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/units"
)

const (
	sweepWallet  = "dendra1pg9q5zs2pg9q5zs2pg9q5zs2pg9q5zs2kcfxne"
	sweepMachine = "dendra1machinekeyofthisminer"
	roleMin      = 10_000 * units.PerDNDR
)

func sweepBase() sweepInput {
	return sweepInput{
		Wallet: sweepWallet, Address: sweepMachine, ID: "m1", AutoStake: true, StakeAuto: true,
		Record:   identity.Registration{State: identity.RegistryPresent, Creator: sweepMachine, Stake: int64(roleMin)},
		Role:     identity.RoleStake{Required: roleMin, RoleMin: roleMin},
		RoleRead: true, BalanceRead: true, Balance: 3 * int64(units.PerDNDR),
	}
}

// R278: what this machine's key holds beyond the stake still missing and the fee reserve goes to the wallet; the sweep
// never takes what the auto-stake still needs, sweeps nothing before the registration, and an unread value is never a
// pass.
func TestSweepPlan(t *testing.T) {
	full := uint64(3*units.PerDNDR - identity.FeeReserve)
	big := int64(50_000 * units.PerDNDR)
	for _, c := range []struct {
		name   string
		edit   func(*sweepInput)
		amount uint64
		code   int
		says   string
	}{
		{"stake at the minimum", func(in *sweepInput) {}, full, exitStopped, units.DNDR(full)},
		{"no wallet", func(in *sweepInput) { in.Wallet = "" }, 0, exitRefused, "names no wallet"},
		{"wallet checksum", func(in *sweepInput) { in.Wallet = sweepWallet[:len(sweepWallet)-1] + "q" }, 0, exitRefused, "is refused"},
		{"wallet is the machine", func(in *sweepInput) { in.Address = sweepWallet }, 0, exitRefused, "own key"},
		{"wallet is the machine, case", func(in *sweepInput) { in.Address = strings.ToUpper(sweepWallet) }, 0, exitRefused, "own key"},
		{"registry unread", func(in *sweepInput) {
			in.Record = identity.Registration{State: identity.RegistryUnread, Why: "timeout"}
		}, 0, exitUnproven, "timeout"},
		{"registry state unknown", func(in *sweepInput) { in.Record.State = "" }, 0, exitUnproven, "could not be read"},
		{"not registered, auto-stake", func(in *sweepInput) { in.Record = identity.Registration{State: identity.RegistryAbsent} }, 0, exitRefused, "not registered yet"},
		{"not registered, no auto-stake", func(in *sweepInput) {
			in.AutoStake = false
			in.Record = identity.Registration{State: identity.RegistryAbsent}
		}, 0, exitRefused, "not registered yet"},
		{"role stake unread", func(in *sweepInput) { in.RoleRead = false }, 0, exitUnproven, "could not be read"},
		{"under the minimum, the surplus", func(in *sweepInput) {
			in.Record.Stake, in.Balance = int64(2_500*units.PerDNDR), big
		}, uint64(big) - 7_500*units.PerDNDR - identity.FeeReserve, exitStopped, "keeping the 7500 DNDR of stake still missing"},
		{"under the minimum, nothing beyond it", func(in *sweepInput) {
			in.Record.Stake, in.Balance = int64(2_500*units.PerDNDR), int64(7_500*units.PerDNDR+identity.FeeReserve)
		}, 0, exitStopped, "nothing to send"},
		{"under the minimum, one udndr beyond it", func(in *sweepInput) {
			in.Record.Stake, in.Balance = int64(2_500*units.PerDNDR), int64(7_500*units.PerDNDR+identity.FeeReserve)+1
		}, 1, exitStopped, "send 0.000001 DNDR"},
		{"one udndr under the minimum", func(in *sweepInput) { in.Record.Stake = int64(roleMin) - 1 }, full - 1, exitStopped, "keeping the 0.000001 DNDR of stake still missing"},
		{"stake zero, 3 DNDR held", func(in *sweepInput) { in.Record.Stake = 0 }, 0, exitStopped, "10000 DNDR of stake still missing"},
		{"stake negative", func(in *sweepInput) { in.Record.Stake = -1 }, 0, exitUnproven, "could not be read"},
		{"stake negative, no auto-stake", func(in *sweepInput) { in.Record.Stake, in.AutoStake = -1, false }, 0, exitUnproven, "could not be read"},
		{"above the minimum", func(in *sweepInput) { in.Record.Stake = int64(roleMin) + 5 }, full, exitStopped, "send "},
		{"stake_max under the minimum, reached", func(in *sweepInput) {
			in.StakeAuto, in.StakeMax = false, 500*units.PerDNDR
			in.Record.Stake = int64(500 * units.PerDNDR)
		}, full, exitStopped, "send "},
		{"stake_max under the minimum, not reached", func(in *sweepInput) {
			in.StakeAuto, in.StakeMax = false, 500*units.PerDNDR
			in.Record.Stake, in.Balance = int64(400*units.PerDNDR), big
		}, uint64(big) - 100*units.PerDNDR - identity.FeeReserve, exitStopped, "the 100 DNDR of stake still missing"},
		{"stake_max above the minimum holds the minimum only", func(in *sweepInput) {
			in.StakeAuto, in.StakeMax = false, 2*roleMin
		}, full, exitStopped, "send "},
		{"stake_max ignored when auto", func(in *sweepInput) {
			in.StakeMax = 500 * units.PerDNDR
			in.Record.Stake, in.Balance = int64(500*units.PerDNDR), big
		}, uint64(big) - 9_500*units.PerDNDR - identity.FeeReserve, exitStopped, "the 9500 DNDR of stake still missing"},
		{"no auto-stake, under the minimum", func(in *sweepInput) {
			in.AutoStake = false
			in.Record.Stake = 0
			in.RoleRead = false
		}, full, exitStopped, "send "},
		{"owner signs, under the minimum", func(in *sweepInput) {
			in.Record.Creator = sweepWallet
			in.Record.Stake = 0
			in.RoleRead = false
		}, full, exitStopped, "send "},
		{"stake missing out of range", func(in *sweepInput) {
			in.Role.RoleMin, in.Record.Stake = math.MaxUint64, 0
		}, 0, exitUnproven, "out of range"},
		{"balance unread", func(in *sweepInput) { in.BalanceRead = false }, 0, exitUnproven, "could not be read"},
		{"balance negative", func(in *sweepInput) { in.Balance = -1 }, 0, exitUnproven, "could not be read"},
		{"balance at the reserve", func(in *sweepInput) { in.Balance = int64(identity.FeeReserve) }, 0, exitStopped, "nothing to send"},
		{"balance one above the reserve", func(in *sweepInput) { in.Balance = int64(identity.FeeReserve) + 1 }, 1, exitStopped, "send 0.000001 DNDR"},
		{"balance zero", func(in *sweepInput) { in.Balance = 0 }, 0, exitStopped, "nothing to send"},
	} {
		t.Run(c.name, func(t *testing.T) {
			in := sweepBase()
			c.edit(&in)
			amount, line, code := sweepPlan(in)
			if amount != c.amount || code != c.code || !strings.Contains(line, c.says) {
				t.Fatalf("sweepPlan = %d, %q, %d; want %d, %q, %d", amount, line, code, c.amount, c.says, c.code)
			}
			if strings.Contains(line, "udndr") {
				t.Fatalf("the plan shows udndr: %q", line)
			}
		})
	}
}

// SendBalance moves funds; the daemon never calls it. Outside the tests, only the sweep verb and its definition
// name it (a call, a method value or a comment alike), only the sweep verb names sweepWith and sweepRun (the daemon
// shares package main and could call them with yes), the only other bank tokens belong to balance queries
// in the registry and the app. No other source names authz or multi-send, and send.go declares one function.
// Reflection and a token built from pieces are not seen.
func TestSendBalanceIsTheSweepsOnly(t *testing.T) {
	var send, bank, verb []string
	err := filepath.WalkDir(".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		s := string(b)
		if strings.Contains(s, "SendBalance") {
			send = append(send, filepath.ToSlash(p))
		}
		balanceQueries := strings.Count(s, `"query", "bank", "balances"`)
		switch filepath.ToSlash(p) {
		case "internal/minerapp/earnings.go":
			balanceQueries += strings.Count(s, `q("bank", "balance", a, "udndr")`)
		case "internal/identity/registry.go":
			balanceQueries += strings.Count(s, `query("query", "bank", "balance", addr, "udndr")`)
		}
		if strings.Count(s, `"bank"`) > balanceQueries || strings.Contains(s, "bank send") ||
			strings.Contains(s, "multi-send") || strings.Contains(s, `"authz"`) {
			bank = append(bank, filepath.ToSlash(p))
		}
		if strings.Contains(s, "sweepWith") || strings.Contains(s, "sweepRun") {
			verb = append(verb, filepath.ToSlash(p))
		}
		if filepath.ToSlash(p) == "internal/chaincli/send.go" {
			if n := strings.Count(s, "\nfunc "); n != 1 {
				t.Errorf("send.go declares %d functions, want SendBalance alone", n)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(send)
	if strings.Join(send, " ") != "internal/chaincli/send.go sweep_cli.go" {
		t.Fatalf("SendBalance named by %q", send)
	}
	if strings.Join(bank, " ") != "internal/chaincli/send.go" {
		t.Fatalf("a bank transfer built by %q", bank)
	}
	if strings.Join(verb, " ") != "sweep_cli.go" {
		t.Fatalf("the sweep's sending path named by %q", verb)
	}
}
