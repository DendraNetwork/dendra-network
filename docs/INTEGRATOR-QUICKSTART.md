# Dendra — Integrator Quickstart (machine API)

> **Who this is for.** An agent, an oracle, or a backend that needs inference whose **response is verifiable on-chain** (a miner drawn at random, a real cost, and a dishonest miner gets *slashed*). Dendra serves the **chat-completions API** (`/v1/chat/completions`): you change `base_url` and additionally receive a **proof block** named `dendra`.
>
> **Status: mainnet, chain id `dendra`.** The mainnet opened on 1 December 2026 at 12:00 UTC. The project's gateway is
> `https://api.dendranetwork.com`. Its free tier has a daily budget; `GET /v1/free/status` says whether it is open.
> To get a free API key without writing code, use https://app.dendranetwork.com/key/.
>
> **What follows describes the protocol. Whether a given stage has run is something you read from the
> chain, not from this page**, so this page states none and gives you the query instead. Counts and
> "has never happened" claims go stale silently; a command does not.
>
> `audit_state` is `"pending"` in every response, by construction: the gateway writes that field as a
> constant and never reads it back (see the note in section 2). To learn what actually happened to a
> job, read the chain, never the response.
>
> **Three stages gate a verdict, in order.** A job must be *opened*; the audit lottery must *draw* a
> jury for it; that jury must *conclude*. Each has its own condition:
> - **Opening** is refused when no eligible, present miner can serve the job. The floor comes from
>   `pool_freeze.go::enoughEligibleMinersToVerify`: with optimistic verification, a full hold and the audit
>   unwind armed (the genesis settings), a job opens with fewer miners than an audit jury needs.
> - **Drawing** is gated on the seed: under `committee_seed_source` = 1 no jury is drawn on a block whose
>   `latest_contributors` is under `committee_min_vrf_contributors`, or whose contributors hold less than two
>   thirds of the committing power (`decentralized_seed.go::MinVrfContributorPowerBps`). The audit is then
>   deferred and the fee stays held.
> - **Concluding** needs votes at the jury bar, the larger of `audit_min_quorum` and two thirds of the anchored
>   seats (`antievasion.go::auditRelativeBar`), from declared judges other than the miner under audit. A drawn
>   job that gets no verdict within `audit_unwind_blocks` returns its fee to the client.
>
> Read all three rather than assuming which one is closed:
> ```
> curl -s https://api.dendranetwork.com/rest/dendra/jobs/v1/miner
> curl -s https://api.dendranetwork.com/rest/dendra/jobs/v1/params
> curl -s https://api.dendranetwork.com/rest/dendra/jobs/v1/committee_seed_health
> ```
> A field missing from these answers holds zero: the chain omits zero values.
>
> Write the `refunded` and `convicted` branches of section 3 whatever those reads return: they are what
> the code reports once an audit closes, and an integrator that omits them acts on an unaudited
> answer as if it were a confirmed one.

## 1. Calling the chat-completions API

No custom SDK. Any chat-completions client works; only `base_url` and the key change. The Python examples below use the `openai` client package (`pip install openai`).

The `base_url` is `https://api.dendranetwork.com/v1`. In the free tier the API key is a **trial token**, earned with a short proof of work and valid for 24 hours:

1. `GET /v1/free/challenge` returns `challenge`, `bits`, `algorithm` and `expires_in` (seconds).
2. Find a `nonce` such that SHA-256 of `<challenge>:<nonce>` starts with at least `bits` zero bits.
3. `POST /v1/free/token` with the JSON body `{"challenge": "...", "nonce": "..."}` (both strings) returns `token` and `expires_at`. A challenge is used once.
4. Send the token where an API key goes: `Authorization: Bearer <token>`. A question without a valid token answers `401 trial_token_required`.

`GET /v1/free/status` says whether the tier is open (`open`), why not (`reason`) and when it reopens (`reopens_at`). The tier has a daily budget and daily allowances, and the day's budget reopens at 00:00 UTC. A gateway you run yourself takes your own key.

**The model must be one the chain's registry names.** `GET /v1/models` lists them. For the trial, use a model whose `free` field is `true`. A request with no model, or with the alias `dendra-network`, is refused with `400 model_not_accepted` and the accepted ids; one too costly for the free tier with `400 model_not_free`.

