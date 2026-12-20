"""Mode A prototype tests. Run: pytest -q (from services/)."""
import hmac
import sys
from pathlib import Path

import pytest
from cryptography.exceptions import InvalidTag

sys.path.insert(0, str(Path(__file__).resolve().parent.parent))

from modea import crypto
from modea.client import Client
from modea.miner import Miner

SECRET = "secret data: file 4471-A medical"


def test_crypto_roundtrip():
    a_sk, a_pk = crypto.gen_keypair()
    b_sk, b_pk = crypto.gen_keypair()
    ka = crypto.derive_session_key(a_sk, b_pk, info=b"job")
    kb = crypto.derive_session_key(b_sk, a_pk, info=b"job")
    assert ka == kb
    sealed = crypto.encrypt(ka, b"hello", aad=b"job")
    assert crypto.decrypt(kb, sealed, aad=b"job") == b"hello"


def test_aead_rejects_wrong_aad():
    _, pk = crypto.gen_keypair()
    sk, _ = crypto.gen_keypair()
    k = crypto.derive_session_key(sk, pk, info=b"x")
    sealed = crypto.encrypt(k, b"data", aad=b"job-1")
    assert crypto.decrypt(k, sealed, aad=b"job-1") == b"data"
    with pytest.raises(InvalidTag):
        crypto.decrypt(k, sealed, aad=b"job-2")


def test_end_to_end_mock():
    client, miner = Client(), Miner("m1", backend="mock")
    sub, key = client.submit("j1", miner.pub, SECRET)
    res = miner.handle_job("j1", sub.client_eph_pk, sub.sealed_prompt)
    legacy = crypto.decrypt(key, res.sealed_result, aad=b"j1").decode()
    out = client.open_result("j1", key, res.sealed_result, sub.sealed_prompt.nonce)
    assert out == legacy
    assert isinstance(out, str) and out


@pytest.mark.parametrize("size", [8, 13, 16, 128])
def test_miner_refuses_nonstandard_request_nonce(size):
    miner = Miner("m1", backend="mock")
    sub, key = Client().submit("j1", miner.pub, "question")
    nonce = bytes(range(size))
    request = crypto.Sealed(nonce, crypto.AESGCM(key).encrypt(nonce, b"question", b"j1"))
    with pytest.raises(ValueError, match="request nonce"):
        miner.handle_job("j1", sub.client_eph_pk, request)


def test_ciphertext_hides_plaintext():
    client, miner = Client(), Miner("m1", backend="mock")
    sub, _ = client.submit("j1", miner.pub, SECRET)
    assert b"4471-A" not in sub.sealed_prompt.ct
    assert b"medical" not in sub.sealed_prompt.ct


def test_ephemeral_keys_unique():
    client, miner = Client(), Miner("m1", backend="mock")
    s1, _ = client.submit("a", miner.pub, "x")
    s2, _ = client.submit("b", miner.pub, "x")
    assert s1.client_eph_pk != s2.client_eph_pk


def test_offered_answer_domains():
    client = Client()
    _, pub = crypto.gen_keypair()
    sub, key = client.submit("j1", pub, "question")
    nonce = sub.sealed_prompt.nonce
    assert nonce == hmac.digest(key, b"dendra/accept-answer/v1", "sha256")[:12]
    for aad in (b"j1", b"dendra/answer/v1\x00j1" + nonce):
        result = crypto.encrypt(key, b"answer", aad=aad)
        assert client.open_result("j1", key, result, nonce) == "answer"
        with pytest.raises(InvalidTag):
            client.open_result("j2", key, result, nonce)
    with pytest.raises(ValueError):
        client.open_result("j1", key, sub.sealed_prompt, nonce)
    with pytest.raises(ValueError):
        client.open_result("j1", key, sub.sealed_prompt, b"")


@pytest.mark.parametrize("versioned", [False, True], ids=["legacy", "v1"])
def test_client_refuses_16_byte_answer_nonce(versioned):
    client = Client()
    _, pub = crypto.gen_keypair()
    sub, key = client.submit("j1", pub, "question")
    prompt_nonce = sub.sealed_prompt.nonce
    aad = b"dendra/answer/v1\x00j1" + prompt_nonce if versioned else b"j1"
    nonce = bytes(range(16))
    result = crypto.Sealed(nonce, crypto.AESGCM(key).encrypt(nonce, b"answer16", aad))
    with pytest.raises(ValueError, match="answer nonce"):
        client.open_result("j1", key, result, prompt_nonce)
