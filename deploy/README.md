# Running Dendra — node, miner, validator

Start here to join the mainnet as a miner, judge or full node.

## Joining the mainnet

The install examples below install the newest signed release, listed under
[Releases](https://github.com/DendraNetwork/dendra-network/releases/latest). The `v0.x` releases cannot join the mainnet.

A machine of the mainnet kit serves a model on an **NVIDIA card**. A judge is added beside the miner on a machine with
enough system RAM (`bash deploy/hw_probe.sh --judge-floor-mb` prints the floor in MB). On a machine with
several cards, a first installation gives each card that has room a miner of its own, with its own model, key and stake
([several cards](mainnet-miner/README.md#several-cards)). On an installed machine, `--gpus all` (`-Gpus all` on Windows)
adds the further cards. Only the first slot can run the judge and node. The kit checks RAM, CPU and disk before enabling the judge. Use `--judge` or `--no-judge` to set the judge
seat explicitly. A host with enough RAM can run a CPU judge without a usable card; mining still needs the card, and
`deploy/install.sh` refuses a host that can do neither. On Linux, pass `--no-gpu --judge` to run a CPU judge on a
machine whose NVIDIA card cannot serve a supported model.

### Mainnet: install

On Ubuntu or Debian, download [`install.sh`](install.sh) from the repository's `main` branch, read it, then run
it. It prepares the host, places the clone on a signed release tag, never on `main`, and hands over to the mainnet
miner kit. Pass the address of your wallet with `--owner`. This example leaves the judge seat off:

```bash
curl -fsSLO https://raw.githubusercontent.com/DendraNetwork/dendra-network/main/deploy/install.sh
less install.sh
bash install.sh --network mainnet --no-judge --owner dendra1...          # plan only
bash install.sh --yes --network mainnet --no-judge --owner dendra1...    # install
```

On Windows, download [`install.ps1`](install.ps1) the same way, read it, then run it in PowerShell:

```powershell
powershell -ExecutionPolicy Bypass -File .\install.ps1 -Network mainnet -NoJudge -Owner dendra1...
powershell -ExecutionPolicy Bypass -File .\install.ps1 -Yes -Network mainnet -NoJudge -Owner dendra1...
```

### Mainnet: day to day

```bash
docker compose -p dendra-miner-mainnet exec miner dendra-miner status --json   # progress, and why it waits
docker compose -p dendra-miner-mainnet logs -f miner                           # logs
docker compose -p dendra-miner-mainnet exec miner dendra-miner sweep           # move to your wallet what the stake does not need
docker compose -p dendra-miner-mainnet exec miner dendra-miner wallet recover  # guided recovery after a loss
```

Back up, together, the Docker volume `dendra-mainnet-miner-keys` and the file
`$HOME/dendra-miner/dendra/secrets/keyring-passphrase` (read it with `sudo cat`). They hold the machine's key.

### Mainnet: updates and removal

Update from the clone the kit was installed from:

```bash
bash deploy/mainnet-miner/kit_update.sh --plan    # the plan only
bash deploy/mainnet-miner/kit_update.sh           # plan, then apply
```

It moves to the newest signed release tag of the same consensus epoch, replays the options of your install and goes
back to the previous release if that fails. A release of a higher epoch belongs to a governed upgrade and is not
taken. The installer schedules one visit a day, tests it and says on its last line whether it works, so the kit updates itself.
The visits are made by cron, which `--yes` can enable and start through systemd, by a systemd timer where no cron runs, or
by a background process where neither exists. Every installation and every update turns the schedule on:
`--no-auto-update` (`-NoAutoUpdate` on Windows) is still accepted and no longer turns it off on the mainnet. A computer
that was off at the hour makes its visit when it comes back. The local miner application shows the last visit and its
result, and says when no visit has come for 48 hours.

A kit installed before the daily update existed does not update itself: run the updater by hand once, and the daily
update takes over. The [update guide](https://miner.dendranetwork.com/update/#update) shows the manual steps.

Removal:

```bash
bash deploy/uninstall.sh --network mainnet          # plan only
bash deploy/uninstall.sh --network mainnet --yes    # remove an unregistered miner, keep its keys
```

The keys, the settings and the passphrase stay, and the command that backs the keys up is printed. While the miner is
registered, `--yes` is refused unless you add `--keep-registration`; `--delete-keys` makes an encrypted archive first
and is refused for a registered miner. On Windows the same removal is `.\install.ps1 -Uninstall -Network mainnet`,
then `-Yes` to apply it.

The mainnet guides are at [miner.dendranetwork.com](https://miner.dendranetwork.com). Outside validators are closed
at launch, until a governance vote opens them.

### Restart an existing node

Run these commands from the node kit directory, `deploy/node-kit` in the published tree. If your
settings are still in `deploy/testnet-node/.env`, copy that file into the new kit with access restricted
to your account. Use the first command only when migrating a node installed by v1.0.3 or earlier
that uses the default image.

```bash
docker tag "$(docker inspect -f '{{.Image}}' "$(docker compose ps -q node)")" dendra.invalid/node:latest
docker compose up -d --no-build
```

### Join as a validator

From a signed release, use the configuration URL and the minimum gas price in `deploy/networks/mainnet.conf`.

```bash
export DENDRA_MIN_GAS_PRICES="$(sed -n 's/^min_gas_price=//p' deploy/networks/mainnet.conf)"
CONFIG_URL=https://api.dendranetwork.com/network-info.txt bash deploy/join.sh --network mainnet --validator --statesync
```

On a new host, `bash deploy/install.sh --network mainnet --validator --yes` prepares the host and calls
the same validator script. Joining syncs the node. Bonding requires a separate transaction.

### Restart an existing node

Run these commands from the node kit directory, `deploy/node-kit` in the published tree.
Use the first command only when migrating a node installed by v1.0.3 or earlier
that uses the default image.

```bash
docker tag "$(docker inspect -f '{{.Image}}' "$(docker compose ps -q node)")" dendra.invalid/node:latest
docker compose up -d --no-build
```
