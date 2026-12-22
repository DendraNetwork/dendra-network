# The mainnet miner kit

This folder holds the kit that runs the Go miner on the mainnet.
How a machine joins, including the installers for a bare Linux host and for Windows, is in
[Joining the mainnet](../README.md#joining-the-mainnet). This page is about the kit itself.

The values the genesis fixes are not repeated here. The chain id and the addresses of the network are read from
[`../networks/mainnet.conf`](../networks/mainnet.conf), filled once the genesis exists, and the digest of the genesis
file is pinned in `docker/GENESIS_SHA256`. Below, `<chain id>` stands for the `chain_id` of that file.

## Card memory check

After installation, an hourly task checks for a new card or kit version. When the card is idle and the miner has
just proved its presence, the task briefly stops the miner and its GPU engine. A separate process writes and reads
back two patterns across free device memory, leaving a margin. The miner resumes after the check. A frozen driver
or machine may require a reboot. Without cron the installer makes one attempt.

The miner includes the result, bytes tested and card fingerprint in its signed private hardware report. The test
helps diagnose faults, has no effect on payment and accepts modified cards. Check `memtest.ALERT` in the chain
directory for failures or unread measurements. The log is in `dendra-miner.conf.hardware/memtest.log`.

## Prerequisites

- A Linux host with an NVIDIA card and the NVIDIA container toolkit for GPU mining. A host with enough RAM can instead run a CPU judge without a GPU.
- systemd or a running user crontab for the browser service.
- Docker with Compose v2, plus `git`, `curl` and `ssh-keygen`, and root or `sudo`.
- Python 3 to verify the public RPC when disk space rules out a local node.
- The bootstrap places the repository clone on a signed release tag.
- The address of a wallet you made on your own computer (`dendra1...`).
- Disk room for the model weights. With the judge on, a second model of about 19 GB is downloaded once.
- To judge, plan for the system RAM that `bash deploy/hw_probe.sh --judge-floor-mb` prints, in MB. The kit also checks available memory, physical CPU cores and disk space.

Pass `--no-auto-update` (`-NoAutoUpdate` on Windows) at installation to remove the daily entry from your crontab and
update by hand.

## Project notices

Once a day the kit fetches a short mainnet notice and its signature from `https://dendranetwork.com/notice.json` and `notice.json.sig`. The requests include no machine ID or webhook address. The host checks the installed release key before reading the text. A notice cannot run commands or change the kit.

Read it in **Rig**, **Card** or `dendra-miner status`. An empty signed notice clears the previous one. A notice also ends at its expiry date. If a check fails, the last verified text stays visible until it expires. Check `kit-update.log` and the clock with `date -u`.

To forward notices, unlock the app and set the existing HTTPS health webhook. The kit sends each serial once, with up to two retries on later daily checks. The host app also checks for notices, so they arrive on a machine without cron or automatic updates. The check goes straight to the site and does not use a proxy. To stop these checks, add `DENDRA_NOTICES=0` to the main kit's `.env`. Remove that line to resume. Health alerts keep their own schedule.

## Install

Follow the [mainnet install guide](https://miner.dendranetwork.com/#install). The kit reads your cards and system
memory and selects the model and the judge seat itself. The options below describe the kit that the bootstrap calls.
Without `--yes`, the bootstrap prints the plan and changes nothing.

| Option | Effect |
|---|---|
| `--network mainnet` | Required. The network is read from `deploy/networks/mainnet.conf` of the clone. |
| `--gpus all` | The default for multiple NVIDIA cards. Each supported card gets its own model, key and stake. Use a list such as `--gpus 2,0` to select specific cards in that order. Windows accepts `-Gpus`. |
| `--replace-card OLD,NEW` | Give the absent card’s slot to an unused replacement. Pass both NVIDIA UUIDs, separated by a comma, to this installer with the usual installation options and `--yes`. The old card must be absent and the replacement must still be unassigned. |
| `--judge on` or `--judge off` | Set the judge role when calling this script directly. The bootstrap uses `--judge` or `--no-judge`. |
| `--wallet <address>` | The wallet that is paid. `--wallet new` makes one on your terminal: 24 words, shown once. |
| `--owner <address>` | The same as `--wallet` when it is given alone. |
| `--owner-signs` | The owner's wallet signs the registration, bonds the stake, and alone updates or deletes the miner. |
| `--stake-max <amount>` | A cap on the stake, in udndr (1 DNDR = 1,000,000 udndr). A new installation defaults to `auto`, the amount the chain requires of the role. The primary keeps its cap. With an explicit cap, automatically added slots start with a zero cap and automatic staking off. Allocate part of the machine cap before enabling staking on another slot. |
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

Each card slot gets a Compose project. The display starts at g0, whose project is `dendra-miner-mainnet`.
The next cards are g1, g2 and so on, with project names ending in `-g1`, `-g2` and so on.
On a shared rig the next eligible update keeps the original signing key, stake and history on g0.
The largest card that fits takes that slot. Equal memory is settled by UUID so reboot order cannot change the choice.
The daily check keeps those bindings, pauses an unavailable card and retries it when it returns.
If a shared installation cannot split, the update starts the new release in the shared layout.
The installer shows the reason and saves it in `.card-layout-reason` beside the primary settings. The daily card check retries.
When a card reading fails, a budget verified within 24 hours can authorize only the last verified model.
While the work model is refused, the miner withholds its presence proof, which also affects jury eligibility.
With automatic selection a new card can join the same payout wallet. A list of selected cards stays fixed.
Back up each new slot using the volume and passphrase path in the installer output or the app's Key backups panel.
The containers run as an unprivileged user.

| Service | What it does | When |
|---|---|---|
| `engine-volumes` | Prepares the model volumes, then exits. | Always |
| `ollama` | Serves the mining model. | Mining |
| `model-init` | Downloads the embedder and any mining model, checking pinned weights before the miner starts. | Always, then exits |
| `miner` | Registers, reports and runs the mining or judge duties of this identity. | Always |
| `ollama-cpu`, `judge-model-init` | Run the CPU engine and download the judge model. | Judge on, g0 |
| `node-net`, `upnp`, `node` | A full node with about two weeks of blocks and a 3 GB memory limit. | Node on, g0 |
| `node-rpc-socket`, `node-share` | Share g0's RPC with the other cards on a private Docker bridge. | Node on, g0, with other cards |
| `card-net`, `node-link` | Bring that RPC to the card's loopback address. | Other cards, when g0 shares its node |

For a CPU-only judge, `ollama-cpu` serves the embedder as well. The node is on by default if the declaration
supplies a genesis and peers. `--no-node` turns it off. State sync needs two RPC hosts to agree. With one host the node
replays from genesis unless the release needs a post-upgrade snapshot. The installer checks free space on the Docker
data filesystem and, on WSL, on the backing Windows drive. The disk budget includes the selected roles, each
card slot's private model store (8, 12, 24, 32 or 48 GiB per work model), and a single 20 GiB reserve for the local node.
Allow 2,560 MiB of host RAM per card below 16 GiB and 3,584 MiB per card at or above 16 GiB.
Only the 8 GB class was measured during generation with Ollama 0.34.4 and text-8gb. The engine used
878 MiB of anonymous memory, 116 MiB of shared memory and 31 MiB of kernel memory. The model file cache was reclaimable. The kit also budgets the host, node and CPU judge.
When resources are limited, automatic selection tries the largest cards first.
If the account service reaches its limit for the connection or the network, the affected miners wait until midnight UTC.
The installed miners continue working. If the models fit and the node would exceed that
budget, the installer keeps the miner and judge roles and uses the project's public RPC. Before starting the kit, it
checks over HTTPS that the RPC is synced on the declared chain. An existing node container is removed when Compose
applies that plan. The installer and `dendra-miner status` give the read and required free space. Free space on the
reported disk and rerun the installer with the same options to restore the node from its data volume. Cards use g0's
RPC only while its view of the declared chain is current. They use the public RPC while g0 is absent or catching up.

The kit writes under `$HOME/dendra-miner/<chain id>/`: the settings file `dendra-miner.conf`, the `.env` of the
compose project, and `secrets/keyring-passphrase`. The keys live in the Docker volume `dendra-mainnet-miner-keys`.
Back up each installed card before replacing the disk. Each volume and its matching passphrase go into a separate
encrypted archive. Keep a private copy of the chain directory's settings as well, including the hidden `.env`
files that bind slot numbers to card UUIDs.

```bash
(
  set -e
  volumes=$(docker volume ls -q)
  keys=$(printf '%s\n' "$volumes" | grep -Ex 'dendra-mainnet(-g[1-9][0-9]?)?-miner-keys')
  for volume in $keys; do
    sudo bash deploy/shared/backup-keys.sh backup --network mainnet --dir "$HOME/dendra-miner" --volume "$volume"
  done
)
```

If the signed network's relay requires a token, place it in `secrets/relay-token` under the chain directory.
Use a regular file owned by UID 65532 with mode 0400. Remove `DENDRA_RELAY_TOKEN` from the process environment.
Restart the miner after changing the file. The miner reads it from the read-only secrets mount at startup.

## Open the miner app

The installer starts the miner app as a systemd service. A host without systemd, or an unattended migration that cannot install a system unit, uses the installing user’s crontab. On a Linux desktop, open **Dendra** from the applications menu. On Windows, open **Dendra Miner** for the installed WSL distribution from Start. On a headless rig, open the printed HTTPS address from a device on the same private network. HiveOS also shows it in the miner's version and health line. The app listens on a private interface, or on loopback when the host has none, on TCP port 47860.

```bash
~/.local/bin/dendra --connect
~/.local/bin/dendra --url
~/.local/bin/dendra --fingerprint
docker compose -p dendra-miner-mainnet exec miner dendra-miner status
```

Run the first command on the rig, inside the installed distribution on Windows. On your phone, join the same trusted private network and type the HTTPS address exactly, including brackets around an IPv6 address. The rig signs its own certificate. Before you accept a warning, open the certificate details and compare all 64 SHA-256 digits against the rig, ignoring only letter case and separators. If the digits differ or the browser cannot show them, stop and use a browser that can verify the certificate. Keep the token out of links and messages.

The service chooses one private address. It prefers private IPv4 on the first default route, then another private IPv4, then private IPv6. A loopback address works only on the rig. With several adapters, use the network of the displayed address. After a network change, wait for the service to restart, run the first command again and check the new fingerprint. A cron restart may wait for the next minute. Do not forward this port on your router.

A Linux-only install inside WSL 2 usually cannot be reached from a phone. Open **Dendra Miner** from Windows Start if the shortcut is installed. For LAN access, connect Windows to the trusted home network. From an administrator PowerShell in the verified kit clone, rerun `./deploy/install.ps1 -Network mainnet` with your original distribution and installation options. Review the plan and repeat the same command with `-Yes` to apply it. The installer uses a private Windows IPv4 address and sets a local-subnet rule for mirrored networking or a restricted forward for NAT. Repeat after a change of Windows LAN address. The WSL address from `--local-url` is for the Windows shortcut.

Anyone who can reach the page can read the status, addresses, balances and service activity. Run `~/.local/bin/dendra --token` on the rig to unlock controls in one browser tab. Each successful unlock consumes the token. A restart of the app ends its sessions. These controls assume you trust the programs in your account and the extensions in that browser.

**Rig** lists the installed slots, GPU draw and limits, and mining rewards. Each partial total says how many cards it covers. Select a card for its readings. **Card** shows what may be blocking earnings and suggests the next step. Unlock the controls to run the health check, try a sample answer on the machine, or check a local node's peer connections. Card g0 has the judge switch. On a slot with a graphics card and no judge, the GPU mining controls start or stop that slot's miner. Health alerts use an optional HTTPS webhook that you enter after unlocking. The rig keeps the address in its private `app/alerts.env` and sends a notice when a measured failure starts or clears.

**Earnings** adds up by day every payment the chain made for the card's work, with the part it holds before release. The app reads them from the rig's own node, which keeps the last 14 days of blocks. Stake returns, refunds and the rewards of delegated stake are not counted. GPU presence and pay without a held part name only the wallet. They count for the card when no other miner uses its wallet. When several miners share a wallet, the page shows that pay apart, once for the wallet. Give each card its own payout wallet to get exact figures. The wallet balance covers the entire payout address. The app checks for new payments every ten minutes while running, even with no page open, and keeps 90 days and the total in the private file `app/earnings.json`. After a longer stop it continues where it left off. If the node no longer has those blocks, the page names the period not counted. A new identity starts a new history. When available, the next scheduled release covers held job pay. The chain can defer it or apply it to stake.

Open **Look up a block or a job** for payment details. Enter a block height for a historical reading and a job ID to read its fee held until finality. Transfers to a shared address cover everyone paid there. Held payments released to a recipient and audit events are filtered by miner. The address next to each balance or adjustment identifies its scope.

**Logs** filters the last 40 lines of the selected service and explains known messages. Anyone who can reach the page sees the explanations; the original lines need the access token. Treat service output as private. The app withholds suspicious lines, but cannot recognize every possible secret in arbitrary text. **Updates** shows the installed release, the last verified candidate, the last scheduled visit and the recorded result.

**Start**, **Stop** and **Restart** identify the slot and the effect before confirmation. Stop and Stop GPU mining interrupt a pending start, restart or test on that slot. A judge switch keeps running through an app restart. Reload Card to see the result and any failure reason. The browser remains available while the computing container is stopped. For service startup errors, read `journalctl -u dendra-miner-app.service` on the rig. On a cron-managed installation, check the app line in `crontab -l`. Wallet signing and recovery use the wallet's own tools.

To stop every card in the installation from a terminal, run `bash deploy/mainnet-miner/control.sh stop` from the clone. Pass the same `--dir` as at installation if you chose a custom directory. Start the miner again from the app. On WSL, the daily updater skips a stopped miner.

## Status and logs

The miner checks free space hourly and writes a warning with the reading, the floor and what to free. Read the `disk` block in `status --json` or the checks in `status --hourly`. The floor reserves space for the kit and the local node. The installer checks space for model downloads. On WSL, the offline hardware reader measures the Windows backing drive through a read-only mount. A missing or stale disk reading is shown as unknown. The readings cover each miner's own state and its local node. They leave out other card slots and separate Docker image stores.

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

The updater installs a newer signed release of the same consensus epoch and replays your saved options. If that
fails, it restores the prior release. For a voted upgrade, the watcher switches the local node at the confirmed
halt and the updater replays the install after the node applies it. Accept a change of signing keys by hand with
`--accept-new-signers`. The run is logged in `kit-update.log`, in the kit's directory.

A kit installed before the daily update existed does not update itself: run the updater by hand once, and the daily
update takes over. The [update guide](https://miner.dendranetwork.com/update/#update) shows how to run it by hand. The
header of [`kit_update.sh`](kit_update.sh) describes the daily run and the commands for a manual one.

The installer adds a daily entry to your crontab when cron is running. If systemd can start cron, the plan names the service and `--yes` enables and starts it. Otherwise the installer prints the update command for your installation.
The local miner application shows the age of the last scheduled run. It shows “not running” before the first visit and after 48 hours without one. On a headless host you can read the UTC timestamp in `kit-update.last` beside `kit-update.log`. Manual runs leave that timestamp untouched.

On update, the kit reads the cards again and removes an outgoing work model after the replacement is declared. Pass the same `--dir` as at install if you changed it.

## Port

The node starts making outbound connections after it verifies genesis. It listens on TCP 26656 inside the kit. Set
`DENDRA_P2P_PORT` to change the host port and `DENDRA_WAN_PORT` to choose the external port on the router.
Both ports must be between 1024 and 65535. Give each rig sharing a router its own external port. Keep the node RPC on loopback.

The kit checks the router mapping every minute. It can also use a public IPv4 interface as a callback candidate. For a manual forward, send the WAN port to the
host port and set `DENDRA_EXTERNAL_ADDRESS` to the public name or address and WAN port. Enclose IPv6 addresses in
brackets. You can use a manual mapping with `--no-upnp`. On Windows, run `deploy/install.ps1` to set up NAT
forwarding or the mirrored-network firewall rule. It accepts `-PeerPort`, `-WanPort` and `-ExternalAddress`.

If the router cannot send one rig's traffic back through another rig's WAN port, set `DENDRA_LAN_PEERS`
on both rigs to comma-separated `node_id@private-address:host-port` entries for their LAN neighbors. The node
uses these routes only for identities with a current entry in the signed witness directory. The private routes stay
on the rig. For an operator-managed TCP relay, set `DENDRA_P2P_RELAY=on` and route the witness request through
the same public IP as the forwarded port. The status identifies that endpoint as relayed.

Read the `p2p` section of `dendra-miner status --json` for the candidate address, current sessions and last callback.
When the signed network configuration names a witness, it connects back and checks the chain and the node identity.
The node advertises the confirmed IP and port after a successful callback. A proof expires after three minutes. If your ISP shares your IPv4 address, ask for a port or use globally routed IPv6.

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

Uninstall checks the registration of each card before stopping any service. It removes the card projects, their model
weights and the kit's daily update entry. A registered miner or an unreadable registration requires
`--keep-registration`. Every key volume, passphrase, settings file and state volume stays on disk. The plan lists
the backup command for each key and the commands for removing retained data volumes. Use `crontab -e` to remove
any hand-written update entry the plan identifies. Mainnet uninstall refuses `--delete-keys`.

Uninstall leaves the registration in place. To leave the chain, use the `dendra-miner exit` flow. It drains new work, then submits the deletion after the service stops and the chain permits exit. With `--owner-signs`, the owner signs the deletion.
