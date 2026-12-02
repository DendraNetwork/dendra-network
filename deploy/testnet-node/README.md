# Testnet node kit — full node (and, optionally, validator)

> **The testnet ended on 7 November 2026 at 23:59 UTC.** This kit joins no open network; the text below describes how
> it ran there. For the mainnet, use release `v1.0.0` and [the mainnet kit](../mainnet-miner/README.md), which runs a
> full node beside the miner.

> **Simplest: `CONFIG_URL=<network-info.txt> bash deploy/join.sh`** (one command, sane defaults, self-diagnostics). This kit remains the **advanced/manual** path.

Run a **node** that syncs the Dendra chain from the public seeds. Useful for: your own RPC,
serving as a network peer, or **becoming a validator**. This package does **not** launch its own chain — it joins
the operator's (public genesis + seeds).

> **Status: research / testnet.** Resettable network: a reset erases balances.

## Prerequisites
- **Docker** + Docker Compose v2.
- The operator's network info: **CHAIN_ID**, **GENESIS_URL** (the public genesis.json), **SEEDS**.
- The **cloned repository**. Without a prebuilt image (below), the first start builds the node image from
  it, which compiles the `dendrad` binary.
- Disk depending on chain size; ports **26656** (P2P) open inbound = a bonus for the network.

## 3 steps — run the node

