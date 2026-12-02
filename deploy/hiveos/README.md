# Mining on a HiveOS rig

Each release publishes a HiveOS custom-miner package next to its binaries: **`dendra-<version>.tar.gz`**
and its checksum, **`SHA256SUMS.hiveos`** (built by [`build.sh`](build.sh) from the tagged tree). The
package does not carry a miner of its own: it runs [`deploy/install.sh`](../install.sh) — the same
installer as on any Linux host — on the **release tag** it was built for, hands it the reference of that
release's miner image (see *Disk* below), then follows the miner's logs.

## The flight sheet

| Field | Value |
|---|---|
| Coin | any name of your choice (the wallet below belongs to it) |
| Wallet | your **payout address**, `dendra1…`: where the Final Testnet Season pays this rig's miner. The public address of a key you keep; never a recovery phrase or a private key — a value that looks like either is refused, and not printed. |
| Miner | **Custom** |
| Installation URL | the URL of `dendra-<version>.tar.gz` in the latest release; while a governed upgrade is pending, in the release of the epoch `network-info.txt` declares (see *A new consensus epoch* below) |
| Wallet and worker template | `%WAL%` — the address alone, no worker name |
| Pool URL | empty for the public network, or the `network-info.txt` address of another network |
| Extra config arguments | one `KEY=VALUE` per line, from the list below |

**Extra config** — an allow-list, nothing else is read:

- `YES=1` — **consent**. Without it the package installs and starts **nothing**: it prints the
  installer's plan (`install.sh --check`) in the miner's log and waits. With it, it runs
  `install.sh --yes`.
- `ROLE=judge` (default) or `ROLE=miner`. The package passes the role to the installer (`install.sh --judge`
  or `--miner`), which states it to the mainnet's miner installer as `--judge on` or `--judge off`: the seat is
  the one the flight sheet names, never chosen by the rig. `ROLE=judge` pulls the judge model, so it needs the
  judge's disk floor (`MIN_DISK_GB_JUDGE` in `install.sh`) whatever the rig's RAM; a rig that should not judge
  takes `ROLE=miner`. Switching later is the same field: change `ROLE` in the flight sheet and restart the
  miner, and the package runs the installer again with the new role. The mainnet's miner serves its model on an
  NVIDIA card: a rig without a usable one is refused, whatever the role (`deploy/hw_probe.sh --role`, read
  before anything is installed).
- The wallet is passed as the miner's owner (`install.sh --owner`): the address the chain pays this miner's
  income to. The package passes no lock on it (the mainnet's miner installer refuses `--payout-lock`).
  `h-config.sh` and `h-run.sh` print it before anything starts; check it before `YES=1`.
- The rig does not update itself: the package passes `DENDRA_AUTO_UPDATE=0`, and the clone stays on the tag
  its package names. Updating means the package of a newer release (below).
- `LIGHT=1` — read the chain from the network's node instead of running a node on the rig (the package passes
  `install.sh --no-node`): less disk and memory, and the rig depends on that node.

A key outside the list is **ignored and named** in the log. A value outside its allowed set, or one that
carries a quote, a dollar sign, a space or another character outside letters, digits and `. _ : / @ , = ? % + ~ -`,
is **refused**: the package then starts nothing and says why in the miner's log. A refused wallet is shown
only when it starts with `dendra1` (a checksum error is worth seeing); any other value is never printed.
When the configuration cannot be written (a full disk, a read-only directory), the previous one is replaced
by a refusal or removed — never left for the miner to apply.

**When the installer stops.** A failure (exit 1) or a refusal (exit 2) is printed and the package waits: it
does not retry on its own, since HiveOS would restart it into the same failure. Exit 3 is read apart. When
`join.sh` started the miner and could not measure its health within its bound (the miner keeps registering),
the installation is applied and the miner's logs follow; when nothing was started (the host or its role could
not be read), the package says so and waits, as for a failure. Restarting the miner in HiveOS resumes an
applied installation without installing again. After an installation that did not end applied (a failure, a
refusal, or a stop while it ran), a restart runs the installer again and never resumes: the installer moves the
clone to the package's tag before `join.sh` decides anything, so the package forgets the previous installation as
soon as a new one starts. Going back to the previous package's Installation URL therefore installs that release
again.

## Check the archive before you use its URL

