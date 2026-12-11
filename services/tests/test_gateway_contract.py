"""Exercise the chat contract through the shipped HTTP handler on loopback."""
import http.client
import importlib.util
import json
import os
import subprocess
import threading
from pathlib import Path
from types import SimpleNamespace

import pytest

from checkout import repo_root

ROOT = Path(os.environ.get("DENDRA_MODEA_DIR") or Path(__file__).resolve().parents[1])
REPO = repo_root()
ANSWER = "A complete sentence. More text that ends mid-word\n  caf\u00e9\t\n"
MESSAGES = [{"role": "user", "content": "hello"}]


@pytest.fixture
def gateway(monkeypatch, tmp_path):
    monkeypatch.setenv("DENDRA_GW_HOST", "127.0.0.1")
    spec = importlib.util.spec_from_file_location("contract_gateway", ROOT / "gateway.py")
    gw = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(gw)
    for name, value in {"API_KEY": "", "MAX_BODY": 262144, "MAX_MESSAGES": 64,
                        "MAX_PROMPT_CHARS": 48000, "FREE_TIER": True, "DYN_PRICING": True,
                        "OUT_ALLOW": 32, "PAID_OUT_ALLOW": 96, "EXPOSE_META": True,
                        "FREE_TOK_DAY": 10000, "FREE_TOK_IP": 10000,
                        "QUOTA_FILE": str(tmp_path / "quota.json"), "cf": None}.items():
        monkeypatch.setattr(gw, name, value)
    gw._QUOTA = {"day": gw.datetime.date.today().isoformat(), "glob": 0, "ip": {}, "open": {}}
    calls = []
    result = {"jid": "job_contract", "answer": ANSWER, "in_tok": 4, "out_tok": 5,
              "truncated": False, "committee": ["miner"], "settle": {"settled": True},
              "fee_actual": 590, "fee_escrow": 860}

    def quick(*args, **kwargs):
        calls.append((args, kwargs))
        return dict(result)

    monkeypatch.setattr(gw.dc, "quick_metered", quick)
    monkeypatch.setattr(gw.dc, "quick", quick)
    # GET /v1/models reads the chain's registry setting (test_model_accepted.py holds those cases); here the
    # registry is not enforced, so the gateway announces its alias and reads no model.
    monkeypatch.setattr(gw.dc, "jobs_params", lambda: {})
    server = gw.ThreadingHTTPServer(("127.0.0.1", 0), gw.Handler)
    thread = threading.Thread(target=lambda: server.serve_forever(poll_interval=0.01))
    thread.start()

    def request(payload=None, path="/v1/chat/completions"):
        conn = http.client.HTTPConnection("127.0.0.1", server.server_port, timeout=5)
        try:
            conn.request("GET" if payload is None else "POST", path,
                         body=None if payload is None else json.dumps(payload).encode(),
                         headers={"Content-Type": "application/json"})
            response = conn.getresponse()
            raw = response.read().decode()
            if response.getheader("Content-Type") == "text/event-stream":
                body = [json.loads(line[6:]) for line in raw.splitlines()
                        if line.startswith("data: ") and line != "data: [DONE]"]
            else:
                body = json.loads(raw)
            return response.status, body
        finally:
            conn.close()

    yield SimpleNamespace(gw=gw, calls=calls, result=result, request=request, tmp=tmp_path)
    server.shutdown()
    server.server_close()
    thread.join(timeout=5)
    assert not thread.is_alive()


def post(gateway, stream=False, **kwargs):
    status, body = gateway.request({"messages": MESSAGES, "stream": stream, **kwargs})
    assert status == 200, body
    if stream:
        content = "".join(c["delta"].get("content", "") for b in body for c in b["choices"])
        finishes = [c["finish_reason"] for b in body for c in b["choices"] if c["finish_reason"]]
        return content, finishes[0], body[-1].get("dendra", {})
    return (body["choices"][0]["message"]["content"],
            body["choices"][0]["finish_reason"], body.get("dendra", {}))


