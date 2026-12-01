"""Bench of the height `client.settle` returns (repetition-genese-s10).

settle-semantic emits no event, so the height at which the settlement transaction was included is the only
anchor a reader has to date finality from the settlement (dendra_repetition_genese.py::s_settled reads it).
`_wait_tx_status` reads that height from `dendrad query tx`; `settle` hands it on. Three readings, never two:

    the settlement transaction included and accepted -> its inclusion height
    refused, never included, or not read             -> 0 (no height is known for this settlement)
    a replay of a job already paid (refused, paid)   -> settled True, height 0: the payment is an earlier one's

A height is never guessed from a later read of the chain: 0 says "not known", which the gate prints as such.
"""
import json
import os
import sys

import pytest

sys.path.insert(0, os.path.dirname(os.path.dirname(os.path.abspath(__file__))))

import client as dc  # noqa: E402

H = "D" * 64


def _resp(**fields):
    d = {"height": "0", "txhash": H}
    d.update(fields)
    return json.dumps(d)


@pytest.fixture()
def chain(monkeypatch):
    """`dendrad query tx` answers the scripted texts in order (the last repeats); the broadcast is `sent`."""
    monkeypatch.setattr(dc, "_node", lambda: [])
    monkeypatch.setattr(dc.time, "sleep", lambda s: None)

    def install(sent, *answers, paid=None):
        answers = list(answers)
        monkeypatch.setattr(dc, "run", lambda cmd, t=120: answers.pop(0) if len(answers) > 1 else answers[0])
        monkeypatch.setattr(dc, "tx_from", lambda *a, **k: sent)
        monkeypatch.setattr(dc, "job_settlement_status", lambda jid: paid)
    return install


def test_wait_tx_status_reads_the_inclusion_height(chain):
    chain(_resp(), "Error: tx (" + H + ") not found\n", _resp(height="41"))
    assert dc._wait_tx_status(_resp(), timeout=5) == {"accepted": True, "reason": "", "height": 41}


def test_an_included_refusal_has_the_height_it_was_refused_at(chain):
    chain(_resp(), _resp(height="41", code=1105, raw_log="primary commit missing"))
    got = dc._wait_tx_status(_resp(), timeout=5)
    assert got["accepted"] is False and got["height"] == 41


@pytest.mark.parametrize("sent", [_resp(code=13, raw_log="insufficient fee"), "Error: account not found\n"])
def test_a_transaction_refused_or_unread_at_broadcast_has_no_height(chain, sent):
    chain(sent, _resp(height="41"))
    assert dc._wait_tx_status(sent, timeout=5)["height"] == 0


def test_the_height_of_another_transaction_is_not_this_ones(chain):
    # The relecture's F3: a `query tx` answer for another hash, included at 41, says nothing of this transaction.
    chain(_resp(), json.dumps({"height": "41", "txhash": "E" * 64}))
    got = dc._wait_tx_status(_resp(), timeout=3)
    assert got["accepted"] is None and got["height"] == 0


def test_a_transaction_never_included_has_no_height(chain):
    chain(_resp(), "Error: tx not found\n")
    got = dc._wait_tx_status(_resp(), timeout=3)
    assert got["accepted"] is None and got["height"] == 0


def test_settle_returns_the_height_of_its_settlement(chain):
    chain(_resp(), _resp(height="57"))
    assert dc.settle("job9", 1000000, client="client") == {"settled": True, "reason": "", "height": 57}


def test_a_replay_of_a_paid_job_is_settled_without_a_height(chain):
    # The chain refuses a second settlement of a job already paid; the payment is the first one's.
    chain(_resp(), _resp(height="58", code=1105, raw_log="job already settled"), paid=True)
    assert dc.settle("job9", 1000000, client="client") == {"settled": True, "reason": "", "height": 0}


def test_a_refused_settlement_has_no_height(chain):
    chain(_resp(), _resp(height="58", code=1105, raw_log="primary commit missing"), paid=False)
    got = dc.settle("job9", 1000000, client="client")
    assert got["settled"] is False and got["height"] == 0 and "primary commit missing" in got["reason"]


def test_an_unread_settlement_has_no_height(chain):
    chain(_resp(), "Error: tx not found\n", paid=None)
    got = dc.settle("job9", 1000000, client="client")
    assert got["settled"] is None and got["height"] == 0


def test_settle_when_ready_hands_the_height_on(chain, monkeypatch):
    chain(_resp(), _resp(height="60"))
    monkeypatch.setattr(dc, "_verification_mode", lambda: 1)
    monkeypatch.setattr(dc, "query", lambda *a, **k: "anchored")
    monkeypatch.setattr(dc, "_commit_anchored", lambda text: True)
    assert dc.settle_when_ready("job9", 1000000, ["m1"], client="client")["height"] == 60
