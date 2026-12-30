package main

import (
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/config"
	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/mesh"
	"github.com/cometbft/cometbft/crypto/ed25519"
	"github.com/cometbft/cometbft/p2p"
	bolt "go.etcd.io/bbolt"
)

func init() {
	verbs["p2p-witness"] = meshWitnessCLI
	verbs["node-network"] = func(args []string) int {
		if len(args) != 2 {
			return exitRefused
		}
		n, err := config.LoadNetwork(config.NetworkDir, "mainnet")
		if err != nil || n.ChainID != args[0] || n.GenesisSHA256 != args[1] {
			fmt.Fprintln(os.Stderr, "node-network: the signed network and genesis must match")
			return exitRefused
		}
		persistent := n.PersistentPeers
		if len(persistent) == 0 {
			persistent = n.Seeds
		}
		return printNodeNetwork(strings.Join(n.Seeds, ","), strings.Join(persistent, ","), strings.Join(n.Witnesses, ","))
	}
	verbs["peer-address"] = func(args []string) int {
		if len(args) != 1 {
			return exitRefused
		}
		if why := publicP2PAddress(args[0]); why != "" {
			fmt.Fprintln(os.Stderr, why)
			return exitRefused
		}
		return exitStopped
	}
	verbs["node-health"] = func(args []string) int {
		if len(args) != 0 {
			return exitRefused
		}
		if sample := os.Getenv(nodeDiskSampleEnv); sample != "" {
			if err := writeDiskSample(sample, "/data/state", readDiskSpace); err != nil {
				fmt.Fprintln(os.Stderr, "node disk reading could not be written:", err)
			}
		}
		doc, err := chaincli.LocalStatus("tcp://127.0.0.1:26657")
		var response struct {
			Result struct {
				Info struct {
					ID string `json:"id"`
				} `json:"node_info"`
			} `json:"result"`
		}
		if err != nil || json.Unmarshal(doc, &response) != nil || len(response.Result.Info.ID) != 40 {
			return exitFailed
		}
		return exitStopped
	}
}
func meshWitnessCLI(args []string) int {
	f := flag.NewFlagSet("p2p-witness", flag.ContinueOnError)
	address := f.String("listen", ":8443", "direct HTTPS listener")
	identity := f.String("identity", "", "dedicated CometBFT witness key, which is also its TLS identity")
	create := f.Bool("new-identity", false, "create the identity when the file is absent, print its public key and stop")
	dbPath := f.String("database", "", "private measurements database")
	access := f.String("access-ids", "", "comma-separated public access node IDs")
	chain := f.String("chain", "dendra", "expected network")
	if f.Parse(args) != nil || f.NArg() != 0 || *identity == "" || *dbPath == "" && !*create {
		fmt.Fprintln(os.Stderr, "p2p-witness needs --identity and --database, or --identity and --new-identity")
		return exitRefused
	}
	load := p2p.LoadNodeKey
	if *create {
		load = p2p.LoadOrGenNodeKey
	}
	key, err := load(*identity)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return exitRefused
	}
	priv, ok := key.PrivKey.(ed25519.PrivKey)
	if !ok || len(priv) != 64 {
		return exitRefused
	}
	if *create {
		fmt.Fprintf(os.Stdout, "%x\n", priv.PubKey().Bytes())
		return exitStopped
	}
	cert, err := mesh.Certificate(priv)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return exitRefused
	}
	db, err := bolt.Open(*dbPath, 0600, &bolt.Options{Timeout: time.Second})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return exitFailed
	}
	defer db.Close()
	var ids []string
	if *access != "" {
		for _, id := range strings.Split(*access, ",") {
			b, err := hex.DecodeString(id)
			if err != nil || len(b) != 20 || strings.ToLower(id) != id {
				return exitRefused
			}
			ids = append(ids, id)
		}
	}
	mux := http.NewServeMux()
	mux.Handle("/mesh", mesh.NewWitness(*chain, priv, db, ids...))
	server := witnessServer(*address, mux, cert)
	fmt.Fprintf(os.Stdout, "Witness public key %x\n", priv.PubKey().Bytes())
	fmt.Fprintln(os.Stderr, server.ListenAndServeTLS("", ""))
	return exitFailed
}

func witnessServer(address string, handler http.Handler, cert tls.Certificate) *http.Server {
	return &http.Server{Addr: address, Handler: handler, MaxHeaderBytes: 8192, ReadTimeout: 2 * time.Second, WriteTimeout: 12 * time.Second, IdleTimeout: 30 * time.Second, TLSConfig: &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{cert}}}
}

func printNodeNetwork(seeds, persistent, witnesses string) int {
	if err := json.NewEncoder(os.Stdout).Encode(map[string]string{"seeds": seeds, "persistent_peers": persistent, "witnesses": witnesses}); err != nil {
		return exitFailed
	}
	return exitStopped
}
