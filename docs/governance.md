# Who governs Dendra at launch, and what you can verify

At launch, Dendra is governed by the project alone. This page says what that means, what the chain lets anyone read to check it, and what is still a limit. It makes no commitment to open governance and gives no date and no condition for doing so. If the project ever decides to open it, that will be discussed and announced separately, with its own text.

## Where things stand at genesis

- **One validator.** At genesis a single validator, run by the project, held all of the voting power. The project's commission is 5 %, its maximum is 20 % and cannot change after genesis, and a change moves it by at most 1 point a day.
- **The vote is the project's.** Parameter changes and other proposals go through the chain's on-chain governance, but the count only includes the project's accounts. A project validator votes with its own delegations and its delegators' shares. Votes from anyone else are cast but not counted. This is a switch in the emission parameters, `project_only_tally`, readable on chain, and the project can turn it off only with a proposal that it passes itself. An ordinary proposal is open for a vote for five days (`voting_period`).
- **Outside validators are closed at launch.** Anyone can run a public node (an endpoint, a bootstrap peer) from the start. A validator run by an outside operator is refused by the chain until a proposal opens the gate (`external_validators_open`). Opening it would let outside validators sign blocks. It would not give them a vote: the count stays the project's until a proposal changes `project_only_tally`. Their total bond is capped at a third of the bonded stake (`external_max_bps` = 3333). The cap is checked when stake is added, so a later slash or withdrawal of the project's own stake could move the outside share above it without any new transaction.
- **Public delegation is closed at launch** (`public_delegation_open`). A delegation to a project validator would add to the project's vote, since that validator votes with its delegators' shares.
- **What a proposal can do.** A proposal can change any parameter, slash a miner without an audit verdict, spend the community pool, and schedule a software upgrade. While the count is the project's alone, the project decides each of these.

## The limits of a single validator

A single validator is a single point of failure and a single party that can change the rules. Two things follow from how the chain counts votes:

- A validator holding more than two thirds of the bonded power concludes blocks alone. If other validators join later, they then fail to commit most blocks: they look healthy and contribute almost nothing.
- Any validator above one third of the power can hold back the random draws that pick miners and audit judges, block by block, by withholding its share of the random seed. A block's seed counts only when the validators that contributed carry two thirds of the committing power, and held-back draws wait for a later block.

So the number of validators that matters is how many actually commit blocks and how the power is spread among them, not how many are bonded.

## What you can verify on the chain

- **Who votes.** The emission parameters hold `project_only_tally` and the project's accounts: `dendrad query emission params -o json`.
- **Who validates, and how the power is spread.** `/cosmos/staking/v1beta1/validators` lists the validators with their power and commission. The number of validators contributing to the random seed is read with `dendrad query jobs committee-seed-health -o json`.
- **Every parameter and every proposal.** `dendrad query jobs params -o json`, `dendrad query emission params -o json` and `dendrad query gov proposals`. Proposals are public during their voting period.
- **The supply.** The binary has no minting module and no module can mint DNDR, and a test checks the genesis total of 10,000,000 DNDR. Changing that would take a software upgrade, which is itself a proposal.
- **What is not a proposal.** A few messages are accepted from one account that a parameter names, without a vote: the [powers page](https://dendranetwork.com/powers/) lists them. At launch no list of judge weights is posted: the pay calculation counts timely valid or invalid reveals, and the account that could post one (`judge_weights_signer`) is empty. A few rules are compiled constants and change only with a software upgrade.

## The two community pools

The chain has two balances that can be called the community's. They are different things.

- **The community pool of the distribution module.** It starts with the community pocket of the genesis, less the part that pays the conversion of the final testnet season, and receives `community_tax` (5 %) of what passes through the fee collector. It is spent by a governance proposal, so while the count is the project's alone, the project decides. The amount of the community pocket is on the pools page.
- **The slash and fee pool** (`Pools.Treasury` in the code). A counter inside the jobs module. It receives the treasury share of each paid job's cut at finality, slashed stake, forfeited held pay and forfeited dispute bonds. The module draws on it to undo a slash that a successful dispute reverses, and to reward an upheld dispute. It has no other use. It is not the project's treasury pocket of the genesis, which is a project account.

## What this page does not say

It gives no date and no condition for opening governance, and no promise that it will open. At launch the project holds all of the governing power, and this page says so plainly.
