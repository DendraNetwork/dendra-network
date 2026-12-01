"""F15: an independent implementation of the answer hash recomputes the public vectors.

The chain (x/jobs/types/answer_hash.go::AnswerHash) and the Go miner and juror (cmd/dendra-miner) share one function;
this file is written again from the specification alone, with hashlib, so that each vector has three answers: the
file, the Go function, and this one. The specification: SHA-256, in lowercase hex, of six parts in this order, each
preceded by its length as 8 big-endian bytes: "dendra/answer-hash/v1", job_id, miner_id, weights_hash, salt, answer.
The salt of a vector that names a reveal key is SHA-256 in lowercase hex of sk || "dendra-prompt-commit-v1" || job_id
(cmd/dendra-miner/internal/reveal/seal.go::PromptSalt).
"""
import hashlib
import json
import os
import pathlib
import unicodedata

import pytest

# The repository the vectors are read from: DENDRA_REPO, which the battery points at the whole tree when it plays a
# copy of prototype/ alone, else this file's.
REPO = pathlib.Path(os.environ.get("DENDRA_REPO") or pathlib.Path(__file__).resolve().parents[3])
VECTORS = REPO / "chain" / "x" / "jobs" / "types" / "testdata" / "answer_hash_vectors.json"
DOMAIN = "dendra/answer-hash/v1"


def answer_hash(job_id, miner_id, weights_hash, salt, answer):
    h = hashlib.sha256()
    for part in (DOMAIN.encode(), job_id.encode(), miner_id.encode(), weights_hash.encode(), salt.encode(), answer):
        h.update(len(part).to_bytes(8, "big"))
        h.update(part)
    return h.hexdigest()


def load():
    doc = json.loads(VECTORS.read_text(encoding="utf-8"))
    assert doc["domain"] == DOMAIN
    # A file that lost its cases would pass every test below.
    assert len(doc["vectors"]) >= 10
    return doc["vectors"]


@pytest.mark.parametrize("v", load(), ids=lambda v: v["name"])
def test_vector(v):
    answer = bytes.fromhex(v["answer_hex"])
    if v.get("sk_hex"):
        sk = bytes.fromhex(v["sk_hex"])
        salt = hashlib.sha256(sk + b"dendra-prompt-commit-v1" + v["job_id"].encode()).hexdigest()
        assert salt == v["salt"], "the salt is not the prompt salt of its reveal key"
    got = answer_hash(v["job_id"], v["miner_id"], v["weights_hash"], v["salt"], answer)
    assert got == v["answer_hash"]
    assert len(got) == 64 and got == got.lower()


def test_hashes_are_distinct_and_one_vector_is_keyed():
    vs = load()
    assert len({v["answer_hash"] for v in vs}) == len(vs)
    assert any(v.get("sk_hex") for v in vs)


def test_nothing_normalises_the_answer():
    # The composed and decomposed vectors are one text to a reader and two byte strings to the hash: no component may normalise.
    vs = {v["name"]: v for v in load()}
    nfc, nfd = vs["nfc-e-acute"], vs["nfd-e-acute"]
    text_nfc = bytes.fromhex(nfc["answer_hex"]).decode("utf-8")
    text_nfd = bytes.fromhex(nfd["answer_hex"]).decode("utf-8")
    assert text_nfc != text_nfd and unicodedata.normalize("NFC", text_nfd) == text_nfc
    assert unicodedata.normalize("NFC", text_nfc) == text_nfc
    assert nfc["answer_hash"] != nfd["answer_hash"]


def test_one_byte_edit_changes_the_hash():
    # The hole of the anchor (W4): an answer edited by one digit is another hash.
    base = answer_hash("j", "dm1a", "", "s", b"Seven times eight is 56.")
    assert base != answer_hash("j", "dm1a", "", "s", b"Seven times eight is 57.")
