package identity

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/hostcmd"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

const (
	topUpMarker    = "stake-topup-unconfirmed"
	stakeFloorFile = "stake-add-height"
	addStakeBlocks = 20

	floorWithoutMarker = "No add-stake marker was found, so clear-pause cannot rebuild the floor. " +
		"Stop the miner and any stake commands, and verify on chain that no earlier add can still land. " +
		"Then restore the floor to a verified synchronized height on the same chain that includes all settled adds."
)

// StakeAddition is saved before signing, while the caller holds LockStake.
type StakeAddition struct {
	Amount     uint64  `json:"amount_udndr,omitempty"`
	Sequence   *uint64 `json:"sequence_before,omitempty"`
	Expires    uint64  `json:"timeout_height,omitempty"`
	Tx         string  `json:"tx,omitempty"`
	ObservedAt uint64  `json:"legacy_observed_height,omitempty"`
	unreadable string
}

func BeginStakeAdd(c *chaincli.Chain, dir, addr string, amount uint64) (*StakeAddition, error) {
	if amount == 0 || amount > math.MaxInt64 {
		return nil, errors.New("the add-stake amount is out of range")
	}
	if StakeAddPending(dir) {
		return nil, errors.New("an earlier add-stake is still pending")
	}
	height := stakeAddHeight(c)
	if height == 0 || height > math.MaxInt64-addStakeBlocks {
		return nil, errors.New("the current block height could not be read")
	}
	seq, ok := stakeAddSequence(c, addr, height)
	if !ok {
		return nil, errors.New("the account sequence could not be read")
	}
	a := &StakeAddition{Amount: amount, Sequence: &seq, Expires: height + addStakeBlocks}
	if err := a.save(dir); err != nil {
		return nil, err
	}
	return a, nil
}

type StakeAddResult struct {
	Output   string
	Err      error
	Refused  bool
	Height   uint64
	Executed bool
}

func (a *StakeAddition) Send(c *chaincli.Chain, dir, message string) StakeAddResult {
	if message != addStakeMessage {
		return StakeAddResult{Err: chaincli.ErrMessageRefused, Refused: true}
	}
	args := []string{c.ID, strconv.FormatUint(a.Amount, 10)}
	flags := []string{"--timeout-height", strconv.FormatUint(a.Expires, 10)}
	out, err := c.TxRetry(message, args, flags, func(out string) bool {
		doc, code, ok := chaincli.Transaction(out)
		height, read := wire.ZeroUint(doc, "height")
		// A CheckTx sequence refusal can be retried with the same amount and expiry.
		return ok && read && height == 0 && code == 32 && wire.Text(doc["codespace"]) == "sdk" &&
			!chaincli.InMempoolCache(doc, code)
	})
	doc, code, parsed := chaincli.Transaction(out)
	cached := parsed && chaincli.InMempoolCache(doc, code)
	result := StakeAddResult{Output: out, Err: err}
	result.Refused = errors.Is(err, chaincli.ErrMessageRefused) || (err == nil && parsed && code != 0 && !cached)
	if result.Refused {
		return result
	}
	if parsed && (code == 0 || cached) {
		a.Tx = wire.Text(doc["txhash"])
		_ = a.save(dir)
	}
	result.Height, result.Executed = c.Fate(out)
	return result
}

func (a *StakeAddition) save(dir string) error {
	if dir == "" {
		return nil
	}
	raw, err := json.Marshal(a)
	if err != nil {
		return err
	}
	return writeStakeFile(dir, topUpMarker, raw)
}

// Only a missing file means this installation has no recorded settlement yet.
func stakeAddFloor(dir string) (uint64, error) {
	if dir == "" {
		return 0, nil
	}
	path := filepath.Join(dir, stakeFloorFile)
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	invalid := func(value string) (uint64, error) {
		recovery := floorWithoutMarker
		if StakeAddPending(dir) {
			recovery = "Stop the miner and any stake commands, and keep " + topUpMarker + " in place. " +
				"If the marker proves the most recent settlement, move only the damaged floor aside and run " + hostcmd.Miner("stake clear-pause") + " to rebuild it before restarting. " +
				"Otherwise, restore the floor to a verified height on the same chain that includes all settled adds."
		}
		return 0, fmt.Errorf("%s: %s. Expected a positive block height in decimal digits (at most %d) with an optional trailing newline. %s",
			path, value, int64(math.MaxInt64), recovery)
	}
	if err != nil {
		return invalid(err.Error())
	}
	if !info.Mode().IsRegular() {
		return invalid("found " + info.Mode().String() + " instead of a regular file")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return invalid(err.Error())
	}
	h, err := strconv.ParseUint(strings.TrimSuffix(string(raw), "\n"), 10, 63)
	if err != nil || h == 0 {
		return invalid(stakeFileValue(raw))
	}
	return h, nil
}

