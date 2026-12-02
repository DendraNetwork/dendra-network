package keeper_test

import (
	"bytes"
	"math"
	"reflect"
	"strings"
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/keeper"
	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
	mrtypes "github.com/DendraNetwork/dendra-network/chain/x/modelregistry/types"
)

func FuzzUpdateMinerPartial(f *testing.F) {
	f.Add("", "eu")
	f.Add("", "")
	f.Add("0", "eu") // the input the trunk's chain-checks found: an invalid operator is refused
	f.Add(sdk.AccAddress(make([]byte, 20)).String(), "")
	f.Add(sdk.AccAddress(bytes.Repeat([]byte{0x42}, 20)).String(), "eu")
	f.Add(strings.ToUpper(sdk.AccAddress(bytes.Repeat([]byte{0x42}, 20)).String()), "eu")
	f.Fuzz(func(t *testing.T, operator, region string) {
		if len(operator)+len(region) > 4096 {
			t.Skip()
		}
		fixture := initFixture(t)
		m := registeredMiner(t, 0x21, 1000)
		creator, err := fixture.addressCodec.BytesToString(make([]byte, 20))
		require.NoError(t, err)
		m.Creator, m.Operator = creator, creator
		m.MinerId = deriveIDFor(t, fixture, creator)
		m.Region = "original"
		require.NoError(t, fixture.keeper.Miner.Set(fixture.ctx, m.MinerId, m))
		_, err = keeper.NewMsgServerImpl(fixture.keeper).UpdateMiner(fixture.ctx, &types.MsgUpdateMiner{Creator: m.Creator, MinerId: m.MinerId, Operator: operator, Region: region})
		// A non-empty operator must be an account address of this chain in its canonical form
		// (x/jobs/keeper/msg_server_miner.go::canonicalAccount): anything else is refused and the record
		// stays as it was. The oracle is the address codec's round trip, not the handler's own code.
		if operator != "" {
			bz, decErr := fixture.addressCodec.StringToBytes(operator)
			canonical := decErr == nil
			if canonical {
				again, encErr := fixture.addressCodec.BytesToString(bz)
				canonical = encErr == nil && again == operator
			}
			if !canonical {
				require.ErrorIs(t, err, sdkerrors.ErrInvalidAddress, "operator %q", operator)
				got, getErr := fixture.keeper.Miner.Get(fixture.ctx, m.MinerId)
				require.NoError(t, getErr)
				require.Equal(t, m, got, "a refused update leaves the record unchanged")
				return
			}
		}
		require.NoError(t, err)
		got, err := fixture.keeper.Miner.Get(fixture.ctx, m.MinerId)
		require.NoError(t, err)
		// x/jobs/keeper/msg_server_miner.go::UpdateMiner is a partial update.
		if operator == "" {
			require.Equal(t, m.Operator, got.Operator)
		} else {
			require.Equal(t, operator, got.Operator)
		}
		if region == "" {
			require.Equal(t, m.Region, got.Region)
		}
		require.Equal(t, m.Stake, got.Stake)
	})
}

// Every jobs RPC is invoked through the shipped message server, with malformed signers, scalar
// extremes and, so that some messages are accepted, well-formed values of the fixture. The property
// holds on the accepted path: no accepted message moves coins into or out of the jobs module without
// the liability that matches them (accounting_invariant_test.go::jobsSurplus).
//
// Filling every string with one fuzzed text never yields an accepted message: a handler checks its
// signer against the address codec, its miner id against the signer, and so on, and the fuzzer does
// not find a checksummed address that is also a consistent identifier. So `picks` chooses, three bits
// per string field, between the text and a value the fixture knows to be well formed, and its top bit
// starts the case with the signer registered as a miner through the shipped CreateMiner.
func FuzzMessageStatelessChecks(f *testing.F) {
	for _, c := range messageFuzzSeeds() {
		f.Add(c.index, c.text, c.amount, c.picks)
	}
	f.Fuzz(func(t *testing.T, index uint8, text string, amount, picks uint64) {
		if len(text) > 4096 {
			t.Skip()
		}
		runMessageFuzzCase(t, messageFuzzCase{index: index, text: text, amount: amount, picks: picks})
	})
}

