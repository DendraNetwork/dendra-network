"""HTTP regressions for flat-rate ceilings and observed settlement status."""
import importlib.util
import json
import subprocess
from types import SimpleNamespace

import pytest

from test_gateway_contract import ANSWER, MESSAGES, ROOT, gateway, post  # noqa: F401


@pytest.fixture
def real_client(gateway, monkeypatch):
    spec = importlib.util.spec_from_file_location("round2_client", ROOT / "client.py")
    client = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(client)
    monkeypatch.setattr(gateway.gw, "dc", client)
    monkeypatch.setattr(client, "_submit_committee_k", lambda: 1)
    return client


@pytest.mark.parametrize("stream", [False, True])
@pytest.mark.parametrize("free", [False, True])
@pytest.mark.parametrize("requested", [None, 3, 10000])
def test_flat_ceiling_reaches_real_submission(gateway, real_client, monkeypatch, stream, free, requested):
    gw, client = gateway.gw, real_client
    gw.DYN_PRICING, gw.FREE_TIER = False, free
    cap = gw.OUT_ALLOW if free else gw.PAID_OUT_ALLOW
    effective = cap if requested is None else min(requested, cap)
    submissions, rewards, reservations = [], [], []

    def submit(prompt, fee, relay_url, **kwargs):
        submissions.append((prompt, fee, relay_url, kwargs))
        return {"jid": "job_contract", "committee": ["miner"], "keys": {}, "beacon": "beacon"}

    def settle(jid, reward, committee, **kwargs):
        rewards.append(reward)
        return {"settled": True}

    reserve = gw.quota_reserve

    def record_reservation(*args):
        reservations.append(args)
        return reserve(*args)

    monkeypatch.setattr(client, "submit_job", submit)
    monkeypatch.setattr(client, "job_results", lambda *a: {"miner": ANSWER})
    monkeypatch.setattr(client, "settle_when_ready", settle)
    monkeypatch.setattr(gw, "quota_reserve", record_reservation)
    options = {} if requested is None else {"max_tokens": requested}
    content, _, meta = post(gateway, stream, **options)
    assert content.encode() == ANSWER.encode()
    assert submissions[0][3]["max_out"] == effective
    assert submissions[0][1] == gw.FEE and rewards == [gw.REWARD]
    assert meta["served_as"]["output_ceiling"] == effective
    assert meta["max_tokens_clamped"] is (requested is not None and requested > cap)
    assert "max_tokens" not in meta["ignored_params"]
    if free:
        assert reservations == [(gw.client_key("127.0.0.1"), max(1, len(submissions[0][0]) // 4) + effective, False)]
        assert gw._QUOTA["open"] == {}
    else:
        assert reservations == []
    # GET /v1/models reads the chain's registry setting (test_model_accepted.py holds those cases); here the
    # registry is not enforced, so the gateway announces its alias and asks no node.
    monkeypatch.setattr(client, "jobs_params", lambda: {})
    status, models = gateway.request(path="/v1/models")
    assert status == 200 and models["data"][0]["max_output_tokens"] == cap


H = "A" * 64


@pytest.mark.parametrize("stream,blocked", [(False, False), (True, False), (False, True), (True, True)])
@pytest.mark.parametrize("backend", ["cli", "rest"])
@pytest.mark.parametrize("case,want,record", [
    ("confirmed", True, None),
    ("timeout", True, {"job": {"job_id": "job_contract", "state": "open+paid+optimistic"}}),
    ("timeout", True, {"job": {"jobId": "job_contract", "state": "open+settled"}}),
    ("timeout", False, {"job": {"job_id": "job_contract", "state": "open"}}),
    ("timeout", False, {"job": {"job_id": "job_contract", "state": "open+finalized"}}),
    ("timeout", None, None),
    ("timeout", None, {}),
    ("timeout", None, {"job": {"job_id": "another_job", "state": "open"}}),
    ("timeout", None, {"job": {"job_id": "job_contract"}}),
    ("timeout", None, {"job": {"job_id": "job_contract", "state": False}}),
    ("timeout", None, {"job": {"job_id": "job_contract", "state": ""}}),
    ("included-refusal", False, {"job": {"job_id": "job_contract", "state": "open"}}),
    ("broadcast-refusal", True, {"job": {"job_id": "job_contract", "state": "open+paid"}}),
    ("unreadable-broadcast", None, None),
    ("broadcast-exception", None, None),
])
def test_observed_settlement_reaches_http(gateway, real_client, monkeypatch, stream, blocked,
                                        backend, case, want, record):
    gw, client = gateway.gw, real_client
    tx_queries, job_queries, statuses = [], [], []
    monkeypatch.setenv("DENDRA_CHAIN_READ", backend)
    monkeypatch.setattr(client.time, "sleep", lambda _: None)
    monkeypatch.setattr(client, "_warn_settle_failure", lambda *a: None)

    def tx_from(*args, **kwargs):
        if case == "broadcast-exception":
            raise subprocess.TimeoutExpired("transaction", 1)
        if case == "unreadable-broadcast":
            return "unreadable broadcast"
        return json.dumps({"txhash": H, **({"code": 1105} if case == "broadcast-refusal" else {})})

    def run(command, **kwargs):
        tx_queries.append(command)
        assert command[:4] == ["dendrad", "query", "tx", H]
        assert command[command.index("--output") + 1] == "json"
        if case in ("confirmed", "included-refusal"):
            return json.dumps({"txhash": H, "height": "9",
                               **({"code": 1105} if case == "included-refusal" else {})})
        return "transaction not found"

    def cli_read(command, **kwargs):
        job_queries.append(command)
        assert command[:5] == ["dendrad", "query", "jobs", "get-job", "job_contract"]
        assert command[command.index("--output") + 1] == "json"
        return subprocess.CompletedProcess(command, 1 if record is None else 0,
                                           "unreadable" if record is None else json.dumps(record), "")

    def rest_read(path, timeout=20):
        job_queries.append(path)
        assert path == "/dendra/jobs/v1/job/job_contract"
        return record

    def quick(*args, **kwargs):
        settlement = client.settle("job_contract", 7)
        statuses.append(settlement)
        return {**gateway.result, "settle": settlement}

    monkeypatch.setattr(client, "tx_from", tx_from)
    monkeypatch.setattr(client, "run", run)
    monkeypatch.setattr(client.subprocess, "run", cli_read)
    monkeypatch.setattr(client, "rest_json", rest_read)
    monkeypatch.setattr(client, "quick_metered", quick)
    if blocked:
        gw.cf = SimpleNamespace(screen=lambda _: SimpleNamespace(blocked=False),
                                screen_output=lambda _: SimpleNamespace(blocked=True),
                                log_refusal=lambda *a: None)
        status, body = gateway.request({"messages": MESSAGES, "stream": stream})
        assert status == 403 and "choices" not in body and ANSWER not in json.dumps(body)
        meta = body["dendra"]
        assert meta["payment"]["settled"] is want
        assert meta["payment"]["refund_issued"] is False and meta["quota"] == "charged"
        assert "unpaid" in meta["notice"] if want is False else "unconfirmed" in meta["notice"]
    else:
        content, _, meta = post(gateway, stream)
        assert content.encode() == ANSWER.encode()
        assert meta["settled"] is want
    assert statuses[0]["settled"] is want
    assert len(job_queries) == (0 if case == "confirmed" else 1)
    assert len(tx_queries) == (24 if case == "timeout" else
                               1 if case in ("confirmed", "included-refusal") else 0)
    assert gw._QUOTA["glob"] == 9
