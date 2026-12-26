# What economic verification guarantees, and what it does not

Dendra does not recompute every answer. A miner is paid for a job without anyone repeating the work, and a random sample of jobs is checked afterwards by a jury of judges, with the miner's own stake at risk. This page says what a cheat costs a miner, what the design promises, what it does not, and what nobody has measured yet.

The figures below are the settings of the launch genesis. They are parameters of the chain, and the chain is the authority: the commands at the end read the live values, and where this page and the chain differ, the chain is right. The chain started on 1 December 2026 at 12:00 UTC, and the days counted on this page run from that time.

## How an answer is checked

1. One miner answers a job. The chain requires full retention in this mode, so the miner's payment and the protocol's cut are held back, not paid, until the job's audit checkpoint.
2. Once the answer is settled, the random seed of a later block decides, once, whether the job is audited. The base rate at launch is 20 % (`audit_sample_bps` = 2000 of 10 000), and it rises with the fee: a job whose fee equals 6 DNDR (`audit_adaptive`) is audited at twice the base rate. The seed is posted after the answer is committed, so the miner cannot know in advance whether it will be checked.
3. An audited job goes to a fresh jury of declared judges, up to 15 of them (`audit_committee_draw_size`), drawn on chain from a pool frozen when the job opened and anchored before anyone votes. Each juror runs a language-model judge and posts a verdict: valid, invalid, or an abstention.
4. An audit convicts a miner only when three bars are met. At least 4 jurors vote (`audit_min_quorum`). The jury excludes the miner being judged, so a conviction needs at least four eligible declared judges besides that miner. At least two thirds of the seated jurors vote invalid, and never fewer than 4. And a strict majority of the voting stake votes invalid, each juror's stake counted up to 200 DNDR (`jury_cap_udndr`). Until 1 March 2027 a judge below the judge's minimum stake, even one without stake, counts as holding at least 5 DNDR (see the rules for new and unstaked identities below). Governance can also slash a miner by proposal, without a jury; at launch only the project's vote counts.

## What a cheat costs a miner

A miner that returns a wrong answer, or no real answer, and is convicted loses:

- **80 % of its stake** (`slash_leak_bps` = 8000), and of any withdrawal the fault can still reach: a withdrawal started after the faulty job, still inside its 14-day delay, does not escape it. The slash takes the stake first, then those withdrawals.
- **All the pay the chain was still holding back for it** (see "New miners, and miners below the minimum stake" below).
- **The fee of that job**, which goes back to the client.

A wrong answer that is not drawn for audit is paid. So the design does not try to make every cheat fail. It tries to make cheating lose money on average, by limiting how much work one stake may carry:

- **A limit on open fees.** A job is refused at opening unless some miner the draw could pick has a stake that covers the fees of all the jobs it already holds open, this one included (or, for a job of at most 1 DNDR, unless a miner under the rules for new miners below can take it). At the launch settings, the stake must be more than five times the sum of those fees: with an audit rate `s` of 20 % and a slash `P` of 80 %, cheating on a job of fee `g` loses money on average when `s * P * stake > (1 - s) * g`, which is `stake > 5 * g`. A miner holding the minimum stake of 20 DNDR is therefore limited to just under 4 DNDR of open fees.
- **One stake answers for all of them.** A stake answers for every job its miner holds open at once, not for each job separately. A job counts against the limit of every miner drawn for it, the one that answers and the others drawn with it (three at launch, `work_committee_size`), so a miner can see its room used by jobs it did not answer. A job that would push the sum past a miner's limit is not given to that miner.

The limit rests on an assumption: that an audited cheat is convicted. For a single job, the arithmetic is this. The cheat gains the fee when the job is not audited, and loses 80 % of the stake when it is audited and convicted. Suppose first that an audited cheat that escapes conviction earns nothing, because its fee is refunded. At the base audit rate of 20 %, cheating then loses money on average only if the share of audited cheats that end in a conviction is above five times the fee divided by the stake. A miner using the whole of its limit is deterred only if nearly every audited cheat is convicted. The audit rate rises with the fee, so for a larger job the share needed is lower: 50 % for a single job of 4 DNDR held by a stake of 20 DNDR.

