"""Bench of the model id `client.submit_job` passes to `open-job`.

The chain refuses an `open-job` without a model id when its model registry is enforced, and refuses one
with a model id when it is not (x/jobs/keeper/job_models.go::jobModelsAt). So the client reads the
`enforce_model_registry` param before any escrow and acts on it:
  * enforced + a model       -> `--model-id <model>` goes to `open-job`, before the `--` terminator;
  * enforced + none / the gateway alias / a malformed id -> refused before any escrow, with a legible message;
  * not enforced             -> no flag at all, the argv exactly as it was;
  * params unreadable or malformed -> an error before any escrow, never a guessed False.
The Go gateway (chain/cmd/dendra-gateway/model_id_test.go) holds the same four cases. The work models in
force are read by `client.work_models`; a model outside them is refused in test_model_accepted.py.
"""
import os
import sys

import pytest

sys.path.insert(0, os.path.dirname(os.path.dirname(os.path.abspath(__file__))))

import client as dc  # noqa: E402

TXHASH = "A" * 64


class _Stop(Exception):
    """Raised by the fake `assigned_committee`: the bench stops once the escrow was attempted."""


LONGEST = "A" + "b._:/-9" * 18 + "c" * (dc.MAX_MODEL_ID_LEN - 1 - 7 * 18)
WORK = ["qwen2.5-7b-instruct:q4_k_m", "m", "m1", LONGEST]    # the work models in force of these cases


def _bench(monkeypatch, params, work=WORK):
    """`submit_job` with the jobs params replaced by `params` and the work models in force by `work`; returns
    the list of `tx_from` calls."""
    calls = []
    monkeypatch.setattr(dc, "jobs_params", lambda: params)
    monkeypatch.setattr(dc, "work_models", lambda: work)
    monkeypatch.setattr(dc, "tx_from", lambda *a, **k: calls.append((a, k)) or "")
    monkeypatch.setattr(dc, "wait_tx_reason", lambda o, timeout=24: (True, ""))
    monkeypatch.setattr(dc, "assigned_committee", lambda *a, **k: (_ for _ in ()).throw(_Stop()))
    return calls


def _submit(model="m", **extra):
    return dc.submit_job("Explain tides.", 500, "http://relay", client="gen", k=1, jid="job1", model=model, **extra)


def test_enforced_with_a_model_passes_model_id_to_open_job(monkeypatch):
    calls = _bench(monkeypatch, {"enforce_model_registry": True})
    with pytest.raises(_Stop):
        _submit("qwen2.5-7b-instruct:q4_k_m")
    assert len(calls) == 1
    args, kwargs = calls[0]
    assert args[:2] == ("gen", "open-job")
    assert tuple(kwargs["flags"]) == ("--model-id", "qwen2.5-7b-instruct:q4_k_m")


def test_the_flag_reaches_the_command_before_the_terminator(monkeypatch):
    seen = []
    monkeypatch.setattr(dc, "jobs_params", lambda: {"enforce_model_registry": True})
    monkeypatch.setattr(dc, "work_models", lambda: WORK)
    monkeypatch.setattr(dc, "_node", lambda: [])
    monkeypatch.setattr(dc, "_keys", lambda: [])
    monkeypatch.setattr(dc._cid, "chain_id", lambda *a: "bench")
    monkeypatch.setenv("DENDRA_MIN_GAS_PRICES", "0.0025udndr")   # a chain other than dendra-testnet needs a price
    monkeypatch.setattr(dc, "run", lambda cmd, t=120: seen.append(list(cmd)) or "")
    monkeypatch.setattr(dc, "wait_tx_reason", lambda o, timeout=24: (True, ""))
    monkeypatch.setattr(dc, "assigned_committee", lambda *a, **k: (_ for _ in ()).throw(_Stop()))
    with pytest.raises(_Stop):
        _submit("m1")
    cmd = seen[0]
    assert "--model-id" in cmd and cmd[cmd.index("--model-id") + 1] == "m1"
    assert cmd.index("--model-id") < cmd.index("--")
    assert cmd[cmd.index("--") + 1:] == ["job1", "500"]


@pytest.mark.parametrize("model", [None, "", dc.GATEWAY_MODEL_ALIAS, "-m", "--yes", "a b", "m\n", "中",
                                   "m;rm", "x" * (dc.MAX_MODEL_ID_LEN + 1), 7])
def test_enforced_without_a_usable_model_is_refused_before_any_escrow(monkeypatch, model):
    calls = _bench(monkeypatch, {"enforce_model_registry": True})
    with pytest.raises(dc.ModelRefusedError) as refused:
        _submit(model)
    assert calls == []
    assert isinstance(refused.value, dc.BeforeEscrowError)      # the free tier hands its quota back on this type
    assert "model" in str(refused.value)


