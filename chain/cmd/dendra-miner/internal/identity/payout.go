package identity

import (
	"strings"
	"time"
)

// PayeeLine says in plain words where the chain pays the income of rec (x/jobs/keeper/payee.go::PayeeOf), and
// whether that account is this machine's key (addr): the key a stolen machine, its backup or its passphrase gives
// away. A wallet protects the income only while this machine's key is not the record's Creator: the Creator alone
// changes the payout and deletes the miner, which returns the stake to it (msg_server_miner.go::UpdateMiner,
// ::DeleteMiner), so the line says so when it is.
func PayeeLine(mid string, rec Registration, addr string) string {
	payee := rec.Payee()
	switch {
	case payee == "":
		return "[daemon] " + mid + ": the chain's record names no payee."
	case strings.EqualFold(payee, addr):
		return "[daemon] " + mid + ": the chain pays this miner's income to " + payee + ", this machine's key: whoever takes this machine, its backup or its passphrase file takes the income. Name a wallet (install.sh --wallet dendra1..., the setting wallet) to have it paid elsewhere."
	case strings.EqualFold(rec.Creator, addr):
		return "[daemon] " + mid + ": the chain pays this miner's income to " + payee + ", a key this machine does not hold. But this machine's key created the miner: whoever takes this machine, its backup or its passphrase file can change the payout and delete the miner, whose stake then goes back to this key once unbonded. Owner mode (install.sh --owner) keeps that power off this machine."
	default:
		return "[daemon] " + mid + ": the chain pays this miner's income to " + payee + ", a key this machine does not hold."
	}
}

// AlignPayout writes the wallet into the record when the record holds another payout address (F27): an update-miner that carries --payout-address, the record's own operator and region, and a stake of 0,
// which asks for no bond change (msg_server_miner.go::UpdateMiner). The chain lets only the Creator change the payout,
// so it is sent only when this machine's key is the Creator; otherwise the line names the key that can. An empty
// wallet sends nothing: UpdateMiner keeps a payout that a message leaves empty and cannot clear one. A refusal or an
// unread answer is logged, and the next reading tries again; the payee is logged once per change.
func (r *Registrar) AlignPayout(rec Registration) {
	if rec.State != RegistryPresent {
		return
	}
	if r.Payout == "" || strings.EqualFold(rec.PayoutAddress, r.Payout) {
		r.sayPayee(rec)
		return
	}
	if !strings.EqualFold(rec.Creator, r.Addr) {
		r.sayPayee(rec)
		logf(r.Log, "[daemon] %s: the wallet setting names %s, but the record is the creator %s's: only that key changes the payout (dendrad tx jobs update-miner %s %s %s 0 --payout-address %s --from <that key>).",
			r.ID, r.Payout, rec.Creator, r.ID, rec.Operator, regionOr(rec.Region), r.Payout)
		return
	}
	operator := rec.Operator
	if operator == "" {
		operator = r.Addr
	}
	logf(r.Log, "[daemon] %s: the chain pays %s and the wallet setting names %s: sending update-miner --payout-address %s.", r.ID, rec.Payee(), r.Payout, r.Payout)
	out, err := r.Chain.Tx("update-miner", []string{r.ID, operator, regionOr(rec.Region), "0"}, []string{"--payout-address", r.Payout})
	if err != nil {
		logf(r.Log, "[daemon] %s: the update-miner that writes the wallet was not sent (%v); the chain still pays %s, and the next reading tries again.", r.ID, err, rec.Payee())
		return
	}
	r.Chain.Fate(out)
	r.sleep(2 * time.Second)
	after := Registry(r.Chain, r.ID)
	if after.State == RegistryPresent && strings.EqualFold(after.PayoutAddress, r.Payout) {
		r.sayPayee(after)
		return
	}
	paid := rec.Payee()
	if after.State == RegistryPresent {
		paid = after.Payee()
	}
	logf(r.Log, "[daemon] %s: payout not written -- the chain still pays %s, not the wallet %s (%s); the next reading tries again.", r.ID, paid, r.Payout, FirstLine(out))
}

func (r *Registrar) sayPayee(rec Registration) {
	if p := strings.ToLower(rec.Payee()); p != r.payeeSaid {
		r.payeeSaid = p
		logf(r.Log, "%s", PayeeLine(r.ID, rec, r.Addr))
	}
}

func regionOr(region string) string {
	if region == "" {
		return "eu"
	}
	return region
}
