package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"cosmossdk.io/collections"
	collcodec "cosmossdk.io/collections/codec"
	sdkmath "cosmossdk.io/math"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	"google.golang.org/protobuf/encoding/protowire"

	emissiontypes "github.com/DendraNetwork/dendra-network/chain/x/emission/types"
	jobstypes "github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// What the service reads of the chain. No gRPC query serves the units, the weights, the last period or the trap
// roots, so they are read from the x/jobs store itself, through the collections codecs of x/jobs/keeper/keeper.go
// and the prefixes of x/jobs/types/keys.go. A point read ("/store/jobs/key") is made at the pass height. A prefix
// read ("/store/jobs/subspace") always walks the latest committed state, whatever height it is asked
// (cosmos-sdk/store/v2/iavl/store.go::Query iterates the working tree), so the pass reads the application height
// again after its prefix reads and starts over when it moved.

const (
	jobsKeyPath      = "/store/jobs/key"
	jobsSubspacePath = "/store/jobs/subspace"
	denom            = "udndr"
)

type reader struct{ n node }

// kvPair is one entry of a prefix read: the full store key, prefix included, and its value.
type kvPair struct{ key, value []byte }

// decodePairs reads the kv.Pairs message a prefix read answers: field 1 repeated, each {1: key, 2: value}.
func decodePairs(b []byte) ([]kvPair, error) {
	var out []kvPair
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 || num != 1 || typ != protowire.BytesType {
			return nil, errors.New("pairs unreadable")
		}
		b = b[n:]
		msg, n := protowire.ConsumeBytes(b)
		if n < 0 {
			return nil, errors.New("pairs unreadable")
		}
		b = b[n:]
		var p kvPair
		for len(msg) > 0 {
			fnum, ftyp, m := protowire.ConsumeTag(msg)
			if m < 0 || ftyp != protowire.BytesType {
				return nil, errors.New("pair unreadable")
			}
			msg = msg[m:]
			v, m := protowire.ConsumeBytes(msg)
			if m < 0 {
				return nil, errors.New("pair unreadable")
			}
			msg = msg[m:]
			switch fnum {
			case 1:
				p.key = append([]byte(nil), v...)
			case 2:
				p.value = append([]byte(nil), v...)
			default:
				return nil, errors.New("pair unreadable")
			}
		}
		out = append(out, p)
	}
	return out, nil
}

// subspace reads every entry under prefix, each key checked to carry it.
func (r reader) subspace(ctx context.Context, prefix []byte) ([]kvPair, error) {
	v, err := r.n.Query(ctx, jobsSubspacePath, prefix, 0)
	if err != nil {
		return nil, err
	}
	pairs, err := decodePairs(v)
	if err != nil {
		return nil, err
	}
	for _, p := range pairs {
		if !bytes.HasPrefix(p.key, prefix) {
			return nil, errors.New("a prefix read answered a key outside its prefix")
		}
	}
	return pairs, nil
}

// decodeKey decodes the part of a store key after prefix with kc, and refuses trailing bytes.
func decodeKey[K any](kc collcodec.KeyCodec[K], key, prefix []byte) (K, error) {
	var zero K
	if !bytes.HasPrefix(key, prefix) {
		return zero, errors.New("key outside its prefix")
	}
	rest := key[len(prefix):]
	n, k, err := kc.Decode(rest)
	if err != nil || n != len(rest) {
		return zero, errors.New("key unreadable")
	}
	return k, nil
}

func encodeKey[K any](kc collcodec.KeyCodec[K], prefix []byte, k K) ([]byte, error) {
	return collections.EncodeKeyWithPrefix(prefix, kc, k)
}

// grpc runs a gRPC query through ABCI at height: the request and the answer are the chain's own protobuf types.
func (r reader) grpc(ctx context.Context, path string, req interface{ Marshal() ([]byte, error) }, height int64, resp interface{ Unmarshal([]byte) error }) error {
	data, err := req.Marshal()
	if err != nil {
		return err
	}
	v, err := r.n.Query(ctx, path, data, height)
	if err != nil {
		return err
	}
	if resp.Unmarshal(v) != nil {
		return fmt.Errorf("query %s unreadable", path)
	}
	return nil
}

func (r reader) jobsParams(ctx context.Context, h int64) (jobstypes.Params, error) {
	var resp jobstypes.QueryParamsResponse
	if err := r.grpc(ctx, "/dendra.jobs.v1.Query/Params", &jobstypes.QueryParamsRequest{}, h, &resp); err != nil {
		return jobstypes.Params{}, err
	}
	return resp.Params, nil
}