> **Does this machine already run a Dendra node?** Then read
> [If this machine already runs a Dendra node](#if-this-machine-already-runs-a-dendra-node) first.
> Compose keys a project by **name**, not by directory: a second copy of this repository resolves to
> the same project and the same data volume, so `up` there **recreates the node you already have**
> instead of adding one. Check in one second, from anywhere:
> ```bash
> docker compose ls --all | grep dendra-node   # a line here = this machine already has that project
> ```

```bash
cd deploy/testnet-node
cp .env.example .env            # 1) copy the config
nano .env                       # 2) fill in CHAIN_ID / GENESIS_URL / SEEDS
docker compose up -d --build    # 3) start (builds the image from this clone: compiles dendrad, then syncs)
```
RPC at `http://127.0.0.1:26657/status` (or `DENDRA_RPC_PORT` if you changed it).

> **A prebuilt image instead of the build.** When `docker/NODE_IMAGE` in your clone carries a line
> `DENDRA_NODE_IMAGE=ghcr.io/dendranetwork/dendra-node@sha256:…`, the release that wrote it compared the
> `dendrad` of that image with its published binary. For a new node, copy that line into `.env`, with
> `DENDRA_NODE_IMAGE_BUILT_FOR=kit_version=K consensus_epoch=E` taken from its `# built-for:` line beside
> it (`deploy/join.sh` checks that pair against the gates of the clone on a later run,
> `deploy/join.sh::node_env_image_reconcile`; on a new node, a digest of this form without it, or for other
> gates, is removed and the clone's node image applies, its pin or a build), then:
> ```bash
> docker compose pull node && docker compose up -d --no-build
> ```
> **Never `--build` with a digest in `.env`**: compose cannot tag a build with a reference by digest, and
> refuses. On a node that already holds chain state, a later `deploy/join.sh` reads such a pin by its
> consensus epoch. A pin of the same epoch with another `kit_version` or another digest is adopted: the image
> the clone pins is pulled by digest, the node is recreated on it with `--no-build`, and the two lines are
> rewritten with that pin and its gates; when the clone pins no node image and its `kit_version` differs, the
> lines are removed and the node is built from the clone. A pin of another epoch, or one without its
> `DENDRA_NODE_IMAGE_BUILT_FOR` line, is refused: changing the consensus binary of a node that holds chain
> state is an upgrade. The one way through is `deploy/join.sh --after-upgrade <plan>` with a pin of an earlier
> epoch, on a node the chain confirms at that plan's halt: the node starts on the clone's node image, and the
> join goes on only once it answers `dendrad query upgrade applied <plan>` with a height. `deploy/join.sh`
> applies a pin only on a Docker engine of the image's platform.
>
> **State sync.** `deploy/join.sh` configures a miner's new node to state-sync: it starts from a snapshot
> when a peer offers one, against a trust point join.sh derives over TLS from the servers
> `docker/STATESYNC_RPC` names, and otherwise stays at height 0 (join.sh names that case). A validator's
> node replays unless `--statesync` is given; `--replay` always replays. On this manual path the
> `STATESYNC_*` lines of `.env` are yours to fill, from those servers rather than from `network-info.txt`,
> which travels over plain HTTP: the trust point decides which chain the node joins. Set
> `STATESYNC_GENESIS_SHA256` to the value of `GENESIS_SHA256`: `node-join.sh` applies a trust point only to
> the genesis it names.

> **The RPC is published on `127.0.0.1` only, by default.** Published on every interface, it would be,
> on a rented machine, an unauthenticated endpoint open to the internet: anyone could submit
> transactions, read your peer topology and run expensive queries. The knob is `DENDRA_RPC_BIND` in
> `.env` (`join.sh` writes it explicitly, and keeps a value you already set):
> · `127.0.0.1` (default) — reachable from this host only: its tools, the Dendra application, and a miner
>   kit on the same machine, which does not go through the host at all (below).
> · `0.0.0.0` — every interface. **Declare it only if this node serves a public RPC**: the endpoint an
>   operator hands to `--remote-rpc` miners as `DENDRA_NODE`, or a state-sync source (`STATESYNC_RPC`)
>   that joiners bootstrap from. Closing such an endpoint takes every miner pointed at it blind at once,
>   and they have no way to tell you — so on that machine, set it before the next start.
> ```bash
> echo 'DENDRA_RPC_BIND=0.0.0.0' >> .env && docker compose up -d   # only for a node that serves a public RPC
> ```
> On a node already started by hand from this directory, the next `up` meets the `preflight` guard
> described below, which refuses a volume that already holds a chain home: say once that it is yours
> (`echo 'DENDRA_ADOPT_EXISTING_HOME=1' >> .env`; `join.sh` writes that line itself for the node it creates).
>
> **A miner on the same machine reaches this node container to container.** This kit owns a Docker
> network named `dendra-chain`; on it the node answers to its compose project name (`dendra-node` unless
> `DENDRA_PROJECT` says otherwise). The miner kit joins it through `docker-compose.local-node.yml`, enabled
> by `COMPOSE_FILE` in the miner's `.env`, and reads `tcp://dendra-node:26657` — a loopback bind costs it
> nothing. Check what your miner reads:
> ```bash
> docker exec dendra-miner-miner-1 printenv DENDRA_NODE
> ```
> · `tcp://dendra-node:26657` (or your project name) — the current setup.
> · `tcp://host.docker.internal:26657` — a miner kit from an older `join.sh`: it went through the Docker
>   bridge gateway, which a `127.0.0.1` bind cuts off. Re-run `deploy/join.sh`; it rewrites the line (from
>   the `CONFIG_URL` the miner kit's `.env` names, or in place when it names none).
> · anything else (`--remote-rpc`) — your miner reads someone else's node.
> `bash deploy/node_reachability.sh` reports what this node currently exposes, and
> `bash deploy/validator_health.sh` compares the declared bind with what Docker actually published.

### Following the sync — and the wall of red you will see

`docker compose logs -f node` shows the height climbing. It also prints, during the whole catch-up, a
**`ERR SECURITY: ... decentralized VRF seed UNDER-DECENTRALIZED ... -> LEGACY fallback`** line at a
rate of roughly one per block, so a long replay prints tens of thousands of them. It looks like the
network is broken. It is not, for the reasons below:

- The line is emitted by `chain/x/jobs/keeper/decentralized_seed.go`, in the branch that compares
  the height's VRF contributor count against `CommitteeMinVrfContributors`, at the moment a committee
  is drawn. A replaying node **re-executes the historical blocks**, so it re-emits the alert once per
  historical draw. Seeing it during a replay says something about the chain's past, not about your
  node. (Cited by the name of the parameter, not by a line number: line numbers drift.)
- What it means is real, not cosmetic: for those draws the anti-grinding property was inactive and
  the committee was drawn from the legacy fallback. The chain does not halt (`decentralized_seed.go`
  returns a non-empty fallback on purpose) — it tells you loudly instead of degrading in silence.
- **Do not expect it to stop when you finish syncing.** It stops when enough validators have anchored
  a VRF key to meet the floor, which is a property of the *network*, not of your node. Read the floor
  rather than trusting this sentence — it is a governed parameter and this document is not its source:
  ```bash
  docker compose exec -T node dendrad query jobs params -o json
  ```
- To watch the sync without the noise:
  ```bash
  docker compose logs -f node | grep -v "UNDER-DECENTRALIZED"
  ```

## If this machine already runs a Dendra node

**The problem.** Compose identifies a project by its **name**, not by its directory. With one fixed
name, a fresh clone of this repository in `/tmp` lists the **running container of the machine's existing
node** in `docker compose ps`, a node that clone never started: `docker compose config` resolves the
same project, so two unrelated source trees map onto the same containers and the same
`dendra-node_node-data` volume.
Running `up -d --build` from the second tree does not create a second node: it **recreates the first
one**, from different sources, on top of its chain state and its validator key.

**The guard.** This kit refuses that by default. A `preflight` service runs before the node,
mounts the data volume **read-only** (it can refuse, it cannot damage) and stops everything if the
volume already holds a chain home that this copy of the kit was not told to use. Measured on this
compose file:

| situation | result |
|---|---|
| volume empty (new node) | `no chain home in volume … -> new node, continuing.`, node starts, `up` returns 0 |
| volume already holds a chain home | `Refusing to start`, node **never started**, `up` returns **1** |
| same, with `DENDRA_ADOPT_EXISTING_HOME=1` | `reusing the existing chain home (moniker …)`, node starts |

The discriminator is `.env`, which lives in **your copy** of the kit and is gitignored — a second
clone gets a fresh `.env` from `.env.example`, does not carry the flag, and is refused. An unset flag
counts as `0`: absence is a refusal, never a pass.

**If it is your own node** (you are seeing this once, after updating the kit), add one line to
`deploy/testnet-node/.env` and re-run:
```bash
echo 'DENDRA_ADOPT_EXISTING_HOME=1' >> deploy/testnet-node/.env
docker compose -f deploy/testnet-node/docker-compose.yml up -d
```

**If you want a genuinely separate node** (to try the kit without touching the one you have), give it
its own project, its own ports and its own image tag:
```bash
cat >> .env <<'EOF'
DENDRA_PROJECT=dendra-try
DENDRA_P2P_PORT=36656
DENDRA_RPC_PORT=36657
DENDRA_REST_PORT=36317
DENDRA_NODE_IMAGE=dendra/node:try
EOF
docker compose up -d --build
```
All five default to the previous literals (`dendra-node`, `26656`, `26657`, `1317`, `dendra/node:latest`) — the REST port is
published on loopback only, but two nodes on one host still cannot share it — so
an operator who sets nothing sees no change. `COMPOSE_PROJECT_NAME` still overrides the project name
if you already use it. What the override buys you, and what it costs:

- A distinct project gets a **distinct volume** (`dendra-try_node-data`), so the second node syncs
  **from scratch** — the whole chain, block by block. On a host applying on the order of 20 blocks per
  second that is about an hour per 90 000 blocks, and it gets longer every day the network runs. Read
  the rate off your own run rather than quoting one: `join.sh` prints the rate it is actually
  sustaining, and that is the only number that predicts your wait.
- `DENDRA_NODE_IMAGE` is not decoration. Both nodes build from the same Dockerfile, so without it the
  second build **retags `dendra/node:latest`** — the tag the first node's container restarts onto.
  This already happened on this machine: the live node's container references image
  `sha256:790dee8c7616…`, and `docker image inspect` on that id answers **`No such image`**, while
  `dendra/node:latest` now points at `sha256:4233913532d8…`. The image the running node was created
  from no longer exists; a rebuild by anyone else decided what it would come back as.
- Changing `DENDRA_P2P_PORT` changes only what is **published on the host**. The node still advertises
  the port from `external_address`, which this kit does not manage, so a second node on a different
  P2P port is reachable by you and invisible to the network until you set that field.

**Two caveats, both measured, neither of which the guard can fix:**

1. **`--force-recreate` destroys before it asks.** Compose recreates the dependent container *before*
   running the guard. Measured on this file: with a node running, `up -d --force-recreate` from a
   foreign tree left the node **recreated and in `created` state — stopped, and not restarted**
   (plain `up -d` left it `running` and untouched). That is still better than the alternative it
   replaces (a foreign binary writing to your chain state), but on a **bonded** validator it is
   downtime, and downtime is metered: see [Availability and peer
   redundancy](#availability-and-peer-redundancy--read-this-before-you-bond-stake). Recover with
   `docker compose -p dendra-node start node`, then unjail.
   `deploy/join.sh` uses `--force-recreate`, so this is the path a joiner actually takes.
2. **The build happens before the guard runs.** Compose builds every service before it starts any of
   them, so a refused `up -d --build` has already rebuilt (and retagged) the image. Set
   `DENDRA_NODE_IMAGE` *before* you experiment, not after.

## Become a validator (manual step: stake bond)
The node must be **synced** (`catching_up: false` in `/status`). Becoming a validator **locks up stake**,
so it is a deliberate action, never automatic. The steps:

```bash
# 1) an operator key (keep the mnemonic somewhere safe)
docker compose exec node dendrad keys add validator --keyring-backend test

# 2) fund it: external joiner -> testnet faucet/channel; operator bootstrap -> send from the genesis node's
#    'validator' key (the faucet is not enough for a bond that keeps stake distribution <2/3)
# 3) create the validator — SDK 0.50+: via a JSON file (the --amount/--pubkey/... flags were removed):
docker compose exec -T node sh -c 'PK=$(dendrad tendermint show-validator); printf "{\"pubkey\": %s, \"amount\": \"<AMOUNT>udndr\", \"moniker\": \"<MONIKER>\", \"commission-rate\": \"0.10\", \"commission-max-rate\": \"0.20\", \"commission-max-change-rate\": \"0.01\", \"min-self-delegation\": \"1\"}" "$PK" > /tmp/validator.json; dendrad tx staking create-validator /tmp/validator.json --from validator --keyring-backend test --chain-id "$CHAIN_ID" --yes'
```
(Amount: for an operator validator, aim for a distribution where no single validator holds >2/3 of total stake. Gas: min-gas-prices=0 on this testnet.)

## Availability and peer redundancy — read this before you bond stake

Bonding turns a sync problem into a **money** problem. A full node that falls behind just catches up;
a **validator** that falls behind gets jailed and slashed.

**What the chain demands — read it here, not from this page.** The parameters that decide your
exposure are **governed**: they change by vote, and any copy of them written into a document is true
only until the next one. This section therefore gives you the rule and the command, and deliberately
quotes no figure you could act on without checking.

```bash
docker compose exec -T node dendrad query slashing params -o json
```

The same four values are served over REST at `/cosmos/slashing/v1beta1/params`, if the operator
exposes the API. The rule that turns them into a budget lives in the Cosmos SDK, in
`x/slashing/keeper/infractions.go`:

    maxMissed = signed_blocks_window - round(signed_blocks_window x min_signed_per_window)

and the chain jails as soon as `missed_blocks_counter` goes **above** `maxMissed`, so the block that
jails you is the one after it. The product alone is how many blocks you must sign, not how many you
may miss; the two coincide only while `min_signed_per_window` is exactly 0.5, and reading it as the
allowance overstates the allowance as soon as that ratio moves. `slash_fraction_downtime` is what the
jail burns, `downtime_jail_duration` is how long you stay out, and `slash_fraction_double_sign` is the
one no restart ever forgives: a double signature tombstones you.

**Do not do this arithmetic by hand.** From the repository root, `deploy/validator_health.sh` reads
the four parameters off the chain, derives the budget, and reports how much of it you have already
spent — including the case, invisible from your own logs, where you are already jailed:

```bash
bash deploy/validator_health.sh
```

Turning a budget in blocks into one in minutes needs the block interval, and the consensus does not
fix it: it emerges from `timeout_commit` and propagation. Measure it on the chain before you rely on
it: divide the time between two block headers by the number of blocks between them. A figure written
here would be an observation, not a constant.

Whatever that budget works out to on the day you read this, two things do not change: **nothing warns
you**, and the cost is automatic.

- **A validator is not a desktop.** A machine that sleeps, reboots for updates, or gets its Docker
  daemon restarted misses every block while it is down, and a run of missed blocks past the allowance
  jails it. `restart: unless-stopped` brings the container back, but the chain counts the blocks you
  did not sign, whatever your container did afterwards. A container that exited with `ExitCode=0` and
  `OOMKilled=false` was stopped from outside: look for what stops it (sleep, an update, a restart of
  the Docker daemon) first.
- **Measure before blaming the hardware.** `docker stats --no-stream` shows the memory and CPU the
  node uses, and `df` the free space on the chain volume. When all three leave room, the node is being
  stopped or cut off from its peers, and more hardware will not help.

**Peer redundancy is the part the kit cannot fix for you.**

- The operator's `network-info.txt` carries **the same value** in `SEEDS` and in `PERSISTENT_PEERS`:
  `publish_network.sh` assigns one from the other, so the two fields can never disagree. How many
  hosts that value names is a **reading, not a property** - open the file and count. If it names one,
  that is two fields, one machine, one point of failure.
- Peer discovery does not rescue you. `pex = true` is already set in the shipped config, but PEX only
  learns addresses that some other node already knows. When every node reaches the same single host,
  the node logs `We need more addresses. Sending pexRequest` followed by `No addresses to dial.
  Falling back to seeds`, and `config/addrbook.json` keeps one entry. Both are in your own node's log
  and home: read them.
- Count the hosts behind your peers, not the connections. The seed's `/net_info` lists its peers, and
  two entries with the **same `remote_ip`** and the same moniker are one machine holding two
  connections. If every peer resolves to one host, every node depends on it, and any hiccup on that
  host puts every validator on the clock toward the jail threshold.
- Nodes behind home NAT make this worse: with `external_address = ""` the node advertises itself as
  `0.0.0.0:26656`, which nobody can dial, so it can accept no inbound peers and never becomes a
  redundancy option for anyone else. If you can forward port **26656**, set **`DENDRA_EXTERNAL_ADDRESS=<your public host:port>`** in
  `.env` and run `docker compose up -d` (on a node started by hand, with `DENDRA_ADOPT_EXISTING_HOME=1`
  in `.env` as well, see the guard above). The node passes it to `dendrad` as `--p2p.external-address`, so removing the
  variable reverts cleanly — nothing is written into the volume. It **refuses to start** on a
  wildcard, loopback or RFC1918 value rather than gossiping one: peers store what you advertise and
  re-gossip it, so a wrong address is worse than none. And it only helps once the port is genuinely
  reachable from outside.

**So, concretely, before you bond:**

1. Ask the operator for **more than one** seed/persistent peer and put the full comma-separated list
   in `SEEDS` and `PERSISTENT_PEERS`. `node-join.sh` writes each string straight into `config.toml`,
   so a list needs no other change.
2. Run the node on something that stays up — a VPS, not a workstation. Disable sleep and unattended
   reboots.
3. If you cannot guarantee that, **run a full node and do not bond.** An unbonded node that goes
   offline costs nobody anything.

**What to watch** (every minute is reasonable; set the alert well below the budget
`deploy/validator_health.sh` derives for you, not at some figure copied from here):

```bash
# Am I keeping up? catching_up must be false and the height must climb.
curl -s localhost:26657/status | jq '.result.sync_info | {latest_block_height, latest_block_time, catching_up}'

# How many peers do I actually have? 1 means no redundancy; 0 means you are already missing blocks.
curl -s localhost:26657/net_info | jq '.result.n_peers'

# Am I in the consensus set, and am I missing blocks?
docker compose exec -T node dendrad query slashing signing-info "$(docker compose exec -T node dendrad tendermint show-validator)"
```

Read the last command with care: proto3 omits zero-valued fields, so a **missing**
`missed_blocks_counter` or `tombstoned` means *zero* / *false*, while a **failed query** means you
learned nothing at all. Do not let a failed query read as healthy.

> **Applying a change from this kit recreates your container.** These files are the kit, not your
> running node — editing them changes nothing until you re-run `docker compose up -d` in this
> directory (a node started by hand also needs `DENDRA_ADOPT_EXISTING_HOME=1` in `.env`, or the
> `preflight` guard refuses its own chain home), and that **recreates** the container (chain state survives in the named `node-data`
> volume, keys included). The recreation costs a short outage. If you are already bonded, that outage
> counts against your missed-block budget: unjail *after* the restart, not before.
>
> **And it can change the binary under you.** The recreated container starts from the *tag*
> `DENDRA_NODE_IMAGE` (default `dendra/node:latest`), not from the image the old container was built
> from, and a tag is mutable. The running container can reference an image id that `docker image
> inspect` no longer knows (**`No such image`**) while `dendra/node:latest` resolves to another digest:
> something rebuilt the tag while the node was up, and a recreation silently adopts it. On a live chain a validator
> running a **different binary** from its peers recomputes a **different app hash** and diverges from
> consensus. Before recreating a bonded node, know which image the tag points at:
> ```bash
> docker inspect -f '{{.Image}}' dendra-node-node-1     # what is running now
> docker image inspect dendra/node:latest --format '{{.Id}}'   # what it would come back as
> ```
>
> **Recreation also throws away your diagnostic history.** The `docker logs` journal belongs to the
> *container*, not to the volume: recreating it starts an empty json-file log, and everything the old
> container recorded (the jail you are trying to explain, the peer churn before it) is gone. If the
> log is why you are looking, save it first: `docker compose logs --no-color node > node-$(date
> +%F).log`.

## Honest notes
- **`keyring-backend test`** = unencrypted keys on disk, fine for a testnet, **not for real value**.
- **Build not tested in Docker CI**: if the `dendrad` build fails, check
  `./cmd/dendrad` in `chain` (see `docker/README.md`).
- **Persistent state** in the `node-data` volume; deleting it = re-sync from scratch.
- **`docker compose ps` now shows two services.** `preflight` is the guard described above; it is
  expected to sit at `exited(0)` next to a running `node`. `exited(78)` means it refused — read its
  output with `docker compose logs preflight`. It is a one-shot check, not a daemon, and it holds no
  state: nothing breaks if you never look at it.
- A miner (serving GPU inference) ≠ a node: to mine, see `deploy/testnet-miner/`.
