# dendra-judge-weights

Under `JUDGE_PAY_MODE_WEIGHTED`, the chain pays the judges' share of an emission epoch from a weight list posted
before the epoch boundary (`MsgPostJudgeWeights`), signed by the account in `jobs.params.judge_weights_signer`.
Without a list, no judge is paid at that boundary, the judge fees wait for a later epoch and the reserve complement
of the epoch is lost (`x/emission/keeper/judge_pay.go`, `x/jobs/keeper/judge_pay.go::TakeJudgeSeats`). This
service computes that list from what the chain holds, posts it once per epoch, and posts the trap root of the
period (`MsgPostTrapRoot`).

## What it lists

Policy `uniform`, the only one until judges are scored against published traps: weight 10000 for every judge that
can be paid at the next boundary, which means:

- every judge holding seat units (`JudgeSeatUnits`);
- every member of a sealed jury still open (`VerdictRounds`), anchored on the jury (`AuditCommittee`) or holding a
  seal on it (`VerdictSeals`).

A judge declared but seated nowhere earns nothing before the boundary and is not listed. The chain takes at most
1000 entries: holders of units come first, most units first, then open seats; the end is cut and logged.

## When it posts

`B` is the next multiple of `emission.params.epoch_blocks` above the head; the list for period `B` is the one the
BeginBlock of `B` reads.

- The trap root of period `B` is posted as soon as the window `(B - epoch_blocks, B]` opens.
- The list of period `B` is posted when `B - margin <= head <= B - 2` (a transaction sent at `B - 1` enters at `B`,
  after the epoch has run).

`margin` must be below `jobs.params.verdict_commit_blocks`: a juror drawn after the list was read then has a whole
commit phase ahead of it and cannot reveal before `B`. The service signs nothing when verdicts are not sealed.

Nothing is kept locally; every pass reads the chain again, so a restart posts nothing twice.

## Trap root format

```
root = hex(sha256("dendra-judge-traps/v1\nperiod=" + B + "\n" + one line "<trap id>\n" per trap, sorted, unique))
```

With no trap, which is every period until scoring exists, the root is `hex(sha256("dendra-judge-traps/v1\nperiod=" + B + "\n"))`.
Anyone can recompute it, for example for `B = 17280`:

```
printf 'dendra-judge-traps/v1\nperiod=17280\n' | sha256sum
```

## What it refuses to sign

The service signs nothing, and says why, when:

- the key is not `judge_weights_signer`;
- the node serves another chain than `--chain-id`, or is catching up;
- the head is more than 10 minutes away from the local clock, or implausibly high for the time since the earliest
  block the node holds;
- the next boundary is above the last period posted by more than 30 epochs, or below it;
- a block was committed while the pass read the store (prefix reads of the SDK store read the latest state whatever
  height is asked; the pass is retried);
- a read fails, or a height the node no longer holds is asked;
- the fee is above `--max-fee`, or above the signer's balance;
- three transactions were already signed for the same action of the same boundary (a node that takes every
  transaction and answers it refused cannot drain the signer past three fees an epoch and an action; a restart
  resets the count);
- the simulation fails.

A refusal is logged once until it changes. The service never exits on a refusal.

`--margin` at or above `verdict_commit_blocks` is lowered to one block below it, and said.

## The node is trusted

The service reads everything from one node, the one beside it. The checks above stop a node that stalled, a head
that is out of time or out of reach of the block rate, a chain that is not the one given. They do not stop a node
that lies with care: a forged head with forged times and a forged earliest block can make the key sign a list for a
wrong period or with wrong weights. The chain refuses a period above its height plus one epoch, so such a list
either fails or holds the lists after it back for one epoch at most. Run the service against a node of the project
on the same machine, never a remote one, and check its lists with `verify` against an independent node.

## Commands

```
dendra-judge-weights run    --key FILE --chain-id ID [--rpc URL] [--margin 60] [--poll 15s] [--gas-price 0.0025] [--max-fee 50000] [--forbid DIR]...
dendra-judge-weights once   --key FILE --chain-id ID [same options]
dendra-judge-weights plan   [--key FILE] [--rpc URL]
dendra-judge-weights verify --period B [--rpc URL]
dendra-judge-weights verify --latest [--rpc URL]
```

