# Network declarations

One file per network, `<name>.conf`, read by the Go miner (`config::LoadNetwork`, in
`chain/cmd/dendra-miner/internal/config/config.go`), by `deploy/mainnet-miner/install.sh`, and by
`deploy/join.sh` through `declaration.sh`. Every kit joins one network at a time, named by `--network`
(`-Network` for `deploy/install.ps1`), and refuses to mix two.

## Format

One `key=value` per line. A line starting with `#` is a comment. An unknown key, a key given twice, or a line
without `=` is a refusal that names the line.

| Key | Required | Meaning |
|---|---|---|
| `chain_id` | yes | The chain id transactions are signed for: lowercase letters, digits and `-`, 3 to 50 characters. |
| `node` | yes for the Go miner | The node to query and broadcast through: an `https://` address, or `tcp://` and `http://` for a local node only (see below). |
| `relay` | yes for the Go miner | The relay the miner talks to: an `https://` URL, or `http://` for a local relay only. |
| `capacity_url` | no | The capacity registry URL, when the network has one; `https://`, or `http://` for a local one only. |
| `config_url` | no | The network-info file the network serves: the address `deploy/install.sh` and `deploy/install.ps1` default to for that network. |
| `hw_report_url` | no | The hardware registry the Go miner's private hardware report goes to (`internal/hwsend`); none sends no report. On a machine that judges, the report also says how many audits ended valid, invalid or abstained and how many votes were turned down, by stage (`internal/telemetry/judge.go`): numbers and the names of the stages, never a question, an answer or a job. |
| `min_gas_price` | no | The minimum gas price the Go miner pays at, in the node's grammar: a plain decimal above zero, at most 18 decimals, then `udndr` (`chain/cmd/dendra-miner/internal/chaincli/chain.go::GasPrice`). None declared is the running testnet's, which pays nothing; any other chain refuses to pay without it. |
| `statesync_rpc` | no | The servers the node of the Go kit takes its state sync trust point from: one to four `https://` URLs, separated by commas. Never read from the network-info file. With fewer than two independent servers, a full node replays verified blocks from genesis. |
| `account_url` | no | The service that opens the account of a new machine key (`chain/cmd/dendra-miner/internal/account`): an `https://` URL, or `http://` for a local one only. |
| `genesis_url` | no | The genesis file a node of the Go kit starts from: an `https://` URL. Declared with `genesis_sha256` or not at all (`chain/cmd/dendra-miner/internal/config/config.go::parseNetwork`). |
| `genesis_sha256` | no | The sha256 of that genesis file, 64 lowercase hex digits. Declared with `genesis_url` or not at all. |
| `seeds` | no | The first peers such a node dials: one to sixteen distinct `<node id>@<host>:<port>` entries, separated by commas, each node id 40 lowercase hex digits (`chain/cmd/dendra-miner/internal/config/config.go::seedList`). |

The node, the relay and the two registries carry the miner's signatures and the relay token: the miner and the
installer read them over TLS, the certificate verified by the system roots, and accept them unencrypted only for this
machine, a loopback address or `localhost` (`chain/cmd/dendra-miner/internal/wire/transport.go::CheckTransport`).
Any other unencrypted address, a private one or a one-label name such as `dendra-node` included, is a refusal.

A required key left empty is a refusal that names it. `mainnet.conf` takes its chain id and addresses at
genesis, and a tree made before then holds them empty; it carries the gas price decided for the mainnet's genesis,
the price each validator starts its node with, and the state sync servers and the account service of the mainnet
host's contract. `testnet.conf` carries the testnet chain id and its network-info address, and leaves node and
relay to that network-info file, which the testnet kit reads (so the Go miner refuses it, naming the key).

## The genesis pin, keyed by chain id

`docker/GENESIS_SHA256` holds one line per network, `<chain_id>=<sha256 of its genesis.json>`. A reader asks for
the line of the chain id the declaration of its network names, never for the first line. `genesis_pin.sh` is the
one reader and writer of that format (`get`, `set`), used by `deploy/join.sh::verify_genesis_info`, the launcher
(`deploy/launch/launch_public.sh`, step 8c) and the operator's checks of the published pin. The consensus epoch is not declared here: it names the
state machine a tree builds, not a network (`docker/CONSENSUS_EPOCH`), and what a network runs is read from its
network-info file.

