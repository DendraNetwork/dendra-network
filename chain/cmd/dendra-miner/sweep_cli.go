package main

import (
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"strings"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/config"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/identity"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/units"
)

// The `sweep` verb (R278): this machine's key registers the miner and stakes out of its own balance, the chain paying
// it while its stake is under the role's minimum (identity.StakeHold); what it holds beyond the stake still missing
// and the fees goes to the owner's wallet when the owner runs `dendra-miner sweep --yes`. Without --yes it shows the
// transfer and sends nothing. It never takes what the auto-stake still needs: while auto-stake runs and the stake of
// a miner this key created is under StakeHold, the difference stays on the key. The fees of the miner's later
// messages stay on it too (identity.FeeReserve). A miner not registered yet sweeps nothing: its registration carries
// the stake the chain requires out of this balance.
func init() { verbs["sweep"] = sweepCLI }

// sweepInput is what one sweep reads: the settings, this machine's address, the registry record, the stake of the
// role and the balance, each with whether it was read.
type sweepInput struct {
	Wallet, Address, ID   string
	AutoStake, StakeAuto  bool
	Policy                identity.AutoStakePolicy
	StakeMax              uint64
	Record                identity.Registration
	Role                  identity.RoleStake
	RoleRead, BalanceRead bool
	Balance               int64
}

// sweepPlan is the amount to send, the line that says why, and the exit code when nothing is sent: 0 with an amount
// to send, or nothing to send; exitRefused for a setting or a stake that forbids it; exitUnproven for a reading that
// failed (an unread value is never a pass).
func sweepPlan(in sweepInput) (uint64, string, int) {
	if in.Wallet == "" {
		return 0, "the settings file names no wallet (wallet=): there is no owner's wallet to send this machine's balance to", exitRefused
	}
	if why := config.PayoutAddressWhy(in.Wallet); why != "" {
		return 0, "the wallet " + in.Wallet + " of the settings file is refused: " + why, exitRefused
	}
	if strings.EqualFold(in.Wallet, in.Address) {
		return 0, "the wallet of the settings file is this machine's own key: nothing to move", exitRefused
	}
	switch in.Record.State {
	case identity.RegistryPresent:
	case identity.RegistryAbsent:
		return 0, "the miner " + in.ID + " is not registered yet: its registration carries the stake the chain requires out of this machine's balance. Run the sweep once it is registered", exitRefused
	default:
		return 0, "the registry could not be read (" + in.Record.Why + "): nothing was sent", exitUnproven
	}
	if in.Record.Stake < 0 {
		return 0, "the miner's stake could not be read: nothing was sent", exitUnproven
	}
	// keep is the stake the auto-stake still adds out of this balance before the wallet is paid (identity.StakeHold).
	var keep, hold uint64
	policy := in.Policy.Effective(in.AutoStake)
	if policy.Mode != identity.AutoStakeOff && strings.EqualFold(in.Record.Creator, in.Address) {
		if !in.RoleRead {
			return 0, "the stake the chain requires of this role could not be read: nothing was sent", exitUnproven
		}
		hold = policy.Hold(in.Role.RoleMin, in.StakeMax, in.StakeAuto)
		if stake := uint64(in.Record.Stake); stake < hold {
			keep = hold - stake
		}
	}
	if !in.BalanceRead || in.Balance < 0 {
		return 0, "the balance of this machine's key could not be read: nothing was sent", exitUnproven
	}
	if keep > math.MaxUint64-identity.FeeReserve {
		return 0, "the stake still missing is out of range: nothing was sent", exitUnproven
	}
	kept := "the " + units.DNDR(identity.FeeReserve) + " of the fees (this transfer's included)"
	if keep > 0 {
		kept = fmt.Sprintf("the %s of stake still missing (the auto-stake adds it as the chain requires it, up to %s) and %s", units.DNDR(keep), units.DNDR(hold), kept)
	}
	balance := uint64(in.Balance)
	if balance <= keep+identity.FeeReserve {
		return 0, fmt.Sprintf("this machine's key %s holds %s, no more than %s it keeps: nothing to send", in.Address, units.DNDR(balance), kept), exitStopped
	}
	amount := balance - keep - identity.FeeReserve
	return amount, fmt.Sprintf("send %s from this machine's key %s to the wallet %s, keeping %s", units.DNDR(amount), in.Address, in.Wallet, kept), exitStopped
}

