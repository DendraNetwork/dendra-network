# Mining on a HiveOS rig

Each release publishes a HiveOS custom-miner package next to its binaries: **`dendra-<version>.tar.gz`**
and its checksum, **`SHA256SUMS.hiveos`** (built by [`build.sh`](build.sh) from the tagged tree). The
package runs [`deploy/install.sh`](../install.sh) for the **release tag** it was built for. On a first installation the bootstrap
hands over to the [mainnet miner kit](../mainnet-miner/README.md), then the package follows the miner's logs.

## Which package to use

Use the signed HiveOS package of the release for the active consensus epoch. The package version comes from
the release tag. The mainnet kit selects the model from the cards, and the flight sheet can choose the judge seat.

## The flight sheet

| Field | Value |
|---|---|
| Coin | any name of your choice (the wallet below belongs to it) |
| Wallet | Your public `dendra1…` payout address. In owner mode, use the address of the wallet that holds the signing key. Keep recovery words and private keys on your own computer. |
| Miner | **Custom** |
| Installation URL | the URL of `dendra-<version>.tar.gz` in the latest release; while a governed upgrade is pending, in the release of the epoch `network-info.txt` declares (see *A new consensus epoch* below) |
| Wallet and worker template | `%WAL%` — the address alone, no worker name |
| Pool URL | leave empty to use the mainnet's declared `network-info.txt`; an address must be https, a plain http one is refused |
| Extra config arguments | one `KEY=VALUE` per line, from the list below |

**Extra config** — an allow-list, nothing else is read:

- `YES=1` — **consent**. Without it the package installs and starts **nothing**: it prints the
  installer's plan (`install.sh --check`) in the miner's log and waits. With it, it runs
  `install.sh --yes`.
- `ROLE=judge` or `ROLE=miner` sets the judge seat explicitly. When omitted, the package chooses it from
  system memory using the kit's hardware policy. The judge downloads its own model. Change the role and
  restart the miner to apply it.
- On a rig with several NVIDIA cards, a first installation gives each supported card that has room its own miner, with
  its own model, signing key and stake. Machine registration pays all slots to the flight sheet wallet.
- `GPUS=all` is your yes to a miner for each further card of a rig that is already installed. Without that line, a new
  package or a daily card check adds no miner and locks nothing, unless you agreed to one miner for each card before, which a
  first installation on several cards does. The miner's log says how many more cards are supported and what each one locks.