func stakeFileValue(raw []byte) string {
	if len(raw) > 64 {
		return fmt.Sprintf("read %q... (%d bytes)", raw[:64], len(raw))
	}
	return fmt.Sprintf("read %q", raw)
}

// RequireStakeAddFloor checks for a floor when clear-pause has no add or withdrawal to settle.
func RequireStakeAddFloor(dir string) error {
	floor, err := stakeAddFloor(dir)
	if err != nil {
		return err
	}
	if floor == 0 {
		return fmt.Errorf("%s is missing. %s", filepath.Join(dir, stakeFloorFile), floorWithoutMarker)
	}
	return nil
}

// EndStakeAdd records the proof height before removing the marker under LockStake.
// A refusal before inclusion has no block and leaves the previous floor in place.
func EndStakeAdd(dir string, height uint64) error {
	if dir == "" {
		return nil
	}
	if height > 0 {
		floor, err := stakeAddFloor(dir)
		if err != nil {
			return err
		}
		if err := writeStakeFile(dir, stakeFloorFile, []byte(strconv.FormatUint(max(height, floor), 10))); err != nil {
			return err
		}
	}
	return os.Remove(filepath.Join(dir, topUpMarker))
}

func StakeAddPending(dir string) bool {
	if dir == "" {
		return false
	}
	_, err := os.Lstat(filepath.Join(dir, topUpMarker))
	return !errors.Is(err, os.ErrNotExist)
}

func readStakeAdd(dir string) *StakeAddition {
	path := filepath.Join(dir, topUpMarker)
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return &StakeAddition{unreadable: err.Error()}
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return &StakeAddition{unreadable: "found a symbolic link instead of a regular file"}
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return &StakeAddition{unreadable: err.Error()}
	}
	if string(raw) == "pending" {
		return &StakeAddition{}
	}
	if wire.HashPattern.Match(raw) {
		return &StakeAddition{Tx: string(raw)}
	}
	var a StakeAddition
	if json.Unmarshal(raw, &a) == nil && a.Sequence != nil &&
		(a.Tx == "" || wire.HashPattern.MatchString(a.Tx)) {
		if a.Amount > 0 && a.Amount <= math.MaxInt64 && a.Expires > addStakeBlocks && a.Expires <= math.MaxInt64 && a.ObservedAt == 0 {
			return &a
		}
		if a.Amount == 0 && a.Expires == 0 && a.ObservedAt > 0 && a.ObservedAt <= math.MaxInt64 {
			return &a
		}
	}
	return &StakeAddition{unreadable: stakeFileValue(raw)}
}

// ResolveStakeAdd settles an earlier add while the caller holds LockStake. A nonzero height is the block
// at which the chain proved the add can no longer land. Pending also covers an unreadable marker.
func ResolveStakeAdd(c *chaincli.Chain, dir, addr string) (uint64, bool) {
	if dir == "" {
		return 0, false
	}
	return readStakeAdd(dir).resolve(c, dir, addr)
}

// StakeAddPauseReason explains a pause that ResolveStakeAdd could not lift.
func StakeAddPauseReason(c *chaincli.Chain, dir string) string {
	return readStakeAdd(dir).pauseReason(c, dir)
}

func (a *StakeAddition) pauseReason(c *chaincli.Chain, dir string) string {
	if _, err := stakeAddFloor(dir); err != nil {
		return err.Error()
	}
	if a != nil && a.unreadable != "" {
		return fmt.Sprintf("The add-stake marker %q could not be read as a valid stake record (%s). A readable record is needed to check the earlier add. "+
			"Stop the miner and any stake commands. Wait until the chain passes the signed timeout height. "+
			"If the sender used this kit's timeout and the signed height is lost, wait for more than %d blocks from the synchronized height observed after stopping all senders. "+
			"For a legacy or unknown sender, verify inclusion or that the signing sequence was consumed. "+
			"Once this is confirmed on chain, record the proof height in %s first, preserving any higher floor. Only then move this file aside and restart the miner.",
			filepath.Join(dir, topUpMarker), a.unreadable, addStakeBlocks, filepath.Join(dir, stakeFloorFile))
	}
	heights := fmt.Sprintf("The node reports block %s. ", stakeStatusValue(c.Status()["latest_block_height"]))
	if a != nil && a.Expires > 0 {
		heights += fmt.Sprintf("The signed timeout height is %d. ", a.Expires)
	}
	if a != nil && a.ObservedAt > 0 {
		heights += fmt.Sprintf("The legacy sequence was observed at block %d. ", a.ObservedAt)
	}
	return "The earlier add-stake is still pending. " + heights +
		"Clearing its marker requires a confirmed result, proof of expiry, or a confirmed sequence advance for a legacy add. " +
		"Run " + hostcmd.Miner("stake clear-pause") + " to check the chain again before retrying. " +
		"If the check succeeds but the marker remains, check that the stake directory is writable."
}

