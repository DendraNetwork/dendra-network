package app

import (
	"fmt"
	"testing"
	"time"

	abci "github.com/cometbft/cometbft/abci/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	jobstypes "github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// The same transaction in the same state uses the same gas on every node. One operator runs two miners;
// in one block it sends a zero-fee commit for the first (its quota of 1), then a zero-fee transaction
// with a commit for each miner. x/jobs/keeper/free_work.go::FreeWork refuses the exemption of the second
// at a miner over quota, and the transaction still executes in the block (the minimum gas price is a
// CheckTx rule). Its GasUsed is hashed into LastResultsHash, so it must not vary between fresh
// nodes fed the same genesis and the same blocks. Found by the consensus review
// (docs/chantiers/frais-invariants/relecture-consensus.md). The genesis is built once: its keys are random,
// and two genesis would order the two miners differently, which is a different input, not a node that
// disagrees. 64 nodes: Go does not draw a two-key map order evenly, and 16 nodes stayed in one order in
// about one run in eight under the map-order walk (docs/chantiers/frais-invariants/relecture-consensus-2.md).
// The code of the transaction is compared with its gas.
func TestFreeWorkGasUsedSameOnEveryNode(t *testing.T) {
	state, valSet, actors := freeGenesis(t)
	op := actors[2]
	seen := map[string]int{}
	for run := 0; run < 64; run++ {
		c := freeChainFrom(t, state, valSet)
		reg := func(a sanctionActor) sdk.Msg {
			return &jobstypes.MsgCreateMiner{Creator: a.address, Operator: op.address, MinerId: a.id, Stake: 1000, EncPubkey: testEncPubkey}
		}
		rsp, err := c.app.FinalizeBlock(&abci.RequestFinalizeBlock{
			Height: 2, Time: guardStart.Add(time.Second),
			Txs: [][]byte{
				signedTx(t, c, actors[0], actors[0].key, 0, sdk.NewCoins(), reg(actors[0])),
				signedTx(t, c, actors[1], actors[1].key, 0, sdk.NewCoins(), reg(actors[1])),
			},
			NextValidatorsHash: c.valSet.Hash(), ProposerAddress: c.valSet.Proposer.Address,
		})
		require.NoError(t, err)
		for _, r := range rsp.TxResults {
			require.Zero(t, r.Code, r.Log)
		}
		c.commit(t)
		commit := func(miner string) sdk.Msg {
			return &jobstypes.MsgCreateCommit{Creator: op.address, JobId: "job__" + miner, ResultCommit: appEmbeddingHashOf("r"), AnswerHash: appTestAnswerHash}
		}
		rsp, err = c.app.FinalizeBlock(&abci.RequestFinalizeBlock{
			Height: 3, Time: guardStart.Add(2 * time.Second),
			Txs: [][]byte{
				signedTx(t, c, op, op.key, 0, sdk.NewCoins(), commit(actors[0].id)),
				signedTx(t, c, op, op.key, 1, sdk.NewCoins(), commit(actors[0].id), commit(actors[1].id)),
			},
			NextValidatorsHash: c.valSet.Hash(), ProposerAddress: c.valSet.Proposer.Address,
		})
		require.NoError(t, err)
		seen[fmt.Sprintf("code=%d gas=%d", rsp.TxResults[1].Code, rsp.TxResults[1].GasUsed)]++
		c.commit(t)
		require.NoError(t, c.app.Close())
	}
	require.Len(t, seen, 1, "the code and GasUsed of the same transaction in the same state must not vary between nodes: %v", seen)
}
