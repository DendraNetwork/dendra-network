package types

import (
	"bytes"
	"reflect"
	"testing"

	"github.com/cosmos/gogoproto/proto"
)

// All local protobuf records are included, so requests, responses and genesis use
// the same transport property as their nested state records.
var wireMessages = []proto.Message{
	&Beacon{},
	&Commit{},
	&GenesisState{},
	&HeldAmount{},
	&Job{},
	&Miner{},
	&Module{},
	&MsgAdjudicateDispute{},
	&MsgAdjudicateDisputeResponse{},
	&MsgClaimSubsidy{},
	&MsgClaimSubsidyResponse{},
	&MsgCreateBeacon{},
	&MsgCreateBeaconResponse{},
	&MsgCreateCommit{},
	&MsgCreateCommitResponse{},
	&MsgCreateJob{},
	&MsgCreateJobResponse{},
	&MsgCreateMiner{},
	&MsgCreateMinerResponse{},
	&MsgCreatePools{},
	&MsgCreatePoolsResponse{},
	&MsgDeclareJudge{},
	&MsgDeclareJudgeResponse{},
	&MsgDeclareUnserved{},
	&MsgDeclareUnservedResponse{},
	&MsgDeleteBeacon{},
	&MsgDeleteBeaconResponse{},
	&MsgDeleteCommit{},
	&MsgDeleteCommitResponse{},
	&MsgDeleteJob{},
	&MsgDeleteJobResponse{},
	&MsgDeleteMiner{},
	&MsgDeleteMinerResponse{},
	&MsgDeletePools{},
	&MsgDeletePoolsResponse{},
	&MsgDisputeVerdict{},
	&MsgDisputeVerdictResponse{},
	&MsgFinalizeJob{},
	&MsgFinalizeJobResponse{},
	&MsgOpenJob{},
	&MsgOpenJobResponse{},
	&MsgPayReal{},
	&MsgPayRealResponse{},
	&MsgPayout{},
	&MsgPayoutResponse{},
	&MsgProveAvailability{},
	&MsgProveAvailabilityResponse{},
	&MsgRegisterValidatorVrfKey{},
	&MsgRegisterValidatorVrfKeyResponse{},
	&MsgReportDivergence{},
	&MsgReportDivergenceResponse{},
	&MsgResolveDispute{},
	&MsgResolveDisputeResponse{},
	&MsgRewardTraining{},
	&MsgRewardTrainingResponse{},
	&MsgRotateMinerKeys{},
	&MsgRotateMinerKeysResponse{},
	&MsgSettlePay{},
	&MsgSettlePayResponse{},
	&MsgSettleSemantic{},
	&MsgSettleSemanticResponse{},
	&MsgSlashMiner{},
	&MsgSlashMinerResponse{},
	&MsgSubmitVrfBeacon{},
	&MsgSubmitVrfBeaconResponse{},
	&MsgUpdateBeacon{},
	&MsgUpdateBeaconResponse{},
	&MsgUpdateCommit{},
	&MsgUpdateCommitResponse{},
	&MsgUpdateJob{},
	&MsgUpdateJobResponse{},
	&MsgUpdateMiner{},
	&MsgUpdateMinerResponse{},
	&MsgUpdateParams{},
	&MsgUpdateParamsResponse{},
	&MsgUpdatePools{},
	&MsgUpdatePoolsResponse{},
	&MsgVerifySemantic{},
	&MsgVerifySemanticResponse{},
	&Params{},
	&PendingEntry{},
	&Pools{},
	&QueryAllBeaconRequest{},
	&QueryAllBeaconResponse{},
	&QueryAllCommitRequest{},
	&QueryAllCommitResponse{},
	&QueryAllJobRequest{},
	&QueryAllJobResponse{},
	&QueryAllMinerRequest{},
	&QueryAllMinerResponse{},
	&QueryAssignedCommitteeRequest{},
	&QueryAssignedCommitteeResponse{},
	&QueryAuditCommitteeRequest{},
	&QueryAuditCommitteeResponse{},
	&QueryAuditDeferredRequest{},
	&QueryAuditDeferredResponse{},
	&QueryCommitteeSeedHealthRequest{},
	&QueryCommitteeSeedHealthResponse{},
	&QueryGetAvailChallengeRequest{},
	&QueryGetAvailChallengeResponse{},
	&QueryGetBeaconRequest{},
	&QueryGetBeaconResponse{},
	&QueryGetCommitRequest{},
	&QueryGetCommitResponse{},
	&QueryGetJobRequest{},
	&QueryGetJobResponse{},
	&QueryGetMinerRequest{},
	&QueryGetMinerResponse{},
	&QueryGetPoolsRequest{},
	&QueryGetPoolsResponse{},
	&QueryHeldSummaryRequest{},
	&QueryHeldSummaryResponse{},
	&QueryMinerJudgeRequest{},
	&QueryMinerJudgeResponse{},
	&QueryParamsRequest{},
	&QueryParamsResponse{},
	&QueryValidatorVrfKeyRequest{},
	&QueryValidatorVrfKeyResponse{},
	&SlashRecord{},
	&StringEntry{},
	&Uint64Entry{},
}

