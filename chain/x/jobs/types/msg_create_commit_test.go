package types_test

import (
	"strings"
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// MsgCreateCommit.ValidateBasic applies the stateless rules of a commit, the key's genre and the result rule by that
// genre (G154), so that CheckTx refuses a commit the handler would refuse, before any mempool relays it. The handler
// keeps them (keeper/msg_server_commit.go::CreateCommit).
func TestMsgCreateCommitValidateBasic(t *testing.T) {
	var _ sdk.HasValidateBasic = (*types.MsgCreateCommit)(nil)
	hash := strings.Repeat("ab", 32)
	for _, c := range []struct {
		name, key, result, want string
	}{
		{"a primary with an embedding hash", "j1__m1", hash, ""},
		{"a primary with a vector", "j1__m1", "1,2,3", "embedding hash"},
		{"a primary with nothing", "j1__m1", "", "embedding hash"},
		{"a retired re-commit", "j1__redo__m1", hash, "retired"},
		{"a redo verdict 0", "j1__redo__verdict__m1", "0", ""},
		{"a redo verdict 1", "j1__redo__verdict__m1", "1", ""},
		{"a redo verdict of another byte", "j1__redo__verdict__m1", "2", "redo verdict"},
		{"an audit verdict", "j1__verdict__m1", "0", ""},
		{"a key of no shape", "nokey", hash, "invalid commit key"},
	} {
		t.Run(c.name, func(t *testing.T) {
			err := (&types.MsgCreateCommit{JobId: c.key, ResultCommit: c.result}).ValidateBasic()
			if c.want == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, sdkerrors.ErrInvalidRequest)
			require.ErrorContains(t, err, c.want)
		})
	}
}