```python
import hashlib
import json
import urllib.request

from openai import OpenAI

API = "https://api.dendranetwork.com/v1"


def call(path, body=None):
    data = json.dumps(body).encode() if body else None
    request = urllib.request.Request(API + path, data=data, headers={"Content-Type": "application/json"})
    return json.load(urllib.request.urlopen(request, timeout=30))


# A trial token is earned with a short proof of work.
c = call("/free/challenge")
n = 0
while int.from_bytes(hashlib.sha256(f"{c['challenge']}:{n}".encode()).digest(), "big") >> (256 - c["bits"]):
    n += 1
token = call("/free/token", {"challenge": c["challenge"], "nonce": str(n)})["token"]

client = OpenAI(base_url=API, api_key=token, timeout=600.0, max_retries=0)
model = next(m.id for m in client.models.list().data if getattr(m, "free", False) is True)

r = client.chat.completions.create(
    model=model,
    messages=[{"role": "user", "content": "Capital of Australia? Answer in one word."}],
)
print(r.choices[0].message.content)
print(r.model_extra["dendra"].get("job_id"))   # keep it: section 3 reads the job back
```

With curl, once you hold a token in `TRIAL_TOKEN` and a model id from the list in `MODEL_ID`:

```bash
curl -s https://api.dendranetwork.com/v1/free/status
curl -s https://api.dendranetwork.com/v1/models
curl -s --max-time 600 https://api.dendranetwork.com/v1/chat/completions -H "Authorization: Bearer $TRIAL_TOKEN" -H "Content-Type: application/json" -d '{"model":"'"$MODEL_ID"'","messages":[{"role":"user","content":"Capital of Australia? Answer in one word."}]}'
```

**Keep a client timeout of about ten minutes.** One consumer GPU serves each answer, and the gateway replies only after it has waited for the answer (up to `DENDRA_TIMEOUT` seconds, 240 by default) and then for the miner's commit on chain before it settles (up to 180 seconds more, `job.go::settleWhenReadyMetered`). A stock 30 s timeout then fails the call as a *client* timeout the gateway never sees.

A job can be refused while the gateway is up, for instance when no present miner serves the model you named: read the miner list above before you suspect your client.

### What the handler applies

The handler applies `messages`, `stream` and `max_tokens`, and `model` selects the registry model.
`max_tokens` must be a positive JSON integer; zero, negative, boolean, null, string and fractional
values return 400 before a job is opened. The gateway uses the smaller of that value and the
tier's output allowance; a request above the allowance sets `max_tokens_clamped` to true in the
`dendra` object. With no request value, the allowance applies. The gateway does not cut the returned text.

`tools`, `tool_choice` and `response_format` return 400 with the unsupported field names,
even if their values are null or empty, before any quota or escrow.
Every top-level field other than `messages`, `stream` and `max_tokens` is listed by name in
`ignored_params`, `model` included although it selects the model; the others, `temperature` and `seed`
among them, configure nothing (`handler.go::contractMeta`).

`GET /v1/models` gives, for each model, `max_prompt_chars` and `max_messages`, read from the gateway's
request guards, `max_output_tokens`, the tier's output allowance, and what the registry says of the model
(`kind`, `param_count`, `license`, minimum job fee and prices in udndr). `context_tokens` is null: the
gateway does not read the model's token context window. The prompt guard counts characters of message
content, not tokens.

`message.content` is the miner's answer, which the gateway returns without trimming. With `stream`, the
gateway replays the completed answer once the job returns; it does not stream live generation.
`finish_reason` is `length` when `truncated` is true and `stop` otherwise. `truncated` is inferred from
the length of the answer against the ceiling (`job.go::quickPriced`), not read from the model's engine, so
it can miss a cut or mark a complete answer as cut.

### Refusals

Read the HTTP status, then the `code`: it sits inside the `error` object, except on the filter's `403`, where it
sits beside an `error` text. The request guards of the paragraphs above answer `400`, `413` or `415` with an
`error` text and no code.

| Status | `code` | Meaning |
|---|---|---|
| 400 | `model_not_accepted`, `model_not_free` | name a listed model, or a cheaper one |
| 401 | `trial_token_required` | earn a token first |
| 403 | `illegal_content` | the content filter refused the prompt or the answer |
| 429 | `quota_exhausted`, `free_budget_daily` | an allowance or the day's budget is used up |
| 502 | `upstream_error`, `no_result` | the job could not be run to an answer |
| 502 | `work_pool_unavailable`, `jury_pool_unavailable` | the opening pool lacks enough eligible model servers or audit participants, respectively |
| 502 | `job_fee_below_minimum` | the gateway offered less than the model's minimum fee |
| 502 | `no_covering_miner` | the chain could not establish coverage by an eligible miner across its open jobs |
| 503 | `free_busy`, `free_budget_empty`, `quota_unavailable`, `models_unavailable` | retry later, or read `/v1/free/status` |
| 504 | `no_committee_response` | no answer came back in time |