def test_the_refusal_names_where_the_registered_models_are_read(monkeypatch):
    _bench(monkeypatch, {"enforce_model_registry": True})
    with pytest.raises(dc.ModelRefusedError) as refused:
        _submit(dc.GATEWAY_MODEL_ALIAS)
    assert "dendrad query modelregistry current-models" in str(refused.value)


def test_a_model_of_the_longest_length_and_the_id_charset_is_passed(monkeypatch):
    calls = _bench(monkeypatch, {"enforce_model_registry": True})
    longest = LONGEST
    assert len(longest) == dc.MAX_MODEL_ID_LEN
    with pytest.raises(_Stop):
        _submit(longest)
    assert tuple(calls[0][1]["flags"]) == ("--model-id", longest)


@pytest.mark.parametrize("params", [{}, {"enforce_model_registry": False}, {"enforceModelRegistry": False},
                                    {"verification_mode": "1"}])
@pytest.mark.parametrize("model", [None, "m", dc.GATEWAY_MODEL_ALIAS])
def test_not_enforced_passes_no_model_id_whatever_the_caller_named(monkeypatch, params, model):
    calls = _bench(monkeypatch, params)
    with pytest.raises(_Stop):
        _submit(model)
    args, kwargs = calls[0]
    assert args == ("gen", "open-job", "job1", "500")
    assert tuple(kwargs.get("flags", ())) == ()


@pytest.mark.parametrize("params", [None, {"enforce_model_registry": None}, {"enforce_model_registry": "true"},
                                    {"enforce_model_registry": 1}, {"enforceModelRegistry": []}])
def test_unreadable_params_are_an_error_before_any_escrow_never_a_false(monkeypatch, params):
    calls = _bench(monkeypatch, params)
    with pytest.raises(dc.BeforeEscrowError) as refused:
        _submit("m")
    assert not isinstance(refused.value, dc.ModelRefusedError)   # the caller's model is not at fault
    assert calls == []


def test_the_params_are_read_through_the_cli_and_may_be_nested_under_params(monkeypatch):
    monkeypatch.setitem(dc._PARAMS, "p", None)
    monkeypatch.setattr(dc, "_use_rest", lambda: False)
    asked = []
    monkeypatch.setattr(dc, "query", lambda sub, *p, flags=(): asked.append((sub, tuple(flags)))
                        or '{"params": {"enforce_model_registry": true}}')
    assert dc._registry_enforced() is True
    assert asked == [("params", ("--output", "json"))]
    monkeypatch.setitem(dc._PARAMS, "p", None)
    monkeypatch.setattr(dc, "query", lambda sub, *p, flags=(): '{"enforce_model_registry": true}')
    assert dc._registry_enforced() is True
    monkeypatch.setitem(dc._PARAMS, "p", None)
    monkeypatch.setattr(dc, "query", lambda sub, *p, flags=(): "Error: node unreachable")
    with pytest.raises(dc.BeforeEscrowError):
        dc._registry_enforced()


@pytest.mark.parametrize("metered", [False, True])
def test_the_gateway_hands_the_requested_model_down_and_answers_a_refusal_400(monkeypatch, metered):
    import gateway as gw
    monkeypatch.setattr(gw, "FREE_TIER", False)
    monkeypatch.setattr(gw, "DYN_PRICING", metered)
    seen = []

    def engine(*a, **k):
        seen.append(k.get("model"))
        raise dc.ModelRefusedError("the model registry is enforced on this chain: name a registered model id")
    monkeypatch.setattr(gw.dc, "quick", engine)
    monkeypatch.setattr(gw.dc, "quick_metered", engine)
    answer, meta = gw.run_dendra([{"role": "user", "content": "hi"}], ip="203.0.113.9", model="m1")
    assert seen == ["m1"]
    assert meta["dendra_failure"] == {"http": 400, "code": "model_not_accepted"}
    assert "name a registered model id" in answer


def test_quick_and_quick_metered_carry_the_model_to_submit_job(monkeypatch):
    seen = []
    monkeypatch.setattr(dc, "submit_job", lambda *a, **k: seen.append(k.get("model")) or {"error": "stop"})
    monkeypatch.setattr(dc, "_pre_escrow_k", lambda k: 1)
    dc.quick("p", 10, 5, "http://relay", model="m1")
    dc.quick_metered("p", 10, 1, 8, "http://relay", model="m2")
    assert seen == ["m1", "m2"]
