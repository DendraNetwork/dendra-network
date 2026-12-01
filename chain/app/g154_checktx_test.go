package app

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"

	abci "github.com/cometbft/cometbft/abci/types"
	dbm "github.com/cosmos/cosmos-db"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	jobstypes "github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// G154: the plain embedding never reaches a block through an honest mempool. The SDK runs no message handler in
// CheckTx (baseapp.go::runTx), so the result rule of the commit handler alone admitted a primary commit carrying a
// vector to the mempool, which gossiped it, and the block kept its bytes after FinalizeBlock refused it. The same
// stateless rule now runs in MsgCreateCommit.ValidateBasic, which CheckTx and FinalizeBlock both run before the ante
// handler: the vector is refused before any node relays it. A primary commit carrying an embedding hash is admitted.
func TestG154CheckTxRefusesAVectorPrimaryCommit(t *testing.T) {
	state, valSet, actors := freeGenesis(t)
	var genesis map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(state, &genesis))
	codecApp := newGuardApp(t, dbm.NewMemDB())
	var jobs jobstypes.GenesisState
	codecApp.AppCodec().MustUnmarshalJSON(genesis[jobstypes.ModuleName], &jobs)
	jobs.JobMap = append(jobs.JobMap, jobstypes.Job{JobId: "jsec", State: "open", Client: actors[1].address, Fee: 1000})
	genesis[jobstypes.ModuleName] = codecApp.AppCodec().MustMarshalJSON(&jobs)
	codecApp.Close()
	state, err := json.Marshal(genesis)
	require.NoError(t, err)
	c := freeChainFrom(t, state, valSet)

	rsp, err := c.app.FinalizeBlock(&abci.RequestFinalizeBlock{
		Height: 2, Time: guardStart.Add(time.Second),
		Txs:                [][]byte{signedTx(t, c, actors[0], actors[0].key, 0, sdk.NewCoins(), freeRegister(actors[0]))},
		NextValidatorsHash: c.valSet.Hash(), ProposerAddress: c.valSet.Proposer.Address,
	})
	require.NoError(t, err)
	for _, r := range rsp.TxResults {
		require.Zero(t, r.Code, r.Log)
	}
	c.commit(t)

	commit := func(result string) []byte {
		return signedTx(t, c, actors[0], actors[0].key, 1, sdk.NewCoins(), &jobstypes.MsgCreateCommit{
			Creator: actors[0].address, JobId: "jsec__" + actors[0].id,
			PromptCommit: "pc", ResultCommit: result, AnswerHash: appTestAnswerHash, Kind: "infer"})
	}
	vec := "123456,-654321,777777"
	tx := commit(vec)
	require.True(t, bytes.Contains(tx, []byte(vec)), "premise: the tx bytes carry the vector")
	ck := checkTx(t, c, tx)
	require.NotZero(t, ck.Code, "CheckTx refuses the vector commit: no mempool keeps or gossips it")
	require.Contains(t, ck.Log, "embedding hash")

	ok := checkTx(t, c, commit(strings.Repeat("ab", 32)))
	require.Zero(t, ok.Code, "an embedding hash passes CheckTx: %s", ok.Log)
}