func FuzzWireRoundTrip(f *testing.F) {
	for i := range wireMessages {
		for _, data := range [][]byte{nil, {0}, {255}, []byte("boundary payload 0123456789")} {
			f.Add(uint16(i), data)
		}
	}
	f.Fuzz(func(t *testing.T, index uint16, data []byte) {
		if len(data) > 4096 {
			t.Skip()
		}
		typ := reflect.TypeOf(wireMessages[int(index)%len(wireMessages)]).Elem()
		original := reflect.New(typ).Interface().(proto.Message)
		cursor := 0
		next := func() byte {
			if len(data) == 0 {
				return 0
			}
			b := data[cursor%len(data)]
			cursor++
			return b
		}
		fillWireValue(reflect.ValueOf(original).Elem(), next, 0)
		encoded, err := proto.Marshal(original)
		if err != nil {
			t.Fatal(err)
		}
		decoded := reflect.New(typ).Interface().(proto.Message)
		if err := proto.Unmarshal(encoded, decoded); err != nil {
			t.Fatal(err)
		}
		if !proto.Equal(original, decoded) {
			t.Fatalf("%s changed: %v -> %v", typ, original, decoded)
		}
		again, err := proto.Marshal(decoded)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(encoded, again) {
			t.Fatalf("%s changed bytes", typ)
		}

		// Successful arbitrary wire decoding must also reach a stable value.
		raw := reflect.New(typ).Interface().(proto.Message)
		if proto.Unmarshal(data, raw) == nil {
			b, err := proto.Marshal(raw)
			if err != nil {
				t.Fatal(err)
			}
			copy := reflect.New(typ).Interface().(proto.Message)
			if err := proto.Unmarshal(b, copy); err != nil {
				t.Fatal(err)
			}
			if !proto.Equal(raw, copy) {
				t.Fatalf("%s decoded value changed", typ)
			}
		}
	})
}

func fillWireValue(v reflect.Value, next func() byte, depth int) {
	if depth > 6 || !v.CanSet() {
		return
	}
	switch v.Kind() {
	case reflect.Struct:
		for i := 0; i < v.NumField(); i++ {
			fillWireValue(v.Field(i), next, depth+1)
		}
	case reflect.Pointer:
		if next()%2 != 0 {
			v.Set(reflect.New(v.Type().Elem()))
			fillWireValue(v.Elem(), next, depth+1)
		}
	case reflect.Slice:
		n := int(next() % 3)
		v.Set(reflect.MakeSlice(v.Type(), n, n))
		for i := 0; i < n; i++ {
			fillWireValue(v.Index(i), next, depth+1)
		}
	case reflect.String:
		b := make([]byte, int(next()%32))
		for i := range b {
			b[i] = ' ' + next()%95
		}
		v.SetString(string(b))
	case reflect.Bool:
		v.SetBool(next()%2 != 0)
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		var n uint64
		for i := 0; i < 8; i++ {
			n = n<<8 | uint64(next())
		}
		v.SetUint(n)
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		var n uint64
		for i := 0; i < 8; i++ {
			n = n<<8 | uint64(next())
		}
		v.SetInt(int64(n))
	}
}