The flight sheet has no field for a checksum: HiveOS installs what the Installation URL serves. Download the
archive yourself first. Verify the list's signature with the signers file of the repository,
`ssh-keygen -Y verify -f docker/RELEASE_SIGNERS -I releases@dendranetwork.com -n dendra-release -s SHA256SUMS.hiveos.sig < SHA256SUMS.hiveos`,
then compare `sha256sum dendra-<version>.tar.gz` with the line in `SHA256SUMS.hiveos` of the same release.

## Turn the hashrate watchdog off

An inference miner computes no hashes. The package reports **`khs` = 0** and **`hs` = [0]** — never a
number of requests or tokens dressed up as a hashrate. HiveOS therefore shows 0 H/s, and **its hashrate
watchdog must be disabled for this rig**, or it restarts the miner in a loop.

What the stats do report:

- `ver` — the package's version and the `kit_version` of the clone it installed;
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

`install.sh` refuses a host whose free disk is below its floor (`MIN_DISK_GB`, higher for a judge) before
it installs anything, because the models and images would not fit and the failure would come an hour
later. A rig booted from a small flash drive usually needs a second drive for Docker's data root; moving it
is a change to the system that this package does not make for you.

**The miner image comes with the package.** A release tag pins no image (`docker/MINER_IMAGE` carries no
value in a tagged tree: an image is pinned on `main`, after the release that built it). So the package of a
release carries the two lines of **that release's** `miner-image.txt` (`lib/miner-image.txt`: a
`# built-for:` line, then the image by digest), and `build.sh` refuses to pack one that names another
release or another kit. Once the clone is checked on the tag, `install.sh` writes those two lines into the
clone's `docker/MINER_IMAGE` (only when the tag names no image, never over a value), and `deploy/join.sh`
judges them like any pin: the official namespace and a full digest, `built-for` gates equal to the clone's
`docker/KIT_VERSION` and `docker/CONSENSUS_EPOCH`, and the image's platform equal to the Docker engine's.
When one of them does not hold, or the pull fails, it builds the image from the tag instead and says why.

