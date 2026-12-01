"""Reason fields, unknown execution, and the chain's signature form."""
import base64
import hashlib
import json
from types import SimpleNamespace

import pytest
from cryptography.hazmat.primitives import hashes, serialization
from cryptography.hazmat.primitives.asymmetric import ec, utils

import judge_worker as judge
import miner as miner
import reveal_worker as reveal
from modea import chain_answers, relay_canon, relay_carrier, relay_signature, relay_write
from modea.cosmos_addr import address_from_pubkey

H = "AB" * 32
SEQUENCE_REASON = "account sequence mismatch, expected 5, got 4: incorrect account sequence"
ORDER = 0xFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFEBAAEDCE6AF48A03BBFD25E8CD0364141


def response(**fields):
    return json.dumps({"height": "0", "txhash": H, **fields})


@pytest.fixture(params=[miner, judge, reveal])
def worker(request, monkeypatch):
    module = request.param
    monkeypatch.setattr(module, "_node", lambda: [])
    monkeypatch.setattr(module._cid, "chain_id", lambda *a: "bench")
    monkeypatch.setattr(module, "_keyring", lambda: SimpleNamespace(flags=lambda: [], stdin=lambda: ""))
    monkeypatch.setattr(module.time, "sleep", lambda _: None)
    return module


def send(worker, monkeypatch, first):
    calls = []
    accepted = response()

    def run(cmd, *args, **kwargs):
        calls.append(cmd)
        return first if len(calls) == 1 else accepted

    monkeypatch.setattr(worker, "run", run)
    result = worker.tx_from("miner", "create-commit", "key", "123", "1", "result")
    return result, calls, accepted


def test_sequence_known_yes_retries(worker, monkeypatch):
    result, calls, accepted = send(worker, monkeypatch, response(code=32, raw_log=SEQUENCE_REASON))
    assert result == accepted
    assert len(calls) == 2


@pytest.mark.parametrize("fields", [dict(raw_log="insufficient funds"), {}, dict(raw_log="")])
def test_sequence_known_no_ignores_event(worker, monkeypatch, fields):
    out = response(code=5, events=[{"type": SEQUENCE_REASON}], **fields)
    result, calls, _ = send(worker, monkeypatch, out)
    assert result == out
    assert len(calls) == 1


@pytest.mark.parametrize("out", ["{}", "Error: " + SEQUENCE_REASON,
    response(code=32, raw_log={"reason": SEQUENCE_REASON}),
    response(code="unread", raw_log=SEQUENCE_REASON), response(raw_log=SEQUENCE_REASON)])
def test_sequence_unknown_never_retries(worker, monkeypatch, out):
    result, calls, _ = send(worker, monkeypatch, out)
    assert result == out
    assert len(calls) == 1


def test_sequence_retry_is_bounded(worker, monkeypatch):
    calls, sleeps = [], []
    out = response(code=32, raw_log=SEQUENCE_REASON)
    monkeypatch.setattr(worker, "run", lambda *a, **kw: calls.append(a) or out)
    monkeypatch.setattr(worker.time, "sleep", sleeps.append)
    assert worker.tx_from("miner", "create-commit") == out
    assert len(calls) == len(sleeps) == 6


@pytest.mark.parametrize("hint", judge._TRANSIENT_BROADCAST)
def test_verdict_transient_known_yes(hint):
    assert judge.verdict_post_outcome(response(code=32, raw_log=hint))[0] == "unconfirmed"


@pytest.mark.parametrize("reason", ["unauthorized", "", None, {"reason": "mempool is full"}])
def test_verdict_transient_known_no_ignores_events(reason):
    out = response(code=4, raw_log=reason, events=[{"type": " ".join(judge._TRANSIENT_BROADCAST)}])
    assert judge.verdict_post_outcome(out)[0] == "refused"


@pytest.mark.parametrize("out", ["{}", response(code=None, raw_log="mempool is full")])
def test_verdict_transient_unknown(out):
    assert judge.verdict_post_outcome(out)[0] == "unconfirmed"


def test_verdict_known_included_success():
    assert judge.verdict_post_outcome(response(), include=lambda _: response(height="9")) == ("anchored", "")


def adjudicate(monkeypatch, broadcast, block):
    calls = []
    monkeypatch.setattr(judge, "run", lambda cmd, **kw: calls.append(cmd) or block)
    monkeypatch.setattr(judge.time, "sleep", lambda _: None)
    state, detail = judge.adjudicate_outcome(broadcast)
    return state, detail, calls


def test_adjudicate_known_yes(monkeypatch):
    state, detail, calls = adjudicate(monkeypatch, response(), response(height="9"))
    assert (state, detail) == ("ok", "")
    assert len(calls) == 1 and calls[0][3] == H


@pytest.mark.parametrize("at_block", [False, True])
@pytest.mark.parametrize("reason", ["unauthorized", "", None, {"reason": "quorum"}])
def test_adjudicate_known_no_ignores_events(monkeypatch, at_block, reason):
    refusal = response(height="9", code=4, raw_log=reason,
                       events=[{"type": "window quorum already resolved pending"}])
    state, _, calls = adjudicate(monkeypatch, response() if at_block else refusal, refusal)
    assert state == "FAILED"
    assert len(calls) == int(at_block)


