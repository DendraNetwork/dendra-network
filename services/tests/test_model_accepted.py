"""Bench of the work models in force (`query modelregistry current-models`, field `work`).

Under an enforced registry, a model the chain would refuse (not registered, revoked, not active now, a judge or
an embedder) is refused by the client and the gateway before any escrow: HTTP 400 model_not_accepted, the quota
handed back, no transaction. GET /v1/models announces those models. The Go gateway holds the same cases
(chain/cmd/dendra-gateway/model_accepted_test.go), and the same message literals.
"""
import importlib.util
import json
import os
import sys

import pytest

sys.path.insert(0, os.path.dirname(os.path.dirname(os.path.abspath(__file__))))

import client as dc  # noqa: E402
from test_gateway_contract import MESSAGES, ROOT, gateway  # noqa: E402,F401

ENFORCED = {"enforce_model_registry": True}


def work_doc(*ids):
    """A current-models answer with these work models, and a judge and an embedder in force."""
    return {"height": "100",
            "work": [{"model": {"id": i, "kind": "MODEL_KIND_TEXT"}, "total_size_bytes": "1"} for i in ids],
            "judge": {"model": {"id": "judge-1", "kind": "MODEL_KIND_JUDGE"}},
            "embedder": {"model": {"id": "embed-1", "kind": "MODEL_KIND_EMBEDDING"}}}


@pytest.fixture(autouse=True)
def _fresh_cache():
    dc.reset_chain_read_state()
    yield
    dc.reset_chain_read_state()


def chain(monkeypatch, models, params=ENFORCED):
    """The client with `params` and the `current-models` answer `models` (None: unreadable); returns the list of
    reads of current-models and the list of `tx_from` calls."""
    reads, txs = [], []
    monkeypatch.setattr(dc, "jobs_params", lambda: params)
    monkeypatch.setattr(dc, "_current_models_doc", lambda t=60: reads.append(1) or models)
    monkeypatch.setattr(dc, "tx_from", lambda *a, **k: txs.append((a, k)) or "")
    monkeypatch.setattr(dc, "wait_tx_reason", lambda o, timeout=24: (True, ""))
    monkeypatch.setattr(dc, "_submit_committee_k", lambda: 1)
    return reads, txs


def submit(model):
    return dc.submit_job("Explain tides.", 500, "http://relay", client="gen", k=1, jid="job1", model=model)


class _Stop(Exception):
    pass


def stop_after_escrow(monkeypatch):
    monkeypatch.setattr(dc, "assigned_committee", lambda *a, **k: (_ for _ in ()).throw(_Stop()))


@pytest.mark.parametrize("model", ["model-z", "text-c", "judge-1", "embed-1", "text-a2", "TEXT-A"])
def test_a_model_outside_the_work_models_is_refused_before_any_escrow(monkeypatch, model):
    _, txs = chain(monkeypatch, work_doc("text-a", "text-b"))   # judge-1 and embed-1 are in force, not work models
    with pytest.raises(dc.ModelRefusedError) as refused:
        submit(model)
    assert isinstance(refused.value, dc.BeforeEscrowError)      # the free tier hands its quota back on this type
    for want in (f'"{model}"', "not accepted", "accepted: text-a, text-b"):
        assert want in str(refused.value)
    assert txs == []


def test_a_work_model_of_the_list_is_passed(monkeypatch):
    _, txs = chain(monkeypatch, work_doc("text-a", "text-b"))
    stop_after_escrow(monkeypatch)
    for model in ("text-a", "text-b"):
        with pytest.raises(_Stop):
            submit(model)
    assert [tuple(k["flags"]) for _, k in txs] == [("--model-id", "text-a"), ("--model-id", "text-b")]


@pytest.mark.parametrize("models", [{"height": "100"}, {"height": 100, "work": []}, {"height": "100", "work": None},
                                    work_doc()])
def test_an_answer_without_work_is_an_empty_list_and_every_model_is_refused(monkeypatch, models):
    _, txs = chain(monkeypatch, models)
    with pytest.raises(dc.ModelRefusedError) as refused:
        submit("m")
    assert "the chain lists no such model now" in str(refused.value)
    assert txs == []


