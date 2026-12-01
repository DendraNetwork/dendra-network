# The mainnet miner kit

This folder holds the kit that runs the Go miner on the mainnet, which starts on 1 December 2026, 12:00 UTC. The
kit is release `v1.0.0`, published after the genesis; before it is published, the installer refuses the mainnet. How a
machine joins, including the installers for a bare Linux host and for Windows, is in
[Joining the mainnet](../README.md#joining-the-mainnet). This page is about the kit itself.

The values the genesis fixes are not repeated here. The chain id and the addresses of the network are read from
[`../networks/mainnet.conf`](../networks/mainnet.conf), filled once the genesis exists, and the digest of the genesis
file is pinned in `docker/GENESIS_SHA256`. Below, `<chain id>` stands for the `chain_id` of that file.

## Prerequisites

- A Linux host with an NVIDIA card and the NVIDIA container toolkit.
- Docker with Compose v2, plus `git`, `curl` and `ssh-keygen`, and root or `sudo`.
- A clone of the repository checked out on one release tag `vX.Y.Z`.
- The address of your wallet (`dendra1...`), or a terminal on a machine you own to make one.
- Disk room for the model weights. With the judge on, a second model of about 19 GB is downloaded once.
- With the judge on, enough system memory: `bash deploy/hw_probe.sh --judge-floor-mb` prints the floor in MB.

## Install

Run from the root of the clone. Without `--yes` the script prints its plan and changes nothing.

```bash
bash deploy/mainnet-miner/install.sh --network mainnet --model text-8gb --judge off --wallet dendra1...          # plan
bash deploy/mainnet-miner/install.sh --network mainnet --model text-8gb --judge off --wallet dendra1... --yes    # install
```

| Option | Effect |
|---|---|
| `--network mainnet` | Required. The network is read from `deploy/networks/mainnet.conf` of the clone. |
| `--model <id>` | Required. The class of your card: `text-8gb`, `text-12gb`, `text-24gb`, `text-32gb` or `text-48gb`. |
| `--judge on` or `--judge off` | Required. Whether this machine also takes a judge seat. |
| `--wallet <address>` | The wallet that is paid. `--wallet new` makes one on your terminal: 24 words, shown once. |
| `--owner <address>` | The same as `--wallet` when it is given alone. |
| `--owner-signs` | The owner's wallet signs the registration, bonds the stake, and alone updates or deletes the miner. |
| `--stake-max <amount>` | A cap on the stake, in udndr (1 DNDR = 1,000,000 udndr). The default is `auto`: the amount the chain requires of the role. |
| `--no-auto-stake` | The kit stakes nothing from your pay. |
| `--no-node` | No full node on this machine: the miner reads the network's node. |
| `--no-upnp` | No port request to the router. |
| `--node <url>` | A node address for the settings file: `https://`, or `http://` and `tcp://` to this machine only. |
| `--dir <path>` | The base directory (default `$HOME/dendra-miner`). |
| `--accept-new-signers` | Accept a signing key file other than the one recorded at the first install, after you compared its fingerprints. |
| `--yes` | Apply the plan. |

`bash deploy/mainnet-miner/install.sh --help` prints the full reference.

With `--yes` the script first checks the release, and refuses on any doubt: the chain's consensus epoch is read over
https, the signature of the release tag is verified against `docker/RELEASE_SIGNERS`, revocations are fetched, and the
miner image is the one the release signs. On a first install the fingerprints of the signing keys are printed: compare
them with the ones the project publishes.

## What the kit starts

One Docker Compose project, `dendra-miner-mainnet`, whose containers run as an unprivileged user.

| Service | What it does | When |
|---|---|---|
| `engine-volumes` | Prepares the model volumes, then exits. | Always |
| `ollama` | The inference engine of the served model. | Always |
| `model-init` | Downloads the model and the embedder and checks their weights against fixed digests; the miner stays stopped if they differ. | Always, then exits |
| `miner` | The miner: registration, requests, reveals, reports and the judge seat. | Always |
| `ollama-cpu`, `judge-model-init` | The judge's engine, on the CPU, and the download of its model. | `--judge on` |
| `node-net`, `upnp`, `node` | A full node that starts from a state sync, keeps about two weeks of blocks and is limited to 3 GB of memory. | Unless the node is off |

The node is on by default. It stays off with `--no-node`, when the network declaration names no state sync server, or
when the judge is on and the machine has less than 29 GB of system memory.

The kit writes under `$HOME/dendra-miner/<chain id>/`: the settings file `dendra-miner.conf`, the `.env` of the
compose project, and `secrets/keyring-passphrase`. The keys live in the Docker volume `dendra-mainnet-miner-keys`.
Back up that volume and the passphrase file together; this writes them into one encrypted archive:

```bash
sudo bash deploy/testnet-miner/backup-keys.sh backup --network mainnet --dir "$HOME/dendra-miner"
```

## Status and logs

```bash
docker compose -p dendra-miner-mainnet exec miner dendra-miner status --json   # progress, and why it waits
docker compose -p dendra-miner-mainnet logs -f miner                     # logs of the miner
docker compose -p dendra-miner-mainnet logs model-init                   # the model download and its checks
```

Each container keeps at most five log files of 20 MB.

## Updates

```bash
bash deploy/mainnet-miner/kit_update.sh --plan    # the plan only
bash deploy/mainnet-miner/kit_update.sh           # plan, then apply
```

The update moves the clone to a newer signed release of the same consensus epoch, runs the install again with the
options you recorded, and goes back to the previous release if that run fails. A release of a higher epoch belongs to
a governed upgrade and is not taken by this script. A change of signing keys is not followed either: it is accepted by
hand with `--accept-new-signers`. The run is logged in `kit-update.log`, in the kit's directory.

The kit schedules nothing. The header of [`kit_update.sh`](kit_update.sh) shows a crontab line with `--cron`, for you
to add and to remove. Pass the same `--dir` as at install if you changed it.

## Port

With the node on, TCP port 26656 is published for the node's peers, and it is the one port the kit publishes. By
default the kit asks your router to forward it, over UPnP. With `--no-upnp` no request is made: the node still reaches
its peers but receives none. The node's RPC stays on this machine. On Windows, `install.ps1` forwards the port.

[`upnp.sh`](upnp.sh) takes the router forward off, and no other:

```bash
bash deploy/mainnet-miner/upnp.sh remove
```

The uninstaller below runs it for you.

## Removal

```bash
bash deploy/uninstall.sh --network mainnet          # plan only
bash deploy/uninstall.sh --network mainnet --yes    # remove the miner, keep its keys
```

It removes the containers, the images and the two model volumes. Every other volume of the project (keys, state, node
data) stays, with the settings and the passphrase.
While the miner is registered, `--yes` is refused unless you add `--keep-registration`. `--delete-keys` first makes an
encrypted archive of the keys and the passphrase, and is refused for a registered miner. The header of
[`../uninstall.sh`](../uninstall.sh) gives every case.

Removing the kit does not take the miner off the chain, and the miner program has no command yet that deregisters it:
`dendra-miner exit` answers that it is not ported. With `--owner-signs`, the owner's wallet is the one that updates or
deletes the miner.
