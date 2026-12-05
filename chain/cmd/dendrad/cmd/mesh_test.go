package cmd

import (
	"testing"

	"github.com/cosmos/cosmos-sdk/server"
	"github.com/spf13/pflag"
)

func TestManualAddressWithoutWitness(t *testing.T) {
	const manual = "peer.example:28000"
	t.Setenv("CHAIN_ID", "dendra-testnet")
	t.Setenv("DENDRA_ROUTER_RESULT", "")
	for _, tc := range []struct{ name, mode, pins, configured, env, flag, want string }{
		{"join environment", "on", "", "", manual, "", manual},
		{"configured", "on", "", manual, "", "", manual},
		{"command line", "on", "", "", "other.example:28001", manual, manual},
		{"monitor disabled", "off", "", "", manual, "", manual},
		{"no address", "on", "", "", "", "", ""},
		{"invalid manual address", "on", "", "", "127.0.0.1:28000", "", ""},
		{"pinned", "on", "https://w.example/mesh", manual, manual, manual, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("DENDRA_MESH", tc.mode)
			t.Setenv("DENDRA_MESH_WITNESSES", tc.pins)
			t.Setenv("DENDRA_EXTERNAL_ADDRESS", tc.env)
			s := server.NewDefaultContext()
			s.Config.SetRoot(t.TempDir())
			s.Config.P2P.ExternalAddress = tc.configured
			flags := pflag.NewFlagSet("start", pflag.ContinueOnError)
			flags.String("p2p.external-address", "", "")
			if tc.flag != "" {
				if err := flags.Set("p2p.external-address", tc.flag); err != nil {
					t.Fatal(err)
				}
			}
			prepareMeshAddress(s, flags)
			if got := s.Config.P2P.ExternalAddress; got != tc.want {
				t.Fatalf("startup address %q, want %q", got, tc.want)
			}
			if tc.pins != "" && s.Viper.GetString(meshManualAddress) != tc.flag {
				t.Fatal("manual address was lost before the mesh could check it")
			}
		})
	}
}