The token route also answers `415` without a JSON content type, `400` `invalid_proof` or `challenge_expired`,
and `429` `trial_tokens_exhausted`.

A prompt the filter refuses spends no quota and opens no job. An answer the filter refuses comes after the
settlement attempt: the response carries no answer, and its `dendra.payment` object has `settled` (true,
false, or null when unknown), `payer` (`subsidy` for the free tier, `gateway_account` otherwise) and
`refund_issued`: false. `dendra.quota` says whether your free allowance was charged. A job that fails after
the gateway has sent something to the chain may keep its charge against the free allowance.

## 2. What Dendra adds: the `dendra` block (the verifiability API)

A successful response carries a `dendra` object (non-streaming: at the root; SSE: in the **last** chunk,
before `[DONE]`). `served_as` records the applied `output_ceiling`, `truncated`, `ignored_params`, and
`stream` (`replayed` for SSE, `none` otherwise). The block also carries `truncated`, `ignored_params` and
`max_tokens_clamped` at its root. A reported cut adds a short `notice`, which never enters the assistant's
content. When a job id is available and the gateway exposes proof metadata, the other fields below are there
for an agent or oracle to **decide whether to trust** the response.

```jsonc
{
  "choices": [ ... ],
  "usage": { "prompt_tokens": 12, "completion_tokens": 3, "total_tokens": 15 },
  "dendra": {
    "job_id": "job_...",              // the on-chain anchor for this inference
    "miner_id": "dm1...",             // the miner that answered; null when several are assigned
    "committee": ["dm1..."],          // the miners assigned to serve (VRF), not the audit jury
    "beacon": "…",                    // the random seed of that draw
    "settled": true,                  // did the chain accept the settlement? true / false / null (not known)
    "audit_state": "pending",         // always "pending" here: the audit comes after settlement
    "cost_udndr": 650,                // settled cost (1 DNDR = 1,000,000 udndr)
    "escrow_udndr": 650,              // the amount held for the job
    "verify": {                       // how to cross-check, without trusting the gateway
      "proof_endpoint": "/proof",
      "query": "dendrad query jobs get-job job_..."
    },
    "truncated": false,
    "ignored_params": ["model"],
    "max_tokens_clamped": false,
    "served_as": { "output_ceiling": 2048, "truncated": false, "ignored_params": ["model"], "stream": "none" }
  }
}
```

Key fields:
- **`settled`** is a three-state report: `true` means the settlement was accepted, or the job was read as paid;
  `false` that a job read at that moment carried no payment; `null` that it is unknown. It does not predict a
  later payment or an audit outcome. Treat an unknown answer as unverified.
- **`audit_state`** is **always `"pending"`** in the response: the sampled audit comes *after* settlement. Read
  the outcome **afterwards** from the chain (section 3).
- **`verify`**: `query` is the `dendrad` command that reads `job_id` on chain. `proof_endpoint` names the path
  of an audit feed; no public feed is served on the mainnet, so read the job from the chain.
- **`cost_udndr` / `usage`**: cost and tokens as the gateway counts them; the job on chain holds the fee.

A gateway run with `DENDRA_EXPOSE_META=0` omits the proof fields. It keeps the served contract and the
payment and quota explanation of an answer refused by the filter.

## 3. Verifying a response by script (the oracle pattern)

The audit is asynchronous: at response time `audit_state="pending"`. Only a sample of jobs is ever drawn for audit, and a drawn job gets its outcome later. Read the job back from the chain by its `job_id` and classify its `state`. The state is a list of markers joined with `+`, so test them as whole words in a set, never as substrings (`noquorum` contains `quorum`). The script reads the address from `GATEWAY` and the job id from its argument:

```bash
export GATEWAY=https://api.dendranetwork.com
```

