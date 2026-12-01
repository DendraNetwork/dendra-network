package keeper_test

import (
	"github.com/DendraNetwork/dendra-network/chain/x/modelregistry/keeper"
	"github.com/DendraNetwork/dendra-network/chain/x/modelregistry/types"
	"reflect"
	"testing"
)

func FuzzMessageStatelessChecks(f *testing.F) {
	server := reflect.TypeOf((*types.MsgServer)(nil)).Elem()
	for i := 0; i < server.NumMethod(); i++ {
		for _, text := range []string{"", "invalid", "model", " ", "00"} {
			f.Add(uint8(i), text)
		}
	}
	f.Fuzz(func(t *testing.T, index uint8, text string) {
		if len(text) > 4096 {
			t.Skip()
		}
		fixture := initFixture(t)
		srv := reflect.ValueOf(keeper.NewMsgServerImpl(fixture.keeper))
		method := server.Method(int(index) % server.NumMethod())
		request := reflect.New(method.Type.In(1).Elem())
		for i := 0; i < request.Elem().NumField(); i++ {
			field := request.Elem().Field(i)
			if field.Kind() == reflect.String {
				field.SetString(text)
			}
		}
		// Invalid signers must be refused through the shipped handler. Parameter
		// arithmetic and nested transport are exercised by their own targets.
		result := srv.MethodByName(method.Name).Call([]reflect.Value{reflect.ValueOf(fixture.ctx), request})
		if result[1].IsNil() {
			t.Fatalf("%s accepted malformed signer %q", method.Name, text)
		}
	})
}