// The seeds reach the property. A target whose seeds are all refused before the property checks
// nothing on `go test`, and the fuzzer did not find an accepted message in 60 s either. This counts
// the seeds that reach it, and the seeds that reach it with coins moving, which is the case the
// property is about.
func TestMessageStatelessChecksSeedsReachTheProperty(t *testing.T) {
	accepted, moved := map[string]int{}, map[string]int{}
	for _, c := range messageFuzzSeeds() {
		var out messageFuzzOutcome
		t.Run("", func(t *testing.T) { out = runMessageFuzzCase(t, c) })
		if out.accepted {
			accepted[out.method]++
		}
		if out.moved {
			moved[out.method]++
		}
	}
	t.Logf("accepted per method: %v; with coins moved: %v", accepted, moved)
	require.NotEmpty(t, accepted, "no seed reaches the accounting property")
	// The stake in both directions: escrowed by two handlers, which must write the liability, and
	// released or cut by three, which must move it to the unbonding queue or wherever it goes next
	// rather than drop it while the coins stay in the module.
	for _, name := range []string{"CreateMiner", "AddStake"} {
		require.Positive(t, moved[name], "no seed has %s move coins into the jobs module", name)
	}
	for _, name := range []string{"UnbondStake", "DeleteMiner", "SlashMiner"} {
		require.Positive(t, accepted[name], "no seed has %s accepted", name)
	}
}

const (
	messageFuzzPickBits   = 3
	messageFuzzPickFields = 63 / messageFuzzPickBits // the string fields picks can reach; the rest take the text
	messageFuzzRegistered = uint64(1) << 63          // the signer starts as a registered miner
	messageFuzzModel      = "fuzz-model"
	messageFuzzStake      = 1000 // the stake of the registered signer
)

// The values picks chooses from, by index. Every other index is the fuzzed text.
const (
	pickText = iota
	pickSigner
	pickMinerID
	pickAuthority
	pickModel
	pickEncPubkey
	pickEmpty
)

type messageFuzzCase struct {
	index         uint8
	text          string
	amount, picks uint64
}

type messageFuzzOutcome struct {
	method          string
	accepted, moved bool
}

// messageFuzzSeeds keeps the original seeds, every field "invalid", and adds for each RPC the same
// amounts with the fields a handler checks set to well-formed values, chosen from the field name only:
// the signer, or the authority in place of the signer for the gated handlers, from a fresh state and
// from a registered signer.
func messageFuzzSeeds() []messageFuzzCase {
	server := reflect.TypeOf((*types.MsgServer)(nil)).Elem()
	var seeds []messageFuzzCase
	for i := 0; i < server.NumMethod(); i++ {
		request := server.Method(i).Type.In(1).Elem()
		for _, amount := range []uint64{0, 1, 9999, 10000, 10001, math.MaxUint64} {
			seeds = append(seeds, messageFuzzCase{index: uint8(i), text: "invalid", amount: amount})
			for _, signer := range []uint64{pickSigner, pickAuthority} {
				picks := messageFuzzSeedPicks(request, signer)
				seeds = append(seeds,
					messageFuzzCase{index: uint8(i), text: "invalid", amount: amount, picks: picks},
					messageFuzzCase{index: uint8(i), text: "invalid", amount: amount, picks: picks | messageFuzzRegistered})
			}
		}
	}
	return seeds
}

