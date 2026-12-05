# Dendra — Litepaper

**Useful-work AI on a sovereign Layer-1.**
$DNDR · fixed supply · mainnet from 1 December 2026 · open source

> **About this document.** It describes the Dendra protocol and the launch configuration of the mainnet, chain id `dendra`, which starts on 1 December 2026, 12:00 UTC, from a fresh genesis, on a permanent chain. The mainnet kit is release `v1.0.0`, published after the genesis; before it the installers refuse the mainnet. $DNDR pays for inference and rewards miners and judges inside the protocol. Verification is *optimistic*: a job is paid at finality with no verdict unless a random sample selects it for re-checking by a jury of judges, who grade the answer with a language model (*LLM-as-judge*); a selected job's fee is paid only on an upheld verdict. The figures given here are those of the launch genesis, and a governance vote can change them: every parameter is queryable (`https://api.dendranetwork.com/rest/dendra/jobs/v1/params`, `dendrad query emission params -o json`). **The settlement path is armed from block 1**: miners, judges, validators and whistleblowers each have a flow, funded by client fees and the pre-allocated Reserve and never by inflation (§6 bis). The Final Testnet Season is over, and its conversion into mainnet DNDR is set out in §6 ter.

---

## Abstract

Dendra is a sovereign Layer-1 whose economic layer pays for **real AI inference** on consumer hardware instead of hashing. It serves open-weight AI models on the GPUs people already own. A GPU (NVIDIA) mines: the kit's hardware probe (`deploy/hw_probe.sh`) picks the open model the card can serve, from its memory. The network's judge model, a mixture-of-experts, runs on the CPU and needs at least `MOE_CPU_MIN_RAM_MB` of system RAM (the floor `deploy/hw_probe.sh` applies; under Windows, the RAM of WSL 2). The mainnet kit installs a judge beside a miner, on a machine with an NVIDIA card; it refuses a machine without a usable NVIDIA card, since running a judge alone on a CPU is not ported to it yet. No mining model runs on the CPU. A full node needs no GPU, and more roles and technologies for CPU-only machines are planned. A client sends a prompt to a gateway that serves the chat-completions API (`/v1/chat/completions`); the chain escrows a fee and draws a *present* miner (one that recently proved it is online) from a verifiable random seed produced by the validators; the gateway seals (encrypts) the prompt to that miner's on-chain key; the miner answers on its own machine and is paid optimistically once the job is final. A random sample of jobs is re-checked by a jury of judges running an LLM-as-judge, and a cheat that the jury convicts is *slashed*: it loses part of its bond, the stake it locked to mine. Everything settles in a fixed-supply, zero-inflation token. Consensus is Byzantine-fault-tolerant proof of stake, with validators distinct from miners; at launch there is one validator, run by the project. The novelty is the *useful-work market* layered on top.

The optimistic path is armed from block 1 of the launch genesis, and the chain's own test suite exercises its slash, refund and unwind paths.

---

## 1. The problem

Two trends are unserved by existing chains:

1. **Wasteful security.** Proof-of-Work spends gigawatts on hashes whose only value is difficulty. The compute does nothing else.
2. **Centralized, opaque AI.** Inference is concentrated in a few clouds; users must trust both the operator's honesty *and* its handling of their data.

Dendra addresses both: the work the network pays for is **inference people actually want**, made **checkable** by sampled audits with stake at risk, on hardware people already own.

---

## 2. Architecture

```
Client --prompt over HTTPS--> Gateway (chat-completions API): reads it, runs the content filter
                                 |  opens the job on the Dendra chain (x/jobs): escrow fee
                                 |  validator VRF seed -> stake-weighted present miner
                                 |  then seals the prompt to that miner's on-chain key
                                 v
                    Assigned miner (inference engine on its own GPU) <-- sealed prompt, via the relay
                                 |  decrypts in memory, answers
                                 |  anchors a commit: salted hashes, never the text
                                 |  payment retained, paid at finality
                                 v
                    VRF-sampled subset -> jury of judges (LLM-as-judge) -> slash cheats
Client <-- answer over HTTPS <-- Gateway <-- sealed answer, via the relay <-- miner
```

*(The diagram shows the **optimistic** model, **armed from block 1 in the launch genesis**. The relay carries ciphertext only; who can read a prompt is set out in §5.)*

