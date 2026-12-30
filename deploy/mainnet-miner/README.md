# The mainnet miner kit

This folder holds the kit that runs the Go miner on the mainnet.
How a machine joins, including the installers for a bare Linux host and for Windows, is in
[Joining the mainnet](../README.md#joining-the-mainnet). This page is about the kit itself.

The values the genesis fixes are not repeated here. The chain id and the addresses of the network are read from
[`../networks/mainnet.conf`](../networks/mainnet.conf), filled once the genesis exists, and the digest of the genesis
file is pinned in `docker/GENESIS_SHA256`. Below, `<chain id>` stands for the `chain_id` of that file.

## Card memory check

After installation, an hourly task checks for a new card or kit version. It tests an idle card once the miner has just
proved its presence: a separate process writes and reads back two patterns across free device memory, leaving a margin.
A registered miner keeps serving during the check, and the card goes back to it when a job arrives. Before
registration, the task stops the miner and its GPU engine for the check, then starts them again. A frozen driver or
machine may require a reboot. Without a schedule the installer makes one attempt.

The miner includes the result, bytes tested and card fingerprint in its signed private hardware report. The test
helps diagnose faults, has no effect on payment and accepts modified cards. Check `memtest.ALERT` in the chain
directory for failures or unread measurements. The log is in `dendra-miner.conf.hardware/memtest.log`.

## Prerequisites

Every NVIDIA card with 8 GB or more is compatible. There is no upper limit.
The kit supports NVIDIA only for now. Support for other brands is coming.
It picks the best model for your machine and keeps it up to date.

- A Linux host with an NVIDIA card and the NVIDIA container toolkit for GPU mining. A host with enough RAM can instead run a CPU judge without a GPU.
- systemd or a running user crontab for the browser service.
- Docker with Compose v2, plus `git`, `curl` and `ssh-keygen`, and root or `sudo`.
- Python 3 to verify the public RPC when disk space rules out a local node.
- The bootstrap places the repository clone on a signed release tag.
- The address of a wallet you made on your own computer (`dendra1...`).
- Disk room for the model weights. With the judge on, a second model of about 19 GB is downloaded once.
- To judge, plan for the system RAM that `bash deploy/hw_probe.sh --judge-floor-mb` prints, in MB. The kit also checks available memory, physical CPU cores and disk space.

The kit updates itself: see [Updates](#updates). `--no-auto-update` (`-NoAutoUpdate` on Windows) is still accepted and no
longer turns that off.

## Project notices

Once a day the kit fetches a short mainnet notice and its signature from `https://dendranetwork.com/notice.json` and `notice.json.sig`. The requests include no machine ID or webhook address. The host checks the installed release key before reading the text. A notice cannot run commands or change the kit.

Read it in **Rig**, **Card** or `docker exec dendra-miner-mainnet-miner-1 dendra-miner status`. An empty signed notice clears the previous one. A notice also ends at its expiry date. If a check fails, the last verified text stays visible until it expires. Check `kit-update.log` and the clock with `date -u`.

To forward notices and health alerts, give the kit an HTTPS webhook. There are two places for it:

1. Unlock the app and save the address under **Health alerts**. This setting decides as soon as it exists. If you save an empty address, alerts stay off whatever the `.env` says.
2. Without a setting in the app, add one line to the main kit's `.env`, without quotes, such as `DENDRA_MINER_ALERT_URL=https://alerts.example/your-webhook`. It covers every card, needs no restart, and an update keeps it. Lines in the `.env` of the other cards are not read.

Both pass the same check: HTTPS, 700 characters at most, no spaces, user name or `#` part, and no address of this machine. Docker Compose also reads the `.env`, so the address there cannot hold a quote or a `$` sign. Write `%24` for a `$`. An update turns such a line into a comment that starts with `# Refused alert address:`. Write the corrected line in its place. The app says when it refuses the address, without showing it. To go back from the app to the `.env` line, delete `app/alerts.env` in the kit's folder. The kit sends each serial once, with up to two retries on later daily checks. The host app also checks for notices, so they arrive on a machine without cron or automatic updates. The check goes straight to the site and does not use a proxy. To stop these checks, add `DENDRA_NOTICES=0` to the main kit's `.env`. Remove that line to resume. Health alerts keep their own schedule.

For a notification in your browser, open **Rig** or **Card** and click **Notify me of project notices**. The browser asks for permission. It then shows each notice once, for as long as a page of the app stays open, even in a background tab. The text comes only from a notice whose signature the host has checked. Click the button again to stop. Some phone browsers cannot show notifications from a page, and the app says so.

## Install

Follow the [mainnet install guide](https://miner.dendranetwork.com/#install). The kit reads your cards and system
memory and selects the model and the judge seat itself. The options below describe the kit that the bootstrap calls.
Without `--yes`, the bootstrap prints the plan and changes nothing.

| Option | Effect |
|---|---|
| `--network mainnet` | Required. The network is read from `deploy/networks/mainnet.conf` of the clone. |
| `--gpus all` | One miner for each supported card that has room, each with its own model, key and stake ([several cards](#several-cards)). A first installation does this by default. On an installed machine it is your yes to a miner for each further card. A list such as `--gpus 2,0` takes those cards alone, in that order. Windows accepts `-Gpus`. |
| `--replace-card OLD,NEW` | Give the absent card’s slot to an unused replacement. Pass both NVIDIA UUIDs, separated by a comma, to this installer with the usual installation options and `--yes`. The old card must be absent and the replacement must still be unassigned. |
| `--judge on` or `--judge off` | Set the judge role when calling this script directly. The bootstrap uses `--judge` or `--no-judge`. |
| `--wallet <address>` | The wallet that is paid. `--wallet new` makes one on your terminal: 24 words, shown once. |
| `--owner <address>` | The same as `--wallet` when it is given alone. |
| `--owner-signs` | The owner's wallet signs the registration, bonds the stake, and alone updates or deletes the miner. |
| `--stake-max <amount>` | A cap on the stake, in udndr (1 DNDR = 1,000,000 udndr). A new installation defaults to `auto`, the amount the chain requires of the role. The primary keeps its cap. With an explicit cap, automatically added slots start with a zero cap and automatic staking off. Allocate part of the machine cap before enabling staking on another slot. |
| `--no-auto-stake` | Disables automatic top-ups. If the app saved a minimum or target, choose Off there first. Registration still requires the stake set by the chain. |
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

## Several cards

On a machine with several NVIDIA cards, each card that is served has a miner of its own, with its own model, key and stake.
The plan names the cards that get a miner. It also names each card that waits, with what the kit read, what the card
needs and what to do. A card that waits stops no other card, and the daily visit looks at it again.

| A card waits when | What it needs |
|---|---|
| Another program uses its memory | 6,977 MiB free on the card, which is what the smallest model takes. The kit leaves that program and that card alone. |
| The system memory is short | 2,560 MiB for a card under 16 GiB and 3,584 MiB from 16 GiB up, beside 2,048 MiB for the system, 3,264 MiB for the local node and 19 GiB for the judge. The kit reads the total and the available memory. |
| The disk is short | 4 GiB for the kit and one model for each card (8, 12, 24, 32 or 48 GiB), beside 20 GiB for the judge's model and 20 GiB for the node. When a card's model is already on this machine, the measured size of that copy counts instead. |
| Its memory cannot be read, or Docker cannot hand it to a container | A card that answers `nvidia-smi`. |
| It is too small | 8,029 MiB of memory in total. No model of the network fits a smaller card. |

A machine that already mines with one of its 8 cards of 8 GB, without a judge, goes up to this many:

| System memory | Free disk | No node | A node to keep |
|---|---|---|---|
| 8 GB, 6 GB of it available | 56 GiB | 2 | 1 |
| 16 GB, 13 GB of it available | 60 GiB | 5 | 4 |
| 96 GB, 91 GB of it available | 60 GiB | 7 | 4 |
| 96 GB, 91 GB of it available | 96 GiB | 8 | 8 |

A first installation keeps more memory aside, so it can start with one card less. A daily visit then adds that card.

Each miner locks its own stake, so the kit asks before it adds one. Once you have agreed to one miner for each card, a card
that comes free or that you add later gets its miner at a daily visit. A first installation on several cards does that: its
plan names the cards, and `--yes` accepts them. The answer is kept as `DENDRA_CARDS_AGREED=all` in the `.env` file.

Without that yes, an update or a daily visit registers no miner for a further card and locks nothing. The installer, the
update log and the miner app then say how many more cards are supported, what each one locks and the command that adds them:
the options of your installation with `--gpus all --yes`. Without `--yes` that command shows which cards fit in the memory
and on the disk that are free. On HiveOS you add the line `GPUS=all` to the flight sheet instead. To choose the cards
yourself, give their numbers with `--gpus`. The kit then keeps to those cards.

An update replaces the miners that work and adds none in the same step. The cards that wait for a miner are looked at ten
minutes later, once the release is confirmed.

When a card is gone and another one appears, you may have exchanged them. The new card can take over the miner of the old
one, with its key and its stake, with `--replace-card <old>,<new>`. The kit names that command, and gives the new card a
miner of its own only at the visit of the next day.

By default each card’s machine key creates the miner and controls its stake. The payout wallet cannot recover that key.
Only with `--owner-signs` does the signing wallet control the stake. In that mode the kit makes no automatic top-ups.

Every hour, the kit can stake the machine key’s balance, including transfers, minus a fee reserve, up to the requirement 48 hours ahead (from ramp start if later) or a higher target.
It cannot debit your external wallet. A numeric `--stake-max` limits top-ups. The app’s saved choice takes precedence over
the installer setting. Choose **Off** on the card’s Stake page to stop top-ups. Registration still needs the stake the
chain requires. Fund the card’s key for that amount and fees when needed. A new card follows the first card’s choice, also
one made in the app: with top-ups off there, or when that choice cannot be read, it starts with them off. It never copies a target.

The Stake page reads the withdrawal delay from the chain (`unbonding_seconds`). The first due date runs from the block
that accepts the withdrawal. An open job can delay payment by an hour at a time. The amount remains subject to penalties
until the chain pays the creator.

When every card is in use on a first installation, the kit still installs one miner. It starts paused and works once its
card is free.

## What the kit starts

Each card slot gets a Compose project. The display starts at g0, whose project is `dendra-miner-mainnet`.
The next cards are g1, g2 and so on, with project names ending in `-g1`, `-g2` and so on.
A rig with one miner for all its cards keeps that miner until you say yes to one for each card. Its signing key, stake and
history then stay on g0, and one miner for all the cards still works while another program fills some of them.
The largest card that fits takes that slot. Equal memory is settled by UUID so reboot order cannot change the choice.
The daily check keeps those bindings, pauses an unavailable card and retries it when it returns.
If none of its cards has room for a miner of its own, the new release starts with the one miner. The installer shows the
reason and saves it in `.card-layout-reason` beside the primary settings. The daily card check retries.
When a card reading fails, a budget verified within 24 hours can authorize only the last verified model.
While the work model is refused, the miner withholds its presence proof, which also affects jury eligibility.
Every card pays the same wallet. A list of selected cards stays fixed.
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
| `search-door`, `searcher`, `search-tool` | Search the web for the people who ask ([below](#web-search)). | Web search on, g0 |
| `card-net`, `node-link` | Bring that RPC to the card's loopback address. | Other cards, when g0 shares its node |

For a CPU-only judge, `ollama-cpu` serves the embedder as well. The node is on by default if the declaration
supplies a genesis and peers. `--no-node` turns it off. State sync needs two RPC hosts to agree. With one host the node
replays from genesis unless the release needs a post-upgrade snapshot. The installer checks free space on the Docker
data filesystem and, on WSL, on the backing Windows drive. The disk budget includes the selected roles, each
card slot's private model store and a single 20 GiB reserve for the local node ([several cards](#several-cards)).
Only the model selected for an 8 GB card was measured during generation with Ollama 0.34.4. The engine used
878 MiB of anonymous memory, 116 MiB of shared memory and 31 MiB of kernel memory. The model file cache was reclaimable.
A judge is installed with the memory that is free on that day as its limit. When cards are added later, the kit counts the
19 GiB the judge needs and lowers that limit.
When resources are limited, automatic selection tries the largest cards first.
If the account service reaches its limit for the connection or the network, the affected miners wait until midnight UTC.
The installed miners continue working. If the models fit and the node would exceed that
budget, the installer keeps the miner and judge roles and uses the project's public RPC. Before starting the kit, it
checks over HTTPS that the RPC is synced on the declared chain. An existing node container is removed when Compose
applies that plan. The installer and `docker exec dendra-miner-mainnet-miner-1 dendra-miner status` give the read and required free space. Free space on the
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
docker exec dendra-miner-mainnet-miner-1 dendra-miner status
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

The miner's program is inside its container, so `dendra-miner` alone is not a command of your machine. The messages of the kit print the full command: copy it as it is. With several cards, card `g2` is the container `dendra-miner-mainnet-g2-miner-1`. On Windows, the printed command starts with `wsl.exe` and runs in PowerShell or in the Linux shell.

The miner checks free space hourly and writes a warning with the reading, the floor and what to free. Read the `disk` block in `status --json` or the checks in `status --hourly`. The floor reserves space for the kit and the local node. The installer checks space for model downloads. On WSL, the offline hardware reader measures the Windows backing drive through a read-only mount. A missing or stale disk reading is shown as unknown. The readings cover each miner's own state and its local node. They leave out other card slots and separate Docker image stores.

```bash
docker exec dendra-miner-mainnet-miner-1 dendra-miner status --json   # progress, and why it waits
docker logs -f dendra-miner-mainnet-miner-1                               # logs of the miner
docker logs dendra-miner-mainnet-model-init-1                             # the model download and its checks
```

Each container keeps at most five log files of 20 MB.

## Web search

The models of this machine can search the web for the people who ask them a question. The searches leave from this machine's
internet connection. They contain a few words of the conversation. Nothing is added about who asks. A machine that nobody
asks sends no search.

The search is on by default, and one command turns it off. It starts at the end of an installation or an update, once a model
of this machine can search. Until then nothing is downloaded or started. The daily visit starts what is missing. An update
from a kit that had no search leaves the start to that visit. If the daily visit does not come on your machine, type
`search on`.

One search serves all the cards. It runs in three containers beside the miner, and whatever happens to it the miner keeps
working. When you stop the miner, the search stops too. It comes back at the next daily visit after the miner runs again,
or when you type `search retry`.

```bash
bash deploy/mainnet-miner/control.sh search off          # turn it off, and keep it off through every update
bash deploy/mainnet-miner/control.sh search on           # turn it on, now
bash deploy/mainnet-miner/control.sh search sources      # turn it on, now, with open sources only and without the web engine
bash deploy/mainnet-miner/control.sh search check        # what runs, and why it does not
bash deploy/mainnet-miner/control.sh search retry        # try again what did not start
bash deploy/mainnet-miner/control.sh search log          # what left this machine, without any question
bash deploy/mainnet-miner/control.sh search machines 5   # how many of your machines share this internet connection
```

Pass the same `--dir` as at installation if you chose a custom directory. None of these commands restarts a miner, and
`off` needs no connection. To install without the search, add `--no-web-search`. The web engine is SearXNG. It takes about
408 MB of disk, and the kit wants 2 GB free before it downloads it and 1 GB of free memory before it starts. If the engine
is missing, the open sources still answer. [What leaves this machine](https://docs.dendranetwork.com/web-search) has the
details.

Before you go back by hand to a kit older than the search, type `search off`: that kit does not know these containers.
Your choice stays in the file `web-search` of the kit's directory.

## Updates

```bash
bash deploy/mainnet-miner/kit_update.sh --plan    # the plan only
bash deploy/mainnet-miner/kit_update.sh           # plan, then apply
```

The updater installs a newer signed release of the same consensus epoch and replays your saved options. If that
fails, it tries to restore the prior release. If only the app fails, the miners stay on the new
release, the next visits try the app again, and a newer release still comes.
For a voted upgrade, the watcher switches the local node at the confirmed
halt and the updater replays the install after the node applies it. Once the node has migrated, the kit keeps the
signed successor and retries its installation. Do not switch back across that migration. Accept a change of signing keys by hand with
`--accept-new-signers`. The run is logged in `kit-update.log`, in the kit's directory.

A kit installed before the daily update existed does not update itself: run the updater by hand once, and the daily
update takes over. The [update guide](https://miner.dendranetwork.com/update/#update) shows how to run it by hand. The
header of [`kit_update.sh`](kit_update.sh) describes the daily run and the commands for a manual one.

Every installation and every update turns the daily update on, whatever your settings say. Once a day the kit looks for a
newer release, checks its signature and installs it. The plan says which program makes the visits:

| Your machine | What makes the visits |
|---|---|
| cron runs, or systemd can start it | a daily line in your crontab, and a line that makes a late visit |
| no cron, but systemd | a systemd timer, `dendra-kit-mainnet-<number>.timer` |
| neither, a container for one | a background process of your user. It ends when the machine restarts: start it again with `kit_update.sh --verify-schedule` |
| HiveOS | the Dendra package. It says each day whether a newer release is out, and you select it in the flight sheet |

A computer that was off at the hour of the visit makes it within a minute or two of coming back. When `crontab` is refused
to you, the timer or the process takes its place.

To stop automatic updates until the next installation or update, run this as the installing user in the installed clone.
Use the same `--dir` as at installation. On Windows run it in the installed WSL distribution.

```bash
bash deploy/mainnet-miner/kit_update.sh --stop-updates
```

This leaves the node watch, network repair and memory check running under cron, systemd or the background process.
On HiveOS, select releases in the flight sheet. Each host log (`kit-update.log`, `node-watch.log` and
`dendra-miner.conf.hardware/memtest.log`) keeps up to 1 MiB.

A miner you stopped in the app or with `control.sh stop` stays stopped. When all of them are, the kit installs nothing until
you start one. When some of them work, the release is installed for all, and those you stopped wait on it, ready to start. A
miner stopped with `docker stop` has no such mark, and an update starts it again.

The last line of an installation says whether the schedule works. The installer asks your scheduler for a test visit, which
goes as far as a real one can without a change, and waits for its answer. If something is in the way, the line names it and
what to do. To run the test again:

```bash
bash deploy/mainnet-miner/kit_update.sh --verify-schedule
```

Your miner works until the new release has its images, its engine and its model ready. If the new release does not report
within five minutes of its start, the kit tries to restore the previous one and retries the release after 1 hour, 6 hours,
then 1, 2, 4 and 7 days. An update you type is tried at once. If the computer is cut off in the middle, the next visit
finishes the update a few minutes after it comes back.

The Updates page of the miner app shows the last visit, its result and what stopped it. The app and your alert address say
when no visit has come for two days, or when an update did not install. Without a screen, read `kit-update.last` and
`kit-update.result` beside `kit-update.log`, or run
`docker exec dendra-miner-mainnet-miner-1 dendra-miner status`.

The private telemetry carries these fields about the updates, and the plan says so: what makes the visits and since when,
what the last test visit found, the date of the last visit, the date and the result of the last check, the step that stopped
it, the release it looked at and how many visits in a row did not end well. They are words of a fixed list, dates and a
release number.

On update, the kit reads the cards again and removes an outgoing work model after the replacement has been declared and has answered a job. Pass the same `--dir` as at install if you changed it.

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

Read the `p2p` section of `docker exec dendra-miner-mainnet-miner-1 dendra-miner status --json` for the candidate address, current sessions and last callback.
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
weights and the kit's schedule. A registered miner or an unreadable registration requires
`--keep-registration`. Every key volume, passphrase, settings file and state volume stays on disk. The plan lists
the backup command for each key and the commands for removing retained data volumes. Use `crontab -e` to remove
any hand-written update entry the plan identifies. Mainnet uninstall refuses `--delete-keys`.

Uninstall leaves the registration in place. To leave the chain, start with `docker exec dendra-miner-mainnet-miner-1 dendra-miner exit --drain`. It drains new work and prints the two commands to run when the work in progress is finished: the first stops the miner, the second submits the deletion once the chain permits exit. With `--owner-signs`, the owner signs the deletion.