# An answer without a height of 1 or more is no reading of a live chain (G1 of the second review): `{}` read as
# "no model" would blame the caller.
@pytest.mark.parametrize("models", [
    None, [], "work", 7, {}, {"work": []}, {"height": "0", "work": []}, {"height": "-1", "work": []},
    {"height": "x", "work": []}, {"height": True, "work": []}, {"height": 1.5, "work": []},
    {"height": "100", "work": {}}, {"height": "100", "work": "a"}, {"height": "100", "work": [1]},
    {"height": "100", "work": [{}]}, {"height": "100", "work": [{"model": None}]},
    {"height": "100", "work": [{"model": {}}]}, {"height": "100", "work": [{"model": {"id": 7}}]},
    {"height": "100", "work": [{"model": {"id": ""}}]}, {"height": "100", "work": [{"model": {"id": "m"}}, {"model": {}}]}])
def test_an_unreadable_list_is_an_error_before_escrow_never_an_empty_one(monkeypatch, models):
    _, txs = chain(monkeypatch, models)
    with pytest.raises(dc.BeforeEscrowError) as refused:
        submit("m")
    assert not isinstance(refused.value, dc.ModelRefusedError)   # the caller's model is not at fault
    assert txs == []


def test_the_alias_refusal_names_the_models_when_readable_and_still_refuses_when_not(monkeypatch):
    chain(monkeypatch, work_doc("text-a", "text-b"))
    for model in ("", dc.GATEWAY_MODEL_ALIAS, None):
        with pytest.raises(dc.ModelRefusedError) as refused:
            submit(model)
        assert str(refused.value) == dc.NEED_MODEL_MESSAGE + "; accepted: text-a, text-b"
    dc.reset_chain_read_state()
    chain(monkeypatch, None)
    with pytest.raises(dc.ModelRefusedError) as refused:
        submit(dc.GATEWAY_MODEL_ALIAS)
    assert str(refused.value) == dc.NEED_MODEL_MESSAGE


def test_the_message_names_at_most_twenty_models(monkeypatch):
    ids = [f"model-{i:02d}" for i in range(25)]
    chain(monkeypatch, work_doc(*ids))
    with pytest.raises(dc.ModelRefusedError) as refused:
        submit("other")
    msg = str(refused.value)
    assert "accepted (20 of 25): model-00, " in msg and "model-19" in msg and "model-20" not in msg
    dc.reset_chain_read_state()
    chain(monkeypatch, work_doc(*ids[:20]))
    with pytest.raises(dc.ModelRefusedError) as refused:
        submit("other")
    assert "; accepted: model-00, " in str(refused.value) and " of " not in str(refused.value)


def test_the_list_is_kept_sixty_seconds_and_a_failed_read_is_never_kept(monkeypatch):
    models = [work_doc("text-a")]
    reads, _ = chain(monkeypatch, None)
    monkeypatch.setattr(dc, "_current_models_doc", lambda t=60: reads.append(1) or models[0])
    assert dc.work_models() == ["text-a"]
    models[0] = work_doc("text-b")                  # the chain moves on; the client still holds the answer
    assert dc.work_models() == ["text-a"] and len(reads) == 1
    dc._WORK["at"] -= dc.PARAMS_TTL_S + 1
    assert dc.work_models() == ["text-b"] and len(reads) == 2
    # A failed read leaves nothing behind: the next call asks the node again.
    dc.reset_chain_read_state()
    models[0] = None
    assert dc.work_models() is None
    models[0] = work_doc("text-a")
    assert dc.work_models() == ["text-a"]


def test_not_enforced_reads_no_models_and_passes_no_flag(monkeypatch):
    reads, txs = chain(monkeypatch, None, params={})
    stop_after_escrow(monkeypatch)
    with pytest.raises(_Stop):
        submit("model-z")
    assert reads == [] and tuple(txs[0][1].get("flags", ())) == ()