```python
import json
import os
import sys
import urllib.request

chain_url = os.environ["GATEWAY"] + "/rest/dendra/jobs/v1"


def audit_outcome(state):
    """How the chain says an audit ended. Markers are whole words: noquorum is not quorum."""
    marks = set(state.split("+"))
    if "clawed" in marks:
        return "convicted"       # a jury convicted the miner and the client was refunded: do not act on the answer
    if "resolved" not in marks:
        return "no_verdict_yet"  # not drawn, waiting for a jury, or still open: most jobs stay here
    if "unwound" in marks:
        return "refunded"        # no jury ruled and the fee went back to the client: nothing was verified
    if {"vindicated", "quorum"} <= marks:
        return "upheld"          # a jury at the bar upheld the answer: that jury's verdict, not a proof
    return "unclear"             # a re-hearing, a governance vote, a challenge no jury ruled on, or an older state: read the job


job_id = sys.argv[1]                 # the client package keeps it in resp.model_extra["dendra"]["job_id"]
job = json.load(urllib.request.urlopen(chain_url + "/job/" + job_id))["job"]
outcome = audit_outcome(job["state"])
```

What each outcome means:

- `convicted`: a jury convicted the miner and the client was refunded. Do not act on the answer.
- `upheld`: a jury at the bar upheld the answer. It is that jury's verdict, reached by a judge model; it is not a recomputation.
- `refunded`: the audit closed with no verdict, because no jury could sit or none ruled in time, and the fee went back to the client. Nothing was verified, so a closed audit is not strong trust: treat the answer as unverified.
- `unclear`: the job closed another way (a re-hearing, a governance vote, or a challenge no jury ruled on), or its state is older than these markers. Read the job and treat the answer as unverified.
- `no_verdict_yet`: no audit has concluded on this job. Most jobs stay here for good, since only a sample is drawn, so this is the baseline with no audit behind it. If the job was drawn, read it again later.

The economic model behind it: which jobs are audited is drawn at random from a later block's seed, a drawn job is judged by a jury of other miners running the judge model the registry names, and a conviction refunds the client and takes from the miner's stake and held pay. A job the draw does not select is checked by nobody; the deterrent is that a miner cannot know which jobs will be.

## 4. Limits

- **Consumer-grade confidentiality is hardened deterrence**, **not** a cryptographic guarantee. The gateway, the serving miner and, for a job drawn for audit, its jurors read the prompt and the answer. The mainnet miner confines its own process (`chain/cmd/dendra-miner/internal/confine/confine.go::Apply`); whoever controls the machine as root can still read its memory. Software attestation is not required by the project's relay, so do not count it as a control, and there is no hardware root of trust: do not design against one. The text never touches the chain, which holds salted hashes of the prompt and the answer, a hash of the answer's embedding, verdicts and counters.
- **Slashing is in the protocol.** Whether a miner has been slashed on the network is a reading of the chain, not of this page; a verdict needs a jury that concludes (see the top of this page).
- **Throughput** is bounded by miner inference, not by the chain; capacity depends on the miners online.
- **Streaming**: the `dendra` block arrives in the **last** SSE chunk (the job settles after generation).
- A content filter runs at the gateway, on the prompt and on the answer. It aims at manifestly illegal content only, so adult, rude or controversial content passes, and it misses much by construction.

## 5. Endpoints

All on `https://api.dendranetwork.com`:

| Path | Role | Key |
|---|---|---|
| `GET /v1/free/status` | whether the free tier is open | none, once the tier is funded |
| `GET /v1/free/challenge`, `POST /v1/free/token` | earn a trial token | none, once the tier is funded |
| `GET /v1/models` | the models served | none, once the tier is funded |
| `POST /v1/chat/completions` | inference (chat-completions API) + `dendra` block | trial token |
| `GET /health` | gateway status | none |
| `GET /rest/dendra/jobs/v1/job/<job_id>` | one job, read from the chain | none |
| `GET /rest/dendra/jobs/v1/params` | the parameters in force | none |
| `/rpc` | the chain's RPC | none |

The proof feed is enabled separately. The job and parameter endpoints above read directly from the chain.

## 6. Paying with your own wallet: signed requests on the relay

The gateway opens every job with its own key. A client that holds DNDR can skip it: it opens the job on
chain itself, pays the fee into escrow, and hands the sealed prompt to the miners through the relay,
signed with the key that paid. No relay token and no gateway key are involved.

