package cmd

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/mesh"
	"github.com/cometbft/cometbft/p2p"
	"github.com/cometbft/cometbft/rpc/client/local"
	"github.com/cosmos/cosmos-sdk/client"
	"github.com/cosmos/cosmos-sdk/server"
	"github.com/spf13/pflag"
	"golang.org/x/sync/errgroup"
)

const meshManualAddress = "dendra-mesh-manual-address"

func startMesh(s *server.Context, c client.Context, ctx context.Context, g *errgroup.Group) error {
	if os.Getenv("DENDRA_MESH") != "on" {
		return nil
	}
	node, ok := c.Client.(*local.Local)
	if !ok {
		return fmt.Errorf("peer monitoring needs the in-process CometBFT client")
	}
	key, err := p2p.LoadNodeKey(s.Config.NodeKeyFile())
	if err != nil {
		return err
	}
	path := meshStatusPath(s)
	witnesses := meshWitnesses()
	routes, err := mesh.LocalRoutes(os.Getenv("DENDRA_LAN_PEERS"))
	if err != nil {
		return err
	}
	manual := s.Viper.GetString(meshManualAddress)
	g.Go(func() error {
		mesh.Run(ctx, node, key, witnesses, strings.Split(s.Config.P2P.PrivatePeerIDs, ","), path, s.Config.P2P.MaxNumOutboundPeers, routes, manual,
			func(msg string) { s.Logger.Error("peer monitoring", "reason", msg) })
		return nil
	})

	return nil
}

func meshStatusPath(s *server.Context) string {
	path := os.Getenv("DENDRA_MESH_STATUS")
	if path == "" {
		path = filepath.Join(s.Config.RootDir, "data", "mesh-status.json")
	}
	return path
}
func meshWitnesses() []string {
	return strings.FieldsFunc(os.Getenv("DENDRA_MESH_WITNESSES"), func(r rune) bool { return r == ',' })
}

// CometBFT fixes its advertised address at startup. Witnessed endpoints are shared through the live directory.
func prepareMeshAddress(s *server.Context, flags *pflag.FlagSet) {
	witnesses := meshWitnesses()
	if len(witnesses) == 0 {
		address := os.Getenv("DENDRA_EXTERNAL_ADDRESS")
		if address == "" {
			address = s.Config.P2P.ExternalAddress
		}
		if flags.Changed("p2p.external-address") {
			address, _ = flags.GetString("p2p.external-address")
		}
		if mesh.PublicP2PAddress(address) != "" {
			address = ""
		}
		s.Config.P2P.ExternalAddress = address
		return
	}
	manual := s.Config.P2P.ExternalAddress
	if flags.Changed("p2p.external-address") {
		manual, _ = flags.GetString("p2p.external-address")
	}
	s.Viper.Set(meshManualAddress, manual)
	s.Config.P2P.ExternalAddress = ""
}
