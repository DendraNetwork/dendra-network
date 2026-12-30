package identity

import (
	"strings"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/hostcmd"
)

// PayeeLine names the actual recipient, including the operator when no payout address is set.
func PayeeLine(mid string, rec Registration, addr string) string {
	payee := rec.Payee()
	switch {
	case payee == "":
		return "[daemon] " + mid + ": the chain's record names no payee."
	case strings.EqualFold(payee, addr):
		return "[daemon] " + mid + ": the chain pays this miner's income to " + payee + ", this machine's key: whoever takes this machine, its backup or its passphrase file takes the income. To have it paid elsewhere, name your wallet with " + hostcmd.Option("--wallet", "dendra1...") + ". Put its address there and check the plan, then add --yes."
	case strings.EqualFold(rec.Creator, addr):
		return "[daemon] " + mid + ": the chain pays this miner's income to " + payee + ", a key this machine does not hold. But this machine's key created the miner: whoever takes this machine, its backup or its passphrase file can change the payout and delete the miner, whose stake then goes back to this key once unbonded. The installer's owner mode (--owner-signs) keeps that power off this machine."
	default:
		return "[daemon] " + mid + ": the chain pays this miner's income to " + payee + ", a key this machine does not hold."
	}
}

// AlignPayout updates a registration whose current payee differs from the selected wallet.
func (r *Registrar) AlignPayout(rec Registration) {
	r.alignPayout(rec, r.Payout)
}

func (r *Registrar) alignPayout(rec Registration, payout string) {
	if rec.State != RegistryPresent {
		return
	}
	if payout == "" || strings.EqualFold(rec.PayoutAddress, payout) {
		r.sayPayee(rec)
		return
	}
	if !strings.EqualFold(rec.Creator, r.Addr) {
		r.sayPayee(rec)
		logf(r.Log, "[daemon] %s: the wallet setting names %s, but the record is the creator %s's: only that key changes the payout (dendrad tx jobs update-miner %s %s %s 0 --payout-address %s --from <that key>).",
			r.ID, r.Payout, rec.Creator, r.ID, rec.Operator, Shell([]string{NoRegion}), payout)
		return
	}
	operator := rec.Operator
	if operator == "" {
		operator = r.Addr
	}
	logf(r.Log, "[daemon] %s: the chain pays %s: sending update-miner --payout-address %s.", r.ID, rec.Payee(), payout)
	out, err := r.Chain.Tx("update-miner", []string{r.ID, operator, NoRegion, "0"}, []string{"--payout-address", payout})
	if err != nil {
		logf(r.Log, "[daemon] %s: the update-miner that writes the wallet was not sent (%v); the chain still pays %s, and the next reading tries again.", r.ID, err, rec.Payee())
		return
	}
	r.Chain.Fate(out)
	r.sleep(2 * time.Second)
	after := Registry(r.Chain, r.ID)
	if after.State == RegistryPresent && strings.EqualFold(after.PayoutAddress, payout) {
		r.sayPayee(after)
		return
	}
	paid := rec.Payee()
	if after.State == RegistryPresent {
		paid = after.Payee()
	}
	logf(r.Log, "[daemon] %s: payout not written -- the chain still pays %s, not the requested address %s (%s); the next reading tries again.", r.ID, paid, payout, FirstLine(out))
}

func (r *Registrar) sayPayee(rec Registration) {
	if p := strings.ToLower(rec.Payee()); p != r.payeeSaid {
		r.payeeSaid = p
		logf(r.Log, "%s", PayeeLine(r.ID, rec, r.Addr))
	}
}

// NoRegion leaves the existing region unchanged on update. The CLI still needs the empty argument.
const NoRegion = ""
