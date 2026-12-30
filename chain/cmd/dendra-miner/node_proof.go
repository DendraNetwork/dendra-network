package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"time"

	cjson "github.com/cometbft/cometbft/libs/json"
	"github.com/cometbft/cometbft/light"
	cmtstate "github.com/cometbft/cometbft/proto/tendermint/state"
	core "github.com/cometbft/cometbft/rpc/core/types"
	sm "github.com/cometbft/cometbft/state"
	"github.com/cometbft/cometbft/types"
	"github.com/cometbft/cometbft/version"
)

// A trust point must expire before validators can withdraw the stake backing its history.
const maxCheckpointLife = 13 * 24 * time.Hour

type headerProof struct {
	server, chain string
	get           func(string, int64) ([]byte, error)
	budget        int
	now           time.Time
	life          time.Duration
}

func (v *headerProof) rpc(path string, result any) error {
	if v.budget <= 0 {
		return fmt.Errorf("proof exceeds 64 requests")
	}
	v.budget--
	b, err := v.get(v.server+path, trustStatusBound)
	if err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	var envelope struct {
		Result json.RawMessage
		Error  json.RawMessage
	}
	if err = json.Unmarshal(b, &envelope); err != nil || len(envelope.Result) == 0 || len(envelope.Error) > 0 {
		return fmt.Errorf("%s returned no successful RPC result", path)
	}
	if err := cjson.Unmarshal(envelope.Result, result); err != nil {
		return err
	}
	// A missing priority or consensus field can decode as a valid zero.
	switch result.(type) {
	case *core.ResultConsensusParams, *core.ResultValidators:
		encoded, err := cjson.Marshal(result)
		var raw, full any
		if err != nil || json.Unmarshal(envelope.Result, &raw) != nil || json.Unmarshal(encoded, &full) != nil || !reflect.DeepEqual(raw, full) {
			return fmt.Errorf("%s returned incomplete or unexpected fields, expected the full Comet response", path)
		}
	}
	return nil
}

// A malformed public key can panic in Comet while either side builds
// a validator set. Report a failed read before opening a store.
func catchCometError(err *error) {
	if recover() != nil {
		*err = fmt.Errorf("invalid Comet data, expected a signed header and validator set")
	}
}

func (v *headerProof) block(height int64) (block *types.LightBlock, err error) {
	defer catchCometError(&err)
	var response core.ResultCommit
	if err := v.rpc(fmt.Sprintf("/commit?height=%d", height), &response); err != nil {
		return nil, err
	}
	if err := response.ValidateBasic(v.chain); err != nil {
		return nil, err
	}
	if response.Height != height {
		return nil, fmt.Errorf("read header %d, expected %d", response.Height, height)
	}
	var vals []*types.Validator
	for page := 1; ; page++ {
		var r core.ResultValidators
		if err := v.rpc(fmt.Sprintf("/validators?height=%d&per_page=100&page=%d", height, page), &r); err != nil {
			return nil, err
		}
		if r.BlockHeight != height || r.Count != len(r.Validators) || r.Count <= 0 || r.Count > 100 || r.Total < len(vals)+r.Count || r.Total > 10000 {
			return nil, fmt.Errorf("read %d validators of %d at %d, expected a complete page for %d", len(r.Validators), r.Total, r.BlockHeight, height)
		}
		vals = append(vals, r.Validators...)
		if len(vals) == r.Total {
			break
		}
	}
	set, err := types.ValidatorSetFromExistingValidators(vals)
	if err != nil {
		return nil, err
	}
	b := &types.LightBlock{SignedHeader: &response.SignedHeader, ValidatorSet: set}
	if err = b.ValidateBasic(v.chain); err != nil {
		return nil, err
	}
	return b, nil
}

func (v *headerProof) advance(from, to *types.LightBlock) error {
	if to.Height == from.Height+1 && !to.LastBlockID.Equals(from.Commit.BlockID) {
		return fmt.Errorf("header %d does not follow block %d", to.Height, from.Height)
	}
	err := light.Verify(from.SignedHeader, from.ValidatorSet, to.SignedHeader, to.ValidatorSet, v.life, v.now, 0, light.DefaultTrustLevel)
	var changed light.ErrNewValSetCantBeTrusted
	if !errors.As(err, &changed) || to.Height <= from.Height+1 {
		return err
	}
	mid, err := v.block(from.Height + (to.Height-from.Height)/2)
	if err != nil {
		return err
	}
	if err = v.advance(from, mid); err != nil {
		return err
	}
	return v.advance(mid, to)
}

func (v *headerProof) verify(p releasePoint) (state sm.State, commit *types.Commit, expiry time.Time, err error) {
	defer catchCometError(&err)
	root, err := v.block(p.Height)
	if err != nil {
		return state, nil, expiry, err
	}
	expiry = root.Time.Add(v.life)
	if got := fmt.Sprintf("%X", []byte(root.Hash())); got != p.Hash {
		return state, nil, expiry, fmt.Errorf("block %d has hash %s, expected %s", p.Height, got, p.Hash)
	}
	if root.Time.After(v.now) || !v.now.Before(expiry) {
		return state, nil, expiry, fmt.Errorf("checkpoint age %s, expected 0 to less than %s. The point ends at %s (%.2f days remaining). Use a fresh point", v.now.Sub(root.Time), v.life, expiry.UTC().Format(time.RFC3339), expiry.Sub(v.now).Hours()/24)
	}
	if err = root.ValidatorSet.VerifyCommit(v.chain, root.Commit.BlockID, root.Height, root.Commit); err != nil {
		return state, nil, expiry, err
	}
	last := root
	for h := p.Snapshot; h <= p.Snapshot+2; h++ {
		if h != root.Height {
			next, e := v.block(h)
			if e != nil {
				return state, nil, expiry, e
			}
			if e = v.advance(last, next); e != nil {
				return state, nil, expiry, e
			}
			last = next
		}
		// The validator hash covers voting power and keys, excluding proposer priorities.
		if got, want := fmt.Sprintf("%X", last.ValidatorSet.ProposerPriorityHash()), p.Priorities[h-p.Snapshot]; got != want {
			return state, nil, expiry, fmt.Errorf("block %d proposer priorities have hash %s, expected %s", h, got, want)
		}
		// Match CometBFT's StateProvider.State. Validator changes take effect two blocks later.
		switch h - p.Snapshot {
		case 0:
			commit = last.Commit
			state = sm.State{ChainID: v.chain, InitialHeight: 1, LastBlockHeight: h, LastBlockID: commit.BlockID, LastBlockTime: last.Time, LastValidators: last.ValidatorSet}
		case 1:
			if len(last.AppHash) != 32 || !bytes.Equal(last.ConsensusHash, p.Params.Hash()) {
				return state, nil, expiry, fmt.Errorf("block %d has app hash %X and consensus hash %X, expected a 32-byte root and %X", h, last.AppHash, last.ConsensusHash, p.Params.Hash())
			}
			state.AppHash, state.LastResultsHash = last.AppHash, last.LastResultsHash
			state.Version = cmtstate.Version{Consensus: last.Version, Software: version.TMCoreSemVer}
			state.Validators, state.ConsensusParams, state.LastHeightConsensusParamsChanged = last.ValidatorSet, p.Params, h
		case 2:
			state.NextValidators, state.LastHeightValidatorsChanged = last.ValidatorSet, h
		}
	}
	return state, commit, expiry, nil
}