func sweepCLI(args []string) int {
	flags := flag.NewFlagSet("dendra-miner sweep", flag.ContinueOnError)
	keydir := flags.String("keydir", identity.DefaultKeyDir, "identity keys directory")
	yes := flags.Bool("yes", false, "send the transfer the plan shows")
	if err := flags.Parse(args); err != nil || flags.NArg() != 0 {
		fmt.Fprintln(os.Stderr, "usage: dendra-miner sweep [--keydir D] [--yes]")
		return exitRefused
	}
	return sweepRun(*keydir, *yes, os.Stdout)
}

func sweepRun(keydir string, yes bool, w io.Writer) int {
	refuse := func(code int, line string) int {
		fmt.Fprintln(os.Stderr, "sweep: "+line)
		return code
	}
	s, err := config.Load(settingsForVerbs)
	if err != nil {
		return refuse(exitRefused, err.Error())
	}
	runner, err := chaincli.NewRunner()
	if err != nil {
		return refuse(exitRefused, err.Error())
	}
	chaincli.Use(runner)
	mid := identity.ResolvedIdentity(keydir)
	if mid == "" {
		return refuse(exitRefused, "no identity is resolved in "+keydir+": the miner has not started on this machine yet")
	}
	kr, err := identity.OpenKeyring(identity.KeyringDirFor(keydir))
	if err != nil {
		return refuse(exitRefused, "keyring: "+err.Error())
	}
	st, addr := kr.ReadKey(mid)
	if st != identity.KeyPresent {
		return refuse(exitRefused, "the key "+mid+" is not readable: "+addr)
	}
	pass := ""
	if kr.Backend == identity.BackendFile {
		pass = kr.Pass
	}
	c := &chaincli.Chain{Node: os.Getenv(config.NodeEnv), ChainID: os.Getenv(config.ChainIDEnv), ID: mid, KeyDir: kr.Dir, Backend: kr.Backend, Pass: pass}
	unlock, err := identity.LockStake(keydir)
	if err != nil {
		return refuse(exitRefused, err.Error())
	}
	defer unlock()
	return sweepWith(c, addr, s, identity.ReadAutoStakePolicy(keydir), yes, w, os.Stderr)
}

// sweepWith is the sweep of the identity c.ID, whose key is addr, on the settings s: the readings, the plan, and with
// yes the transfer. Its refusals go to errw.
func sweepWith(c *chaincli.Chain, addr string, s *config.Settings, policy identity.AutoStakePolicy, yes bool, w, errw io.Writer) int {
	refuse := func(code int, line string) int {
		fmt.Fprintln(errw, "sweep: "+line)
		return code
	}
	in := sweepInput{Wallet: s.Wallet, Address: addr, ID: c.ID, AutoStake: s.AutoStake, Policy: policy, StakeAuto: s.StakeAuto, StakeMax: s.StakeMax}
	in.Record = identity.Registry(c, c.ID)
	if policy.Effective(s.AutoStake).Mode != identity.AutoStakeOff && in.Record.State == identity.RegistryPresent && strings.EqualFold(in.Record.Creator, addr) {
		in.Role, in.RoleRead = identity.ReadRoleStake(c, registrationRole(s), 0)
	}
	in.Balance, in.BalanceRead = identity.Balance(c, addr)
	amount, line, code := sweepPlan(in)
	if amount == 0 {
		if code == exitStopped {
			fmt.Fprintln(w, "sweep: "+line+".")
			return code
		}
		return refuse(code, line)
	}
	if !yes {
		fmt.Fprintln(w, "sweep plan: "+line+".")
		fmt.Fprintln(w, "Nothing was sent. Run it again with --yes to send it.")
		return exitStopped
	}
	out, err := c.SendBalance(addr, s.Wallet, amount)
	if err != nil {
		return refuse(exitFailed, "the transfer was not sent ("+err.Error()+"): "+identity.FirstLine(out))
	}
	height, ok := c.Fate(out)
	if !ok {
		return refuse(exitFailed, "the transfer is not recorded as executed ("+identity.FirstLine(out)+"): read the balance of "+s.Wallet+" before running it again")
	}
	fmt.Fprintf(w, "sweep: sent %s to the wallet %s at height %d.\n", units.DNDR(amount), s.Wallet, height)
	return exitStopped
}