Two other outcomes make the cheat's position better than that. If the jury upholds the cheat, it is paid in full. And if a sealed jury finishes below the bars with at least 4 valid votes and no invalid vote, a refunded cheat is still owed half of its net share out of the Reserve (see the second guarantee below), which is about a third of the fee. These figures follow from the settings. They are not a measurement of how often a jury convicts.

### New miners, and miners below the minimum stake

Until 1 March 2027, the open phase, people can join before they hold DNDR. The chain asks a stake that rises: none before 1 February 2027, then in a straight line up to the minimum on 1 March 2027. The minimum is 20 DNDR to mine (`min_stake`) and 10 DNDR for a judge that does not mine (`judge_min_stake_udndr`); an identity that does both needs 20 DNDR. From 1 February 2027 an identity is drawn only while its stake is at least what the chain asks that day: a miner for work, a judge for a jury. The rules for new and unstaked identities bound the work more tightly:

- A miner below the minimum stake is drawn only for jobs whose open fees sum to at most 1 DNDR (`newcomer_max_fee_udndr`), or to what its own stake covers under the limit above if that is more. In its first 7 days after registration (`newcomer_seconds`), a miner is held to the 1 DNDR whatever it has staked. That 7-day rule applies to every registration, also after the open phase.
- In the draws, a miner or a judge below its minimum counts as holding at least 5 DNDR (`zero_stake_draw_weight_udndr`), so an identity without stake can be drawn, and a jury of judges without stake can conclude.
- Until 1 March 2027, half of each job or jury-seat payment of an identity below its minimum is held back for at least 14 days (`held_pay_bps` = 5000, `held_pay_seconds`), longer while the identity holds open jobs. At maturity it is paid to the payout address it was held from. A conviction takes all of it. After 1 February 2027 the project may lower the share to a quarter by a governance vote; until such a vote it stays at half. From 1 March 2027 nothing more is held back this way.
- In its first 7 days, every job a new miner serves is audited (`newcomer_audit_bps` = 10000). So is every job a welcomed miner serves while what a conviction would take from it, its held pay plus 80 % of its stake, is below what would make a cheat lose money on average at the ordinary audit rate (about 3.29 DNDR at launch). This rate applies only where a full jury can be seated from the pool frozen for that job. Where it cannot, the ordinary rate applies. An honest job that is audited this way is paid only if the jury upholds it at the bar; if the jury does not conclude, the client is refunded and the miner is paid at most the half described under the guarantees below.
- A conviction ends the welcome: the identity loses the 1 DNDR allowance and the 5 DNDR weight in the draws. From then on only its own stake lets it take jobs, and the audit rate it was under does not fall.

From 1 March 2027 the open phase is over: a miner needs 20 DNDR to be drawn for work, and a judge that does not mine 10 DNDR to be drawn on a jury. A stake under that minimum, after a slash for instance, is not drawn until it is back at it.

## What the design guarantees

- **A drawn job's fee is never released to its miner without a verdict.** If no verdict concludes within `audit_unwind_blocks` (17 280 blocks at launch), or a sealed jury finishes below the bars, the client gets the whole retained fee back, protocol cut included, and nobody is slashed.
- **A jury that sat and found the work right can pay the miner half.** When a sealed jury was seated and finished voting below the bars, and the votes that came say the work was right, the miner is owed half of its retained share (`unwound_honest_pay_bps` = 5000), paid from the Reserve and not from the client's refund, within the Reserve's outflow limit. The conditions are strict: at least 4 valid votes, no invalid vote, no vote saying the answer itself prevents judging, abstentions that did not by themselves sink the bar, and a client who is neither the miner's operator nor its payee. When no jury could be seated, or the audit ends at `audit_unwind_blocks` without one, the miner is paid nothing for that job.
- **An audit below the bars slashes nobody.** A concluded verdict is not re-heard by the jury; a slash recorded before a disputed job is resolved can still be reversed by a successful dispute.
- **The fee limit is enforced by the chain**, when a job is opened and again when its miner is drawn.
- **The settings are readable.** The audit rate, the slash share, the retention and the minimum stake are on-chain parameters.