You need a clone of release `v1.0.0` or later (published after the genesis), which carries the network's
declaration in `deploy/networks/mainnet.conf`; `dendrad`; and a key with a balance that covers the fee and the
gas. Open Bash in the root of the clone. Enter an ID from the list of active work models.
An empty or unreadable list ends this shell before the fee lookup.

```bash
conf(){ sed -n "s/^$1=//p" deploy/networks/mainnet.conf; }
export DENDRA_CHAIN_ID=$(conf chain_id)
export DENDRA_NODE=$(conf node)
export DENDRA_RPC_URL=$(conf node)
export DENDRA_REST_URL=https://api.dendranetwork.com/rest
export DENDRA_RELAY=$(conf relay)
export DENDRA_MIN_GAS_PRICES=$(conf min_gas_price)
set -o pipefail
WORK_IDS=$(dendrad query modelregistry current-models --node "$DENDRA_NODE" --output json |
  python3 -c 'import json, re, sys
doc = json.load(sys.stdin)
rows = doc.get("work")
if not re.fullmatch(r"[1-9][0-9]*", str(doc.get("height"))) or not isinstance(rows, list) or not rows:
    sys.exit("No readable list of active work models.")
ids = [row["model"]["id"] for row in rows]
if not all(isinstance(mid, str) and re.fullmatch(r"[a-zA-Z0-9][a-zA-Z0-9._:/-]{0,127}", mid) for mid in ids):
    sys.exit("Unreadable work model ID.")
print("\n".join(ids))') || exit 1
printf '%s\n' "$WORK_IDS"
read -r -p 'Active work model ID: ' MODEL || exit 1
grep -Fxq -- "$MODEL" <<<"$WORK_IDS" || { echo 'Choose an ID from the list above.' >&2; exit 1; }
dendrad query modelregistry model "$MODEL" --node "$DENDRA_NODE"
```

**The price.** The relay accepts a signed request when the job is still open on chain and escrowed at
least the relay's request price, in udndr: one price per request, whatever the model. A fee above the price
is accepted. The helper checks that the price published as `REQUEST_PRICE_UDNDR` in `network-info.txt`
matches the price served by the active relay at `GET /request-price`. It returns the larger of that
price and the chain's `min_job_fee_udndr` for the model. The commands below run the check just before
opening a job and stop if a source is unreadable or the prices disagree.

```bash
signed_request_fee() (
  set -o pipefail
  NETWORK=$(curl -fsS https://api.dendranetwork.com/network-info.txt) || exit 1
  LIVE=$(curl -fsS "$DENDRA_RELAY/request-price") || exit 1
  dendrad query modelregistry model "$MODEL" --node "$DENDRA_NODE" --output json |
    python3 -c 'import json, sys
prefix = "REQUEST_PRICE_UDNDR="
prices = [line[len(prefix):] for line in sys.argv[1].splitlines() if line.startswith(prefix)]
if len(prices) != 1 or not prices[0].isascii() or not prices[0].isdecimal() or prices[0].startswith("0"):
    sys.exit("Expected one positive request price in network-info.txt.")
price = json.loads(sys.argv[2])["request_price_udndr"]
if type(price) is not int or price <= 0 or price != int(prices[0]):
    sys.exit("The active relay price does not match the published price.")
model = json.load(sys.stdin)["model"]
if model["id"] != sys.argv[3]:
    sys.exit("The registry returned a different model.")
minimum = str(model.get("min_job_fee_udndr", 0))
if not minimum.isascii() or not minimum.isdecimal():
    sys.exit("The model fee is invalid.")
print(max(price, int(minimum)))' "$NETWORK" "$LIVE" "$MODEL"
)
```

The reference client explains opening refusals from the model fee floor, the server pool and the audit pool.
The optimistic coverage check can give the same refusal for an empty work pool, insufficient coverage of
open jobs, or an unreadable check. A deposit refused on the relay's price reports both amounts in the
`why` field of its `401` (`UNDERPAID`).

**With the reference client** (`services/cli.py`, after `pip install -r requirements.txt` in
that directory), which opens the job, seals the prompt to the on-chain key of each assigned miner
(`client.py::_submit_committee_k`), deposits it, waits for the answer and settles. It signs with
`dendrad`'s `test` keyring, which keeps the key unencrypted on disk: use a key that holds only what you are
ready to expose that way. It reads the chain through `DENDRA_RPC_URL` and `DENDRA_REST_URL`, exported above: the
mainnet serves both behind one https front, at paths the client cannot derive from `DENDRA_NODE` alone.