func messageFuzzSeedPicks(request reflect.Type, signer uint64) uint64 {
	var picks uint64
	for i := 0; i < request.NumField() && i < messageFuzzPickFields; i++ {
		var choice uint64
		switch request.Field(i).Name {
		case "Creator", "Signer":
			choice = signer
		case "Operator", "PayoutAddress", "Client", "Attestor", "Recipient", "Address":
			choice = pickSigner
		case "Authority":
			choice = pickAuthority
		case "MinerId":
			choice = pickMinerID
		case "ModelId":
			choice = pickModel
		case "EncPubkey", "NewEncPubkey":
			choice = pickEncPubkey
		case "VrfPubkey": // optional at registration, and checked when present
			choice = pickEmpty
		}
		picks |= choice << (messageFuzzPickBits * uint(i))
	}
	return picks
}

func runMessageFuzzCase(t *testing.T, c messageFuzzCase) messageFuzzOutcome {
	t.Helper()
	server := reflect.TypeOf((*types.MsgServer)(nil)).Elem()
	fixture := initFixture(t)
	fixture.modelReg.put(testModel(messageFuzzModel, mrtypes.ModelKind_MODEL_KIND_TEXT))
	msgServer := keeper.NewMsgServerImpl(fixture.keeper)
	signer, err := fixture.addressCodec.BytesToString(bytes.Repeat([]byte{0x42}, 20))
	require.NoError(t, err)
	minerID := deriveIDFor(t, fixture, signer)
	if c.picks&messageFuzzRegistered != 0 {
		_, err := msgServer.CreateMiner(fixture.ctx, &types.MsgCreateMiner{
			Creator: signer, Operator: signer, MinerId: minerID, Stake: messageFuzzStake, EncPubkey: testEncPubkey,
		})
		require.NoError(t, err, "the registered starting state is built by the shipped handler")
	}
	values := map[uint64]string{
		pickSigner: signer, pickMinerID: minerID, pickAuthority: fixture.authority,
		pickModel: messageFuzzModel, pickEncPubkey: testEncPubkey, pickEmpty: "",
	}

	method := server.Method(int(c.index) % server.NumMethod())
	request := reflect.New(method.Type.In(1).Elem())
	v := request.Elem()
	for i := 0; i < v.NumField(); i++ {
		switch v.Field(i).Kind() {
		case reflect.String:
			value := c.text
			if i < messageFuzzPickFields {
				if s, ok := values[c.picks>>(messageFuzzPickBits*uint(i))&(1<<messageFuzzPickBits-1)]; ok {
					value = s
				}
			}
			v.Field(i).SetString(value)
		case reflect.Uint64:
			v.Field(i).SetUint(c.amount)
		}
	}

	// Measured after the starting state, so that the case checks only what the fuzzed message does.
	balanceBefore := fixture.bank.mod[types.ModuleName].AmountOf("udndr")
	surplusBefore, err := jobsSurplus(fixture.ctx, fixture.keeper, balanceBefore)
	require.NoError(t, err, "the starting state is backed")

	result := reflect.ValueOf(msgServer).MethodByName(method.Name).Call([]reflect.Value{reflect.ValueOf(fixture.ctx), request})
	out := messageFuzzOutcome{method: method.Name}
	if !result[1].IsNil() {
		return out
	}
	out.accepted = true
	balanceAfter := fixture.bank.mod[types.ModuleName].AmountOf("udndr")
	out.moved = !balanceAfter.Equal(balanceBefore)

	// Every coin the message brought into the jobs module or took out of it is matched by a liability
	// written or released, so the surplus of balance over liabilities does not change: a handler that
	// records a stake or a fee it did not escrow, or pays out what it still records as owed, moves it.
	surplusAfter, err := jobsSurplus(fixture.ctx, fixture.keeper, balanceAfter)
	require.NoError(t, err, "%s accepted, and the jobs module no longer covers its liabilities", method.Name)
	require.True(t, surplusAfter.Equal(surplusBefore),
		"%s accepted: the jobs module balance went from %s to %s udndr and its surplus over liabilities from %s to %s",
		method.Name, balanceBefore, balanceAfter, surplusBefore, surplusAfter)
	// A comparison-only proof field can span the whole uint64 domain.
	_ = sdk.MsgTypeURL(request.Interface().(sdk.Msg))
	return out
}