## Where it is read

- The miner image copies these files to `/app/networks/` (`config::NetworkDir`, `docker/Dockerfile.miner-go`), and
  `dendra-miner run` reads the one named by the `network=` line of its settings file. `deploy/mainnet-miner/install.sh`
  reads the copy in the clone it runs from and writes a directory per chain id; its compose project and volumes carry
  the network's name (`dendra-miner-<network>`, `dendra-<network>-*`).
- `deploy/join.sh --network <name>` reads `<name>.conf` of its clone (`resolve_network`): the default is the testnet,
  or the network the clone recorded (`DENDRA_NETWORK` in the node kit's `.env`). One clone joins one network: a
  second network runs from a second clone, which `deploy/install.sh --network <name>` puts in
  `$HOME/dendra-network-<name>`. The node of a network other than the testnet runs as the compose project
  `dendra-node-<name>`, so its chain volume is its own; two nodes on one host also need their own host ports
  (`DENDRA_P2P_PORT`, `DENDRA_RPC_PORT`, `DENDRA_REST_PORT` in the second node kit's `.env`). A network-info file
  that serves another chain than the declared one is refused. The miner kit of `deploy/join.sh`
  (`deploy/testnet-miner`) is the testnet's; on another network the miner is the Go miner.
- `deploy/install.sh` and `deploy/install.ps1` run before any clone exists, so they carry the chain id and the
  network-info address of each declared network; a bench of the repository holds them equal to these files.

## Signed network file

The miner reads a network file only with its signature beside it, `<name>.conf.sig`: an SSH signature under the
namespace `dendra-network`, by a key of `docker/RELEASE_SIGNERS` whose line allows that namespace, of the file's
bytes framed with the network's name (`chain/cmd/internal/netsig/netsig.go::Payload`), so that one network's
signature never vouches for another's file. The image carries the signers file at `/app/RELEASE_SIGNERS`, beside
the network directory and not inside it (`config.go::SignersFile`). A file without a valid signature is refused at
startup, after the form is read: an empty key is still named first.

A signer signs a filled declaration with ssh-keygen, and anyone checks it with the updater:

    dendra-updater network payload mainnet.conf | ssh-keygen -Y sign -n dendra-network -f <key> > mainnet.conf.sig
    dendra-updater network verify --kit <kit root> mainnet.conf

A key signs a network file only when its line in `docker/RELEASE_SIGNERS` lists the `dendra-network` namespace.

## Full nodes and callback witnesses

`persistent_peers` lists public full nodes as comma-separated `node_id@host:port` entries. Enclose an IPv6 literal in brackets. Each identity appears once per list. Kits reading an older signed declaration use its seeds as persistent contacts.

`p2p_witnesses` lists up to four comma-separated HTTPS endpoints. Append `#` and the 64 lowercase hexadecimal digits of the witness Ed25519 public key to each URL. Each witness needs a dedicated identity and an Internet connection independent of the requesting node. The signed result contains the candidate address, the chain, the callback time and the expiry. The node shares the IDs and directions of public neighbors with each witness. Access operators keep individual reports private and expose counts for monitoring. An empty list leaves incoming reachability unmeasured.

On a public access host, place the witness Compose settings in the host state directory as `witness.env`
with mode 0600. The host firewall then includes TCP 8443 for the direct TLS listener. The validator role keeps
this port closed. Bind the peer port and witness to the public interface and the metrics port to a private
interface. Give each witness its own Comet node key and certificate. Set `DENDRA_ACCESS_IDS` to the public
access node IDs. The witness prunes detailed observations older than a day and keeps up to 128 identities confirmed within the past day. The exporter's summary contains counts. To monitor registered miners, mount the registry's
`aggregates/` directory using `DENDRA_NODE_COUNTS_DIR` and add the private scrape addresses to the file-based target discovery of your monitoring service.
