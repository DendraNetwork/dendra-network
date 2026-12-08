#!/usr/bin/env python3
"""A first request to the Dendra network, with the Python standard library only.

    python3 examples/first_request.py "Capital of Australia? Answer in one word."

The gateway serves the chat-completions API (/v1/chat/completions), opens the job on chain and pays
its fee from its own account. It takes a key, set in DENDRA_API_KEY and sent as
"Authorization: Bearer <key>": a trial token of the free tier (the exchange that earns one, with a
complete client in Python, is in https://docs.dendranetwork.com/#api), or the key of a gateway you run
yourself. DENDRA_GATEWAY_URL points the script at another gateway, for example
http://127.0.0.1:8651/v1 for a stack you run yourself.
The mainnet takes registered model ids only: the script asks the model DENDRA_MODEL names, else the
first one the gateway lists that it does not mark as outside the free tier.
The script prints the answer, the `dendra` object, and the commands that read the job back.
"""
import json
import os
import sys
import urllib.error
import urllib.request

BASE = os.environ.get("DENDRA_GATEWAY_URL", "https://api.dendranetwork.com/v1").rstrip("/")
API_KEY = os.environ.get("DENDRA_API_KEY", "")
# The gateway replies once the miner has answered (up to DENDRA_TIMEOUT) and its commit is on chain (up
# to commit_wait), plus two transactions. A shorter timeout fails here only; the job goes on.
TIMEOUT_S = 600


def auth():
    return {"Authorization": "Bearer " + API_KEY} if API_KEY else {}


def choose_model():
    """(model id, None), or (None, why there is none). A gateway on a chain that enforces its model
    registry, as the mainnet does, refuses any other name (400 model_not_accepted)."""
    named = os.environ.get("DENDRA_MODEL", "")
    if named:
        return named, None
    url = BASE + "/models"
    try:
        with urllib.request.urlopen(urllib.request.Request(url, headers=auth()), timeout=30) as r:
            listed = json.loads(r.read())["data"]
        for entry in listed:
            if entry.get("free") is not False:
                return entry["id"], None
    except Exception as e:  # no answer, a refusal, or a body that is not the list
        return None, "the models could not be read at %s: %s (or set DENDRA_MODEL)" % (url, e)
    return None, "%s lists no model to ask: set DENDRA_MODEL" % url


def ask(model, prompt):
    """POST one chat request. Returns (status, parsed body); a body that is not JSON comes back as None."""
    body = json.dumps({"model": model,
                       "messages": [{"role": "user", "content": prompt}]}).encode("utf-8")
    headers = {"Content-Type": "application/json", **auth()}
    req = urllib.request.Request(BASE + "/chat/completions", data=body, method="POST", headers=headers)
    try:
        with urllib.request.urlopen(req, timeout=TIMEOUT_S) as r:
            status, raw = r.status, r.read()
    except urllib.error.HTTPError as e:
        status, raw = e.code, e.read()
    try:
        return status, json.loads(raw)
    except ValueError:
        return status, None


def main():
    prompt = " ".join(sys.argv[1:]) or "Capital of Australia? Answer in one word."
    model, why = choose_model()
    if model is None:
        print(why, file=sys.stderr)
        return 1
    try:
        status, resp = ask(model, prompt)
    except Exception as e:  # timeout, DNS, refused connection: no HTTP status at all
        print("no answer from %s: %s" % (BASE, e), file=sys.stderr)
        return 1
    if status != 200 or not isinstance(resp, dict):
        err = resp.get("error") if isinstance(resp, dict) else None
        # A failed job carries an error object with a "code": quota_exhausted (429), upstream_error or
        # no_result (502), quota_unavailable (503), no_committee_response (504). The free tier adds
        # trial_token_required (401), free_budget_empty and free_busy (503). For a content-filter 403,
        # read "illegal_content" in error.code on the free tier or in top-level code when self-hosted.
        if isinstance(err, dict):
            code = err.get("code", "")
        else:
            code = resp.get("code", "") if isinstance(resp, dict) else ""
        print("HTTP %d, code %r" % (status, code), file=sys.stderr)
        print(json.dumps(resp, indent=2), file=sys.stderr)
        return 1

    choices = resp.get("choices", [])
    answer = choices[0].get("message", {}).get("content", "") if choices else ""
    print("answer:", answer)
    print("usage: ", json.dumps(resp.get("usage", {})))

    meta = resp.get("dendra")
    if not isinstance(meta, dict):
        # The gateway leaves the object out when its operator turned it off (DENDRA_EXPOSE_META=0).
        print("no dendra object in this answer: the job cannot be looked up from it")
        return 0
    print("dendra:", json.dumps(meta, indent=2))

    job_id = meta.get("job_id", "")
    miner_id = meta.get("miner_id") or ""
    rest = os.environ.get("DENDRA_REST_URL", "https://api.dendranetwork.com/rest").rstrip("/") + "/dendra/jobs/v1"
    print()
    print("Read the job back from the chain:")
    print("  python3 examples/read_job.py " + job_id)
    print("  curl -s " + rest + "/job/" + job_id)
    if miner_id:
        print("  curl -s " + rest + "/commit/" + job_id + "__" + miner_id)
    print("  curl -s " + rest + "/audit_committee/" + job_id)
    return 0


if __name__ == "__main__":
    sys.exit(main())