def test_the_rest_route_and_the_cli_command_of_the_list(monkeypatch):
    targets = []
    monkeypatch.setattr(dc, "_use_rest", lambda: True)
    monkeypatch.setattr(dc, "rest_json", lambda target, t=20: targets.append(target) or work_doc("text-a"))
    assert dc.work_models() == ["text-a"]
    assert targets == ["/dendra/modelregistry/v1/current_models"]
    dc.reset_chain_read_state()
    monkeypatch.setattr(dc, "rest_json", lambda target, t=20: None)    # a route the node does not serve
    assert dc.work_models() is None
    dc.reset_chain_read_state()
    monkeypatch.setattr(dc, "_use_rest", lambda: False)
    monkeypatch.setattr(dc, "_node", lambda: ["--node", "tcp://n:26657"])
    seen = []

    def run(cmd, **kw):
        seen.append(list(cmd))
        return type("R", (), {"returncode": 0, "stdout": json.dumps(work_doc("text-a")), "stderr": ""})()
    monkeypatch.setattr(dc.subprocess, "run", run)
    assert dc.work_models() == ["text-a"]
    assert seen == [["dendrad", "query", "modelregistry", "current-models", "--output", "json",
                     "--node", "tcp://n:26657", "--", "0"]]
    dc.reset_chain_read_state()
    monkeypatch.setattr(dc.subprocess, "run", lambda cmd, **kw: type(
        "R", (), {"returncode": 1, "stdout": json.dumps(work_doc("text-a")), "stderr": "boom"})())
    assert dc.work_models() is None


# The messages are the same text in the Go gateway: model_accepted_test.go holds these literals too.
def test_the_messages_are_the_ones_the_go_gateway_writes(monkeypatch):
    chain(monkeypatch, work_doc("text-a", "text-b"))
    with pytest.raises(dc.ModelRefusedError) as refused:
        submit("model-z")
    assert str(refused.value) == ('the model "model-z" is not accepted on this chain: only a registered text or '
                                  "image model that is active now can be named; accepted: text-a, text-b")
    with pytest.raises(dc.ModelRefusedError) as refused:
        submit(dc.GATEWAY_MODEL_ALIAS)
    assert str(refused.value) == ("the model registry is enforced on this chain: name a registered model id "
                                  "(read them with `dendrad query modelregistry current-models`); "
                                  "accepted: text-a, text-b")
    dc.reset_chain_read_state()
    chain(monkeypatch, {"height": "100"})
    with pytest.raises(dc.ModelRefusedError) as refused:
        submit("m")
    assert str(refused.value) == ('the model "m" is not accepted on this chain: only a registered text or image '
                                  "model that is active now can be named; the chain lists no such model now")


# The gateway, whole.
@pytest.fixture
def real_gateway(gateway, monkeypatch):  # noqa: F811
    gw = gateway.gw
    spec = importlib.util.spec_from_file_location("accepted_client", ROOT / "client.py")
    client = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(client)
    monkeypatch.setattr(gw, "dc", client)
    monkeypatch.setattr(client, "_submit_committee_k", lambda: 1)
    return gateway, client


@pytest.mark.parametrize("dynamic", [True, False])
def test_the_gateway_answers_400_for_a_model_the_chain_would_refuse(real_gateway, monkeypatch, dynamic):
    gateway, client = real_gateway
    gw = gateway.gw
    gw.DYN_PRICING = dynamic
    sent = []
    monkeypatch.setattr(client, "jobs_params", lambda: ENFORCED)
    monkeypatch.setattr(client, "_current_models_doc", lambda t=60: work_doc("text-a"))
    monkeypatch.setattr(client, "tx_from", lambda *a, **k: sent.append((a, k)) or "out")
    # What the chain would answer to this open-job: the gateway must not get that far.
    monkeypatch.setattr(client, "wait_tx_reason", lambda o, timeout=24: (
        False, 'model "model-z" is not active at the job\'s anchor height 100: unauthorized'))
    status, body = gateway.request({"messages": MESSAGES, "model": "model-z"})
    assert status == 400
    assert body["error"]["code"] == "model_not_accepted" and body["error"]["type"] == "invalid_request_error"
    assert "accepted: text-a" in body["error"]["message"]
    assert sent == [] and gw._QUOTA["glob"] == 0


def test_a_pool_refusal_of_the_chain_stays_a_retryable_502(real_gateway, monkeypatch):
    gateway, client = real_gateway
    sent = []
    monkeypatch.setattr(client, "jobs_params", lambda: ENFORCED)
    monkeypatch.setattr(client, "_current_models_doc", lambda t=60: work_doc("text-a"))
    monkeypatch.setattr(client, "tx_from", lambda *a, **k: sent.append((a, k)) or "out")
    monkeypatch.setattr(client, "wait_tx_reason", lambda o, timeout=24: (False, "job refused: 0 eligible miner(s)"))
    status, body = gateway.request({"messages": MESSAGES, "model": "text-a"})
    assert status == 502 and body["error"]["code"] == "no_result" and "please retry" in body["error"]["message"]
    assert len(sent) == 1


