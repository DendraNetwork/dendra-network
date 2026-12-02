package app

import (
	"errors"
	"fmt"
	"os"

	"cosmossdk.io/log/v2"
	abci "github.com/cometbft/cometbft/abci/types"
	cmttypes "github.com/cometbft/cometbft/types"
	dbm "github.com/cosmos/cosmos-db"
	"github.com/cosmos/cosmos-sdk/baseapp"
	"github.com/cosmos/cosmos-sdk/client/flags"
	genutiltypes "github.com/cosmos/cosmos-sdk/x/genutil/types"
)

// MainnetInitChainResult is what InitChain of this binary makes of a genesis file: the app hash after the first
// block and the number of validators the gentxs made.
type MainnetInitChainResult struct {
	AppHash    []byte
	Validators int
}

type mainnetAppOptions map[string]any

func (o mainnetAppOptions) Get(key string) any { return o[key] }

// InitChainMainnetGenesis runs InitChain of this binary over the genesis, on a throwaway in-memory store. It is
// the part of the check a file comparison cannot make: each gentx delivered with its signature (for the chain
// id of the file), its fee and its bond against the pocket balances, and every module's InitGenesis, the
// emission reserve backing included. Two runs over the same file give the same app hash.
func InitChainMainnetGenesis(gen *genutiltypes.AppGenesis) (res MainnetInitChainResult, err error) {
	if gen.Consensus == nil || gen.Consensus.Params == nil {
		return res, errors.New("the genesis carries no consensus parameters")
	}
	home, err := os.MkdirTemp("", "dendra-mainnet-initchain-")
	if err != nil {
		return res, err
	}
	defer os.RemoveAll(home)
	defer func() {
		// InitChain panics on a gentx it cannot deliver; the panic is the refusal.
		if r := recover(); r != nil {
			err = fmt.Errorf("InitChain refused the genesis: %v", r)
		}
	}()
	a := New(log.NewNopLogger(), dbm.NewMemDB(), true, mainnetAppOptions{flags.FlagHome: home}, baseapp.SetChainID(gen.ChainID))
	params := gen.Consensus.Params.ToProto()
	rsp, err := a.InitChain(&abci.RequestInitChain{
		ChainId:         gen.ChainID,
		Time:            gen.GenesisTime,
		InitialHeight:   gen.InitialHeight,
		ConsensusParams: &params,
		AppStateBytes:   gen.AppState,
	})
	if err != nil {
		return res, fmt.Errorf("InitChain refused the genesis: %w", err)
	}
	if len(rsp.Validators) == 0 {
		return res, errors.New("InitChain made no validator")
	}
	// InitChain answers the hash of the last commit, which no genesis has yet. The first block, finalized over
	// the genesis state, gives the app hash that depends on that state.
	vals, err := cmttypes.PB2TM.ValidatorUpdates(rsp.Validators)
	if err != nil {
		return res, err
	}
	valSet := cmttypes.NewValidatorSet(vals)
	fin, err := a.FinalizeBlock(&abci.RequestFinalizeBlock{
		Height:             gen.InitialHeight,
		Time:               gen.GenesisTime,
		NextValidatorsHash: valSet.Hash(),
		ProposerAddress:    valSet.Proposer.Address,
	})
	if err != nil {
		return res, fmt.Errorf("the first block over the genesis failed: %w", err)
	}
	return MainnetInitChainResult{AppHash: fin.AppHash, Validators: len(vals)}, nil
}