- **Validators and miners:** validators order and finalise blocks with Byzantine-fault-tolerant consensus. Miners answer and judge requests; they never validate (**miners ≠ validators**), so owning a GPU never secures consensus. At launch there is one validator, run by the project; outside validators and public delegation are closed until a governance vote opens them. The block interval emerges from `timeout_commit` and propagation rather than from a protocol constant, so this page counts durations in blocks.
- **Randomness:** random draws decide which miner serves a job, whether its answer is audited, and who sits on its jury. Each validator attaches to its block vote (a *vote extension*) the output of a verifiable random function (VRF), randomness anyone can check; the outputs are aggregated, with the VRF input bound to the block hash (anti-precompute). Under `committee_seed_source` = 1, a block's seed counts for job assignment and audit draws only when at least `committee_min_vrf_contributors` validators contributed to it, together carrying two thirds of the voting power that committed the block; §7 says what a draw does when its seed does not count. The launch genesis sets that floor to 1, so at launch the project's validator alone produces that randomness. A jury that re-hears a dispute against a settled job uses that seed when it counts, and otherwise the hash of the block in which the dispute opens (`redo_committee.go::anchorRedoCommittee`). Read the validators with `curl -s https://api.dendranetwork.com/rpc/validators` and the floor with `dendrad query jobs params -o json`.
- **Gateway:** a chat-completions API (`/v1/chat/completions`) that existing chat-completions clients can use; the project runs one at `https://api.dendranetwork.com`.
- **On-chain module `x/jobs`:** escrow, committee assignment, commit anchoring, settlement, slashing, pools.
- **Off-chain:** miners, set up by the installer (`deploy/install.sh --network mainnet` on Linux, `deploy/install.ps1 -Network mainnet` on Windows, each downloaded, read, then run with `--yes`, or `-Yes` on Windows, rather than piped from `curl` into a shell), which hands over to the mainnet miner kit (`deploy/mainnet-miner/`); the desktop application *Dendra* (`deploy/app`), which shows a mainnet miner without driving it; and an encrypted relay.

---

## 3. Job lifecycle

1. **Open + escrow.** The gateway opens a job and the chain locks the fee in a module account. The gateway sets the fee before the job opens, from the size of the request and the output ceiling, and the settlement pays that escrowed fee whole, whatever length the answer has (`chain/cmd/dendra-gateway/job.go::quickMetered` and `::quickPriced`).
2. **Assignment.** The chain draws one stake-weighted **primary** miner among **present** miners (those that proved availability in, or registered during, the current or the previous window) that serve the job's model. The draw is seeded by the validators' **ECVRF** beacon, bound to the block hash, so the requester cannot grind the job id to choose a complicit miner (anti-grinding). Miners rank by `hash(seed | jobId | minerId)`, **weighted by stake**. A weight stops growing at `draw_cap_udndr` (200 DNDR at launch) or at `assignment_stake_cap_multiple` × `min_stake`, whichever is lower (`stake.go::drawWeight`, `committee.go::capAssignmentWeights`): below the ceiling, splitting a stake does not raise its share of the work; above it, splitting into identities that each still reach the ceiling does. During the welcome period (§6 bis) a miner below the minimum stake that holds at least what is asked that day weighs at least `zero_stake_draw_weight_udndr` (5 DNDR), and a new miner weighs that amount whatever it staked. Read the live values with `GET /dendra/jobs/v1/params` rather than here.
3. **Inference.** The miner decrypts the prompt in memory, runs its model, returns the answer sealed to the gateway through the relay, and anchors a *commit* on chain: a salted hash of the prompt, a salted hash of the answer and a hash of the answer's embedding (a list of numbers that summarises its meaning). Neither the text nor the embedding is written on chain (`commit_result.go::ValidateCommitResult`).
4. **Settlement.** The chain records the job as answered. Under the launch genesis (`hold_bps` = 10000) the miner's net share, the judges' share and the protocol's cut stay held until the job's audit checkpoint, where they are released, judged or refunded (§4, §6 bis).

Settlement is **replay-safe**: a single shared predicate marks a job paid across every settlement path, so it is paid at most once.

The launch genesis selects the optimistic mode (`verification_mode` = 1), in which a jury running a language-model judge grades the answer. An earlier redundant mode, with three miners per job compared by their embeddings, is retired: the chain holds no embedding to compare (`msg_server_settle_semantic.go::SettleSemantic`). Read the mode with `dendrad query jobs params -o json`.

---