@pytest.mark.parametrize(("wire", "message"), [
    ("fee too high for the optimistic Nash equilibrium: no miner that could be drawn stakes enough over "
     "its open jobs, lower the fee", "found no eligible miner that could cover this fee together with its open jobs"),
    ("job refused: 0 miner(s) serving model text-a and embedder embed-a (min_model_pool)",
     "enough eligible miners serving the requested model and its embedding model"),
    ("job refused: 0 eligible miner(s) (and present, when availability windows are armed)",
     "enough eligible audit participants"),
    ("fee 12 below the minimum job fee 1200 of model text-a", "below the minimum for the requested model"),
    ("unchanged refusal", "unchanged refusal"),
])
def test_reference_client_explains_the_opening_guard(real_gateway, monkeypatch, wire, message):
    _, client = real_gateway
    monkeypatch.setattr(client, "_open_job_flags", lambda model: ())
    raw = json.dumps({"code": 18, "raw_log": wire, "txhash": "A" * 64})
    monkeypatch.setattr(client, "tx_from", lambda *a, **k: raw)

    def unexpected_committee(*a):
        pytest.fail("the client tried to read a committee for a refused job")

    monkeypatch.setattr(client, "assigned_committee", unexpected_committee)
    refused = client.submit_job("hi", 12, "https://example.test", k=1, model="text-a")
    assert message in refused["error"]
    assert "lower the fee" not in refused["error"]


def test_reference_client_explains_simulation_errors_after_the_sdk_prefix(real_gateway, monkeypatch):
    _, client = real_gateway
    monkeypatch.setattr(client, "_open_job_flags", lambda model: ())
    raw = ("Error: rpc error: code = Unknown desc = " + "x" * 140 + ": failed to execute message; "
           "message index: 0: fee 12 below the minimum job fee 1200 of model text-a")
    monkeypatch.setattr(client, "tx_from", lambda *a, **k: raw)

    refused = client.submit_job("hi", 12, "https://example.test", k=1, model="text-a")
    assert "below the minimum for the requested model" in refused["error"]
    assert "xxxxxxxx" not in refused["error"]


def models_of(body):
    return [m["id"] for m in body["data"]]


def test_models_list_announces_the_work_models_when_the_registry_is_enforced(real_gateway, monkeypatch):
    gateway, client = real_gateway
    monkeypatch.setattr(client, "jobs_params", lambda: ENFORCED)
    monkeypatch.setattr(client, "_current_models_doc", lambda t=60: work_doc("text-a", "text-b"))
    status, body = gateway.request(path="/v1/models")
    assert status == 200 and models_of(body) == ["text-a", "text-b"]
    assert all(m["max_prompt_chars"] == gateway.gw.MAX_PROMPT_CHARS for m in body["data"])
    client.reset_chain_read_state()
    monkeypatch.setattr(client, "_current_models_doc", lambda t=60: {"height": "100"})  # an empty list is announced as such
    status, body = gateway.request(path="/v1/models")
    assert status == 200 and models_of(body) == []


def test_models_list_announces_the_alias_when_the_registry_is_not_enforced(real_gateway, monkeypatch):
    gateway, client = real_gateway
    monkeypatch.setattr(client, "jobs_params", lambda: {})
    monkeypatch.setattr(client, "_current_models_doc", lambda t=60: pytest.fail("the registry was read"))
    status, body = gateway.request(path="/v1/models")
    assert status == 200 and models_of(body) == [gateway.gw.MODEL_ID]


@pytest.mark.parametrize("params,models", [
    (None, work_doc("text-a")), ({"enforce_model_registry": "yes"}, work_doc("text-a")),
    (ENFORCED, None), (ENFORCED, [1]), (ENFORCED, {"height": "100", "work": [{}]}), (ENFORCED, {})])
def test_models_list_with_an_unreadable_chain_is_a_503_never_an_invented_list(real_gateway, monkeypatch,
                                                                              params, models):
    gateway, client = real_gateway
    monkeypatch.setattr(client, "jobs_params", lambda: params)
    monkeypatch.setattr(client, "_current_models_doc", lambda t=60: models)
    status, body = gateway.request(path="/v1/models")
    assert status == 503 and body["error"]["code"] == "models_unavailable" and "data" not in body
    assert "please retry" in body["error"]["message"]