@pytest.mark.parametrize("at_block", [False, True])
@pytest.mark.parametrize("reason", ["no open dispute for this job: invalid request",
    "fresh committee below quorum: invalid request"])
def test_adjudicate_deferral_reads_reason(monkeypatch, at_block, reason):
    refusal = response(height="9", code=18, raw_log=reason)
    state, detail, _ = adjudicate(monkeypatch, response() if at_block else refusal, refusal)
    assert state == "deferred" and reason in detail


@pytest.mark.parametrize("at_block", [False, True])
@pytest.mark.parametrize("unknown", ["", "{}", "Error: quorum pending",
    response(height="9", code=None, raw_log="quorum pending"),
    response(height="9", code="unread", raw_log="unauthorized"),
    response(height="9", txhash="CD" * 32)])
def test_adjudicate_unknown_is_unconfirmed(monkeypatch, at_block, unknown):
    # A different hash is a valid broadcast, but cannot confirm this transaction.
    if not at_block and "CD" * 32 in unknown:
        unknown = json.dumps({"raw_log": "quorum pending"})
    state, _, calls = adjudicate(monkeypatch, response() if at_block else unknown, unknown)
    assert state == "unconfirmed"
    assert len(calls) <= 24


@pytest.mark.parametrize("reason", [None, False, 7, 1.5, [], {"error": "refused"}])
def test_non_string_raw_log_is_unknown(reason):
    assert chain_answers.tx_reason(response(code=7, raw_log=reason)) is None


def test_missing_raw_log_is_a_read_empty_reason():
    assert chain_answers.tx_reason(response(code=7)) == ""


@pytest.fixture
def signed_write():
    sk = ec.generate_private_key(ec.SECP256K1())
    pub = sk.public_key().public_bytes(serialization.Encoding.X962, serialization.PublicFormat.CompressedPoint)
    message = relay_canon.canonical_message("res", "job__miner", b"{}", "miner", 9)
    amino = relay_carrier.document_amino(hashlib.sha256(message).digest(), address_from_pubkey(pub), "10", "160")
    r, s = utils.decode_dss_signature(sk.sign(amino, ec.ECDSA(hashes.SHA256())))
    s = min(s, ORDER - s)
    low = r.to_bytes(32, "big") + s.to_bytes(32, "big")
    high = r.to_bytes(32, "big") + (ORDER - s).to_bytes(32, "big")
    # Both forms verify mathematically. The chain permits only the low-S form.
    sk.public_key().verify(relay_carrier.signature_to_der(high), amino, ec.ECDSA(hashes.SHA256()))
    doc = {"body": {"memo": hashlib.sha256(message).hexdigest()},
           "auth_info": {"signer_infos": [{
               "public_key": {"@type": "/cosmos.crypto.secp256k1.PubKey", "key": base64.b64encode(pub).decode()},
               "mode_info": {"single": {"mode": "SIGN_MODE_LEGACY_AMINO_JSON"}}, "sequence": "160"}]},
           "signatures": [base64.b64encode(low).decode()]}
    parsed_pub, parsed_sig, sequence = relay_carrier.signature_elements(json.loads(json.dumps(doc)))
    assert (parsed_pub, parsed_sig, sequence) == (pub, low, "160")
    return pub, message, low, high


def test_signature_known_yes(signed_write):
    pub, message, low, _ = signed_write
    assert relay_carrier.verifier("10", "160")(pub, message, low) is True


def refusal(pub, signature):
    return relay_write.verify_write("res", "job__miner", b"{}", "miner", 9, pub, signature,
        None, None, canon=lambda *a: (relay_canon.canonical_message(*a), relay_canon.digest(*a)),
        verify_signature=relay_carrier.verifier("10", "160"),
        address_from_key=address_from_pubkey, read_height=relay_canon.message_height)


def test_signature_known_no_high_s_has_invalid_signature_reason(signed_write):
    pub, message, low, high = signed_write
    assert relay_carrier.verifier("10", "160")(pub, message, high) is False
    high_result = refusal(pub, high)
    wrong_result = refusal(pub, low[:32] + b"\x00" * 32)
    assert high_result.accepted is False
    assert high_result.reason == wrong_result.reason == relay_write.INVALID_SIGNATURE
    assert high_result.detail == wrong_result.detail == "signature does not cover this message"


@pytest.mark.parametrize("signature", [b"x" * 63, b"x" * 65, b"\x00" * 64])
def test_signature_unknown_input_is_refused(signed_write, signature):
    pub, message, _, _ = signed_write
    assert relay_carrier.verifier("10", "160")(pub, message, signature) is False
    result = refusal(pub, signature)
    assert result.accepted is False and result.reason == relay_write.INVALID_SIGNATURE


def test_signed_client_preserves_canonical_signature(signed_write):
    pub, _, low, _ = signed_write
    doc = {"auth_info": {"signer_infos": [{"public_key": {"key": base64.b64encode(pub).decode()},
           "mode_info": {"single": {"mode": "SIGN_MODE_LEGACY_AMINO_JSON"}}, "sequence": "160"}]},
           "signatures": [base64.b64encode(low).decode()]}
    headers = relay_signature.headers_from_signed(doc, "miner", 9, "10", "160")
    assert base64.b64decode(headers[relay_signature.HEADER_SIG]) == low
