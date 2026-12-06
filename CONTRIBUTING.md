# Contributing to Dendra

Thanks for your interest. Dendra is open to contributions.

**The mainnet starts on 1 December 2026, 12:00 UTC**, with chain id `dendra`, from a fresh genesis, on a
permanent chain. The first mainnet kit, `v1.0.0`, was published after the genesis; the
[latest release](https://github.com/DendraNetwork/dendra-network/releases/latest) is the one to install. At launch there is **one
validator, run by the project**: it holds all the voting power and orders and finalises every block, so
consensus tolerates no fault. A validator holding a third or more of the power is a single point of
failure: if it stops, the chain stops. Surviving the loss of any one validator takes at least four
validators, each below a third (n >= 3f+1). At launch nothing about it is decentralised or fault-tolerant;
outside validators and public delegation are closed until a governance vote opens them.
Read the validator set with `curl -s https://api.dendranetwork.com/rpc/validators`
(or `dendrad query staking validators`) rather than from this page. This page gives no count and no
comparison; read them instead:
`curl -s https://api.dendranetwork.com/rest/dendra/jobs/v1/miner` gives `pagination.total`, the
registered count. It is an upper bound, since only miners that proved availability in the current or
previous window are drawn for work or audit. The rule behind it: the jury excludes the miner under audit, so
a verdict needs votes at the jury bar (the larger of `audit_min_quorum` and two thirds of the anchored seats), so the jury needs at least that many declared judges that are present and eligible, besides the miner under audit. The [detailed overview](docs/overview.md#the-live-network) states this with the queries that check it.

**The protocol pays for work**: miners and judges are paid out of client fees, and the pre-allocated Reserve
pays presence once per emission epoch and completes the judges' pay, never out of inflation (see
[What the protocol pays](docs/overview.md#what-the-protocol-pays)). The genesis sets `hold_bps` to
10000, so the miner's net share and the protocol's cut are retained at settlement. A job the audit lottery
does not draw releases them at finality, a drawn job is paid on an upheld verdict, and a conviction slashes
the miner and refunds the client. The launch genesis adds no work subsidy to a fee.

**The Final Testnet Season ended** on 7 November 2026 at 23:59 UTC. It was a separate reward programme, coded in
`services/final_season_*.py` with its rules at
[dendranetwork.com/final-season](https://dendranetwork.com/final-season/), and it paid testnet DNDR by a formula
published in advance. Each ranked day was published with its evidence, and anyone can recompute it with
`services/final_season_rank.py`. Each testnet DNDR the season paid becomes one mainnet DNDR, credited in
the mainnet genesis. Keep the two apart: on-chain pay is computed by the keeper code from parameters readable on a
live node, the season's rewards by the published formula. Describing either as the other is wrong, and so is
describing the network as offering nothing to earn. `$DNDR` pays for inference and rewards miners inside the
protocol.

Two independent floors stand between a job and a concluded audit, and **each needs a different
contribution**. The VRF contributor floor, `committee_min_vrf_contributors`, defers a draw on any block
carrying fewer validator VRF vote-extensions than it; anchored **validators** count toward it, never
miners. A job deferred that way unwinds like an audit that cannot conclude: after `audit_unwind_blocks`, its
fee and the protocol's cut return to the client. The genesis sets that floor to 1. While `committee_min_vrf_contributors`
is 1, one validator's VRF output carrying at least two thirds of the committing power is enough to seed a draw, so **at launch the project's validator alone produces
the randomness of every assignment and audit draw**. Raising the floor takes independent validators and a governance vote. The jury
floor is the second: an audit concludes only when votes reach the jury bar (the larger of `audit_min_quorum` and two thirds of the anchored seats, `antievasion.go::auditRelativeBar`) and the jury excludes
the miner under audit, so it needs at least that many declared judges that are present and eligible, besides the miner under audit. That floor gates the
verdict, not the job: with `audit_unwind_blocks` above zero and `hold_bps` at 10000, a job opens below it
(`pool_freeze.go::enoughEligibleMinersToVerify`). Read that quorum, `audit_sample_bps`,
`audit_unwind_blocks`, `hold_bps` and `committee_min_vrf_contributors` from the chain
(`dendrad query jobs params -o json`, or `https://api.dendranetwork.com/rest/dendra/jobs/v1/params`) rather than from any page. The first
sets how many must vote and the second what share of settled jobs the lottery draws. A drawn job whose jury
does not conclude within `audit_unwind_blocks` returns its fee and the protocol's cut to the client. Nothing
is paid unverified, and nothing is held for ever.

Which side of either floor the network stands on is not written here, for the same reason no count is: read
it from the chain (`/rest/dendra/jobs/v1/committee_seed_health` for the contributors, `/rest/dendra/jobs/v1/miner`
for the miners, both on `https://api.dendranetwork.com`). A page that names the blocking floor is wrong the day
either one moves.

## Where things live

- **Chain (Go, Cosmos SDK 0.54.4):** `chain/`, modules `x/jobs`, `x/emission`, `x/modelregistry`. This is the source of truth.
- **Services of the mainnet (Go):** `chain/cmd/`: gateway, relay, miner and judge, account service, among others.
- **Reference stack (Python):** `services/`: gateway, miner, relay, client, judge glue, content filter, exporter, faucet. The testnet kit and the local stack run it.
- **Economic model:** `tokenomics/`.
- **Run kits:** `deploy/` (the mainnet miner kit is `deploy/mainnet-miner/`), `docker/`.
- **Design rationale:** the [litepaper](docs/litepaper.md) and the comments of the code that decides. Read them for the area before proposing a protocol change.

## Dev workflow

- Chain and Go services: `cd chain && go build ./... && go test ./...` (Go 1.26.5 or later, as `chain/go.mod` says).
- Python stack: `cd services && pip install -r requirements.txt` then run components per `deploy/`.
- Full local network, a separate chain of your own: [Run a local stack](docs/overview.md#or-run-a-separate-local-stack-of-your-own).

## Pull requests

1. Open an issue first for anything non-trivial (protocol, tokenomics, security) so we can agree on direction.
2. Keep PRs focused. Include a test for each behavioral change (the chain favors deterministic table tests).
3. **Do not** weaken the core invariants without agreeing on it in an issue first: fixed supply / zero mint, no plaintext on-chain, balanced escrow / settle-once, non-recoverable demand, "never the bond" on clawback, the anti-bubble `R` rule.
4. By contributing you agree your contribution is licensed under **Apache-2.0** (the project license).

## Security

Do **not** file security issues publicly; see [`SECURITY.md`](SECURITY.md).

## Honesty rule

Dendra's communication stays honest: the network's state as it is (at launch, one validator run by the project), and **no claim of superiority over frontier models**. The property offered is on-chain verifiability plus privacy, stated without ranking anyone else, and the consumer tier is hardened **deterrence**, not a cryptographic guarantee. Please keep contributions (code comments, docs) in the same spirit.

The same rule applies to measurements: a claim states a **property**, not an isolated number. When the property does not hold everywhere, cite the measurement **and its perimeter** (which machines, which validator set, which run) rather than dropping the qualifier.

And it applies to tense. A sentence about the **protocol** ("a proven cheat is slashed") and a sentence about the **network** ("cheats are being slashed") are both allowed; writing the first and letting a reader take it for the second is not. When a doc asserts something about what is running, it should name the query that settles it.

**Understating is not a safe default.** Honesty here is symmetric: writing "there is nothing to earn" because a network is small is as false as overstating what it pays, and harder to spot, because it sounds cautious. The rule is the same in both directions: describe what the code does, cite the file that does it, and let the reader check. A claim about rewards must point at the code that computes them (a keeper file and a parameter readable from a live node for on-chain pay; for the Final Testnet Season, its published formula); otherwise it does not belong in the docs.
