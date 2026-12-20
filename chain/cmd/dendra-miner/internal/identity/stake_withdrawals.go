package identity

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

const (
	stakeJournal = "stake-withdrawals.json"
	stakeHistory = 32
	// Keep room for the chain's withdrawal queue as well as local history.
	stakeJournalMax = 100 + stakeHistory
	withdrawalGuard = "stake-withdrawal-unconfirmed"
)

type StakeWithdrawal struct {
	Amount    uint64 `json:"amount_udndr"`
	Tx        string `json:"tx"`
	Height    uint64 `json:"height"`
	At        int64  `json:"requested_at"`
	Completes int64  `json:"completes_at"`
}

func ReadStakeWithdrawals(dir string) ([]StakeWithdrawal, error) {
	raw, err := os.ReadFile(filepath.Join(dir, stakeJournal))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var list []StakeWithdrawal
	if json.Unmarshal(raw, &list) != nil || len(list) > stakeJournalMax {
		return nil, errors.New("invalid stake withdrawal journal")
	}
	for _, entry := range list {
		if entry.Amount == 0 || entry.Completes < 0 {
			return nil, errors.New("invalid stake withdrawal entry")
		}
	}
	return list, nil
}

func WriteStakeWithdrawals(dir string, list []StakeWithdrawal) error {
	if n := len(list) - stakeHistory; n > 0 {
		now := list[len(list)-1].At
		kept := make([]StakeWithdrawal, 0, len(list))
		for _, entry := range list[:n] {
			if now <= 0 || entry.Completes == 0 || entry.Completes >= now {
				kept = append(kept, entry)
			}
		}
		list = append(kept, list[n:]...)
	}
	if len(list) > stakeJournalMax {
		return errors.New("stake withdrawal journal is full")
	}
	raw, err := json.Marshal(list)
	if err != nil {
		return err
	}
	return writeStakeFile(dir, stakeJournal, raw)
}

// StakeWithdrawalPending uses block time. A withdrawal without a known release time or an unreadable journal pauses staking.
func StakeWithdrawalPending(dir string, now int64) bool {
	if dir == "" {
		return false
	}
	if _, err := os.Lstat(filepath.Join(dir, withdrawalGuard)); !errors.Is(err, os.ErrNotExist) {
		return true
	}
	list, err := ReadStakeWithdrawals(dir)
	if err != nil {
		return true
	}
	for _, entry := range list {
		if now <= 0 || entry.Completes == 0 || entry.Completes >= now {
			return true
		}
	}
	return false
}

// WithdrawalMarker is the content of the pause an unconfirmed withdrawal leaves: what was asked, the stake read before
// it, when (block time), and the hash of the broadcast once the node returned one. The hash is what lets a later pass
// read the chain and decide.
type WithdrawalMarker struct {
	Amount     uint64 `json:"amount_udndr"`
	Before     uint64 `json:"stake_before_udndr,omitempty"`
	BeforeRead bool   `json:"stake_before_read,omitempty"`
	At         int64  `json:"started_at,omitempty"`
	Tx         string `json:"tx,omitempty"`
}

// BeginStakeWithdrawal leaves a durable pause before broadcast, including if the sender dies before it journals the result.
func BeginStakeWithdrawal(dir string, m WithdrawalMarker) error {
	raw, err := json.Marshal(m)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(dir, withdrawalGuard), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	if _, err = f.Write(raw); err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return syncStakeDir(dir)
}

func EndStakeWithdrawal(dir string) error {
	return os.Remove(filepath.Join(dir, withdrawalGuard))
}

// ReadWithdrawalMarker reads the pause: exists says a marker is there, readable says its content can be trusted (a
// marker of an older kit, or a damaged one, exists and is not readable: only the operator command lifts it).
func ReadWithdrawalMarker(dir string) (m WithdrawalMarker, exists, readable bool) {
	if dir == "" {
		return m, false, false
	}
	raw, err := os.ReadFile(filepath.Join(dir, withdrawalGuard))
	if errors.Is(err, os.ErrNotExist) {
		return m, false, false
	}
	if err != nil {
		return WithdrawalMarker{}, true, false
	}
	if json.Unmarshal(raw, &m) != nil || m.Amount == 0 || (m.Tx != "" && !wire.HashPattern.MatchString(m.Tx)) {
		return WithdrawalMarker{}, true, false
	}
	return m, true, true
}

