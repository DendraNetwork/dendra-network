# Dendra, in detail

This page is the long description of the project: the roles, the life of a request, verification, the economy and
who reads a prompt. The repository's README is the short version. The [litepaper](litepaper.md) argues the design
choices, [governance](governance.md) says who can change what, and [verification](verification.md) covers how to
check the repository and the chain.

> **Status: the mainnet started on 1 December 2026, 12:00 UTC.** `$DNDR` pays for inference and rewards miners
> and judges inside the protocol. The chain is permanent. The [Final Testnet Season](#final-testnet-season) ended
> on 7 November 2026, and its rewards are converted into mainnet DNDR in the genesis. Beyond what the chain does,
> this repository makes no promise.

## The roles

- **GPU (NVIDIA): mine.** The kit's hardware probe, [`deploy/hw_probe.sh`](../deploy/hw_probe.sh), reads the card's
  memory and gives the class of open model it can serve.
- **Judge: beside your miner.** Pass `--judge` to the Linux bootstrap to add the judge or `--no-judge` to leave it off.
  A miner with the judge enabled can be drawn onto a jury. The network's judge model, a mixture-of-experts, runs on the CPU and needs at least `MOE_CPU_MIN_RAM_MB` of
  system RAM (the floor [`deploy/hw_probe.sh`](../deploy/hw_probe.sh) applies;
  `bash deploy/hw_probe.sh --judge-floor-mb` prints it; under Windows, the RAM of WSL 2).
- **No NVIDIA card:** a machine that meets the judge's requirements can run the CPU judge on its own.
  No mining model runs on the CPU.
- **Full node:** no GPU is needed. Use the [standalone mainnet node kit](../deploy/mainnet-node/install.sh),
  or run the node that comes with the miner kit. Outside validators are closed at launch.

## Final Testnet Season

The Final Testnet Season ended on 7 November 2026 at 23:59 UTC. It paid miners and judges testnet DNDR by a
formula published in advance, on what the chain recorded and on the programme's published evidence, and anyone can
recompute a ranked day with [`final_season_rank.py`](../services/final_season_rank.py). Each testnet DNDR the
season paid becomes one mainnet DNDR, credited in the mainnet genesis to the address that received it, at most
3 000 DNDR in total, taken from the community pocket. Faucet grants, transfers, on-chain job pay and the work
subsidy of the testnet are not converted.

## What Dendra is

Dendra is a sovereign Layer-1 whose useful work is **AI inference**. A client sends a prompt over HTTPS to a gateway
that serves the chat-completions API (`/v1/chat/completions`), which runs a content filter and then **seals**
(encrypts) the prompt to the serving miner's on-chain key. The relay carries ciphertext only. The miner decrypts it
in memory and runs the inference **on its own machine**, on its GPU, with an open model sized to that card. The work
is **settled on a sovereign Cosmos chain** (payment, vesting, anti-Sybil) and **verified economically**. A random sample of jobs is re-checked by a jury of judges, who read the prompt and the answer to
judge them, and a dishonest miner that a concluding jury convicts is **slashed** (loses part of its bond) and loses
the pay still held for it. The chain stores no prompt or answer text: it stores salted hashes of the prompt and of
the answer, a hash of the answer's *embedding* (a list of numbers that summarises its meaning, never written on
chain), verdicts and counters.

## How it works

A request goes from the chat client to the chat-completions gateway, which opens a job on the chain (escrow, VRF
beacon, stake-weighted committee). The miner answers the sealed prompt on its own machine, the chain settles the job,
and the answer returns through the relay and the gateway. Verification is **optimistic**: one primary miner is paid
(k=1), a fresh committee audits a VRF-sampled fraction of jobs, and a proven cheat is **hard-slashed**, which makes
cheating negative-EV wherever an audit can conclude. The jury floor is a rule: `audit_min_quorum` declared judges
that are present and eligible, besides the miner under audit, which the jury excludes; below it, a drawn job is
refunded to its client after `audit_unwind_blocks` and nobody is slashed. On a missing reveal the shipped juror
abstains (`chain/cmd/dendra-miner/judge_sealed.go::judgeAbstainVote`), since it cannot be told apart from a relay
outage. When the audit unwinds, the held fee returns to the client. The audit judge is an
**LLM-as-judge** (an embedding cosine cannot judge correctness: it accepts both word-salads and fluent false facts).
The audit committee is **drawn and anchored on-chain** at sampling time, stake-weighted, and **only its summoned
members can vote**. A hard slash requires **at least two thirds of the anchored seats** to return "invalid" and a
strict majority of the voting stake, with at least `audit_min_quorum` voters, so
a minority verdict cannot slash an honest miner. With no anchored committee, no hard slash fires at all
(fail-closed). The launch genesis **arms** this optimistic mode; an earlier redundant mode, with three miners per job
compared by their embeddings, is retired, since the chain holds no embedding to compare
(`chain/x/jobs/keeper/msg_server_settle_semantic.go::SettleSemantic`). The randomness behind every
assignment and audit draw comes from a **VRF seed**: each validator that anchored a VRF key contributes through its
vote-extension, with a verifiable random function whose output anyone can check.