## What it does not guarantee

- **That any single answer is correct.** Only a sample is checked. A wrong answer that is not drawn is paid.
- **That the fee limit makes cheating lose money in practice.** The limit assumes that every audited cheat ends in a conviction. That rate has not been measured, and no conviction is possible while there are too few judges to seat a jury: on a small network a drawn job is refunded and nobody can be slashed. The limit counts all the jobs a miner holds open and is backed by one stake: each conviction takes a share of what remains, and the total loss cannot exceed that stake, the withdrawals it can still reach and its held pay. How far below a full conviction rate the limit still makes cheating lose money, for a miner holding several jobs at once, has not been measured, and the project gives no figure.
- **That the jury catches a given share of wrong answers.** The detection rate, the share of wrong answers that end in a conviction, has not been measured. The sampling rate is known. The rate at which a drawn audit ends in a conviction is not.
- **That judges are independent.** For a given audit, kit judges use the model the registry pinned to that job, so their errors are correlated. The kit's judge abstains, instead of voting invalid, when all it finds is a disagreement with its own reference answers or an answer that reads as incoherent. The chain does not enforce this, and a conviction still needs the three bars above. A wrong answer that stays coherent is therefore not convicted by kit judges: its retained fee goes back to the client when the audit ends without a verdict, and an answer the jury upholds is paid. This is the main reason the fee limit is not a guarantee.
- **That a miner reveals the answer it served.** A primary commit carries a hash of the exact bytes of its answer, which the chain requires, and the kit's judge judges only a revealed answer that opens it. But a miner learns that it is audited before it reveals, and the judge abstains on a reveal that does not match, or that never comes, since it cannot tell the miner's silence from the network's. An audit left below its bars for that reason slashes nobody: the job's fee goes back to the client, and the miner keeps its stake. The hash also shows only that the reveal is the answer committed, not that it is the answer the client received: both come from the miner.
- **That identities are scarce.** Each identity counts in the stake bar up to a cap, so splitting a large stake across identities can raise its weight there, and each identity that declares a judge can hold a jury seat. One operator can hold several seats on the same audit. A test of that case is planned and not done. The limit on registrations (`registration_cap`) is 50 a day across the whole network for addresses without a proven card. It slows a farm of identities down, and a farm can also fill that window and delay honest newcomers who have no card.
- **That the rules for new miners close every gap.** Without a full jury the ordinary audit rate applies even to a new miner. While fewer than 4 judges can sit on a jury (`audit_min_quorum`), a cheat that is drawn for audit is refunded rather than convicted, and between 4 and 14 judges a new miner falls back to the ordinary rate. Jobs open from genesis: this window is accepted, and the full audit of a new miner applies wherever a full jury can sit.
- **Confidentiality against a malicious miner.** Prompts are encrypted to the miner's on-chain key, and the miner software blocks its own core dumps and a debugger attach by the same user where the host allows it, but a miner that has decrypted a prompt can read it. On an audit, the drawn jurors read the prompt and the answer too. For consumer GPUs this is hardened deterrence, not a cryptographic guarantee. A hardware-enclave tier is on the roadmap. It is not available.

## What is still unmeasured

- The share of wrong answers that end in a conviction.
- How far below a full conviction rate the fee limit still makes cheating lose money, for a miner holding several jobs at once, at the launch audit rate, retention and slash settings.
- How many seats a single operator can hold on one jury, and what that does to the outcome.

When any of these is measured, the figure is published with its block height and the command that reads it.

## Checking it yourself

```
dendrad query jobs params -o json
dendrad query jobs held-summary -o json
dendrad query jobs committee-seed-health -o json
```

The first shows the audit rate, the slash share, the retention setting, the minimum stake and the new-miner settings. The second shows the retained total and the age of the oldest retention. The third shows the number of validators contributing to the random seed. Add `--node https://api.dendranetwork.com/rpc` to read them from the project's public node.