// RecordStakeWithdrawalTx adds the broadcast hash to the marker, by an atomic replacement.
func RecordStakeWithdrawalTx(dir, tx string) error {
	m, exists, readable := ReadWithdrawalMarker(dir)
	if !exists || !readable || !wire.HashPattern.MatchString(tx) {
		return errors.New("the withdrawal marker cannot take the transaction hash")
	}
	m.Tx = tx
	raw, err := json.Marshal(m)
	if err != nil {
		return err
	}
	return writeStakeFile(dir, withdrawalGuard, raw)
}

// The outcomes of ResolveStakeWithdrawal.
const (
	WithdrawalNone        = "none"         // no marker
	WithdrawalRecorded    = "recorded"     // the chain shows the withdrawal executed: it is in the journal, the marker is lifted
	WithdrawalNotExecuted = "not_executed" // the chain shows the transaction failed: nothing was unbonded, the marker is lifted
	WithdrawalUnproven    = "unproven"     // nothing proved either way: the marker stays
)

// ResolveStakeWithdrawal lifts the marker only on a proof read from the chain: the transaction of the marker, found by
// its hash, executed (it is journaled with the completion time the chain gave, then the marker goes) or failed (the
// marker goes). A marker with no hash, an unreadable marker or journal, a query that fails or an answer that is not well
// formed lifts nothing. The caller holds LockStake.
func ResolveStakeWithdrawal(c *chaincli.Chain, dir string) string {
	m, exists, readable := ReadWithdrawalMarker(dir)
	if !exists {
		return WithdrawalNone
	}
	if !readable || m.Tx == "" || c == nil {
		return WithdrawalUnproven
	}
	r, height, code := readStakeTx(c, m.Tx)
	if r == nil {
		return WithdrawalUnproven
	}
	if code != 0 {
		if EndStakeWithdrawal(dir) != nil {
			return WithdrawalUnproven
		}
		return WithdrawalNotExecuted
	}
	list, err := ReadStakeWithdrawals(dir)
	if err != nil {
		return WithdrawalUnproven
	}
	known := false
	for _, e := range list {
		known = known || strings.EqualFold(e.Tx, m.Tx)
	}
	if !known {
		list = append(list, StakeWithdrawal{Amount: m.Amount, Tx: m.Tx, Height: height, At: m.At, Completes: CompletionTime(r)})
		if WriteStakeWithdrawals(dir, list) != nil {
			return WithdrawalUnproven
		}
	}
	if EndStakeWithdrawal(dir) != nil {
		return WithdrawalUnproven
	}
	return WithdrawalRecorded
}

// readStakeTx returns the result of a transaction recorded in a block.
func readStakeTx(c *chaincli.Chain, hash string) (wire.Object, uint64, uint64) {
	r, err := c.Read("query", "tx", hash, "--output", "json")
	if err != nil || !strings.EqualFold(wire.Text(r["txhash"]), hash) {
		return nil, 0, 0
	}
	height, hok := wire.ZeroUint(r, "height")
	code, cok := wire.ZeroUint(r, "code")
	if !hok || height == 0 || height > 0x7fffffffffffffff || !cok || code > 0xffffffff {
		return nil, 0, 0
	}
	return r, height, code
}

// CompletionTime is the completion_time of the stake_unbonding event of a transaction result
// (x/jobs/keeper/msg_server_stake.go::UnbondStake), or 0 when the result carries none.
func CompletionTime(tx wire.Object) int64 {
	list, _ := tx["events"].([]any)
	for _, e := range list {
		ev := wire.Obj(e)
		if wire.Text(ev["type"]) != "stake_unbonding" {
			continue
		}
		attrs, _ := ev["attributes"].([]any)
		for _, a := range attrs {
			at := wire.Obj(a)
			if wire.Text(at["key"]) == "completion_time" {
				if n, err := strconv.ParseInt(wire.Text(at["value"]), 10, 64); err == nil && n > 0 {
					return n
				}
			}
		}
	}
	return 0
}