Those three properties are **pinned by a dedicated test suite**,
[`chain/x/jobs/keeper/readme_public_claims_test.go`](../chain/x/jobs/keeper/readme_public_claims_test.go),
which exercises the anchored-committee rule, the two-thirds bar and the zero-seat (fail-closed) case under the
**default** parameters, not under a launch-kit setting.

## The live network

**The mainnet started on 1 December 2026, 12:00 UTC**, from a fresh genesis, on a permanent chain. Read its activity directly from the chain:

```
curl -s https://api.dendranetwork.com/rest/dendra/jobs/v1/job
curl -s "https://api.dendranetwork.com/rpc/tx_search?query=%22message.module%3D%27jobs%27%20AND%20tx.height%3E%3D1%20AND%20tx.height%3C%3D1000%22&per_page=1"
```

At launch there is one validator, operated by the project: outside validators and public delegation are closed
until a governance vote opens them ([who can change what](https://dendranetwork.com/powers/)).

**Validators order the blocks and seed the draws.** Validators order and finalise blocks with CometBFT
consensus; read the set with `curl -s https://api.dendranetwork.com/rpc/validators`. A bonded
validator that anchors a VRF key (`tx jobs register-validator-vrf-key`) contributes to the randomness of
every work assignment and every audit draw through its vote-extension. A draw's seed counts only when at
least `committee_min_vrf_contributors` validators contributed on that block, together carrying at least
two thirds of the committing power. Read the floor as `committee_min_vrf_contributors` in
`dendrad query jobs params -o json`.

**Two independent floors stand in the path of a job.** The first is applied when a job is opened:
`chain/x/jobs/keeper/pool_freeze.go::enoughEligibleMinersToVerify` counts the miners eligible **and
present** in the pool the job would freeze. Its full floor is `audit_min_quorum` + 1 (a quorum of 0, or
absent from the output, selects the compiled 4 through `effectiveSlashFloor`), because the jury
excludes the miner under audit. It refuses a job below that floor unless the chain runs optimistic
verification (`verification_mode` 1) with `audit_unwind_blocks` above 0 and `hold_bps` at 10000. With
all three, the floor drops to one present miner: an audited job no jury can conclude then ends with its
client refunded after `audit_unwind_blocks` if it is stalled. A selected job needs a verdict before its fee can be paid to the miner. The second floor is the seed floor above, applied to the audit draw:
`dendrad query jobs committee-seed-health -o json` returns `latest_contributors` and the floor side by
side; only a bonded validator moves it, never a miner registration. On a block below either bar no
sampled audit is drawn and the due jobs are deferred (the chain logs each deferral), so a proposer gains
nothing by withholding the seed. A settled job whose audit draw waits for a seed is refunded to its
client after `audit_unwind_blocks`, exactly as one no jury can conclude.

**Live figures come from the chain**: `/dendra/jobs/v1/params`, `/dendra/jobs/v1/miner`,
`/dendra/jobs/v1/committee_seed_health`. When the open-job refusal fires, it names the shortfall in the
transaction's error.

**The protocol pays for work from block 1.** A miner that registers and serves a job is paid in `$DNDR`
by the protocol, out of the client fee and the pre-allocated Reserve. The mechanism, role by role, is
in [What the protocol pays](#what-the-protocol-pays). With `hold_bps` at 10000, as in the launch
genesis, settlement **retains the whole fee**: the miner's net share, the protocol's cut and the
deferred burn. Finality pays the miner and the validators/team/treasury cut; a retention that no jury
resolves within `audit_unwind_blocks` returns to the client, cut included. The mechanism is in
[Escrow](#escrow).

| Fact | Verify it yourself |
|---|---|
| **Supply starts at exactly 10,000,000 DNDR and can only fall.** `x/mint` is not in the binary, so no code path increases it; the soft burn on fees is the only thing that moves the total, and it moves it **down**. So the check is an **inequality, never an equality**: one denom, `0 < supply ≤ 10000000000000 udndr`, strictly below the genesis figure once any fee has burned, and never larger between two reads. Read it live. | `curl -s https://api.dendranetwork.com/rest/cosmos/bank/v1beta1/supply` should return exactly one entry, `denom: udndr`. Compare its `amount` against the genesis total `10000000000000` (in `https://api.dendranetwork.com/genesis.json`, `app_state.bank.supply`): it must be no larger, and strictly smaller once any fee has burned; the gap is the burn since genesis. Read it twice: it must never have grown. |
| **The served genesis matches the one this repository pins.** The pinned digest, [`docker/GENESIS_SHA256`](../docker/GENESIS_SHA256), reaches you through the repository host, and `deploy/join.sh` refuses a served genesis that differs from it, so a truncated download and a forged genesis host are both caught. | `curl -s -o g.json https://api.dendranetwork.com/genesis.json && sha256sum g.json`, then compare with `GENESIS_SHA256` in `https://api.dendranetwork.com/network-info.txt` and with the line of this chain in `docker/GENESIS_SHA256` of your clone (`<chain_id>=<sha256>`); all three must agree. |
| **The active validator set is read from the chain.** Bonded validators that are not jailed order the blocks; those that anchored a VRF key also contribute to the randomness beacon. The staking registry can also list a **jailed** validator, which keeps its stake but produces no blocks and contributes nothing to the beacon, so the active set is the one to read. Jail for downtime costs stake, which is why [`deploy/README.md`](../deploy/README.md#becoming-a-validator-read-this-first) states the cost of the role before you bond. | Active set: `curl -s https://api.dendranetwork.com/rpc/validators`, then read `result.total` and compare the `voting_power` values. Registry: `curl -s https://api.dendranetwork.com/rest/cosmos/staking/v1beta1/validators`, then read `status` and `jailed` on each; a validator in the active set is `BOND_STATUS_BONDED` with `jailed: false`. |
| **A draw needs a validator VRF seed, counted block by block.** The launch genesis sets `committee_seed_source=1`, so a work assignment or a sampled audit draw happens only on a block where at least `committee_min_vrf_contributors` validators carried a VRF vote-extension ([`chain/x/jobs/keeper/audit_sampling.go`](../chain/x/jobs/keeper/audit_sampling.go), the `committee_seed_source == 1` branch), and only if those contributors carry at least two thirds of the committing power. Contributors are counted **per block**, so this reads as a rate: a validator contributes on the blocks its vote-extension reaches the proposer, and a jailed validator does not contribute. Jobs that found no seed are re-queued for a later block (the chain logs each deferral and emits an `audit_draw_deferred` event), and one whose retention reaches `audit_unwind_blocks` is refunded to its client. Deferral is **fail-closed** throughout: no retained payment released to the miner, no slash fired. | `dendrad query jobs committee-seed-health -o json`: compare `latest_contributors` against `committee_min_vrf_contributors`; a draw runs only when the first reaches the second, **for that block**. In `dendrad query jobs audit-deferred -o json`, `job_ids` lists the jobs the lottery selected whose jury was below the floor (`deferred_no_jury`); jobs deferred for want of a seed are not listed there, so read `dendrad query jobs held-summary -o json` (the retained total and the age of the oldest retention). `audits_opened` counts each job's first selection, whether deferred or anchored, plus human disputes. |
| **The jury floor is set by a parameter.** An audit's jurors are drawn from the **declared judges** among the miners present in the job's frozen pool (availability proved in the current or previous window; a judge declares itself on chain and stays eligible while it answers), the jury excludes the miner under audit, and a verdict needs votes at the jury bar (`audit_min_quorum` when set, else the compiled floor, and at least two thirds of the anchored seats, `chain/x/jobs/keeper/antievasion.go::auditRelativeBar`), so an audit can only conclude once **at least `audit_min_quorum` declared judges are eligible and present, besides the miner under audit**. When an audit unwinds, the client gets the retained fee and protocol cut back and the miner keeps its stake. A stalled audit can unwind after `audit_unwind_blocks`. A sealed jury that finishes below the threshold can unwind sooner, and its votes may qualify the miner for a Reserve payment. Read the parameters from the chain. | `dendrad query jobs list-miner -o json`: `pagination.total` is the registered count, a ceiling on the present one · `dendrad query jobs miner-judge <miner_id>`: `declared` for one miner (no query lists the judges: read the miners you care about) · `dendrad query jobs params -o json`: read `audit_min_quorum` and `audit_unwind_blocks` · `dendrad query jobs held-summary -o json` shows what is retained and for how long. Over plain HTTP: `curl -s https://api.dendranetwork.com/rest/dendra/jobs/v1/miner` and `.../dendra/jobs/v1/params` |
| **A miner's bond stays in place while it has a retained fee.** A held payment counts as an open obligation, and the same guard that refuses a voluntary exit also blocks eviction ([`chain/x/jobs/keeper/msg_server_miner.go`](../chain/x/jobs/keeper/msg_server_miner.go), the open-obligations branch). The bond stays locked until that audit concludes, or until `audit_unwind_blocks` elapses and the fee returns to the client. Stake an amount you are happy to leave in place while audits resolve. | `dendrad query jobs held-summary -o json` |

**An empty answer is an answer.** On a fresh genesis `audit-deferred` returns `{}` and `list-miner` an
object with no entries. Protobuf omits fields at their zero value, so a field missing from the JSON
means zero; a query that fails returns an error instead.

**A deferral ends by itself.** It is a threshold being unmet, not a failure, and two distinct thresholds
gate a *selected* job's verdict:

1. **Enough VRF contributors on the same block.** `register-validator-vrf-key` from a bonded validator
   makes it a contributor, and the `committee_min_vrf_contributors` floor has to be met **on the block
   the draw is attempted**. A validator contributes on the blocks its vote-extension reaches the
   proposer, and jail stops the contribution. `committee-seed-health` prints the count for the block it
   was asked about: compare `latest_contributors` against `committee_min_vrf_contributors`.
2. **`audit_min_quorum` declared judges present.** The jury is drawn from the declared judges among the
   present, eligible miners of the job's frozen pool, except the primary, and it is anchored only once it
   has at least `audit_min_quorum` members. Both outcomes are gated on the jury bar: `audit_min_quorum`
   when set, else the compiled floor, and at least two thirds of the anchored seats, rounded up
   (`auditRelativeBar`): releasing a held fee requires valid votes at that bar, and a slash needs invalid
   votes at it ([`chain/x/jobs/keeper/antievasion.go`](../chain/x/jobs/keeper/antievasion.go),
   `auditVindicateDecision` and `auditSlashDecision`). At least `audit_min_quorum` declared judges, plus
   the primary they are judging, is the miner floor: read `audit_min_quorum` from
   `dendrad query jobs params -o json`, and read each judge with
   `dendrad query jobs miner-judge <miner_id>`. Below that floor no committee is anchored: the selected job
   is marked, its draw defers with `deferred_no_jury` (listed by `audit-deferred`), and once its retention
   reaches `audit_unwind_blocks` the client is refunded. A judge declares itself from a node started with
   `--judge`, and one that stops voting leaves the draw after `judge_missed_draws_max` seats without a
   verdict.

Both are required before a *selected* job's held fee is paid. Neither needs a genesis change or a
redeployment, and neither is waited on for ever: a retention that no jury concludes within
`audit_unwind_blocks` returns to the client, fee and cut together. Retention is checkable:
`dendrad query jobs held-summary -o json` returns the retained total, the number of retentions and the
**age of the oldest one**.

The chain, not this page, is the live state: re-run the queries above to read it.

## Tested end to end

- **The invariants hold in the binary itself and are pinned by the test suite**: fixed supply,
  settle-once, bonds untouched outside a slash, the two-thirds anchored-seat bar.
- **Inference to payment ran end to end on a bench**: real jobs, settled on chain, with the supply
  decreasing by burn and never minting.
- **Audit, committee verdict and slash** are exercised by the chain's test suite, which covers the slash,
  refund and unwind paths, and ran on a bench with miners and judges side by side. On the mainnet, read the same
  paths live with `audit-deferred` and `held-summary`.

A draw that read the **live** miner set would let an identity created after the seed becomes public grind its
identifier into a committee, which defeats stake-weighting, since hashing is free and stake is not. The chain closes
that by freezing the eligible set at job opening, and it is shipped: `OpenJob` writes the anchor unconditionally,
both draws filter on it, and a missing anchor is an error rather than a permissive default. The mainnet runs it from
its genesis.

## Send a request

The project's gateway is `https://api.dendranetwork.com`. It serves the chat-completions API
(`/v1/chat/completions`), so an existing chat-completions client connects by changing its base URL, key and model
(an active model of the chain's registry). The gateway opens the job on chain, pays its fee, seals the prompt to the
serving miner and returns the answer ([who reads what](#confidentiality-who-reads-a-prompt)).

A community vote funded the free tier. A short proof of work earns a
free API key (90 days) or a trial token (24 hours). Send either as a bearer credential. The tier has a daily budget
and a daily allowance per network address. Both reset at 00:00 UTC. A gateway you run yourself takes your own key.

```bash
# Check free-tier status and list the models.
curl -s https://api.dendranetwork.com/v1/free/status
curl -s https://api.dendranetwork.com/v1/models
```

The proof-of-work exchange, with a complete client in Python, is in the
[API documentation](https://docs.dendranetwork.com/#api).

A response a miner served carries a `dendra` block: the job's id on chain, the miner that answered and how to check
it. No `dendra` block means that no miner served the job: handle that case.

**Find the job on chain** with the chain's REST API, which needs no key, or with
`python3 examples/read_job.py <job_id>`. This reads the most recent job the chain lists, as written:

```bash
curl -s "https://api.dendranetwork.com/rest/dendra/jobs/v1/job?pagination.limit=1&pagination.reverse=true"
```

For your own job, put its `job_id` (and its `miner_id`) in these paths:

| GET under `https://api.dendranetwork.com/rest/dendra/jobs/v1` | What it says |
|---|---|
| `/job/<job_id>` | `client` (the gateway's account, which paid), `miner_id`, `fee` (escrowed, in udndr) and `state` |
| `/assigned_committee/<job_id>` | the drawn order; the first member is the primary, the miner that optimistic settlement pays |
| `/commit/<job_id>__<miner_id>` | what the miner committed: `prompt_commit` (a salted hash of the prompt), `answer_hash` (a salted hash of the answer's bytes), `result_commit` (a hash of the answer's embedding), `model_id` and `weights_hash` |
| `/audit_committee/<job_id>` | the jury anchored for an audit; `404` with "no jury anchored" when no audit has opened on the job |

The chain appends markers to `state`. `+paid+optimistic`: settled. `+disputed`: an audit is open, drawn
by the lottery or by a dispute. `+resolved+vindicated+quorum`: the jury upheld the answer.
`+resolved+clawed+quorum`: the jury convicted the miner, which is slashed, and the fee goes back to the
client. `+resolved+unwound`: the audit closed without a verdict, the retained fee is returned, and the miner keeps its stake.
`+expired+refunded`: no miner served the job. A settled job without `+disputed` was either passed over
by the audit lottery or is still waiting for its draw: `/audit_deferred` lists the drawn jobs waiting for
a jury. An omitted numeric field in a valid protobuf JSON response encodes zero. An unavailable response leaves the state unknown.

**What verification covers.** A share `audit_sample_bps` of settled jobs is drawn for audit, and the
drawn job's jury, judges running the judge model, reads the prompt and the answer and votes
([Verification & security model](#verification--security-model)). It checks the miner's answer to the
prompt the gateway sealed. A job the lottery passes over is not judged. When a drawn audit unwinds without a verdict, the client receives the retained fee back. The chain stores no prompt or
answer text, and the gateway builds the response you receive, `dendra` object included: reading the
job shows that a job was opened, served by the named miner, committed and settled, and leaves open
whether the text you received is the one the miner committed.

## Run it

Two paths: join the public network, or run a separate local stack of your own. They use the same ports, so run one at
a time.

### Join the public network

Follow the [mainnet install guide](https://miner.dendranetwork.com/#install). The bootstrap selects the newest
signed release for the network's rules by default. The `v0.x` releases are the testnet's and do not join the mainnet.
The bootstrap supplies the model and judge settings required by the signed release it installs. It prints its plan
and changes nothing without `--yes` (`-Yes` on Windows).

How a machine joins the mainnet:

- **Account.** The kit makes its own key. The project's account service sends a new address 0.000001 DNDR, enough
  for the account to exist and sign, to at most 50 new addresses a day in all and 2 a day for each internet
  connection. The kit asks for it itself.
- **Wallet.** The bootstrap asks for the address of your wallet. Make it on your own computer. The wallet needs
  no DNDR to join.
- **Stake.** None before 1 February 2027. The stake the chain asks then rises in a straight line until 1 March 2027, to 20 DNDR for a miner
  and 10 DNDR for a judge that does not mine; a machine that does both needs 20 DNDR. Except in owner mode, the
  kit builds that stake from your pay: until the stake reaches the minimum of your role, your pay stays on the
  machine's own key, and the kit stakes from it what the chain asks that day. From then on your pay goes to your
  wallet, and `dendra-miner sweep`, which you run, moves there what that key holds beyond the stake still missing.
  `--no-auto-stake` pays your wallet from the first day and stakes nothing.
- **Held pay.** Until 1 March 2027, while you hold less than your minimum stake, half of each job or jury payment
  is held for at least 14 days and then paid to the address your pay was going to when it was held. After 1 February 2027
  the project may lower the share to a quarter by a governance vote.
- **Node.** The mainnet kit also runs a full node, on by default; `--no-node` turns it off. It asks your router
  (UPnP) to open port 26656 so that other nodes can reach yours; `--no-upnp` refuses it.

Mining and judging need **no inbound port**: the miner dials out to the relay and the chain, so a connection behind
carrier-grade NAT qualifies.

- **Guides:** [miner.dendranetwork.com](https://miner.dendranetwork.com) for the mainnet;
  [`deploy/README.md`](../deploy/README.md) for the mainnet kits in this repository.
- **Wallet:** [Dendra Wallet](https://app.dendranetwork.com/wallet/): create or import a wallet, check a
  balance, send DNDR. Keys stay in the browser. The same page is in this repository
  ([`wallet/web/index.html`](../wallet/web/index.html)) if you prefer to serve it yourself.

**Content filter.** The gateway screens every prompt with a content filter before sealing it to the miner: a CPU
regex stage (patterns kept out of the repository), and an LLM classifier stage built into
[`services/content_filter.py`](../services/content_filter.py) that switches on with
`DENDRA_GUARD_MODEL`.

### Or run a separate local stack of your own

This starts a **separate chain that is not connected to anything**: your own genesis, your own
validator, no peers. It is for reading the code with something running in front of you, not for
joining.

```bash
# `docker/Dockerfile.services` does `COPY --from=dendra.invalid/chain:build`, so the chain image must exist
# before the services image is built. Compose does not order builds (`depends_on` orders start-up),
# and a bare `up -d` on a clean machine fails with "pull access denied for dendra/chain", which points
# at a registry when the missing piece is a local build step.
docker compose build chain      # dendra/chain:latest (provides dendrad)
docker compose build relay      # dendra/services:latest, which copies dendrad out of the image above
docker compose up -d            # chain + relay + this local chain's faucet + gateway (content filter inlined) + reverse proxy
```

> **Run one or the other.** This stack binds `26657` and `26656`, ports a joining kit also uses.
> It takes its chain id from `DENDRA_CHAIN_ID` and refuses to start without one; give it a name other
> than a public network's, whose history it does not share.
> The two run under different Docker project names, so a kit's "a node is already running" check
> does not see this one, and the installation stops on a port already in use. If you started this stack
> and then want to join, `docker compose down` first.

## Tokenomics (fixed supply, zero mint)

- **Fixed supply: 10,000,000 DNDR at genesis, never more; the fee burn only lowers it. Zero inflation, zero mint.**
  Custom modules have no `Minter`, and the standard `x/mint` module is **removed from the chain binary entirely**, so
  fixed supply holds **by construction** (a fresh genesis boots to exactly 10,000,000 DNDR).
- **Genesis pockets.** The split between the pockets is in the repository's README and the
  [litepaper](litepaper.md). The Final Testnet Season conversion comes out of the community pocket. The treasury,
  startup and team pockets are vesting accounts: part is free at genesis and the rest unlocks every 30 days
  (treasury and startup over 24 periods, team over 12). Read it from the genesis the network serves
  (`https://api.dendranetwork.com/genesis.json`).
- **Emission = release of the pre-allocated Reserve** (never minting). The launch genesis selects the presence model
  (`emission.params.model`): once per emission epoch (`epoch_blocks`), the Reserve pays presence, role by role, at
  rates that decay over time and under a yearly ceiling. Which role receives what, and against which file, is set out
  in [What the protocol pays](#what-the-protocol-pays).
- Out of the fee of each optimistic job, the protocol takes `protocol_fee_bps`, burns `fee_burn_bps` and sets aside
  `judge_share_bps` for the judges; the miner keeps what remains (the `minerNet` term in
  [`msg_server_settle_semantic.go`](../chain/x/jobs/keeper/msg_server_settle_semantic.go)). The launch values are
  in the genesis. The cut is retained per job and paid at finality, and the burn is deferred to finality; both return
  to the client with a refunded job.
- **No work subsidy at launch.** `work_gate_bps` and the reserve split settings are 0 in the launch genesis, so no
  subsidy is added to a miner's fee. The work and availability pools remain in the code
  ([`emission.go::EpochRelease`](../chain/x/emission/keeper/emission.go)) and would pay only after a governance
  vote.

## What the protocol pays

*(Everything below is a **parameter** of the running chain, readable with
`dendrad query jobs params -o json` and `dendrad query emission params -o json`. What a participant
receives depends on real traffic and on what is left in the
Reserve.)*

The money has exactly two origins, and **neither is inflation**:

1. **The client fee**, escrowed when a job opens.
2. **The pre-allocated Reserve**, a pocket of the genesis held by the `x/emission` module account from block 1.
   Every `epoch_blocks` it pays presence at rates that decay by period (`period_epochs`, `decay_bps`),
   never more than `outflow_cap_bps_per_year` of itself over a year; when more is owed, each amount is
   scaled down and the rest stays in the Reserve:
   [`chain/x/emission/keeper/presence.go`](../chain/x/emission/keeper/presence.go).

There is no third origin. `x/mint` is removed from the binary, so a reward cannot be minted even by
governance. [`chain/app/fixed_supply_test.go`](../chain/app/fixed_supply_test.go) pins this.

**Miner.** Two flows at launch:

- **Per job served.** At settlement the fee is split into soft burn (`fee_burn_bps`), protocol cut
  (`protocol_fee_bps`), the judges' share (`judge_share_bps`, on optimistic jobs), and **the rest to
  the miner** (the `minerNet` term in
  [`msg_server_settle_semantic.go`](../chain/x/jobs/keeper/msg_server_settle_semantic.go)); under
  `hold_bps` that share is retained and paid at finality (see [Escrow](#escrow)).
- **Presence**, paid once per emission epoch to a miner that passed availability challenges in the
  epoch ([`availability.go`](../chain/x/jobs/keeper/availability.go)), did work in it (a commit or a
  verdict) and held the required stake. It grows with the miner's own stake up to `gpu_stake_cap`,
  where it is worth `gpu_rate_per_epoch`, and with the share of challenges passed
  (`presence_prorata`). During the welcome period (`open_phase`), a miner it covers below the minimum
  stake counts for `presence_floor_stake_udndr`
  ([`presence_source.go`](../chain/x/jobs/keeper/presence_source.go)). Availability windows
  (`avail_epoch_blocks`) also decide which miners are **present**, and only present miners are drawn
  for work or audit.

**Validator.** The transaction fees, and a share of the protocol cut (`validator_reward_bps`),
retained per job and sent to `fee_collector` at finality. The Reserve also pays delegation presence, a
yearly rate (`delegator_rate_bps_per_year`) on each delegation to a bonded validator, the validator's
commission going to its operator; the project's own accounts are paid none of it
([`presence.go`](../chain/x/emission/keeper/presence.go)). At launch the one validator is the
project's and public delegation is closed.

**Whistleblower.** Anyone may dispute a job by posting `dispute_bond`. An **upheld** dispute returns
the bond **and** pays a reward, bounded by the remaining Treasury (the `upheld` branch of
[`msg_server_adjudicate.go`](../chain/x/jobs/keeper/msg_server_adjudicate.go)). An **unfounded**
dispute forfeits the bond to the Treasury: the reward is paid for by the people who guess wrong, which
is what keeps it from being free money.

**Judge.** A juror is a registered miner that declared a judge. It is paid for each verdict it reveals in time,
out of the judges' share of job fees (`judge_share_bps`) and a complement from the Reserve, under a ceiling per epoch
(`judge_pay_cap_per_epoch`, [`judge_pay.go`](../chain/x/emission/keeper/judge_pay.go)). It is also
paid for the jobs it serves if it also mines.

### Escrow

`hold_bps` is at its maximum (10000) in the launch genesis. The module therefore **retains** the
whole fee at settlement (the miner's net payment, the protocol's cut and the deferred burn) rather
than handing anything over on the spot, and resolves it at the job's audit checkpoint: finality, the
draw of the next block.

**The order of the two checks decides what happens.** The VRF-seed test runs *before* the per-job
lottery and returns early below the contributor floor
([`audit_sampling.go`](../chain/x/jobs/keeper/audit_sampling.go)): on a block without a seed, no job
reaches the draw at all and **every** due retention stays held, not a fraction of it. On a block with
one, the checkpoint resolves each job one of two ways:

- a job the audit lottery does **not** select is **released** at that checkpoint: the miner is paid and
  the cut goes to validators, team and treasury (same file, the `releaseHeld` branch). The selected
  share is `audit_sample_bps`, a governable parameter; read it with
  `dendrad query jobs params -o json` (or `/dendra/jobs/v1/params`);
- a job the lottery **does** select waits for its jury. An upheld verdict pays it; a conviction slashes
  the miner and refunds the client.

**An audit that unwinds returns the retained fee to the client, including the protocol cut.** The
miner keeps its stake. A stalled audit can unwind after `audit_unwind_blocks` blocks from settlement.
This includes a draw still waiting for a seed. A sealed jury that finishes voting without a verdict can
unwind when voting closes ([`audit_unwind.go`](../chain/x/jobs/keeper/audit_unwind.go)).
The miner can then qualify for a separate Reserve payment of `unwound_honest_pay_bps` of its retained
share, subject to the [eligibility rules](https://explorer.dendranetwork.com/#unwind-pay) and the
Reserve's outflow cap ([`judge_pay.go`](../chain/x/jobs/keeper/judge_pay.go), `unwoundHonestDue`).

This is the protocol failing closed. A payment that cannot be verified is not released, and it is not
destroyed either: it goes back to the client who paid it. `held-summary` reports the age of the oldest
retention, so this stays checkable.

## Confidentiality: who reads a prompt

On the public chat and API path the prompt reaches the Dendra gateway over HTTPS. The gateway runs the content filter,
then seals the prompt to the serving miner's on-chain key with X25519 + HKDF-SHA256 + AES-256-GCM
([`services/modea/crypto.py`](../services/modea/crypto.py)), and decrypts the answer it returns to you
over HTTPS.

- **The gateway** reads the prompt, filters it, and encrypts it to the serving miner.
- **The relay** carries ciphertext only.
- **The serving miner** decrypts the prompt in memory to answer it. The miner software confines its own process (no
  core dumps, no debugger attach from the same user, no privilege gain) where the host allows it
  (`chain/cmd/dendra-miner/internal/confine/confine.go::Apply`). Whoever controls the machine as
  root can still read its memory.
- **The jurors**, if the job is drawn for audit: the miner seals the prompt and the answer again, for the jurors the
  chain anchored for that audit and for no other miner
  (`chain/cmd/dendra-miner/internal/reveal/worker.go::CommitteePubs`), and they read both to
  judge. Each copy is sealed to the encryption key the juror registered on chain. For a juror that registered none, it
  is sealed to the key the relay serves for it, which a relay that replaces that key can open.
- **The chain** holds salted hashes of the prompt and of the answer, and a hash of the answer's embedding, never
  the text.

On the public network a prompt from outside the project goes through the Dendra gateway, or, when the relay applies a
request price, through a client that pays for its own job and signs its request with the key that paid; the relay's
token is not distributed ([Send a request](#send-a-request)). Such a client seals its own prompt, so the plaintext
never reaches the Dendra gateway. A stack you run yourself ([Run it](#run-it)) keeps the plaintext off the Dendra
gateway, on a separate chain served by miners you attach to it. As with any hosted model, keep secrets out of your
prompts.

## Repository layout

```
chain/               Cosmos SDK 0.54.4 chain (source of truth): x/{jobs,emission,modelregistry}, proto, genesis
chain/cmd/           The binaries: the node, the services and the tools of the kits
services/            Reference off-chain stack: gateway, miner, relay, client, judge glue, regex content-filter, exporter, faucet
tokenomics/          Canonical economic model (tokenomics_v5)
deploy/              Node / validator / miner kits + installers
docker/              Dockerfiles, entrypoints, monitoring provisioning
wallet/              Web wallet (single-file HTML) + docs
docs/                This page, the litepaper and the other published documents
```

## Verification & security model

Every mechanism below ships in this repository and is covered by its tests.

- **Optimistic verification + LLM-as-judge** (two-stage: coherence, then same-fact).
- **Anti-evasion**: a silent primary earns nothing. The shipped juror abstains on a missing reveal, so the held fee
  returns to the client on an unwind and the stake is untouched. The parameter `silence_slash_bps` has no effect: the only code that
  reads it, `chain/x/jobs/keeper/antievasion.go::clawbackPayment`, has no production caller.
- **Fee-hold v2** ("never the bond"): clawbacks come from the withheld fee, never from the security bond.
- **Pro-honest floor** before any hard slash: "invalid" from **≥2/3 of the anchored committee seats** and a strict
  majority of the voting stake; the bar is the larger of that and `audit_min_quorum` jurors
  (`antievasion.go::auditRelativeBar`).
- Assignment via a **VRF beacon aggregated from validator vote-extensions** (see [The live network](#the-live-network)).

The [litepaper](litepaper.md) describes these choices in prose.