- `--chain-id` is required to sign: the key never signs for the chain a node names.
- `run` loops; `once` makes one pass and waits for the fate of what it sent (`--wait`, default 60s).
- `plan` signs nothing and prints the decision of one pass as JSON.
- `verify` compares the list and the trap root of a passed boundary `B` to the chain. It checks that the list was in
  place at `B - 1`, that it is uniform, that it has its trap root, and that no judge with units at `B - 1` was left
  out. Point it at a node other than the one the service uses: against the same node it can only confirm what that
  node answered. A judge that left the miner registry since `B` is not seen. `--latest` checks the last boundary the
  node has passed (the multiple of `epoch_blocks` at or below its head), so a timer can run the same command each
  time (`deploy/dendra-judge-weights/`); before the first boundary it says there is nothing to verify and exits 0.

When `--key` is not given, `DENDRA_JUDGE_WEIGHTS_KEY_FILE` names the key file.

Exit codes: 0 done, 1 refused or a finding, 2 unreadable or a usage error.

Logs are JSON lines on stderr. The lines that need a human are at the error level. They say when:

- a boundary passed with no list, or with an older one;
- a transaction was refused, or accepted after its boundary;
- the signer balance covers fewer than ten transactions.

## The key

One line of 64 lowercase hexadecimal digits (the secp256k1 private key), mode 0600 (a file readable by
others is refused), outside the node's data directory (`--forbid` it, the key is refused inside). Keep it in a
directory of mode 0700; that is not checked. The file is read once, at start.

## Rotating the signer

A vote that names another `judge_weights_signer`, after a key was stolen or lost, does not stop the pay on the last
list. Each boundary pays from the last list posted, whoever signed it (`x/jobs/keeper/judge_pay.go::TakeJudgeSeats`),
up to `judge_pay_cap_per_epoch`, until a list of the new signer is in. The chain takes a list of any period above
the last one and at most one epoch above the head (`x/jobs/keeper/msg_server_judge_weights.go::PostJudgeWeights`),
but this service posts only the list of the next boundary, and refuses while the last period posted is above that
boundary: a stolen list posted one epoch ahead keeps paying until the head passes it. A stopped or refusing service
has the same effect: every boundary pays from the last list. So the same vote also sets `judge_pay_mode` to
`JUDGE_PAY_MODE_PRESENCE`: every judge is then paid by its seat units, and no list is read. The service posts
nothing while the mode is not weighted. Return to `JUDGE_PAY_MODE_WEIGHTED` by a later vote, once the head is past
the last period posted (read it with the command at the end of this page): the new service then posts the list of
the next boundary. A return that executes in block `B - 1` is too late for the list of `B` (see "When it posts"),
and `B` pays from the last list once more. Check with `verify --period B` that the list of `B` is the new signer's.

Do not shorten `emission.params.epoch_blocks` while a stolen list is the last one. The last period stays where it
was, and each boundary before it pays from that list: an epoch shortened from `e_old` to `e_new` blocks turns one
such boundary into up to `e_old / e_new`, rounded up, and the first list of the new signer comes that much later.
The extra boundaries split the same window of fees, so the sum grows only where `judge_pay_cap_per_epoch` bounded
the longer epoch. Setting the mode to presence first removes the effect.

## After a genesis export

An exported genesis carries `JudgeWeightsPeriod`, the weight lists and the trap roots as they are. An import at a
height keeps the heights, and the lists go on. A zero-height export (`--for-zero-height`) restarts the heights, and a
period carried from the former chain would hold back every list until the new heights reach it: the chain refuses
such an import when a period is above block 1 plus one emission epoch
(`x/jobs/keeper/genesis.go::checkImportedJudgePeriods`), as it refuses served models dated above block 1. Export at a
height instead. To read the last period before an export or a rotation, no query route serves it; the store key
does, as 8 bytes big-endian:

```
curl -s "http://127.0.0.1:26657/abci_query?path=%22/store/jobs/key%22&data=0x$(printf 'judge_weights_period/value/' | od -An -v -tx1 | tr -d ' \n')"
```