- A card that another program uses is left alone. A card without enough free memory, system memory or disk, or without a
  memory reading, waits by name in the log while the other cards work, and the runner looks at it again every 24 hours.
  [Several cards](../mainnet-miner/README.md#several-cards) gives what each card needs.
- An owner-signed rig keeps its single identity through package updates. The kit keeps existing slot bindings by card UUID.
  It also selects the model for older flight sheets that include a `MODEL` value.
- `OWNER_SIGNS=1` enables [offline owner registration](#offline-owner-registration). The wallet signs the
  registration, bonds the stake and receives the pay. The rig holds the operator key.
- `OWNER_SIGNS=0` is the default. The rig registers with its own key and uses its earnings to build its stake.
  The flight sheet wallet receives the pay once the rig reaches the stake required for its role.
  Check the wallet address in the miner's log before setting `YES=1`.
- The rig does not update itself: the package passes `DENDRA_AUTO_UPDATE=0`, and the clone stays on the tag
  its package names. While the runner is active it checks the cards at restart and every 24 hours.
  Updating the release means installing a newer package (below).
  Each day the miner's log says whether a newer release is out, and the Updates page of the miner app shows it too.
- `LIGHT=1` — read the chain from the network's node instead of running a node on the rig (the package passes
  `install.sh --no-node`): less disk and memory, and the rig depends on that node.
- `SEARCH=0` turns the rig's [web search](../mainnet-miner/README.md#web-search) off, `SEARCH=1` turns it on. Without
  this line the search is on once a model of the rig can search, and `control.sh search off` turns it off from the
  rig's shell. The flight sheet decides again only when you change the value.
- `SEARCH_MACHINES=5` says how many of your machines share this internet connection. A wrong value on one of these two
  lines keeps the search off and says why, also after an update you type on the rig. The cards work.

A key outside the list is **ignored and named** in the log. A value outside its allowed set, or one that
carries a quote, a dollar sign, a space or another character outside letters, digits and `. _ : / @ , = ? % + ~ -`,
is **refused**: the package then starts nothing and says why in the miner's log. A refused wallet is shown
only when it starts with `dendra1` (a checksum error is worth seeing); any other value is never printed.
When the configuration cannot be written (a full disk, a read-only directory), the previous one is replaced
by a refusal or removed — never left for the miner to apply.

**When the installer stops.** The package prints an error or refusal and waits for you to correct it and
restart the miner. It records an applied installation so the next start can resume it. An installed rig resumes its existing services before the package asks the transactional updater for its signed release. An interrupted upgrade uses the updater’s saved transaction on restart.

## Offline owner registration

Use the public address of your wallet in the Wallet field and add `OWNER_SIGNS=1` to Extra config. Review the
plan, then add `YES=1` and restart the miner. Use a fresh rig or restore the operator key for this wallet's
miner. The kit refuses to change the identity of a machine-mode miner while it is registered.

1. Wait for the miner's log to show the unsigned registration and its commands. You can read the log on the
   rig with `docker compose -p dendra-miner-mainnet logs miner`.
2. Run the printed copy command on the rig and transfer the unsigned JSON to your own computer. Check that it
   contains a single registration with the expected wallet, operator, payout address, stake and fee. Check the
   chain ID in the printed `dendrad tx sign` command, then sign offline using the keyring that holds your wallet.
   Keep the keyring and recovery words on your own computer.
3. Transfer the signed JSON to the rig and run the printed broadcast command. If the operator has no account,
   send it the opening transfer of 0.000001 DNDR from your own computer. Check the registered operator and
   payout address before relying on the rig. The wallet receives the miner's earnings from its first paid job.

## Check the archive before you use its URL

The flight sheet has no field for a checksum: HiveOS installs what the Installation URL serves. Download the
archive yourself first. Verify the list's signature with the signers file of the repository,
`ssh-keygen -Y verify -f docker/RELEASE_SIGNERS -I releases@dendranetwork.com -n dendra-release -s SHA256SUMS.hiveos.sig < SHA256SUMS.hiveos`,
then compare `sha256sum dendra-<version>.tar.gz` with the line in `SHA256SUMS.hiveos` of the same release.

## Turn the hashrate watchdog off

The flight sheet defaults to `LIGHT=0`. Set `WAN_PORT` per rig when several rigs share a router.
For an existing manual forward, set `EXTERNAL_ADDRESS` to the public address and WAN port. Changing either
value reapplies the flight sheet. The miner statistics include the latest incoming P2P verdict when available.

An inference miner computes no hashes. The package reports **`khs` = 0** and **`hs` = [0]** — never a
number of requests or tokens dressed up as a hashrate. HiveOS therefore shows 0 H/s, and **its hashrate
watchdog must be disabled for this rig**, or it restarts the miner in a loop.

What the stats do report:

- `ver` — the package version, each slot's kit version from a fresh heartbeat, and the result and age of the primary miner's last hourly check
  (`docker exec dendra-miner-mainnet-miner-1 dendra-miner status --hourly` reads `miner-health.last.json`). With several slots, use the same command
  in each secondary miner container for its own report;
- `uptime` — since the miner's container started;
- `ar` — commits anchored and commits refused, read from the miner's own heartbeat when it carries those
  two counters. They count the miner's `create-commit` transactions **since its process started** (a
  restart of the miner sets both back to zero): *anchored* when the commitment was then read on the chain,
  *refused* when the chain answered the transaction with a non-zero code — a job retried after a refusal
  counts each refused attempt. A transaction whose fate was not read counts in neither: no answer, not
  found in time, or refused while the node estimated its gas (it is then never broadcast, and the miner's
  log names the reason). A miner that anchored nothing shows `[0, 0]`; when the heartbeat cannot be read,
  or does not carry them, `ar` is **left out** rather than shown as zero.

## Disk

The mainnet installer checks the filesystem backing Docker for room for the selected models and roles.
Its disk plan accounts for each card's model and a single reserve for the local node. A rig booted from a
small flash drive may need a second drive for Docker's data.

The mainnet installer reads `miner-go-image.txt` from the signed release and pulls the miner image by digest.

## Keys: back them up, and restore them after a reflash

The chain derives the miner ID from the account that registers it. In machine mode that is the rig's key,
which also holds its stake. In owner mode that is the wallet. If the operator key is lost in owner mode,
the wallet can sign an offline update to name a replacement key for the same miner.

Where things live on the rig:

- the key: the Docker volume `dendra-mainnet-miner-keys`;
- the keyring passphrase: `~/dendra-miner/<chain id>/secrets/keyring-passphrase`, next to the miner's
  settings (`~/dendra-miner/<chain id>/.env`), where the miner's installer writes them;
- what the package remembers between starts (the settings last applied): `~/.config/dendra/hiveos`, mode
  `0700`, outside the package directory, which a package update replaces;
- the backups: `~/.config/dendra/backups`.

`~` is the home of root when the tool runs as root (it reads it with `getent passwd 0`, whatever `HOME` a
`sudo` kept), so the backups and a pending restore land where the package, run as root, looks.

All of them are on the system drive, and **a reflash rewrites the system drive**. Only a copy kept off the
rig survives it.