```bash
export DENDRA_SIGN_KEY=mykey          # replace mykey with the name of your funded key
(cd services && python3 cli.py submit --help)
```

For the CLI, pass your prompt, the active work model in `MODEL`, your signing key as the client,
and the result of `signed_request_fee` as the fee. The same request through the reference client library is:

```bash
FEE=$(signed_request_fee) && (cd services &&
  python3 - "$MODEL" "$FEE" <<'PYTHON'
import os
import sys
from client import quick

result = quick("Capital of Australia? Answer in one word.", fee=int(sys.argv[2]), reward=1500,
               relay_url=os.environ["DENDRA_RELAY"], client=os.environ["DENDRA_SIGN_KEY"],
               model=sys.argv[1], timeout=240)
if "error" in result:
    sys.exit(result["error"])
print(result["answer"])
PYTHON
)
```

`DENDRA_SIGN_KEY` and `--client` name the same key on purpose: the relay attributes the request to the
address that signed it, and accepts it only when that address is the client the chain records for the job.

**By hand**, the order is the same:

1. Choose a job id (letters, digits and underscores, no `__`) and open the job with
   `JOB=job_$(date +%s) && FEE=$(signed_request_fee) && dendrad tx jobs open-job "$JOB" "$FEE" --model-id "$MODEL" --from mykey --keyring-backend test --chain-id "$DENDRA_CHAIN_ID" --node "$DENDRA_NODE" --gas auto --gas-adjustment 1.6 --gas-prices "$DENDRA_MIN_GAS_PRICES"`.
2. Read the committee: `dendrad query jobs assigned-committee "$JOB" --node "$DENDRA_NODE"`. Its `members`
   are the miner ids; the next two steps run once per member, with that id in `MID`.
3. Seal the prompt to the member's anchored encryption key (`/rest/dendra/jobs/v1/miner`, field `enc_pubkey`)
   and send it with `POST $DENDRA_RELAY/req/${JOB}__$MID`, with the signature headers that
   `services/modea/relay_signature.py::headers` builds. `X-Dendra-Miner` must be the member's id.
4. Read the sealed answers: `GET $DENDRA_RELAY/res/${JOB}__$MID`, open to anyone, since only you
   hold the key that decrypts them.
5. Settle the job from the same key.

**What the relay checks, in this order**, and the code it answers with when a check fails:

| Check | Refusal |
|---|---|
| the miner the key names is the miner the header names | `KEY_MISMATCH` |
| the signature verifies over this exact body | `INVALID_SIGNATURE`, `MALFORMED` |
| the signing address is the client the chain records for the job | `FOREIGN_CLIENT`, `UNKNOWN_JOB` |
| the relay has a request price | `PRICE_UNSET` |
| the job can be read on chain | `FEE_UNREADABLE`, `JOB_STATE_UNREADABLE` |
| the job's state is `open`: a job paid, settled, expired or refunded takes no request | `JOB_NOT_OPEN` |
| the job's `fee` is at least that price | `UNDERPAID` |
| `<mid>` is a member of the committee the chain assigned to the job | `UNASSIGNED_MINER`, `COMMITTEE_UNREADABLE` |
| the miner is attested, when the relay requires it | `NOT_ATTESTED` |
| the deposit was not seen before | `REPLAY`, `HEIGHT_REGRESSION` |

The checks before the last one record nothing: a deposit refused on one of them can be sent again
unchanged once the cause is gone. A relay that does not read signatures answers `401` with `why` starting
`off`. Every deposit key is write-once: a second, different request for the same `<job_id>__<mid>` is
refused `409`.

## 7. Reading external demand

When the mainnet proof feed is enabled, `GET /proof` carries `external_demand`. It counts paid or
settled jobs still in the mainnet listing at `read_at_height`. It excludes refunds, unwinds, clawbacks
and adjudications. The chain uses the same adjudication marker for refunds and releases.
`project_chat_jobs` and `project_workload_jobs` count the declared current and retired payers for each
service. `external_jobs` and `external_clients` count jobs and distinct addresses outside those
payer histories. `external_share_bps` divides those jobs by `settled_jobs_listed`. The share is null
for an empty listing. Missing payer coverage gives null counts with an explanation in
`unmeasured_reason`. If the job listing cannot be verified, `refresh.current` is false.

See also: [`deploy/README.md`](../deploy/README.md) to run a miner.