## 4. Verification: optimistic, sampled, judged

A language model rarely answers twice in the same words, so answers cannot be compared byte for byte. Dendra pays optimistically and re-checks a random sample: settle fast, audit some, slash what a jury convicts.

1. **One miner, paid at finality.** The primary answers once, so a job costs one inference and its latency is that of a single inference. Its payment is retained at settlement and resolved at the audit checkpoint: a job the lottery skips is final there and pays the miner and the cut; a job the lottery takes waits for a verdict (§6 bis).
2. **VRF-sampled audit.** After the commit, at each block the VRF seed decides whether a job is audited, through `H(seed ‖ jobId) mod 10000 < audit_sample_bps` (`bps` = basis points, hundredths of a percent; 2000, or 20 %, at launch). The seed is posted *after* the commit, so the miner cannot know in advance whether it will be checked. Every job of a miner in its first 7 days is drawn (`newcomer_audit_bps` = 10000). These are **governable** on-chain parameters: read them with `dendrad query jobs params -o json`.
3. **Jury + LLM-as-judge.** On an audited job, the primary **reveals** its answer to a jury drawn on chain by stake from the VRF seed, among the declared judges of the pool frozen when the job opened that are present, eligible and holding the stake asked of a judge that day (none in the first 30 days, §6 bis), excluding the miner under audit, and anchored before anyone votes. The draw targets `audit_committee_draw_size` seats (15 at launch). Each juror runs an **LLM-as-judge** and commits a **sealed verdict**, valid, invalid or an abstention, revealed later (`sealed_verdicts`); only a miner with the judge turned on posts one. Every juror of the kit runs the same judge model, a mixture-of-experts on the CPU, so judge errors are correlated; judge diversity on chain is listed as coming in §8. Against that correlation, the kit's judge abstains, rather than voting invalid, when all it finds is a divergence between the answer and its own reference answers, until the project lifts that guard after a dated measurement; an answer that is not a coherent attempt at the request is still voted invalid. While the guard holds, a cheat whose answer stays coherent is not convicted by kit judges: its retained fee unwinds to the client, unless the jury upholds the answer (a kit judge votes valid when its reference answers agree with the answer, or when it finds the request ambiguous), and an upheld answer is paid.
4. **Three bars to convict.** An audit convicts a miner only when three bars are met: at least `audit_min_quorum` jurors vote, "invalid" verdicts come from at least **two thirds of the seated jurors**, *and* from a **strict majority of the voting stake**, each juror's stake being counted up to a cap (`jury_cap_udndr`). Governance can also slash a miner by proposal, without a jury; at launch that vote is the project's alone. The convicted primary loses `slash_leak_bps` of its stake (80 % in the launch genesis) and the retained payment is **refunded to the client**. The same bar with "valid" verdicts upholds the answer, and the miner is paid. An audit below the bars slashes nobody, and a concluded verdict is not re-heard: any remedy goes through governance.
5. **A missing reveal.** The kit's judge abstains when a reveal is missing, since an absent reveal cannot be told apart from a relay outage, and when the revealed answer does not open the hash the miner committed. A stalled audit can unwind after `audit_unwind_blocks`. A sealed jury that finishes without a verdict can unwind when voting closes.
6. **The jury floor.** A verdict needs `audit_min_quorum` voters (4 at launch; 0, or absent from the output, selects the compiled floor, `antievasion.go::effectiveSlashFloor`), and the jury excludes the miner under audit, so a jury needs `audit_min_quorum` declared judges that are present and eligible, besides the miner under audit: at least 5 registered miners. When an audit unwinds, the client gets the full retained fee back, including the protocol cut and deferred burn, and the miner keeps its stake. A drawn job's fee is never released to its miner without a verdict. When a sealed jury closes short of the bar although at least `audit_min_quorum` of its judges voted the answer valid and none voted it invalid, the Reserve, not the client, can pay the miner a share of the retained amount (`unwound_honest_pay_bps`), under further conditions (`x/jobs/keeper/judge_pay.go::unwoundHonestDue`). A positive `audit_unwind_blocks` enables the timeout for a stalled audit. The chain requires the full retention in this mode (`hold_bps` = 10000, checked by `types/params.go::Validate`).
7. **Stake-sized deterrence.** Where a jury can conclude, cheating is loss-making whenever `s·P > (1−s)·g` (audit rate `s`, slash `P`, cheat gain `g`, taken as the fee). Opening a job is refused unless some miner the draw could pick holds a stake that covers the fees of all the jobs it has open, this one included, under that inequality (`msg_server_open_job.go`, `stake.go::nashCovered`); a miner in its first 7 days, and a miner without enough stake during the welcome period, can take small jobs on a maximum fee (`newcomer_max_fee_udndr`, 1 DNDR) instead of its stake. The bound assumes that every audited cheat is convicted. That rate is not measured, and no conviction is possible while there are too few judges to seat a jury. The limit is backed by one stake: each conviction takes a share of what remains, and the total loss cannot exceed that stake. How far below a full conviction rate it still makes cheating lose money has not been measured, and no figure is given. [The page on what economic verification guarantees, and what it does not](verification.md), says this in full.

