#!/usr/bin/env bash
# A first request to the Dendra network.
#
#   bash examples/first_request.sh
#
# The gateway serves the chat-completions API (/v1/chat/completions). It opens the job on chain and
# pays its fee from its own account. It takes a key, set in DENDRA_API_KEY and sent as
# "Authorization: Bearer <key>": a trial token of the free tier (the exchange that earns one is in
# https://docs.dendranetwork.com/#api), or the key of a gateway you run yourself. DENDRA_GATEWAY_URL
# points the script at another gateway, for example http://127.0.0.1:8651/v1 for a stack you run
# yourself. The mainnet takes registered model ids only: set DENDRA_MODEL to one the gateway lists
# (without it, the script prints the list and stops). To ask something else, edit the "content" value
# in BODY.
set -euo pipefail

BASE="${DENDRA_GATEWAY_URL:-https://api.dendranetwork.com/v1}"
AUTH=()
if [ -n "${DENDRA_API_KEY:-}" ]; then
  AUTH=(-H "Authorization: Bearer $DENDRA_API_KEY")
fi

MODEL="${DENDRA_MODEL:-}"
if [ -z "$MODEL" ]; then
  echo "Set DENDRA_MODEL to one of the model ids listed at $BASE/models:" >&2
  curl -sS --max-time 30 ${AUTH[@]+"${AUTH[@]}"} "$BASE/models" >&2 || true
  echo >&2
  exit 2
fi
# The id goes into the JSON body as it is: only the characters a model id may hold.
case "$MODEL" in
  *[!A-Za-z0-9._:/-]*) echo "DENDRA_MODEL is not a model id" >&2; exit 2 ;;
esac
BODY='{"model":"'"$MODEL"'","messages":[{"role":"user","content":"Capital of Australia? Answer in one word."}]}'

OUT="$(mktemp)"
trap 'rm -f "$OUT"' EXIT

# The gateway answers once the miner has answered and the job is settled: up to DENDRA_TIMEOUT for the
# answer, then up to commit_wait for the miner's commit, plus two transactions. A shorter client timeout
# fails on the client side only, and the job goes on.
if ! CODE="$(curl -sS --max-time 600 -o "$OUT" -w '%{http_code}' -H 'Content-Type: application/json' ${AUTH[@]+"${AUTH[@]}"} -d "$BODY" "$BASE/chat/completions")"; then
  echo "no answer from $BASE within 600 s, or the connection failed" >&2
  exit 1
fi

echo "HTTP $CODE"
cat "$OUT"
echo

# 200 carries choices[0].message.content and the "dendra" object (job_id, miner_id, verify, ...).
# A failed job (429, 502, 503, 504) carries an "error" object whose "code" names the cause: quota_exhausted,
# upstream_error or no_result, quota_unavailable, no_committee_response. The free tier adds
# trial_token_required (401), free_budget_empty and free_busy (503). For a content-filter 403,
# read "illegal_content" in error.code on the free tier or in top-level code when self-hosted.
[ "$CODE" = "200" ]
