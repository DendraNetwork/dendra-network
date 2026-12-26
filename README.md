# Dendra ($DNDR)

Dendra is a sovereign Layer-1 chain whose useful work is AI inference: miners serve open-weight models on their GPUs
and are paid in DNDR. A drawn jury of judges re-checks a sample of answers, and a convicted miner loses held pay and
part of its stake.

An audit concludes only with at least `audit_min_quorum` judges (4 at genesis), and the jury excludes the miner under
audit. A slash needs at least two thirds of the jury's anchored seats, so
a minority verdict cannot slash an honest miner.

**Mainnet genesis: 1 December 2026, 12:00 UTC.** The first mainnet kit, `v1.0.0`, was published after it. Install the
[latest release](https://github.com/DendraNetwork/dendra-network/releases/latest): the bootstrap below picks the
newest signed one that runs the rules the network declares. The `v0.x` releases belong to the testnet and do not
join the mainnet.

## Mine

On Ubuntu or Debian with an NVIDIA card, download the bootstrap, then read it:

```bash
curl -fsSLO https://raw.githubusercontent.com/DendraNetwork/dendra-network/main/deploy/install.sh
less install.sh
bash install.sh --network mainnet --no-judge --owner dendra1...
```

The bootstrap asks for the address of your wallet. Put it in place of `dendra1...`.
The last command prints the plan. Add `--yes` to apply it.
The kit sizes the model for the smallest card by default. On Linux, add `--gpus all` to run a separate identity and model on each card.
For Windows and the judge role, see the [miner guide](https://miner.dendranetwork.com/#install).

No stake before 1 February 2027; it then rises until 1 March 2027, to 20 DNDR for a miner, 10 DNDR for a judge only. Except in owner
mode, pay stays on the machine's own key until your role's minimum is reached, then goes to your wallet;
`dendra-miner sweep` moves there what that key holds beyond the stake still missing. `--no-auto-stake` pays your
wallet from day one and stakes nothing. Until 1 March 2027, under the minimum, half of each job or jury payment is held for at least 14
days. [Details](docs/overview.md#join-the-public-network).

## Verify a kit

In your clone, which sits on the release tag the installer placed it on, require a good signature for
releases@dendranetwork.com for that tag (the signers file comes from that clone):

```bash
git -c gpg.program=/bin/false -c gpg.x509.program=/bin/false -c gpg.ssh.allowedSignersFile=docker/RELEASE_SIGNERS verify-tag "refs/tags/$(git describe --tags --exact-match)"
```

The `dendra=` line of `docker/GENESIS_SHA256` must equal this digest:

```bash
curl -s https://api.dendranetwork.com/genesis.json | sha256sum
```

## Container images

The images on the [packages page](https://github.com/DendraNetwork?tab=packages&repo_name=dendra-network) carry the
version of the release that built them. The kit's installer picks the miner and node images by digest, so a miner
never pulls them by hand; the cloud miner image is the one exception, since a rented pod takes its full reference
from the release's checksum-listed `cloud-image.txt` (see `deploy/cloud/README.md`).

| Image | What it is |
|---|---|
| `dendra-miner-go` | The miner, installed by the kit |
| `dendra-node` | A full node of the chain, for x86-64 and arm64 |
| `dendra-miner-cloud` | The miner and its model server in one container, for a rented GPU pod |
| `dendra-gateway` | Project server: the public API that takes requests |
| `dendra-relay` | Project server: carries the encrypted messages between the gateway and the miners, without reading them |
| `dendra-rpc-gate` | Project server: filters the public access to the chain's node |
| `dendra-accounts` | Project server: opens the on-chain account of a new machine, so it can sign its first transaction |
| `dendra-miner` | Retired: the Python miner of the testnet that ended on 7 November 2026 |

The project servers are published so that anyone can check what the network's host runs; you do not need them to mine.

## Supply

10,000,000 DNDR at genesis, with no mint. At launch the project runs the only validator; a governance vote opens
outside validators and public delegation.
Genesis allocation: reserve 30% / community 28% / treasury 20% / startup 10% / validator 7% / team 5%.

## Links

[Website](https://dendranetwork.com) · [Docs](https://docs.dendranetwork.com) ·
[API quickstart](docs/INTEGRATOR-QUICKSTART.md) ·
[Miner guides](https://miner.dendranetwork.com) · [Explorer](https://explorer.dendranetwork.com) ·
[Discord](https://discord.gg/bFc4kqBXW4) · [Litepaper](docs/litepaper.md) · [Verification](docs/verification.md) ·
[Contributing](CONTRIBUTING.md) · [Security](SECURITY.md) (report privately) · [License](LICENSE) ·
[Notice](NOTICE)