func (r reader) emissionParams(ctx context.Context, h int64) (emissiontypes.Params, error) {
	var resp emissiontypes.QueryParamsResponse
	if err := r.grpc(ctx, "/dendra.emission.v1.Query/Params", &emissiontypes.QueryParamsRequest{}, h, &resp); err != nil {
		return emissiontypes.Params{}, err
	}
	return resp.Params, nil
}

// point reads one store key at height: nil when absent.
func (r reader) point(ctx context.Context, key []byte, h int64) ([]byte, error) {
	if h <= 0 {
		return nil, errors.New("a point read needs a height")
	}
	return r.n.Query(ctx, jobsKeyPath, key, h)
}

// lastPeriod is JudgeWeightsPeriod at height: 0 when no list was ever posted (the Item is absent).
func (r reader) lastPeriod(ctx context.Context, h int64) (uint64, error) {
	v, err := r.point(ctx, jobstypes.JudgeWeightsPeriodKey, h)
	if err != nil {
		return 0, err
	}
	if v == nil {
		return 0, nil
	}
	p, err := collections.Uint64Value.Decode(v)
	if err != nil || len(v) != 8 {
		return 0, errors.New("last period unreadable")
	}
	return p, nil
}

// trapRootAt is the trap root of period at height, found false when none is posted.
func (r reader) trapRootAt(ctx context.Context, h int64, period uint64) (string, bool, error) {
	key, err := encodeKey(collections.Uint64Key, jobstypes.JudgeTrapRootsKey, period)
	if err != nil {
		return "", false, err
	}
	v, err := r.point(ctx, key, h)
	if err != nil || v == nil {
		return "", false, err
	}
	s, err := collections.StringValue.Decode(v)
	if err != nil {
		return "", false, errors.New("trap root unreadable")
	}
	return s, true, nil
}

// unitsAt is one judge's JudgeSeatUnits at height, 0 when absent.
func (r reader) unitsAt(ctx context.Context, h int64, id string) (uint64, error) {
	key, err := encodeKey(collections.StringKey, jobstypes.JudgeSeatUnitsKey, id)
	if err != nil {
		return 0, err
	}
	v, err := r.point(ctx, key, h)
	if err != nil || v == nil {
		return 0, err
	}
	u, err := collections.Uint64Value.Decode(v)
	if err != nil || len(v) != 8 {
		return 0, errors.New("units unreadable")
	}
	return u, nil
}

// readCandidates reads, in the latest state, the units and the seats of every open sealed jury.
func (r reader) readCandidates(ctx context.Context) (candidates, error) {
	c := candidates{units: map[string]uint64{}, seats: map[string]bool{}}
	rounds, err := r.subspace(ctx, jobstypes.VerdictRoundKey)
	if err != nil {
		return c, err
	}
	for _, p := range rounds {
		jury, err := decodeKey(collections.StringKey, p.key, jobstypes.VerdictRoundKey)
		if err != nil {
			return c, err
		}
		var round jobstypes.VerdictRound
		if round.Unmarshal(p.value) != nil {
			return c, errors.New("verdict round unreadable")
		}
		if err := r.addJurySeats(ctx, jury, c.seats); err != nil {
			return c, err
		}
	}
	// The units last. A prefix read sees the block the node is executing before abci_info reports it, so a block can
	// land between two reads of this function. A reveal moves a seat from an open jury to the units, and units only
	// grow until the boundary erases them: read in this order, a juror who reveals in between is seen on one side or
	// the other. Read the other way, the juror could be seen on neither.
	pairs, err := r.subspace(ctx, jobstypes.JudgeSeatUnitsKey)
	if err != nil {
		return c, err
	}
	for _, p := range pairs {
		id, err := decodeKey(collections.StringKey, p.key, jobstypes.JudgeSeatUnitsKey)
		if err != nil {
			return c, err
		}
		u, err := collections.Uint64Value.Decode(p.value)
		if err != nil || len(p.value) != 8 {
			return c, errors.New("units unreadable")
		}
		c.units[id] = u
	}
	return c, nil
}

// addJurySeats adds the anchored members of one jury (AuditCommittee, the CSV x/jobs/keeper/judge.go::anchoredSeats
// splits) and its seal holders (VerdictSeals under the jury key).
func (r reader) addJurySeats(ctx context.Context, jury string, seats map[string]bool) error {
	committeeKey, err := encodeKey(collections.StringKey, jobstypes.AuditCommitteeKey, jury)
	if err != nil {
		return err
	}
	members, err := r.subspace(ctx, committeeKey)
	if err != nil {
		return err
	}
	for _, p := range members {
		if !bytes.Equal(p.key, committeeKey) {
			continue // a longer jury key sharing this one's bytes: its own round reads it
		}
		raw, err := collections.StringValue.Decode(p.value)
		if err != nil {
			return errors.New("committee unreadable")
		}
		for _, id := range strings.Split(raw, ",") {
			if id = strings.TrimSpace(id); id != "" {
				seats[id] = true
			}
		}
	}
	sealPrefix := append(append([]byte(nil), jobstypes.VerdictSealKey...), nonTerminalString(jury)...)
	seals, err := r.subspace(ctx, sealPrefix)
	if err != nil {
		return err
	}
	pc := collections.PairKeyCodec(collections.StringKey, collections.StringKey)
	for _, p := range seals {
		k, err := decodeKey(pc, p.key, jobstypes.VerdictSealKey)
		if err != nil {
			return err
		}
		if k.K1() == jury && k.K2() != "" {
			seats[k.K2()] = true
		}
	}
	return nil
}