**Back up**, once the miner runs, in one gesture, with the copy of the tool the package carries (`lib/` of
the package directory; the miner's log prints its full path):

    sudo bash <package directory>/lib/backup-keys.sh backup --network mainnet

It asks for a passphrase twice (at least `BK_MIN_PASSPHRASE` characters; it is never written to a file and
never printed), and writes one archive, `dendra-keys-<volume>-<UTC time>.dkb`, readable by root only. The
archive holds the key and the keyring passphrase together, encrypted with your passphrase; it is read back and
opened before it is reported as written, and it names the chain id, so that a restore knows where the
passphrase goes back. Copy it off the rig: another computer, or a drive you unplug (`--to <dir>` writes it there directly, on a
file system with or without hard links).
Without its passphrase nobody can open it, you included. The miner's log gives the backup command for each
installed volume and names its latest archive on the rig or reports it missing.

If you installed separate slots, run `docker volume ls -q` and repeat the backup for each secondary key
volume. Append its exact name, for example `--volume dendra-mainnet-g1-miner-keys`, to the backup and
restore commands. Keep every archive off the rig. Save the private slot settings, including the hidden
`.env` files under the chain directory, to recover the GPU UUID bindings.

**After a reflash**, restore before the miner first starts to keep the same rig key:

1. install the package with the same flight sheet, **without** `YES=1`;
2. install Docker Engine and Compose v2 by hand (<https://docs.docker.com/engine/install/>): the package's
   installer would install it where it can, and it waits for `YES=1`, which must come after the restore;
3. copy the archive onto the rig, and run `sudo bash <package directory>/lib/backup-keys.sh restore <archive> --network mainnet`:
   the package carries the tool, so the restore needs no clone;
4. for separate card slots, restore each remaining archive to its original volume and put the saved
   slot settings back under the same chain directory before setting `YES=1`. For a shared installation,
   set `YES=1` after the primary restore.

The restore checks the archive before writing, creates the Compose key volume when needed, restores the
passphrase under `~/dendra-miner/<chain id>/secrets`, and compares both with the archive. Directories newly
created by a root restore are owned by root with mode `0700`. Run the restore under the account that will
install the miner. HiveOS runs as root.

The restore refuses a volume or passphrase file with different contents. When Docker is missing it records the
restore as pending (`~/.config/dendra/restore-pending`). The package waits for the restore to finish, or for
you to remove that file if you deliberately want to start a new identity. `backup-keys.sh verify <archive>`
checks the archive without restoring it.

## A new consensus epoch: the governed upgrade

Follow the upgrade announcement for the plan, height and new release. Once the governed node upgrade
permits the new epoch, use the installed kit updater and switch packages as described below.

## Stopping, updating, removing

- **Stop the miner in HiveOS** and what the package started stops too: an installation still running (the
  installer and everything it started, as one process group), then the primary project
  (`docker compose -p dendra-miner-mainnet stop`) and any secondary miner projects. The primary also
  holds the local node when installed. They are started with
  `restart: unless-stopped`, and stopping only the package would leave them running out of sight. Starting
  again resumes them without reinstalling, as long as the settings and the release tag have not changed.
- **Update an installed rig** by selecting the newer release package. The runner starts the installed services and requests the exact flight-sheet release from the transactional updater. To update the kit before switching the flight sheet, use
  `bash "$HOME/dendra-network-mainnet/deploy/mainnet-miner/kit_update.sh" --network mainnet`.
  Once that succeeds, change the Installation URL to the package for the release the updater installed.
  Keep the flight sheet settings when switching packages. The package resumes the installed miners
  after checking its release tag.
- **Remove** the miner with the uninstaller of the clone the package installed, `dendra-network-mainnet` in
  the home of the user HiveOS runs the miner as (root). First stop the miner in HiveOS and take the flight
  sheet off the rig: a flight sheet still applied would start the package again, and the package installs
  what it finds missing. The removal reads the miner's registration through the running miner, so start
  its containers again, by hand, without the package:

      docker compose -p dendra-miner-mainnet start

  Start each secondary project as well if you installed separate slots. Read their project names with
  `docker compose ls --all`. Then read the plan (it changes nothing):

      bash /root/dendra-network-mainnet/deploy/uninstall.sh --network mainnet --dir /root/dendra-miner

  and remove:

      bash /root/dendra-network-mainnet/deploy/uninstall.sh --network mainnet --dir /root/dendra-miner --yes

  This removes the miner's containers and model weights. Its key volume, keyring passphrase, settings,
  state and node data remain on the rig. The plan prints their names and the command to back up the
  keys. A registered miner or an unreadable registration requires an explicit `--keep-registration`.
  Back up the keys using the command above before removing the flight sheet or reflashing the rig.

  The uninstall leaves `/etc/dendra/rented-host` in place. It keeps wallet recovery words off the rig,
  including when someone runs the installer from a shell. Only remove that marker when repurposing the
  machine and you want to permit local wallet operations.
