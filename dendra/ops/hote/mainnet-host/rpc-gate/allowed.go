package main

// allowed is the whole list of RPC methods the public may call, each with the clients that need it (read in their
// code, November 2026). A method absent from it is refused: net_info, dump_consensus_state and consensus_state name the
// node's peers, the validator of a pair among them; unsafe_* and dial_* act on the node; broadcast_tx_commit holds a
// connection for a block; subscribe needs the websocket, which no client opens. To add one, name its caller here.
//
// Clients: the miner kit's dendrad CLI with --node on a public RPC (chain/cmd/dendra-miner/internal/chaincli/chain.go,
// deploy/join.sh with --remote-rpc), dendra-updater (chain/cmd/dendra-updater/chainrpc.go), the wallet through
// CosmJS (wallet/web/index.html), the explorer and the site (sites/explorer/index.html, sites/main/index.html),
// dendra-alert's network page (chain/cmd/dendra-alert/network.go), the signer of the judges' weight lists
// (chain/cmd/dendra-judge-weights/node.go, installed beside the node by deploy/dendra-judge-weights/install.sh).
//
// Two of them carry a search of the transactions: tx_search, and abci_query under the application's own name for it.
// bounded_search.go bounds the first and closes the second.
var allowed = map[string]string{
	"status":            "every client first: dendrad --node, CosmJS connect, chainrpc.go, join.sh, explorer, site, dendra-alert",
	"abci_query":        "every chain query: dendrad query and account lookup, CosmJS, chainrpc.go, join.sh, kit_update.sh",
	"broadcast_tx_sync": "every transaction: dendrad tx (sync is the SDK's default mode, no client changes it), CosmJS broadcastTx",
	"tx":                "dendrad query tx <hash>: the kit waits for its transactions (chaincli/chain.go), exit-miner.sh",
	"block":             "dendrad query tx reads the block of the transaction (cosmos-sdk x/auth/tx/query.go); dendra-alert network.go",
	"tx_search":         "CosmJS waits for a broadcast transaction; dendrad query txs; the explorer's transaction list",
	"validators":        "the explorer and the site: the validator set",
	"blockchain":        "the site: the latest blocks",
	"abci_info":         "dendra-judge-weights reads the application's height (node.go, AppHeight): on one machine it reaches the node through this gate, and its hourly verify reads another node's",
	"header":            "dendra-judge-weights reads a block's time (node.go, HeaderTime); the header is a part of what block already gives",
	"block_results":     "a sealed jury's juror reads the clock of its jury in the events of a block (chain/cmd/dendra-miner/judge_sealed.go::juryClockAt, dendrad query block-results): refused, a judge without a synced node of its own never seals nor abstains",
	// A node that joins by state sync verifies its snapshot with CometBFT's light client against the rpc_servers its
	// config.toml names (docker/STATESYNC_RPC, deploy/join.sh): CometBFT v0.39.4 light/provider/http/http.go calls
	// Commit (signedHeader) and Validators (validatorSet), statesync/stateprovider.go calls ConsensusParams. Both
	// answer what every block's header already commits to; neither names a peer.
	"commit":           "state sync: the light client reads the signed header of a height (light/provider/http/http.go, signedHeader)",
	"consensus_params": "state sync: the state provider reads the consensus parameters of the trusted height (statesync/stateprovider.go, State)",
}