Auditing only a *fraction* of jobs makes a **costly LLM-judge affordable**. Deterrence does not need every job checked: it needs cheating to lose money on average. The detection rate of the jury, the share of wrong answers that end in a conviction, has not been measured.

---

## 5. Who can read a prompt

On the public chat and API path:

- **the Dendra gateway**: it receives the prompt over HTTPS, runs the content filter, then seals (encrypts) it to the serving miner's on-chain key (X25519 ECDH + HKDF-SHA256 + AES-256-GCM); it also decrypts the answer it returns to you over HTTPS;
- **not the relay**: it carries ciphertext only;
- **the serving miner**: it decrypts the prompt in memory to answer;
- **the jurors, if the job is drawn for audit**: the miner seals the prompt and the answer again, for the jurors the chain anchored for that audit and for no other miner, and they read both to judge. Each copy is sealed to the encryption key the juror registered on chain; for a juror that registered none, to the key the relay serves for it, which a relay that replaces that key can open;
- **not the chain**: it stores salted hashes of the prompt and of the answer, and a hash of the answer's embedding, never the text.

A client that pays for its own job and signs its request with the key that paid seals its own prompt, so the plaintext never reaches the Dendra gateway; the serving miner, and the jurors if the job is drawn, still read it. The miner software confines its own process where the host allows it (no core dumps, no debugger attach from the same user, no privilege gain: `confine.go::Apply`). That confinement does not stop whoever controls the machine as root from reading its memory. The gateway's code is open source, and its content filter matches fixed text patterns. Do not put secrets in a prompt.

---

## 6. Tokenomics: $DNDR

A **fixed-supply token**: the medium for paying for inference and rewarding miners and judges.

| Property | Value |
|---|---|
| Max supply | **10,000,000 DNDR** (hard cap, **zero inflation, zero mint**) |
| Base unit | `udndr`: 1 DNDR = 1,000,000 udndr |
| Genesis allocation | Six pockets, below |
| Emission | Payments out of the pre-allocated **Reserve** only. **No minting, at any rate.** |
| Emission model | Presence (`emission.params.model`): once per emission epoch (`epoch_blocks` = 17,280 blocks), the Reserve pays presence, at rates that decay over time and under a yearly ceiling |
| Burn | 5 % of fees (`fee_burn_bps = 500`), deferred until the job is final and returned to the client on a refund |
| Protocol cut | 15 % of a final job fee (`protocol_fee_bps`), split between validators, team and a common fund; the judges get 8 % (`judge_share_bps`), the miner 72 % |

| Pocket at genesis | DNDR | Share | Time lock | Who can move it |
|---|---|---|---|---|
| Reserve | 3,000,000 | 30 % | none; the code pays it out epoch by epoch | no key; governance sets the rules of the payments |
| Community pool | 2,800,000, less 2,357.667689 for the Final Testnet Season: it starts with 2,797,642.332311 | 28 % | none | governance |
| Treasury | 2,000,000 | 20 % | 400,000 free; 1,600,000 released over 24 periods of 30 days | the project |
| Startup | 1,000,000 | 10 % | 200,000 free; 800,000 released over 24 periods of 30 days | the project |
| Project validator | 700,000 | 7 % | none; 600,000 staked at genesis | the project |
| Team | 500,000 | 5 % | 100,000 free; 400,000 released over 12 periods of 30 days | the project |

