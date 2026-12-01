package keeper_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"cosmossdk.io/collections"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/keeper"
	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// G98: `MsgRewardTraining` stays registered (removing it would change the message registry and the
// service descriptor the genesis ships with) but it is dormant. No signer, the authority included,
// can credit `training_paid`: nothing on chain proves that training compute happened, so a payout
// recorded from it would be a payment without verification.
func TestRewardTrainingDormantG98(t *testing.T) {
	f := initFixture(t)
	srv := keeper.NewMsgServerImpl(f.keeper)
	rando, err := f.addressCodec.BytesToString([]byte("randomCaller________________"))
	require.NoError(t, err)
	require.NoError(t, gvSetMiner(f, f.ctx, "m0", types.Miner{MinerId: "m0", Operator: rando, Stake: 1000}))

	before, beforeErr := f.keeper.Pools.Get(f.ctx)
	if beforeErr != nil {
		require.ErrorIs(t, beforeErr, collections.ErrNotFound)
	}

	cases := []struct {
		name string
		msg  *types.MsgRewardTraining
	}{
		// The case that used to succeed: authority, existing miner, units in bounds.
		{"authority, valid units", &types.MsgRewardTraining{Creator: f.authority, MinerId: "m0", Units: 100}},
		{"authority, one unit", &types.MsgRewardTraining{Creator: f.authority, MinerId: "m0", Units: 1}},
		{"authority, zero units", &types.MsgRewardTraining{Creator: f.authority, MinerId: "m0", Units: 0}},
		{"authority, old upper bound", &types.MsgRewardTraining{Creator: f.authority, MinerId: "m0", Units: 1_000_000_000_000_000}},
		{"authority, out of bounds", &types.MsgRewardTraining{Creator: f.authority, MinerId: "m0", Units: 1_000_000_000_000_001}},
		{"authority, unknown miner", &types.MsgRewardTraining{Creator: f.authority, MinerId: "nobody", Units: 100}},
		{"non-authority", &types.MsgRewardTraining{Creator: rando, MinerId: "m0", Units: 100}},
		{"invalid creator", &types.MsgRewardTraining{Creator: "not-an-address", MinerId: "m0", Units: 100}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp, err := srv.RewardTraining(f.ctx, tc.msg)
			require.Nil(t, resp)
			require.ErrorIs(t, err, sdkerrors.ErrInvalidRequest)
			require.Contains(t, err.Error(), "dormant")
		})
	}

	after, afterErr := f.keeper.Pools.Get(f.ctx)
	if beforeErr != nil {
		require.ErrorIs(t, afterErr, collections.ErrNotFound, "a refused reward-training must not create the pools")
		return
	}
	require.NoError(t, afterErr)
	require.Equal(t, before, after, "a refused reward-training must leave every pool untouched")
	require.Zero(t, after.TrainingPaid)
}

// G98: the only transaction that credited `Pools.TrainingPaid` was RewardTraining, and nothing reads it
// (the genesis import writes the Pools record as a whole, without naming the field). This walks every
// hand-written Go file of the chain module (tests and generated protobuf code excluded) and fails on any
// mention of the field or its getter, so a payout cannot be wired to it again without this case being
// rewritten on purpose. String literals naming the field (JSON name, reflection lookup) are caught too.
// Out of reach: readers outside chain, and proto reflection by field number.
func TestTrainingPaidHasNoReaderG98(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", "..", ".."))
	require.NoError(t, err)
	_, err = os.Stat(filepath.Join(root, "go.mod"))
	require.NoError(t, err, "the chain module root must hold go.mod: %s", root)

	forbidden := map[string]bool{"TrainingPaid": true, "GetTrainingPaid": true}
	scanned, sawHandler := 0, false
	var hits []string
	fset := token.NewFileSet()
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		name := d.Name()
		if d.IsDir() {
			if path != root && (strings.HasPrefix(name, ".") || name == "vendor" || name == "node_modules") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") ||
			strings.HasSuffix(name, ".pb.go") || strings.HasSuffix(name, ".pb.gw.go") || strings.HasSuffix(name, ".pulsar.go") {
			return nil
		}
		file, perr := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if perr != nil {
			return perr
		}
		scanned++
		rel, _ := filepath.Rel(root, path)
		if filepath.ToSlash(rel) == "x/jobs/keeper/msg_server_reward_training.go" {
			sawHandler = true
		}
		ast.Inspect(file, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.Ident:
				if forbidden[x.Name] {
					hits = append(hits, fset.Position(x.Pos()).String())
				}
			case *ast.BasicLit:
				// The JSON name, and the field name as a string (a reflection lookup), in any case.
				v := strings.ToLower(x.Value)
				if x.Kind == token.STRING && (strings.Contains(v, "training_paid") || strings.Contains(v, "trainingpaid")) {
					hits = append(hits, fset.Position(x.Pos()).String())
				}
			}
			return true
		})
		return nil
	})
	require.NoError(t, err)
	// A walk that read nothing would pass on any tree: the count is printed and bounded below.
	t.Logf("scanned %d hand-written Go files under %s", scanned, root)
	require.Greater(t, scanned, 100, "the walk saw too few files to mean anything")
	require.True(t, sawHandler, "the walk must cover the RewardTraining handler itself")
	require.Empty(t, hits, "Pools.TrainingPaid must have no reader or writer outside tests and generated code")
}