@pytest.mark.parametrize("stream", [False, True])
@pytest.mark.parametrize("truncated", [False, True])
def test_finish_reason_uses_cut_flag(gateway, stream, truncated):
    gateway.result["truncated"] = truncated
    _, finish, _ = post(gateway, stream)
    assert finish == ("length" if truncated else "stop")


@pytest.mark.parametrize("stream", [False, True])
def test_cut_content_is_exact_and_notice_is_metadata(gateway, stream):
    gateway.result["truncated"] = True
    content, _, meta = post(gateway, stream)
    assert content.encode("utf-8") == ANSWER.encode("utf-8")
    assert meta["truncated"] is True
    assert "limit" in meta["notice"]


@pytest.mark.parametrize("answer", [ANSWER, "one", " x  y\n\n", "\t\n", "\U0001f332" * 25])
def test_replayed_deltas_equal_plain_bytes(gateway, answer):
    gateway.result["answer"] = answer
    plain, _, _ = post(gateway)
    replayed, _, _ = post(gateway, True)
    assert plain.encode() == answer.encode() == replayed.encode()


@pytest.mark.parametrize("free", [False, True])
@pytest.mark.parametrize("requested", [3, 10000])
def test_max_tokens_controls_reservation_and_miner_allowance(gateway, free, requested):
    gw = gateway.gw
    gw.FREE_TIER = free
    cap = gw.OUT_ALLOW if free else gw.PAID_OUT_ALLOW
    effective = min(requested, cap)
    _, _, meta = post(gateway, max_tokens=requested)
    assert gateway.calls[0][0][3] == effective
    assert meta["max_tokens_clamped"] is (requested > cap)
    assert meta["served_as"]["output_ceiling"] == effective
    if free:
        assert gw._QUOTA["glob"] == min(9, max(1, len(gw.messages_to_prompt(MESSAGES)) // 4) + effective)


@pytest.mark.parametrize("value", [0, -1, True, 2.5, "3", None])
def test_invalid_max_tokens_opens_no_job(gateway, value):
    status, body = gateway.request({"messages": MESSAGES, "max_tokens": value})
    assert status == 400 and "max_tokens" in body["error"]
    assert gateway.calls == []


@pytest.mark.parametrize("field", ["tools", "tool_choice", "response_format"])
@pytest.mark.parametrize("stream", [False, True])
def test_unsupported_parameters_are_refused_before_job(gateway, field, stream):
    status, body = gateway.request({"messages": MESSAGES, "stream": stream, field: None})
    assert status == 400 and field in body["error"]
    assert gateway.calls == [] and gateway.gw._QUOTA["glob"] == 0


@pytest.mark.parametrize("stream", [False, True])
def test_unknown_parameters_are_listed(gateway, stream):
    _, _, meta = post(gateway, stream, model="other-alias", temperature=0.1, seed=4, extra_flag=True)
    assert meta["ignored_params"] == ["extra_flag", "model", "seed", "temperature"]


@pytest.mark.parametrize("free", [False, True])
@pytest.mark.parametrize("dynamic", [False, True])
def test_models_publish_only_known_limits(gateway, free, dynamic):
    gw = gateway.gw
    gw.FREE_TIER, gw.DYN_PRICING = free, dynamic
    gw.MAX_PROMPT_CHARS, gw.MAX_MESSAGES = 321, 7
    status, body = gateway.request(path="/v1/models")
    assert status == 200
    model = body["data"][0]
    assert model["id"] == gw.MODEL_ID
    assert model["context_tokens"] is None
    assert model["max_prompt_chars"] == 321 and model["max_messages"] == 7
    assert model["max_output_tokens"] == (32 if free else 96)


@pytest.mark.parametrize("stream", [False, True])
@pytest.mark.parametrize("expose", [False, True])
def test_served_as_survives_hidden_proof_metadata(gateway, stream, expose):
    gateway.gw.EXPOSE_META = expose
    _, _, meta = post(gateway, stream, max_tokens=6, temperature=1)
    assert meta["served_as"] == {"output_ceiling": 6, "truncated": False,
                                 "ignored_params": ["temperature"],
                                 "stream": "replayed" if stream else "none"}
    assert ("job_id" in meta) is expose


@pytest.mark.parametrize("stream", [False, True])
@pytest.mark.parametrize("free", [False, True])
@pytest.mark.parametrize("settled", [True, False, None])
def test_output_refusal_reports_payment_and_quota(gateway, stream, free, settled):
    gw = gateway.gw
    gw.FREE_TIER = free
    gateway.result["settle"] = {"settled": settled}
    gw.cf = SimpleNamespace(screen=lambda _: SimpleNamespace(blocked=False),
                            screen_output=lambda _: SimpleNamespace(blocked=True),
                            log_refusal=lambda *a: None)
    status, body = gateway.request({"messages": MESSAGES, "stream": stream})
    assert status == 403 and body["code"] == "illegal_content"
    assert "choices" not in body and ANSWER not in json.dumps(body)
    meta = body["dendra"]
    assert meta["payment"] == {"settled": settled, "refund_issued": False,
                               "payer": "subsidy" if free else "gateway_account"}
    assert meta["quota"] == ("charged" if free else "not_applicable")
    assert "refund" in meta["notice"]
    if settled is not True:
        assert "unconfirmed" in meta["notice"]
    assert gw._QUOTA["glob"] == (9 if free else 0)


@pytest.mark.parametrize("dynamic", [False, True])
def test_pre_escrow_failure_releases_saved_reservation(gateway, monkeypatch, dynamic):
    gw = gateway.gw
    gw.DYN_PRICING = dynamic
    # Restore the real entry point: failure occurs in the shipped pre-submission read.
    original = importlib.util.spec_from_file_location("contract_client", ROOT / "client.py")
    client = importlib.util.module_from_spec(original)
    original.loader.exec_module(client)
    monkeypatch.setattr(gw, "dc", client)
    submitted = []

    def unread():
        raise ValueError("params unread")

    monkeypatch.setattr(client, "_submit_committee_k", unread)
    monkeypatch.setattr(client, "tx_from", lambda *a, **k: submitted.append(a))
    status, _ = gateway.request({"messages": MESSAGES})
    assert status == 502 and submitted == []
    assert gw._QUOTA["glob"] == 0 and gw._QUOTA["open"] == {}
    assert json.loads((gateway.tmp / "quota.json").read_text())["glob"] == 0


@pytest.mark.parametrize("dynamic", [False, True])
def test_local_job_id_refusal_releases_reservation(gateway, monkeypatch, dynamic):
    gw = gateway.gw
    gw.DYN_PRICING = dynamic
    spec = importlib.util.spec_from_file_location("contract_client", ROOT / "client.py")
    client = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(client)
    monkeypatch.setattr(gw, "dc", client)
    monkeypatch.setattr(client, "_submit_committee_k", lambda: 1)
    submit = client.submit_job
    submitted = []
    monkeypatch.setattr(client, "submit_job", lambda *a, **k: submit(*a, **k, jid="bad__id"))
    monkeypatch.setattr(client, "tx_from", lambda *a, **k: submitted.append(a))
    status, _ = gateway.request({"messages": MESSAGES})
    assert status == 502 and submitted == []
    assert gw._QUOTA["glob"] == 0 and gw._QUOTA["open"] == {}
    assert json.loads((gateway.tmp / "quota.json").read_text())["glob"] == 0


@pytest.mark.parametrize("dynamic", [False, True])
@pytest.mark.parametrize("stage", ["chain-id", "missing-binary", "unknown-after-attempt"])
def test_transaction_preparation_evidence_controls_quota(gateway, monkeypatch, dynamic, stage):
    gw = gateway.gw
    gw.DYN_PRICING = dynamic
    spec = importlib.util.spec_from_file_location("contract_client", ROOT / "client.py")
    client = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(client)
    monkeypatch.setattr(gw, "dc", client)
    monkeypatch.setattr(client, "_submit_committee_k", lambda: 1)
    # The registry setting is read before the escrow (its own bench: test_open_job_model_id.py); here the
    # transaction is the thing under test, so the params read answers "not enforced" and runs no command.
    monkeypatch.setattr(client, "jobs_params", lambda: {})
    monkeypatch.setattr(client._cid, "chain_id", lambda *a: "bench-chain")
    monkeypatch.setenv("DENDRA_MIN_GAS_PRICES", "0.0025udndr")   # a chain other than dendra-testnet needs a price
    commands = []

    def unread(*a):
        raise ValueError("chain id unread")

    def run(*a, **k):
        commands.append(a)
        if stage == "missing-binary":
            raise FileNotFoundError("transaction executable unavailable")
        raise subprocess.TimeoutExpired("transaction", 1)

    if stage == "chain-id":
        monkeypatch.setattr(client._cid, "chain_id", unread)
    monkeypatch.setattr(client, "run", run)
    status, _ = gateway.request({"messages": MESSAGES})
    assert status == 502
    assert bool(commands) is (stage != "chain-id")
    est = max(1, len(gw.messages_to_prompt(MESSAGES)) // 4) + gw.OUT_ALLOW
    expected = est if stage == "unknown-after-attempt" else 0
    assert gw._QUOTA["glob"] == expected
    assert gw._QUOTA["open"] == ({gw.client_key("127.0.0.1"): est} if expected and not dynamic else {})
    assert json.loads((gateway.tmp / "quota.json").read_text())["glob"] == expected


@pytest.mark.parametrize("dynamic", [False, True])
@pytest.mark.parametrize("outcome", [None, {"error": "params unread"}, RuntimeError("params unread")])
def test_unknown_failure_keeps_reservation(gateway, monkeypatch, dynamic, outcome):
    gw = gateway.gw
    gw.DYN_PRICING = dynamic

    def unknown(*a, **k):
        if isinstance(outcome, Exception):
            raise outcome
        return outcome

    monkeypatch.setattr(gw.dc, "quick", unknown)
    monkeypatch.setattr(gw.dc, "quick_metered", unknown)
    status, _ = gateway.request({"messages": MESSAGES})
    assert status == 502
    est = max(1, len(gw.messages_to_prompt(MESSAGES)) // 4) + gw.OUT_ALLOW
    assert gw._QUOTA["glob"] == est
    assert gw._QUOTA["open"] == ({} if dynamic else {gw.client_key("127.0.0.1"): est})


@pytest.mark.parametrize("sent, expected", [({"model": "m1"}, "m1"), ({"model": 7}, None),
                                            ({"model": None}, None), ({}, None)])
def test_the_requested_model_reaches_the_client_engine(gateway, sent, expected):
    post(gateway, **sent)
    assert gateway.calls[-1][1]["model"] == expected


def test_a_refused_model_is_answered_400_and_hands_the_quota_back(gateway, monkeypatch):
    gw = gateway.gw

    def refuse(*args, **kwargs):
        raise gw.dc.ModelRefusedError("the model registry is enforced on this chain: name a registered model id")
    monkeypatch.setattr(gw.dc, "quick_metered", refuse)
    status, body = gateway.request({"messages": MESSAGES, "model": "dendra-network"})
    assert status == 400
    assert body["error"]["code"] == "model_not_accepted" and body["error"]["type"] == "invalid_request_error"
    assert "name a registered model id" in body["error"]["message"]
    assert gw._QUOTA["glob"] == 0


def test_api_documentation_matches_served_contract(gateway):
    _, _, meta = post(gateway, True, max_tokens=100, temperature=0.5)
    docs = REPO / "docs"
    guides = [*docs.glob("QUICKSTART-*.md"), *docs.glob("*-QUICKSTART.md")]
    assert len(guides) == 1
    doc = guides[0].read_text(encoding="utf-8")
    for field in ("served_as", "output_ceiling", "ignored_params", "max_tokens_clamped",
                  "context_tokens", "max_output_tokens", "refund_issued"):
        assert f"`{field}`" in doc
    assert meta["served_as"]["stream"] == "replayed" and meta["max_tokens_clamped"] is True
