# dendra-alert

`dendra-alert` sends the owner's alerts to a private chat channel through a webhook. It runs on
the chain host every five minutes with the mainnet timer, or from the existing testnet cron. It reads the node and the services on that
host and posts a message when something needs the owner: the block height stops, the node process
grows past a memory limit, nodes are still below the kit floor shortly before its deadline, a
ranked day was left without a grade, or the season payout cron raised its alert or went silent. It
also reads the proof feed (the age of its snapshot, and bursts of slash events), reports the measured
block interval beside the one the chain parameters assume, and, once the Discord bot is reinstalled on
the host, checks that the bot is there and can be watched.

An alert is posted once when it starts, again when its content changes or after the reminder
delay, and once more when it ends. What the last pass saw lives in `state.json` under the state
directory, beside the webhook file, which is read without a default and never printed.

With a second webhook, the program also keeps a board for the owner in another private channel:
one message rewritten at every pass with the state of the network, and one summary every
`DENDRA_ALERT_BOARD_SUMMARY_EVERY_H` hours (see [The board](#the-board)).

## Build

```bash
cd chain && go build ./cmd/dendra-alert
```

## Mainnet host and outside witness

The mainnet installer takes a role, a locally built Linux binary, and optionally an offline image root.
Run it locally on each machine. The host role uses the paired mainnet host layout. The witness runs on a
second machine with its own timer, clock, RPC reading, state and private destination.

| Role | Private state directory | Operation every five minutes |
| --- | --- | --- |
| `watch` | `/var/lib/dendra-watch` | Read the node and expected services, deliver changes, update the optional board and write a receipt. |
| `witness` | `/var/lib/dendra-witness` | Read the receipt and independently sample the RPC height. Report a missing, invalid, future or ten-minute-old receipt. |

1. In each role's state directory (mode 700), the owner places the private chat webhook URL on one line
   in `webhook` (mode 600). A second file named `board-webhook` enables the host's live board and four-hour
   UTC summaries. The installer and each pass require an explicit alert destination.
2. Copy the role's settings from the alerts directory to `settings` in its state directory. On the host, set
   the accounts and workload address/minimum pairs in udndr, select the expected Compose services for the
   machine and set `DENDRA_ALERT_PLAN_HEIGHT` for a voted upgrade. The pair profile reads kit announcements
   from the published network-info file. It warns when the measured block interval differs by more than
   20 percent from the target. Adjust `DENDRA_ALERT_INTERVAL_TOLERANCE_PCT` to change this threshold.
3. Provision a private directory on storage independent of the host for the watch receipt. Mount it at
   `/var/lib/dendra-watch-clock` on both machines, writable by the host and readable by the witness.
   The writer creates a mode-600 file and replaces it atomically. Use a directory mount with bounded I/O
   timeouts, or replicate the receipt to a local file on the witness. The two paths are individually
   configurable. Set the witness RPC to an independently reachable mainnet node.
4. Run the installer of the mainnet host runbook for each role on its machine, with the role (`watch` or
   `witness`) and the path of the built `dendra-alert` binary. The installer and its systemd unit files belong
   to the owner's host runbook and are not part of this repository. Installation preserves the existing
   settings, webhook and state. An offline image root as the last argument enables the timer in that image.
   A local installation enables and starts the timer immediately.

The witness receives only a Unix timestamp. It alerts if the host misses two five-minute intervals,
including when delivery failed or the receipt stopped reaching it. Its alert records whether a recent
block advanced, the observed height stayed unchanged, or the RPC reading was unavailable. A fresh
receipt resolves the alert. Inspect the timer with `systemctl list-timers dendra-watch.timer` and its
pass with `journalctl -u dendra-watch.service`. The witness units are named `dendra-witness`.

The mainnet payout check reads the latest due presence epoch from the governed cadence and checks
the node's finalization events for `emission_presence_epoch`, including epochs that paid zero coins.
When the event is missing it verifies the parameters at that block before alerting. Block results
are read through the local container. The mainnet board omits the testnet season. An unavailable
proof or capacity feed appears as unknown on the board.

## Sub-commands

```
dendra-alert run      one pass: read, compare with the last pass, post what changed, then
                      rewrite the board and post the summary when it is due
dendra-alert check-recipient   validate the alert webhook file locally and exit
dendra-alert status   read everything and print it, the board as it would be sent now
                      included; posts nothing and writes no state
dendra-alert network  print the state of the testnet or the mainnet (DENDRA_ALERT_NETWORK) read from public
                      endpoints only;
                      needs no webhook, no state directory and no host service; writes nothing
dendra-alert dashboard [--listen 127.0.0.1:8787]
                      serve the state of `network` as a page for your own browser, on a
                      loopback address only; writes nothing
dendra-alert baseline print the ranked days with no grade that the public status lists now,
                      as ungraded_ranked_days=0,1,6 (nothing is written; install stores the list
                      as the accepted days)
dendra-alert test     post one test message to the webhook, and one to the board webhook
                      when it is set
dendra-alert help     (also -h, --help)
```

`status` prints, besides the checks, the lines `board webhook: ready`, `off (no board-webhook
file)` or `not ready: <why>`, `board message: <id>` or `none yet`, `summary: last posted <UTC
time>` or `never`, then the board one line per field (`board    Height: 387,116`). The
board is printed whether its webhook is set or not, but its sources are judged only when the board
webhook is ready: then a board source that cannot be read, or the stale proof feed, makes `status`
exit 1, as a check that cannot read does. With the board off they do not. `test` exits 0 only when
every webhook that is set delivered.

## The network command

`dendra-alert network` prints the state of a public network, the testnet or the mainnet, in one call, from
any machine. `DENDRA_ALERT_NETWORK` picks the network: `testnet` (the default) or `mainnet`; any other value
is refused at start with exit 2. It reads only public endpoints (GET), needs no webhook, no state directory
and no `$HOME`, reads nothing on the host, and writes nothing anywhere. It prints one line per figure:

| Line | Reads |
|---|---|
| `height` | the RPC `/status`: latest block height and time, read by the same code as the `blocks` check |
| `interval` | mean time between two blocks, from the time of the latest block and of the block `DENDRA_ALERT_NET_WINDOW_BLOCKS` back (block 1 when the chain is younger); the line states the window and the heights |
| `epoch`, `kit` | `network-info.txt`: `CONSENSUS_EPOCH`, `KIT_VERSION`, `KIT_MIN`, `KIT_DEADLINE`. A kit line the file leaves out is `none announced` |
| `min kit` | `params.min_kit_version` of x/jobs, from the REST `/dendra/jobs/v1/params` (`query.proto`); the on-chain floor, distinct from `KIT_MIN` of `network-info.txt`. An omitted field is 0, no floor enforced |
| `seed` | the REST `/dendra/jobs/v1/committee_seed_health` (`QueryCommitteeSeedHealthResponse`): the seed source in force, and for the decentralized one the height of the latest seed, its contributors against the floor, and their share of the power against the bar. Source 1 with no recent seed is a defect (see below) |
| `vrf key` | the REST `/dendra/jobs/v1/validator_vrf_key/<operator>`, only when `DENDRA_ALERT_NET_VRF_OPERATOR` and `DENDRA_ALERT_NET_VRF_PUBKEY` are set; otherwise the line says `not configured` and is no defect. An anchored key equal to the expected one is fine; a key that is different, or none anchored yet (the message says `host.sh anchor`), is a defect |
| `active miners`, `nodes`, `kits`, `judges` | the capacity registry, with the same readers as the board: miners present on chain, live and proven nodes, proven nodes by kit, declared active judges. The mainnet reads `/hw-report/totals`. |
| `proposals` | the REST `/cosmos/gov/v1/proposals` asked for the voting period: id, title, end time, expedited. More than one page is reported as unread |
| `season`, `ungraded` | the season programme status: day (or `ended`), end time, ranked days with no grade. The mainnet has no programme: the lines say `not applicable on this network` |

A field a feed leaves out is the zero of its type (a count of 0, day 0, not ended). A source that
cannot be read, or a figure it cannot measure (null, not measured, malformed), prints `?`, adds a line
`unreadable  <source>: <reason>`, and makes the exit code 1; the other sources are still read. A line
that does not apply to the network is neither: it prints no `?` and does not change the exit code.

A defect is a figure that was read and is wrong. It adds a line `defect      <line>: <reason>` and makes
the exit code 1, like an unknown figure. There are three:

- `seed`: `committee_seed_source` is 1 (decentralized VRF) and `has_recent_seed` is false. No committee is
  drawn from a decentralized seed then, which is what a validator running without its VRF key causes. The
  64-bit fields of the answer arrive as JSON strings and are read as whole numbers; a field the answer
  leaves out is 0 (or false). A source other than 0 or 1, or a field that is not a whole number, makes the
  line unreadable, not a defect.
- `vrf key`: the key anchored for the operator is not the expected one, or none is anchored.
- `height`: the latest block is older than `DENDRA_ALERT_NET_STALL_S` seconds, so the chain is not
  producing. A block dated after the reading is not counted as old.

Each address and limit is a setting that is read from the environment only (the settings file is not
read). An address the environment gives wins over the default of the network, on both networks. The
defaults depend on `DENDRA_ALERT_NETWORK`:

| Setting | Testnet (default) | Mainnet |
|---|---|---|
| `DENDRA_ALERT_NETWORK` | `testnet` | `mainnet` |
| `DENDRA_ALERT_NET_RPC_URL` | `https://testnet-api.dendranetwork.com/rpc` | `https://api.dendranetwork.com/rpc` |
| `DENDRA_ALERT_NET_REST_URL` | `https://testnet-api.dendranetwork.com/rest` | `https://api.dendranetwork.com/rest` |
| `DENDRA_ALERT_NET_CAPACITY_URL` | `https://testnet-api.dendranetwork.com/capacity` | none: the lines do not apply |
| `DENDRA_ALERT_NET_INFO_URL` | `https://testnet-api.dendranetwork.com/network-info.txt` | `https://api.dendranetwork.com/network-info.txt` |
| `DENDRA_ALERT_PROGRAMME_URL` | `https://testnet-api.dendranetwork.com/final-season/v1` (shared with the grading check) | none: the lines do not apply |
| `DENDRA_ALERT_NET_STALL_S` | `120` | `60` (blocks come every 5 s) |
| `DENDRA_ALERT_NET_WINDOW_BLOCKS` | `1000` | `1000` |
| `DENDRA_ALERT_READ_TIMEOUT_S` | `20` (shared) | `20` (shared) |
| `DENDRA_ALERT_NET_VRF_OPERATOR` | not set | not set |
| `DENDRA_ALERT_NET_VRF_PUBKEY` | not set | not set |

`DENDRA_ALERT_NET_VRF_OPERATOR` is the `dendra1...` address of the operator of the validator (45 characters,
the bech32 alphabet; the checksum is not verified here) and `DENDRA_ALERT_NET_VRF_PUBKEY` is the expected VRF
public key, 64 lowercase hex characters. Set both or neither: one alone, or a value in the wrong format, is
refused at start with exit 2.

The reading is `network.go::readNetwork`, which returns a `networkState` with a figure or an unknown
for each line and a reason for each unknown (`networkState.failures`) and for each defect
(`networkState.defects`), so that a page can show the same state.

## The dashboard command

`dendra-alert dashboard` shows the output of `network` as a page in your own browser. You start it by
hand and it runs until you press Ctrl-C: it is not a service and installs nothing. From WSL, in
`chain`:

```bash
go run ./cmd/dendra-alert dashboard
```

then open `http://127.0.0.1:8787/`. The address is the setting `DENDRA_ALERT_DASH_LISTEN` or the option
`--listen`; the option wins. Only an IP address of `127.0.0.0/8` or `::1` with a port is accepted. Any
other address, the wildcard addresses and every host name (`localhost` included) are refused at start
with exit 2, before anything listens.

- `/` is one page with its style and script inline: no external file, font, cookie or storage. It
  asks `/api/network` again every 60 s and shows each line of `network`, the time of the reading, and
  for every unknown figure a visible `unknown` mark with the reason of its source.
- `/api/network` is the same reading as JSON. Each figure is `{"known": true, "value": 12}`; a figure
  the source could not give is `{"known": false, "value": null}`, never 0, and a figure the feed
  leaves out is a known 0, as in `network`. `lines` repeats the lines of `network` with an `unknown`
  flag, a `defect` text (empty when the line is right) and the `reasons` of the source; `unreadable` lists
  the failed sources, `defects` lists the lines that read a wrong figure, and `complete` tells whether
  every source was read in full and no line is a defect.
- One reading is kept for at most 30 s, so any number of open tabs makes one set of calls to the public
  endpoints, and the server never reads more often than that. A reading takes the settings of `network`
  from the environment (the table above).
- Only GET and HEAD are served, and only with the listen address as the `Host` header, so that a page
  of another site cannot reach it through a name that resolves to your machine. Every answer carries
  `Content-Security-Policy`, `X-Content-Type-Options: nosniff` and `Referrer-Policy: no-referrer`.
- It needs no webhook, no `$HOME` and no state directory, and writes no file.

Exit codes: 0 after Ctrl-C, 1 if the server fails, 2 when it is not run (an option or a setting that
is refused, or an address that cannot be bound).

## The checks

| Name | Fires when |
|---|---|
| `blocks` | the height read from the node's `/status` has not changed for `DENDRA_ALERT_STALL_S` seconds |
| `memory` | no container runs for the chain service, or `dendrad` holds resident memory plus swap at or above `DENDRA_ALERT_CHAIN_MEM_PERCENT` of its container's memory cap, rounded down to whole MiB. A missing or nonpositive cap, an invalid `GOMEMLIMIT`, or a threshold at or below an active `GOMEMLIMIT` counts as unreadable. |
| `kit` | inside the lead window before `DENDRA_KIT_DEADLINE`, more proven live nodes than tolerated still declare a kit below `DENDRA_KIT_MIN` |
| `grading` | a ranked day with sampled answers has no grade, and the owner did not accept it |
| `payout` | the season payout cron raised its alert file, or wrote nothing to its log for `DENDRA_ALERT_PAYOUT_SILENT_H` hours |
| `bot` | the Discord bot's container exists and does not run, has restarted three times, or its health check says Discord no longer answers it. No container is quiet (not deployed, or taken down on purpose) unless `DENDRA_ALERT_BOT_EXPECTED=1`: then no container fires `bot-missing`, and a running container that reports no health check fires `bot-blind` |
| `proof` | two alerts from one read of the proof feed. `proof-stale`: the snapshot the feed serves is older than `DENDRA_ALERT_PROOF_MAX_AGE_S` seconds. `slash-burst`: its slash counters rose by `DENDRA_ALERT_SLASH_BURST_EVENTS` events or more within `DENDRA_ALERT_SLASH_WINDOW_H` hours |
| `interval` | alerts outside a configured positive tolerance. It reports the measured time between blocks over `DENDRA_ALERT_INTERVAL_WINDOW_BLOCKS` blocks beside the interval the parameters assume (`chaintime.TargetBlockSeconds`) and their ratio, in the status and on the board |
| `balance` | the udndr balance of the accounts key or of the workload key is under its threshold, or cannot be read. Each key is watched when its address and its threshold are both set (`DENDRA_ALERT_ACCOUNTS_ADDRESS` with `DENDRA_ALERT_ACCOUNTS_MIN_UDNDR`, `DENDRA_ALERT_WORKLOAD_ADDRESS` with `DENDRA_ALERT_WORKLOAD_MIN_UDNDR`); neither has a default, and the check is quiet while no key is set |
| `disk` | a node filesystem or the configured disk path reaches `DENDRA_ALERT_DISK_MAX_USED_PCT` percent used (early warning), has fewer than `DENDRA_ALERT_DISK_MIN_FREE_GIB` GiB free (urgent), or cannot be read |
| `front` | the public https front does not answer a node: the GET of `DENDRA_ALERT_FRONT_URL` (in practice `https://api.dendranetwork.com/rpc/status`) fails to connect, times out, fails TLS, answers anything but HTTP 200, or answers JSON with no `result.sync_info.latest_block_height` as a string of digits. It is an error of the check, not a finding: the unreadable alert `front-unreadable` fires after `DENDRA_ALERT_UNKNOWN_PASSES` passes, as for the node. Off while `DENDRA_ALERT_FRONT_URL` is empty |

The balance check reads `/cosmos/bank/v1beta1/balances/<address>/by_denom?denom=udndr` from `DENDRA_ALERT_REST_URL` and
compares the amount as a whole number of any size: a balance equal to its threshold is not under it. Each key has
one alert, `balance-accounts` or `balance-workload`, that says which key, its balance and its threshold. An answer
that is not JSON, has no balance, names another denom or carries an amount that is not a whole number is not read
as a zero: the alert says the balance is `?`, at the first pass, and it changes from low to unreadable and back
without being resolved in between. An address that is not a valid `dendra1` bech32 address (checksum included), a
threshold that is not a whole number above zero, or half a pair refuses the start with a message naming the setting.

The disk check discovers the node and validator homes and their data directories under `/srv/dendra`. It also
reads `DENDRA_ALERT_DISK_PATH` and discovers any node homes under that path. Each filesystem has one reported reading and
its own alert. Free space from `statfs` is what a process without root privileges can write. The used percentage
is used space divided by used plus available space, rounded up as in `df`. Used at or above the limit produces an
early alert. Free space under the floor takes precedence and produces an urgent alert. An unreadable path gives
`?`. A test compares the default thresholds of 75 percent and 10 GiB with the decisions of `dendra_host.sh`.

The front check reads the public front the way the world does, with one GET of `DENDRA_ALERT_FRONT_URL`, from this host,
because every other check reads the node on loopback and stays green when the front (the web server, with the RPC gate, the REST
and the accounts service behind it) is dead. The read is good only with HTTP 200 and a node's `/status` body; a redirect is not
followed. The unreadable alert names the cause in short plain English (connection refused, no answer within the read
timeout, TLS error, HTTP 403 instead of 200, the answer is not JSON, no height). The URL must be an absolute `https://`
URL with a host and no credentials; anything else refuses the start naming the setting.

The proof check answers one of three ways about the feed. Fresh: the snapshot is at most the limit old,
and nothing fires. Old: it is older, and `proof-stale` fires; the reason the feed gives for its failing
builds is never quoted. Unreadable: the feed did not answer, sent no built snapshot, or sent a time that
cannot be an age (zero, or ahead of the clock of the host); that is an error of the check, and the
unreadable alert follows after `DENDRA_ALERT_UNKNOWN_PASSES` passes. An unreadable feed is never read as
fresh. The slash counters are running totals, so the alert keeps the readings of the window in
`state.json`, each dated by the time the feed built the snapshot it came from. A counter that goes down
(jobs pruned, feed rebuilt) starts a new series, and a null counter makes the read unreadable, never a
zero. The message gives the number of events, the time they took, the amount slashed in that time and
the threshold; it names no miner and claims no share of stake, since the feed carries neither for the
window.

A planned stop pauses the proof and interval checks. Set the voted height in `DENDRA_ALERT_PLAN_HEIGHT`.
At the halt, `/status` reports that height while the application still has the preceding block committed.
The blocks check keeps its last observation in `state.json` so the watch can continue if RPC goes away.
The grace runs for `DENDRA_ALERT_PLAN_GRACE_H` hours from the first observation of the halt. When configured,
a matching mainnet `upgrade-info.json` can confirm a halt between polls and anchor grace to the marker's
timestamp. Normal alerting applies once grace expires, the chain advances past the planned height, or no
height has ever been observed. Disk and unrelated service checks continue during the planned stop.

A check that cannot read its source does not fire at once: after `DENDRA_ALERT_UNKNOWN_PASSES`
failed passes in a row it raises an unreadable alert. A check named in `DENDRA_ALERT_SKIP_CHECKS`
no longer speaks, and the records it raised go without a message.

## The board

The board is optional. Its webhook is the file `board-webhook` of the state directory, read by the
same rules as `webhook` (mode 600, one URL alone on one line, an https chat webhook URL, no
symbolic link, the value never printed). Without that file the board is off: `run` logs
`board: off (no board-webhook file)` and the alerts work as before. Any other problem with the
file is logged and makes the pass exit 1; it never stops an alert.

The board comes after the alerts of the pass, once their state is saved, so it never delays or
blocks one. It still runs under the lock of the pass, so all of it, reads and posts, is bounded by
four times `DENDRA_ALERT_READ_TIMEOUT_S`, at most 90 seconds, and its three sources are read side
by side. Every pass then:

- rewrites the live message. With no message on record it posts one (with `wait=true`, so that the
  reply carries the message id, digits only, which is recorded in `state.json`). With an id on
  record it edits that message; an HTTP 404 means the owner deleted it, and a new one is posted and
  recorded. Any other failure (429, 5xx, no answer) is logged, keeps the id, makes the pass exit 1,
  and the next pass tries again.
- posts the summary, a new message that is never edited, once per period of
  `DENDRA_ALERT_BOARD_SUMMARY_EVERY_H` hours. The periods start at 00:00 UTC (every 4 hours, the
  default: 00:00, 04:00, 08:00, 12:00, 16:00 and 20:00 UTC), so the value must divide 24. A
  summary is due on the first pass whose period is later than the period of the last summary
  posted, or when none was posted yet; a pass that comes after several missed periods posts one
  summary only. It gives the change of the main figures since the previous summary. A summary that
  fails to post is tried again at the next pass, and nothing is recorded until it goes out. The
  log says `board: summary posted (period of <UTC start>)` or `board: the summary was not posted:
  <why>`.

Every message carries an empty mention list, so it can ping nobody. The board shows numbers and
the program's own words only, never a text an operator declared (no model or GPU names), so a
declared string cannot put markdown or a link in the channel.

The live message: its description says `No alert firing.` or `Alerts firing:` with the keys of
every alert that fires after the pass, delivered or not, and `Unreadable:` with the checks and
sources that could not be read this pass. `Stale:` names the proof feed when it serves a snapshot
it kept because its builds fail (its `refresh.current` is false), with the time of that snapshot
and since when the builds fail; its figures then show, marked `(stale)`. Its color is red when an
alert is firing, amber when nothing fires but something could not be read or is stale, green
otherwise.

A board message whose id the program lost is no longer rewritten: it keeps the time of its last
pass and can be deleted by hand. That happens when the reply to a post never came back although
the chat took the message, when `state.json` could not be saved after the post or was set aside,
and when the board was turned off (see below); the next pass posts a new message.

| Field | Reads |
|---|---|
| Height | the node's `/status`, `latest_block_height`, as the `blocks` check read it |
| Last block | the age of `latest_block_time` against the clock of the pass |
| Block interval | what the `interval` check measured: seconds per block over its window, the assumed interval and their ratio. Shown only while that check runs |
| Node memory | resident memory plus swap of `dendrad` and the alert threshold from the same reading. An unreadable check shows `?`. |
| Nodes (mainnet: Machines reporting) | capacity `live_nodes` and `verified.live_nodes`; on the mainnet, `live_nodes`, the machines that send their hardware |
| GPUs proven (mainnet: GPUs reported) | capacity `verified.gpus` and `verified.vram_total_mb`, in GiB |
| Judges | capacity `verified.judge_roles.active`; on the mainnet, the miners present that hold a judge seat |
| Active miners | capacity `onchain.present`, when `onchain.measured` is true |
| Kits proven | capacity `verified.kit_versions`, highest kit first |
| Jobs | proof `jobs.total` and `jobs.settled` |
| Audits | proof `audit_outcomes.audits_opened`, `.verified` (concluded by a jury) and `.in_progress`; when the feed cannot give one, proof `jobs.resolved_by_quorum` plus `.resolved_by_adjudication`, and `jobs.audit_pending` plus `.deferred_no_jury` |
| Held | proof `held.count` and `held.total_udndr`, in DNDR with two decimals |
| Slashes | proof `slashes.events` |
| Season | programme status `day`, `ended` and `rules.end_time` |
| Ungraded days | programme status `ungraded_ranked_days`, marked accepted when every day is in `DENDRA_ALERT_ACCEPTED_UNGRADED_DAYS` |
| Payout cron | what the `payout` check concluded: `ok` and its note, or the alert keys |

The summary gives Blocks, Jobs settled, Audits opened and Concluded by a jury as a change and the
value now (`+16,900 (height 387,116)`), then Nodes, Judges active now and Season day (on the mainnet,
Active miners and Judges present), and the alerts firing now. The figures it showed are kept in `state.json` for the next one.

The zero rule holds on every field. A source that answered but omits a number shows 0, the zero
value of the field. A value or a section the source sent as null shows `?` in its place, and the
source stays readable: its name does not go to `Unreadable` and the color does not change. Every
field of a source that could not be read shows `?`, and the name of that source goes to
`Unreadable`. A number of another form (a fraction, a string, a negative count) fails the read of
the source. The proof feed must also send a built snapshot: before its first build, or after
failed builds with nothing kept, it serves its `refresh` section alone, with
`refresh.snapshot_generated_at` null, and a payload without that time or without one of its
`jobs`, `audit_outcomes`, `held` or `slashes` sections counts as not read. A field of a check that
is skipped says `not checked (skipped)`. In the summary, a figure unknown now or in the previous
summary gives `?` for its change, and so does a figure of a stale proof feed; an unknown figure is
stored as null, never as 0.

## Settings

A value comes from the environment first, then from the file `settings` of the state directory
(`NAME=VALUE` lines; a name that is not a setting is an error, so a typo is never taken for a
value), then from the default below. `DENDRA_ALERT_DIR` names that directory, so it cannot be set
in the file. `{home}` in a default stands for `$HOME`, which must be set
to an absolute path.

| Name | Default | Role |
|---|---|---|
| `DENDRA_ALERT_DIR` | `{home}/.dendra-alert` | state directory: webhook, board-webhook, settings, state.json, alert.log, run.lock |
| `DENDRA_ALERT_RPC_URL` | `http://127.0.0.1:26657` | RPC of the chain node on this host |
| `DENDRA_ALERT_CAPACITY_URL` | `http://127.0.0.1:8092/capacity` | capacity registry on this host (`verified.kit_versions`) |
| `DENDRA_ALERT_PROGRAMME_URL` | `https://testnet-api.dendranetwork.com/final-season/v1` | season programme API, as the grading cron reads it (`status.ungraded_ranked_days`) |
| `DENDRA_ALERT_ENV_FILE` | `{home}/dendra/.env` | compose `.env` that carries `DENDRA_KIT_MIN` and `DENDRA_KIT_DEADLINE` |
| `DENDRA_ALERT_PAYOUT_DIR` | `{home}/.dendra-season-payout` | directory of the season payout cron (season-payout.alert, season-payout.log) |
| `DENDRA_ALERT_COMPOSE_PROJECT` | `dendra` | compose project name of the chain host |
| `DENDRA_ALERT_CHAIN_SERVICE` | `chain` | compose service name of the node |
| `DENDRA_ALERT_STALL_S` | `900` | seconds the block height may stay still before the blocks alert fires |
| `DENDRA_ALERT_CHAIN_MEM_PERCENT` | `90` | whole percentage of the running chain container's memory cap at which the memory alert fires, from `50` to `99` |
| `DENDRA_ALERT_KIT_LEAD_H` | `72` | hours before `DENDRA_KIT_DEADLINE` from which the adoption check runs |
| `DENDRA_ALERT_KIT_BELOW_MAX` | `0` | verified live nodes below `DENDRA_KIT_MIN` tolerated before the adoption alert fires |
| `DENDRA_ALERT_PAYOUT_SILENT_H` | `7` | hours without a line in season-payout.log before the payout cron counts as silent |
| `DENDRA_ALERT_ACCEPTED_UNGRADED_DAYS` | (empty) | ranked days with no grade that the owner accepted, separated by commas or spaces |
| `DENDRA_ALERT_UNKNOWN_PASSES` | `3` | consecutive passes a check may fail to read before an unreadable alert fires |
| `DENDRA_ALERT_REPEAT_H` | `12` | hours between two reminders of an alert that stays firing |
| `DENDRA_ALERT_SKIP_CHECKS` | (empty) | checks to leave out, separated by commas: blocks, memory, kit, grading, payout, bot, proof, interval, balance, disk, front |
| `DENDRA_ALERT_READ_TIMEOUT_S` | `20` | seconds a read of the node, a service or docker may take |
| `DENDRA_ALERT_PROOF_URL` | `http://127.0.0.1:8090/proof` | proof feed on this host (jobs, audits, held funds, slashes), read by the proof check and for the board |
| `DENDRA_ALERT_BOARD_SUMMARY_EVERY_H` | `4` | hours between two board summaries; the periods start at 00:00 UTC (every 4: 00, 04, 08, 12, 16, 20). One of 1, 2, 3, 4, 6, 8, 12 or 24 |
| `DENDRA_ALERT_BOT_PROJECT` | `dendra-bot` | compose project name of the Discord bot, watched by the bot check |
| `DENDRA_ALERT_BOT_SERVICE` | `bot` | compose service name of the Discord bot |
| `DENDRA_ALERT_BOT_EXPECTED` | `0` | `1` once the Discord bot is reinstalled on this host: no container then fires `bot-missing`, a running one with no health check fires `bot-blind`. Only 0 or 1 |
| `DENDRA_ALERT_PLAN_HEIGHT` | `0` | upgrade plan height reported by `/status` at the halt. Zero means no plan |
| `DENDRA_ALERT_PLAN_GRACE_H` | `6` | hours during which the halt at the plan height counts as planned |
| `DENDRA_ALERT_PROOF_MAX_AGE_S` | `300` | seconds the snapshot the proof feed serves may be old before `proof-stale` fires |
| `DENDRA_ALERT_SLASH_BURST_EVENTS` | `5` | slash events the proof feed may add within one window before `slash-burst` fires |
| `DENDRA_ALERT_SLASH_WINDOW_H` | `1` | hours of that window, 1 to 48 |
| `DENDRA_ALERT_INTERVAL_WINDOW_BLOCKS` | `600` | blocks back from the latest one over which the interval check measures |
| `DENDRA_ALERT_REST_URL` | `http://127.0.0.1:1317` | REST of the chain node on this host, read by the balance check |
| `DENDRA_ALERT_ACCOUNTS_ADDRESS`, `DENDRA_ALERT_ACCOUNTS_MIN_UDNDR` | (not set) | `dendra1` address of the key of the accounts service and the udndr balance under which it alerts; both or neither |
| `DENDRA_ALERT_WORKLOAD_ADDRESS`, `DENDRA_ALERT_WORKLOAD_MIN_UDNDR` | (not set) | the same for the client key of the project workload |
| `DENDRA_ALERT_DISK_PATH` | `/srv/dendra` | additional path to check and optional root of node homes |
| `DENDRA_ALERT_DISK_MAX_USED_PCT` | `75` | percent used from which the disk alert fires |
| `DENDRA_ALERT_DISK_MIN_FREE_GIB` | `10` | GiB free under which the disk alert is urgent |
| `DENDRA_ALERT_FRONT_URL` | (not set) | absolute `https://` URL of the public front, read by the front check (`https://api.dendranetwork.com/rpc/status`); empty leaves the check off |

`DENDRA_ALERT_BOARD_DAILY_HOUR_UTC`, read by the binary that posted the summary once per UTC day,
is no longer read. A settings file that still holds it keeps loading: the line is ignored, and each
run and the status command print a note asking to remove it.

Each run and the status command print a note if `DENDRA_ALERT_CHAIN_MEM_MIB` is still set. The
check reads the memory cap and `GOMEMLIMIT` from the running container. An absent `GOMEMLIMIT`
or the value `off` disables the Go limit.

## The state directory

Everything the command keeps lives under `DENDRA_ALERT_DIR`: the `webhook` file, the optional
`board-webhook` file, the `settings` file, `state.json` (what the last pass saw, the board's
message id and the time and figures of the last summary included), `alert.log` (rotated at 1 MiB) and `run.lock`. A
second pass that finds the lock held stops without posting; a `state.json` that does not parse is
set aside and the pass starts from an empty state, so a damaged file cannot stop every later
alert.

The board's record is the `board` key of `state.json`. Its fields are those of the binary that posted one summary
per UTC day, so a state written by either reads with the other; with the new binary, the next
summary after such a state waits for the next period. A pass that finds no `board-webhook` file
drops that key, so that a state written while the board is off reads with a binary older than the
board, whose decoder refuses a key it does not know and would set the whole state aside (every
firing alert would then be posted again as new). Before going back to such a binary, remove the
`board-webhook` file and let one `run` pass.

The slash readings are the `slashes` key of `state.json`, present only while the proof check runs and has
read something. With that check skipped a pass drops the key, so that the state reads again with a binary
older than the check, whose decoder refuses a key it does not know. Before going back to such a binary,
skip the `proof` check and let one `run` pass.

The webhook is read from the file `webhook` of the state directory and from nowhere else: mode
600, one URL alone on one line, an https chat webhook URL (a redirect is not followed, and the
value never appears in a message or an error).

## Exit codes

- 0: the command did its work. For `run`, the pass finished, whether alerts are firing or not, or
  another pass holds the lock.
- 1: `run` or `test` could not deliver a message (to either webhook), or found a board webhook
  file that is there but not ready; `status` found an alert firing, a check it could not read, a
  board source it could not read or a stale proof feed while the board webhook is ready, a state
  it could not read or a webhook file that is not ready; `baseline` could not read the public
  status; `network` could not read a source in full (a `?` is on its output) or found a defect (a
  `defect` line is on its output).
- 2: usage, or the configuration is not ready (for `network` and `dashboard`, a setting that is not an
  http or https address, a network other than `testnet` or `mainnet`, a window or stall limit that is not a
  whole number, or only one of the two VRF settings; for `dashboard`, also a listen address
  that is not loopback); for `run` and `test`, also the webhook file or the
  state directory, and for `run` a state that could not be read or saved.
