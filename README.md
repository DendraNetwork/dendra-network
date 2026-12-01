# Dendra ($DNDR)

Dendra is a sovereign Layer-1 chain whose useful work is AI inference: miners serve open-weight models on their GPUs
and are paid in DNDR. A drawn jury of judges re-checks a sample of answers, and a convicted miner loses held pay and
part of its stake.

An audit concludes only with at least `audit_min_quorum` judges (4 at genesis), and the jury excludes the miner under
audit. A slash needs at least two thirds of the jury's anchored seats, so
a minority verdict cannot slash an honest miner.

**Mainnet genesis: 1 December 2026, 12:00 UTC.** The mainnet kit is release `v1.0.0`, published after it. Earlier
releases do not join the mainnet.

## Mine

On Linux with Docker and an NVIDIA GPU:

```bash
git clone https://github.com/DendraNetwork/dendra-network.git && cd dendra-network
git checkout v1.0.0
bash deploy/mainnet-miner/install.sh --network mainnet --model text-8gb --judge off --wallet new
```

This prints a plan and changes nothing; add `--yes` to install.

- `--model`: your card's class, `text-8gb`, `text-12gb`, `text-24gb`, `text-32gb` or `text-48gb` (take the lower).
- `--wallet`: the mainnet kit asks for the address of your wallet, or makes one with `new`.
- `--judge on`: also judge, on the CPU; `bash deploy/hw_probe.sh --judge-floor-mb` prints the RAM needed, in MB.

No stake for 30 days; it then rises until day 60, to 20 DNDR for a miner, 10 DNDR for a judge only. Except in owner
mode, pay stays on the machine's own key until your role's minimum is reached, then goes to your wallet;
`dendra-miner sweep` moves there what that key holds beyond the stake still missing. `--no-auto-stake` pays your
wallet from day one and stakes nothing. Under the minimum, part of the first 60 days' pay is held for at least 14
days. [Details](docs/overview.md#join-the-public-network).

## Verify a kit

In your clone, require a good signature for releases@dendranetwork.com (the signers file comes from that clone):

```bash
git -c gpg.program=/bin/false -c gpg.x509.program=/bin/false -c gpg.ssh.allowedSignersFile=docker/RELEASE_SIGNERS verify-tag refs/tags/v1.0.0
```

The `dendra=` line of `docker/GENESIS_SHA256` must equal this digest:

```bash
curl -s https://api.dendranetwork.com/genesis.json | sha256sum
```

## Supply

10,000,000 DNDR at genesis, with no mint. At launch the project runs the only validator; a governance vote opens
outside validators and public delegation.
Genesis allocation: reserve 30% / community 28% / treasury 20% / startup 10% / validator 7% / team 5%.

## Links

[Website](https://dendranetwork.com) · [Docs](https://docs.dendranetwork.com) ·
[Miner guides](https://miner.dendranetwork.com) (Windows too) · [Explorer](https://explorer.dendranetwork.com) ·
[Discord](https://discord.gg/bFc4kqBXW4) · [Litepaper](docs/litepaper.md) · [Verification](docs/verification.md) ·
[Contributing](CONTRIBUTING.md) · [Security](SECURITY.md) (report privately) · [License](LICENSE) ·
[Notice](NOTICE)