That write is the clone's only local change, and `install.sh` accepts it as such only when the file holds
exactly the bytes it wrote (it keeps a copy in the clone's `.git`); it undoes it before moving the clone to
another tag, so a newer package never runs the previous release's image. Any other edit to the clone is
refused as local work, as before.

**When the package carries no image** — a package built by hand with `build.sh` without its third argument;
the release workflow always gives it — the rig builds the miner image from the tag's `docker/Dockerfile.miner`,
which compiles `dendrad` in Go: the first installation then takes longer, and needs more disk and memory
while it builds. The miner's log says which of the two happened. That build names its base images by the digest of
their multi-platform index and installs its Python packages from `docker/miner-requirements.txt` by hash
(`docker/Dockerfile.miner`). The Ollama image of
`deploy/testnet-miner/docker-compose.yml` is pinned by version and digest (its `x-ollama-image` line).

## Keys: back them up, and restore them after a reflash

The rig's identity is its key: the chain derives the miner id from the key's address
(`chain/x/jobs/types/miner_id.go::DeriveMinerID`). Same key, same address, same identity. **A lost key
is a lost identity**: its stake, and the season points it would go on earning. Points already earned are
paid to the payout address their rows name (`services/final_season_payout.py::parse_day`), which the
key does not hold.

Where things live on the rig:

- the key: the Docker volume `dendra-mainnet-miner-keys`;
- the keyring passphrase: `~/dendra-miner/<chain id>/secrets/keyring-passphrase`, next to the miner's
  settings (`~/dendra-miner/<chain id>/.env`), where the miner's installer writes them;
- what the package remembers between starts (the settings last applied): `~/.config/dendra/hiveos`, outside
  the package directory, which a package update replaces;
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
Without its passphrase nobody can open it, you included. Every time HiveOS applies the flight sheet, the
miner's log names the latest backup on the rig, or says there is none.

**After a reflash**, restore before the miner first starts, since a miner that starts on an empty volume
creates a new key, and so a new identity:

1. install the package with the same flight sheet, **without** `YES=1`;
2. install Docker Engine and Compose v2 by hand (<https://docs.docker.com/engine/install/>): the package's
   installer would install it where it can, and it waits for `YES=1`, which must come after the restore;
3. copy the archive onto the rig, and run `sudo bash <package directory>/lib/backup-keys.sh restore <archive> --network mainnet`:
   the package carries the tool, so the restore needs no clone;
4. then set `YES=1`.

The mainnet miner has one key per rig, in that one volume: `--network mainnet` names it, and refuses any
other `--volume`. `deploy/uninstall.sh --delete-keys` writes its key backup in the same encrypted format,
and the same restore puts it back.

The restore checks the whole archive in memory before it writes anything: a wrong passphrase or an altered
byte is refused, and nothing is touched. It creates the volume (as the volume of the compose project
`dendra-miner-mainnet`), writes the key and the passphrase file (in `~/dendra-miner/<chain id>/secrets`, the
chain id the archive names), and reads both back byte for byte. It never writes over a key: a volume that already holds files, or a
passphrase file with other bytes, is refused. When Docker is missing it writes nothing and records the
restore as pending (`~/.config/dendra/restore-pending`): the package then installs nothing until the restore
is finished, or that file is removed to start a new identity on purpose. `backup-keys.sh verify <archive>`
checks an archive and changes nothing.

## A new consensus epoch: the governed upgrade

The package has no step of its own for a governed upgrade. `build.sh` still writes the plan the release's tree
registers into the manifest (`DENDRA_UPGRADE_PLAN`), and the miner's log prints it, but `h-run.sh` passes it to no
installation: `install.sh --after-upgrade` is a gesture of the testnet's kit, which the mainnet's miner installer
refuses (see the header of `h-run.sh`). The rig does not update itself either (`DENDRA_AUTO_UPDATE=0`), and the
mainnet kit's own update (`deploy/mainnet-miner/kit_update.sh`) never crosses a consensus epoch: a release of
another epoch is a governed upgrade, a gesture made on the machine.

At a governed upgrade of the mainnet, follow the announcement of the release of the new epoch: it names the plan,
its height and its package. Changing the Installation URL to that package installs it as any update does (below);
the package confirms no halt and relays no plan on its own.

## Stopping, updating, removing

- **Stop the miner in HiveOS** and what the package started stops too: an installation still running (the
  installer and everything it started, as one process group), then the containers of the miner's compose
  project (`docker compose -p dendra-miner-mainnet stop`), the node's included when the package installed
  one (without `LIGHT=1`: it is a service of the same project). They are started with
  `restart: unless-stopped`, and stopping only the package would leave them running out of sight. Starting
  again resumes them without reinstalling, as long as the settings and the release tag have not changed.
- **Update** by changing the Installation URL to the package of a newer release; that is also what the
  miner's log says when the network publishes a newer kit. A package never follows a branch and never
  pulls: its files stay on the tag written in its `h-manifest.conf` (the images, see *Disk* above).
- **Remove** the miner with the uninstaller of the clone the package installed, `dendra-network-mainnet` in
  the home of the user HiveOS runs the miner as (root). First stop the miner in HiveOS and take the flight
  sheet off the rig: a flight sheet still applied would start the package again, and the package installs
  what it finds missing. The removal reads the miner's registration through the running miner, so start
  its containers again, by hand, without the package:

      docker compose -p dendra-miner-mainnet start

  Then read the plan (it changes nothing):

      bash /root/dendra-network-mainnet/deploy/uninstall.sh --network mainnet --dir /root/dendra-miner --delete-keys

  and remove:

      bash /root/dendra-network-mainnet/deploy/uninstall.sh --network mainnet --dir /root/dendra-miner --delete-keys --yes

  It asks for an archive passphrase twice, on the terminal (or reads it from `--passphrase-fd <n>`; with
  neither, it refuses and removes nothing), and first writes one encrypted archive of the key and its keyring
  passphrase into `/root/dendra-backup-<UTC time>`, read back and opened before anything goes. Then it removes
  the containers and images of `dendra-miner-mainnet`, its model volumes, its keys volume, its state volume
  and the passphrase file; no other compose project and no other volume is touched, and the clone, the
  settings file and Docker stay. Copy the archive off the rig: it restores as above, with
  `--network mainnet`. A miner still registered on the chain is refused, with the reason, and so is one whose
  registration cannot be read (the containers not started); nothing is removed then. Without `--delete-keys`,
  the key, its passphrase and the state volume stay, and the plan prints the command that backs them up.