// RegistryAfterStakeAdd reads the latest stake from a state that includes the settlement block.
func RegistryAfterStakeAdd(c *chaincli.Chain, id, dir string, settledAt uint64) Registration {
	floor, err := stakeAddFloor(dir)
	if err != nil {
		return Registration{State: RegistryUnread, Why: err.Error()}
	}
	status := c.Status()
	height, synced := stakeAddTip(status)
	if synced {
		rec := RegistryAt(c, id, max(height, settledAt, floor))
		// The registry backend may already serve the settlement block while status lags.
		if rec.State == RegistryPresent || height >= floor {
			return rec
		}
	}
	if height > 0 && height < floor {
		return Registration{State: RegistryUnread, Why: fmt.Sprintf("%s records block %d. The node reports block %d. "+
			"If the floor is correct, keep it and wait for a synchronized node on the same chain to serve block %d. "+
			"If it came from another chain, check which chain this miner should use and select a node on that chain. "+
			"If the floor was mistyped or needs to be restored for the configured chain %q, stop the miner and any stake commands. "+
			"Keep any add-stake marker in place and verify that no earlier add can still land on that chain. "+
			"Then restore it to a verified height on that chain that includes all settled adds.",
			filepath.Join(dir, stakeFloorFile), floor, height, floor, c.ChainID)}
	}
	return Registration{State: RegistryUnread, Why: fmt.Sprintf("The node reports latest_block_height=%s and catching_up=%s. "+
		"Expected a block height from 1 to %d and catching_up=false. "+
		"Wait for the node to finish syncing or use a synchronized node on the same chain.",
		stakeStatusValue(status["latest_block_height"]), stakeStatusValue(status["catching_up"]), int64(math.MaxInt64))}
}

func stakeStatusValue(value any) string {
	if value == nil {
		return "?"
	}
	return fmt.Sprint(value)
}

func (a *StakeAddition) resolve(c *chaincli.Chain, dir, addr string) (uint64, bool) {
	if a == nil {
		return 0, false
	}
	if a.unreadable != "" {
		return 0, true
	}
	if a.Tx != "" {
		if _, height, _ := readStakeTx(c, a.Tx); height > 0 {
			return height, EndStakeAdd(dir, height) != nil
		}
	}
	height := stakeAddHeight(c)
	if height <= max(a.Expires, a.ObservedAt) {
		return 0, true
	}
	seq, ok := stakeAddSequence(c, addr, height)
	if !ok {
		return 0, true
	}
	if a.Sequence == nil {
		// The older sender has stopped signing under this lock. Its sequence could be at most
		// the committed sequence now. Save that bound before waiting for a later transaction.
		a.Sequence = &seq
		a.ObservedAt = height
		_ = a.save(dir)
		return 0, true
	}
	if seq < *a.Sequence || (a.ObservedAt != 0 && seq == *a.Sequence) {
		return 0, true
	}
	// An older add is invalid after its sequence is consumed. For new markers, the signed
	// timeout also covers a sequence the signer may have fetched after the initial reading.
	return height, EndStakeAdd(dir, height) != nil
}

func stakeAddHeight(c *chaincli.Chain) uint64 {
	height, synced := stakeAddTip(c.Status())
	if !synced {
		return 0
	}
	return height
}

func stakeAddTip(status wire.Object) (uint64, bool) {
	catchingUp, syncRead := status["catching_up"].(bool)
	height, ok := wire.UintValue(status["latest_block_height"])
	if !ok || height == 0 || height > math.MaxInt64 {
		return 0, false
	}
	return height, syncRead && !catchingUp
}

func stakeAddSequence(c *chaincli.Chain, addr string, height uint64) (uint64, bool) {
	d, err := c.Read("query", "auth", "account", "--output", "json", "--height", strconv.FormatUint(height, 10), "--", addr)
	if err != nil {
		return 0, false
	}
	a := wire.Obj(d["account"])
	accountType := wire.Text(a["type"])
	if value := wire.Obj(a["value"]); value != nil {
		a = value
	}
	if !strings.EqualFold(wire.Text(a["address"]), addr) || addr == "" {
		return 0, false
	}
	if accountType == "/cosmos.auth.v1beta1.BaseAccount" {
		// The SDK's Amino form omits zero fields in a known account record.
		return wire.ZeroUint(a, "sequence")
	}
	return wire.UintValue(a["sequence"])
}