// nonTerminalString is the encoding of a string as the first part of a pair key: its bytes and the delimiter.
func nonTerminalString(s string) []byte {
	return append([]byte(s), 0)
}

// weightsOf reads the list posted for period, in the latest state (a list is written once and never replaced,
// x/jobs/keeper/msg_server_judge_weights.go::PostJudgeWeights).
func (r reader) weightsOf(ctx context.Context, period uint64) (map[string]uint64, error) {
	prefix, err := collections.EncodeKeyWithPrefix(jobstypes.JudgeWeightsKey, collections.Uint64Key, period)
	if err != nil {
		return nil, err
	}
	pairs, err := r.subspace(ctx, prefix)
	if err != nil {
		return nil, err
	}
	pc := collections.PairKeyCodec(collections.Uint64Key, collections.StringKey)
	out := map[string]uint64{}
	for _, p := range pairs {
		k, err := decodeKey(pc, p.key, jobstypes.JudgeWeightsKey)
		if err != nil {
			return nil, err
		}
		w, err := collections.Uint64Value.Decode(p.value)
		if err != nil || len(p.value) != 8 || k.K1() != period {
			return nil, errors.New("weight unreadable")
		}
		out[k.K2()] = w
	}
	return out, nil
}

// account reads the signer's account number and sequence at height.
func (r reader) account(ctx context.Context, h int64, addr string) (uint64, uint64, error) {
	var resp authtypes.QueryAccountResponse
	if err := r.grpc(ctx, "/cosmos.auth.v1beta1.Query/Account", &authtypes.QueryAccountRequest{Address: addr}, h, &resp); err != nil {
		return 0, 0, err
	}
	if resp.Account == nil || resp.Account.TypeUrl != "/cosmos.auth.v1beta1.BaseAccount" {
		return 0, 0, errors.New("signer account unreadable")
	}
	var acc authtypes.BaseAccount
	if acc.Unmarshal(resp.Account.Value) != nil || acc.Address != addr {
		return 0, 0, errors.New("signer account unreadable")
	}
	return acc.AccountNumber, acc.Sequence, nil
}

// balance reads the signer's udndr at height.
func (r reader) balance(ctx context.Context, h int64, addr string) (uint64, error) {
	var resp banktypes.QueryBalanceResponse
	if err := r.grpc(ctx, "/cosmos.bank.v1beta1.Query/Balance", &banktypes.QueryBalanceRequest{Address: addr, Denom: denom}, h, &resp); err != nil {
		return 0, err
	}
	if resp.Balance == nil {
		return 0, errors.New("balance unreadable")
	}
	if resp.Balance.Denom != denom || resp.Balance.Amount.IsNil() || resp.Balance.Amount.IsNegative() || !resp.Balance.Amount.IsUint64() {
		return 0, errors.New("balance unreadable")
	}
	return resp.Balance.Amount.Uint64(), nil
}

// simulate runs a signed transaction through the node's simulation (baseapp "/app/simulate", which answers the
// SimulationResponse as protobuf JSON) and returns the gas it used.
func (r reader) simulate(ctx context.Context, tx []byte) (uint64, error) {
	v, err := r.n.Query(ctx, "/app/simulate", tx, 0)
	if err != nil {
		return 0, err
	}
	var doc struct {
		GasInfo *struct {
			GasUsed string `json:"gas_used"`
		} `json:"gas_info"`
	}
	if json.Unmarshal(v, &doc) != nil || doc.GasInfo == nil {
		return 0, errors.New("simulation unreadable")
	}
	g, err := strconv.ParseUint(doc.GasInfo.GasUsed, 10, 64)
	if err != nil || g == 0 {
		return 0, errors.New("simulation unreadable")
	}
	return g, nil
}

// feeFor is ceil(gas x price) in udndr.
func feeFor(gas uint64, price sdkmath.LegacyDec) (uint64, bool) {
	f := price.MulInt(sdkmath.NewIntFromUint64(gas)).Ceil().TruncateInt()
	if f.IsNegative() || !f.IsUint64() {
		return 0, false
	}
	return f.Uint64(), true
}
