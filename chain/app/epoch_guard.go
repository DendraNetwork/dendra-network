package app

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	abci "github.com/cometbft/cometbft/abci/types"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/module"
)

// Consensus epoch guard.
//
// The upgrade module compares binary and state only around a stored plan. With no plan on chain it checks
// nothing, so a node started on this binary over a state of another epoch would apply this epoch's rules to
// it, with no migration run, and leave the network at the first block whose result depends on them.
//
// The state records the consensus version of every module: the InitChainer writes this binary's at genesis.
// This binary's epoch registers no upgrade plan (upgrades.go): a chain reaches it only from a new genesis, so
// a state of this epoch holds exactly this binary's versions. A module of this binary that the state holds at
// another version, below or above, or does not hold, means another epoch's binary wrote the state.
//
// Where it runs. The guard is the first step of the PreBlocker, before the modules' PreBlock. With no plan in
// this binary nothing there writes a version, and on a state of the previous epoch the upgrade module would
// otherwise stop the node first, with a message that does not name the cause: "upgrade handler is missing"
// for the last plan that state applied, or "UPGRADE NEEDED" at the height of a plan still pending. An epoch
// that registers a plan again reads the versions after the modules' PreBlock at that plan's height, where its
// handler writes them; TestEpochGuardBinaryRegistersNoPlan fails until it does.
//
// How the node stops. The PreBlocker returns an error, the form the upgrade module uses for its own halts, and
// FinalizeBlock fails before anything of the block reaches the store. A node at the head then stops its
// consensus and keeps running: its RPC answers and its height no longer moves. A node catching up from its
// peers exits. A restart of either exits at the handshake, on the same block. The sign is the guard's line in
// the log, not the state of the process or of its container. A panic would end the whole process when the
// block runs as an optimistic execution, whose goroutine recovers nothing.
//
// What comes before the refusal. The guard runs at FinalizeBlock: a validator on this binary has already
// proposed, signed and stored the refused block. On a network of one validator that block is final, and the
// binary of that state's epoch must replay it. It can while PrepareProposal and ExtendVote (vote_extensions.go)
// build the same block and extension in both binaries, and this binary's ProcessProposal accepts no block the
// other would reject: a stored block replays through FinalizeBlock alone, and this binary only rejects more
// (a block without the vote-extension envelope above the enable height).
//
// What the guard does not see: a genesis of another epoch started by this binary, whose InitChainer stores
// this binary's versions. The genesis dendra-testnet started from is refused at InitChain
// (refuseEpoch14Genesis), and so is a zero-height export of that chain, which keeps its chain id and genesis
// time, whatever epoch the exported state is at.

// refuseStateFromAnotherEpoch runs first in the PreBlocker, before the modules' PreBlock.
func (app *App) refuseStateFromAnotherEpoch(ctx sdk.Context) error {
	return refuseStoredVersions(ctx, app.UpgradeKeeper.GetModuleVersionMap, app.ModuleManager.GetVersionMap())
}

// refuseStoredVersions reads the stored versions with read, the upgrade keeper's reader, and refuses the block
// when the read fails: a state whose versions are not read is not shown to be at this binary's epoch. It meters
// the read on a gas meter of its own: the block's context then meters exactly what it metered before the guard
// existed.
func refuseStoredVersions(ctx sdk.Context, read func(context.Context) (module.VersionMap, error), binary module.VersionMap) error {
	stored, err := read(ctx.WithGasMeter(storetypes.NewInfiniteGasMeter()))
	if err != nil {
		return fmt.Errorf("consensus epoch guard: reading the stored module versions: %w", err)
	}
	return epochGuard(stored, binary)
}

// epochGuard refuses a state that holds a module of this binary at a version other than this binary's, or
// holds no version for it. A module the state holds and this binary does not run is not read. A binary with
// no module version is refused, since it would compare nothing. The modules are listed in the order of their
// names, so every node writes the same message.
func epochGuard(stored, binary module.VersionMap) error {
	if len(binary) == 0 {
		return errors.New("consensus epoch guard: this binary registers no module version")
	}
	names := make([]string, 0, len(binary))
	for name := range binary {
		names = append(names, name)
	}
	sort.Strings(names)
	var other []string
	first := ""
	for _, name := range names {
		have, ok := stored[name]
		if ok && have == binary[name] {
			continue
		}
		got := "no version"
		if ok {
			got = fmt.Sprintf("version %d", have)
		}
		if first == "" {
			first = name
		}
		other = append(other, fmt.Sprintf("module %s at %s and this binary runs version %d", name, got, binary[name]))
	}
	if first == "" {
		return nil
	}
	return errors.New("consensus epoch guard: the chain state holds " + strings.Join(other, ", ") + "; " +
		"this binary's consensus epoch registers no upgrade plan: a chain reaches it only from a new genesis, and " +
		"this binary applies no block of a state that another epoch's binary wrote. Read the stored version with: " +
		"dendrad query upgrade module-versions " + first + ". A node that has exited answers nothing: add --node and " +
		"the RPC address of a node that runs, such as the network's")
}

// The genesis dendra-testnet started from, at epoch 14, before UpgradeEpoch15: its chain id and genesis time,
// read with curl -s https://testnet-api.dendranetwork.com/genesis.json (the file docker/GENESIS_SHA256 names
// by its SHA-256), fields chain_id and genesis_time.
const epoch14GenesisChainID = "dendra-testnet"

var epoch14GenesisTime = time.Date(2026, time.October, 6, 23, 25, 57, 565805212, time.UTC)

// refuseEpoch14Genesis refuses to start this binary from the genesis dendra-testnet started from. The
// InitChainer would store this binary's versions over that epoch 14 state and the epoch guard would see
// nothing: the node would replay the epoch 14 history under this epoch's rules and stop much later, on an app
// hash the network did not compute, and that message does not name the cause.
//
// It reads the chain id, the genesis time and the initial height, never the state. An export of that chain at a
// height (dendrad export) starts at that height plus one and is not refused. A zero-height export (dendrad export
// --for-zero-height) keeps the chain id and the genesis time of the node's genesis file and writes initial
// height 0, which genesis loading reads as 1: it is refused, whatever epoch the exported state is at, and a
// chain restarted from it takes a new genesis time. The data directory must be empty too: CometBFT keeps the
// first genesis a data directory loaded and reads that one at every start.
func refuseEpoch14Genesis(req *abci.RequestInitChain) error {
	if req.ChainId != epoch14GenesisChainID || !req.Time.Equal(epoch14GenesisTime) || req.InitialHeight > 1 {
		return nil
	}
	return fmt.Errorf("consensus epoch guard: this genesis carries the chain id %s and the genesis time that network started "+
		"from at epoch 14, before the upgrade plan %q, and starts at height 1. It is that genesis, or an export of that chain "+
		"at zero height, which keeps both fields (dendrad export --for-zero-height). This binary's consensus epoch registers "+
		"no upgrade plan and runs no state of that network: a node of that network runs that network's release. A chain "+
		"restarted from a zero-height export takes a new genesis_time and an empty data directory",
		epoch14GenesisChainID, UpgradeEpoch15)
}