At launch every pocket is held by a key of the project or ruled by a vote that counts only the project's accounts. The project's pockets stake 2,100,000 DNDR behind its validator at genesis. What each pocket is for, and the commands that read it on the chain, are on [the pockets page](https://dendranetwork.com/pockets/); [who can change what](https://dendranetwork.com/powers/) lists every special power.

### 6 bis. Who gets paid, for what, and out of which pocket

The protocol **pays for work**, from block 1 of the launch genesis. Two sources fund its pay, and neither is inflation: the **client fee** escrowed at job opening, and the **pre-allocated Reserve** (`x/emission/keeper/presence.go`). `x/mint` is absent from the binary, so no reward path can mint (`chain/app/fixed_supply_test.go`).

| Role | What it is paid | Implemented in |
|---|---|---|
| **Miner** | The job fee less the burn, the protocol cut and the judges' share, released at the job's finality; and **presence** from the Reserve, once per emission epoch | `x/jobs/keeper/msg_server_settle_semantic.go` · `x/jobs/keeper/availability.go` · `x/emission/keeper/presence.go` |
| **Judge** | For each verdict it reveals in time, out of the judges' share of job fees and a complement from the Reserve, under a ceiling per epoch (`judge_pay_cap_per_epoch`, 300 DNDR at launch); and, as a miner, for the jobs it serves | `x/emission/keeper/judge_pay.go` |
| **Validator** | Transaction fees; a share of the protocol cut (`validator_reward_bps`), retained per job and sent at its finality to `fee_collector`; and presence on delegations from the Reserve, which the project's own accounts are not paid (public delegation is closed at launch) | `x/emission/keeper/presence.go` |
| **Whistleblower** | On an upheld dispute: the `dispute_bond` (30 DNDR at launch) back **plus** a reward, bounded by what the common fund holds. On an unfounded one, the bond is forfeited to that fund | `x/jobs/keeper/msg_server_adjudicate.go` |

Of a final job fee of 100 DNDR, the miner receives 72, the judges 8, the validators 7.5 (5 % of which goes to the community pool), the common fund 6.501 and the team 0.999, and 5 are burned. A refunded job burns nothing. The split says how a client's fee divides, not what any participant receives: that depends on real traffic and on what remains in the Reserve, and every share is a governable on-chain parameter.

**Presence.** A miner that passed the availability challenges, did work in the epoch and held the required stake is paid in proportion to that stake: 0.30 DNDR per epoch at 500 DNDR, and no more above (`gpu_rate_per_epoch`, `gpu_stake_cap`); during the welcome period, a miner below the minimum stake that holds at least what is asked that day counts for 20 DNDR (`presence_floor_stake_udndr`). The addresses the genesis lists as the project's are paid no presence. In an epoch the Reserve pays at most its yearly ceiling of 10 % divided by the number of epochs in a year; when more is owed, every payment is scaled down. After each period of 91 epochs the rates fall by 10 %, or by 20 % when the last year of payments exceeded 5 % of the Reserve. Governance can change these rules, far enough to empty the Reserve, and at launch only the project's accounts count in a vote.

**Stake and the welcome period.** A miner is asked no stake during the chain's first 30 days; the stake asked then rises in a straight line until day 60, to 20 DNDR (`min_stake`) for a miner and 10 DNDR (`judge_min_stake_udndr`) for a judge that does not mine; an identity that does both needs 20 DNDR. During those 60 days, half of each job or jury payment to an identity below its minimum is held for at least 14 days (`held_pay_bps`, `held_pay_seconds`), then paid to the address the pay was going to; a conviction takes it, and a governance vote can change the share. In its first 7 days (`newcomer_seconds`) a new miner takes at most 1 DNDR of jobs at a time, and every job it settles is drawn for audit.

**Two balances, named.** The community pool of the distribution module starts with the community pocket of the genesis less the season conversion, receives `community_tax` (5 %) of what passes through the fee collector and is spent by a governance proposal. The common fund of the jobs module, which the chain's answers call `treasury` (`Pools.Treasury` in the code) and which is not the treasury pocket, receives its share of each final job fee, slashed stake, forfeited dispute bonds and forfeited held pay; it pays out only when a dispute is upheld, a reward to its author and, when governance resolves the dispute, the stake the dispute shows was wrongly taken.

**Escrow, as a property.** `hold_bps` = 10000 in the launch genesis, so at settlement the miner's net share, the judges' share **and** the protocol's cut are **retained** under the job's id, next to the deferred burn, and resolved at the job's audit checkpoint: the draw that follows its settlement. A job the audit lottery does not select is **final** there: the miner's share is released (`antievasion.go::releaseHeld`), the burn executed and the cut paid (the validators' share to `fee_collector`, the team's to the governed `team_address`, the rest into the common fund: `protocol_cut.go::payRetainedCut`). A selected job is paid the same way on a verdict that upholds the miner's work; on a conviction the miner is slashed and the client refunded; and on an unwind the held fee, including the cut and deferred burn, goes back to the client. A stalled audit can unwind after `audit_unwind_blocks` blocks (17,280 at launch), including a job still waiting for a seed. A sealed jury can unwind when voting closes and its votes can qualify the miner for a separate Reserve payment as described above. No selected job's fee is released to its miner without a verdict, and nothing is held for ever; an unselected job is paid without a verdict by design, and the deterrent is that the miner cannot know in advance whether the draw will select it.

Held means **retained until the audit resolves or `audit_unwind_blocks` elapses**, whichever comes first. `dendrad query jobs held-summary -o json` reports the retained total and the **age of the oldest retention**, so anyone can check that bound.

**The Reserve is funded where the payments draw from it.** The 3,000,000 DNDR of the Reserve are credited in the genesis to the emission **module account**, the account the payments draw from, and the node **refuses to boot** on a Reserve counter that no module balance backs. Both halves are queryable: `dendrad query auth module-account emission` gives the address, `dendrad query bank balances <that address>` gives what it holds, and the genesis `app_state.bank.balances` says what was credited.

**Retention and exit.** A held fee counts as an open obligation: a miner with an open retention can neither leave nor be removed. Each retention ends (released, judged, or unwound to its client) within about `audit_unwind_blocks` of settlement, so the bond is free once the miner stops taking work and that bound has passed. Plan the bond for that window.

**Key properties.**
- **No protocol minting.** All rewards come from client fees and the pre-allocated Reserve; the chain does not mint new tokens for them. The protocol's **custom modules hold no `Minter` permission**, and the standard `x/mint` module is **removed from the chain binary entirely**. With no minting module to configure, the fixed supply holds **by construction**, and this is checked at runtime: a fresh genesis boots to a total supply of **exactly 10,000,000 DNDR** in a single denom. De-registering the module removes the lever that `inflation=0` genesis parameters would have left for a governance proposal to pull.
- **No work subsidy at launch.** The launch genesis selects the presence model: no subsidy is added to a miner's fee (`work_gate_bps` = 0).
- **Real skin in the game.** Miner bonds are escrowed in DNDR; slashing takes the bond; the 5 % burn really reduces supply.
- **Validated (supply).** The bound is *structural*, not statistical: the Reserve is the only emission source, and no code path can create a coin. `chain/app/fixed_supply_test.go` locks three independent facts: no minting module is wired into the app, the exact per-module permission set is pinned (only IBC `transfer` carries `Minter`, and only for foreign denominations, never native `udndr`), and both committed genesis files total exactly 10,000,000 DNDR.
- **Long-run security.** A fixed supply means a finite security budget. Validators earn transaction fees and a share of each paid job's protocol cut; the Reserve pays presence at rates that decay by period, and as it drains, fees and the cut carry the budget.

### 6 ter. The Final Testnet Season and the mainnet genesis

**A fresh genesis.** The mainnet starts from its own genesis: no testnet balance, registration, job or history moves over, apart from the conversion of the season's rewards.

**The Final Testnet Season** was a reward programme run on top of the testnet, with no registration. It ended on 7 November 2026 at 23:59 UTC. It paid miners and judges testnet DNDR by a formula published in advance, applied to what the chain recorded and to the programme's published evidence, and anyone can recompute a ranked day with `final_season_rank.py`. Rules: [dendranetwork.com/final-season](https://dendranetwork.com/final-season/).

**The conversion.** The season paid 2,357.667689 testnet DNDR to 63 addresses. The mainnet genesis credits each of these addresses one mainnet DNDR for each testnet DNDR it was paid, and takes that sum from the community pocket; the season could pay at most 3,000 DNDR in all, with no cap per identity. An address is not a person: one party can hold several. The list of addresses and amounts is published with the code, with its checksum, in `docs/snapshots/final-season/season-list.json`, and the genesis file shows what each address is credited. Faucet grants, the stake, transfers, on-chain job pay and the testnet's work subsidy are not converted.

---

## 7. Security model

| Property | Mechanism |
|---|---|
| Block order and finality | Byzantine-fault-tolerant consensus among the validators (§2). At launch there is one, run by the project, so consensus tolerates no fault. |
| Randomness of draws | Validators' VRF outputs, attached to their block votes (vote extensions) and aggregated, with the VRF input bound to the block hash. A block's seed counts only with at least `committee_min_vrf_contributors` contributors carrying two thirds of the committing power (`decentralized_seed.go::committeeBaseSeedSourced`). Under `committee_seed_source` = 1 and the deferred reveal that optimistic mode uses (`committee_reveal_delay` > 0), a block whose seed does not count assigns no job and draws no sampled audit; both wait for a later block, and a retention still waiting after `audit_unwind_blocks` unwinds to its client. A jury that re-hears a dispute against a settled job is drawn from the hash of the block in which the dispute opens when the seed does not count (`redo_committee.go::anchorRedoCommittee`). The contributor count is exposed on chain (`committee-seed-health`). |
| Answer checking | A sampled audit, concluded by a jury at the three-bar test of §4 (enough voters, two thirds of the seated jurors, and a strict majority of the voting stake), with the miner's stake at risk. Each identity counts in the stake bar up to a cap, so splitting a large stake across identities can raise its weight there, and each identity that declares a judge can hold a seat: the jury draw gives each identity at most one seat, weighs each candidate by its stake, and seats every eligible declared judge when they number no more than the seats (`audit_committee.go::drawMembersWithDomain`). The seat lock and the `audit_min_quorum` voter floor count identities, so several identities can hold several seats on the same audit. |
| Jury pool | Frozen at the job's opening height: an identity registered later cannot be drawn for that job. |
| Prompt confidentiality | Encryption from the gateway to the miner's on-chain key, sealed again by the miner to the anchored jurors when the job is drawn for audit; process confinement of the miner software where the host allows it, which a root user of that machine can bypass; salted hashes on chain, never the text (§5). |
| Settlement | A job settles at most once, through a single shared predicate across every settlement path; anchored commits are immutable. |
| Parameter changes | A governance proposal. At launch only the project's accounts are counted in the vote (`project_only_tally`, readable on chain); the project holds all of the governing power, with no commitment to open it. [The page on who governs at launch](governance.md) says what can be verified. |
| Supply | `x/mint` absent from the binary; a fresh genesis boots to exactly 10,000,000 DNDR in a single denom (`chain/app/fixed_supply_test.go`). |
| Code | Open source; the chain's test suite covers the slash, refund and unwind paths. |

---

## 8. Status & roadmap

- **Built: the protocol.** Escrow; stake-weighted draws from a real RFC-9381 ECVRF, verified on chain for availability proofs and committee seeding; on-chain miner-key anchoring with key rotation; optimistic verification with a language-model judge; settlement that pays a job at most once; Reserve payments, stakes, burn and slashing, all covered by the chain's test suite.
- **Mainnet.** It starts on 1 December 2026, 12:00 UTC. The mainnet kit is release `v1.0.0`, published after the genesis. Read every parameter with `dendrad query jobs params -o json` or `https://api.dendranetwork.com/rest/dendra/jobs/v1/params`.
- **Roadmap, by status.** Integrated: held fees and random audits, AI juries and slashing, encryption to the miner, availability proofs and presence pay, the model registry, a chat-completions API and chat, a model sized to the miner's GPU, a judge model running on the CPU, installers and a HiveOS package, protected keys and stake, signed releases, a miner and services written in Go, a fixed supply. Ready to switch on: validators from outside the project, randomness from several validators, a penalty for absent miners. In development: a confidential MPC mode, and signed miner fingerprints that a confidential job can require. Coming: judge diversity on chain, verification by recomputation, image verification (verified effort), pooled multi-GPU serving, attestation on chain, per-request model routing, a data-center enclave tier, and more roles and technologies for CPU-only machines. The full board: [dendranetwork.com/roadmap](https://dendranetwork.com/roadmap/).

---

## Disclaimer

Dendra is open-source software. $DNDR pays for inference and rewards miners and judges inside the protocol. At launch the network has one validator, run by the project, and governance counts the project's accounts only. The rewards of the Final Testnet Season are converted into mainnet DNDR in the genesis, as §6 ter sets out. The gateway applies a regex prefilter with known false negatives; it is not a guarantee that unlawful content is blocked, and users are solely responsible for submitted content. The software is provided "as is", under the Apache-2.0 licence. Read the source.
