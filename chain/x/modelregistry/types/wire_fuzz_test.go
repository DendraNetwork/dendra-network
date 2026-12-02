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
	&GenesisState{},
	&Model{},
	&Artifact{},
	&CurrentModel{},
	&MsgCancelSunset{},
	&MsgCancelSunsetResponse{},
	&MsgRevokeModel{},
	&MsgRevokeModelResponse{},
	&MsgSetModelPrice{},
	&MsgSetModelPriceResponse{},
	&QueryCurrentModelsRequest{},
	&QueryCurrentModelsResponse{},
	&Module{},
	&MsgDeregisterModel{},
	&MsgDeregisterModelResponse{},
	&MsgRegisterModel{},
	&MsgRegisterModelResponse{},
	&MsgUpdateParams{},
	&MsgUpdateParamsResponse{},
	&Params{},
	&QueryModelRequest{},
	&QueryModelResponse{},
	&QueryModelsRequest{},
	&QueryModelsResponse{},
	&QueryParamsRequest{},
	&QueryParamsResponse{},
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

// The input price is a varint at field 24 of Model and at field 5 of MsgSetModelPrice; FuzzWireRoundTrip fills it
// like every other field, by reflection. A record written before the field existed carries no byte for it: it reads
// 0, the value the migration fills (keeper/migrations.go::Migrator.Migrate1to2), and written back unchanged it keeps
// its bytes, so the migration rewrites only the records it gives an input price.
func TestPriceInWireShape(t *testing.T) {
	base, err := (&Model{}).Marshal()
	if err != nil {
		t.Fatal(err)
	}
	withIn, err := (&Model{PriceInPerMtokUdndr: 300}).Marshal()
	if err != nil {
		t.Fatal(err)
	}
	// Field 24, wire type 0: the key 24<<3 = 192 is the varint c0 01; 300 is the varint ac 02. It is the highest
	// number of Model, so it closes the encoding.
	if want := append(append([]byte(nil), base...), 0xc0, 0x01, 0xac, 0x02); !bytes.Equal(withIn, want) {
		t.Fatalf("Model with price_in_per_mtok_udndr 300: %x, want %x", withIn, want)
	}
	msg, err := (&MsgSetModelPrice{PriceInPerMtokUdndr: 300}).Marshal()
	if err != nil {
		t.Fatal(err)
	}
	if want := []byte{0x28, 0xac, 0x02}; !bytes.Equal(msg, want) {
		t.Fatalf("MsgSetModelPrice with price_in_per_mtok_udndr 300: %x, want %x", msg, want)
	}

	old := Model{Id: "m", Kind: ModelKind_MODEL_KIND_TEXT, MinJobFeeUdndr: 1000, PriceOutPerMtokUdndr: 2000, License: "mit"}
	oldBytes, err := old.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	var read Model
	if err := read.Unmarshal(oldBytes); err != nil {
		t.Fatal(err)
	}
	if read.PriceInPerMtokUdndr != 0 {
		t.Fatalf("a record without field 24 reads price_in_per_mtok_udndr %d, want 0", read.PriceInPerMtokUdndr)
	}
	again, err := read.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(oldBytes, again) {
		t.Fatalf("a record without field 24 changed bytes on a round trip: %x -> %x", oldBytes, again)
	}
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
