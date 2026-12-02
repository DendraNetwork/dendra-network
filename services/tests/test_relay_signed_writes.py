"""The relay's signed-write policy, exercised through real HTTP in all three regimes.

The unit tests cover the pieces; this one covers the decision — that `off` changes nothing, that
`observe` measures without refusing, and that `enforce` actually refuses. A policy is the one thing
that cannot be proven by reading it: every regime has to be watched doing its job and, more
importantly, watched not doing the others'.
"""
import base64
import binascii
import hashlib
import importlib
import json
import os
import sys
import tempfile
import threading
import urllib.error
import urllib.request
from pathlib import Path

import pytest

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
os.environ.setdefault("DENDRA_RELAY_STORE", tempfile.mkdtemp(prefix="dendra-signed-"))

from modea import relay_canon, relay_carrier  # noqa: E402
from modea import relay_signature as rs  # noqa: E402
from modea.cosmos_addr import address_from_pubkey  # noqa: E402

pytest.importorskip("cryptography")
from cryptography.hazmat.primitives import hashes, serialization  # noqa: E402
from cryptography.hazmat.primitives.asymmetric import ec, utils  # noqa: E402


@pytest.fixture(autouse=True)
def _environment_restored():
    """`Relay` writes the sign mode and the store into os.environ and drops the token. Each case gets
    the environment back afterwards, with the relay reloaded under it, so no later suite inherits them.
    The last lines are the teardown check: the three variables `Relay` touches must be back to their earlier
    values (or absent again), or the case that left them changed fails here."""
    before = dict(os.environ)
    yield
    if dict(os.environ) != before:
        os.environ.clear()
        os.environ.update(before)
        if "relay" in sys.modules:
            importlib.reload(sys.modules["relay"])
    for name in ("DENDRA_RELAY_SIGN", "DENDRA_RELAY_STORE", "DENDRA_RELAY_TOKEN"):
        assert os.environ.get(name) == before.get(name), f"{name} was not restored"

KIND, KEY, HEIGHT = "res", "j1__dm1abc", 77
BODY = b'{"result":"ok"}'
ACCT, SEQ = "10", "160"


def _identity():
    sk = ec.generate_private_key(ec.SECP256K1())
    pub = sk.public_key().public_bytes(encoding=serialization.Encoding.X962,
                                       format=serialization.PublicFormat.CompressedPoint)
    return sk, pub, address_from_pubkey(pub)


def _headers(sk, pub, address, *, kind=KIND, key=KEY, body=BODY, miner="dm1abc", height=HEIGHT):
    """Builds the headers an honest writer sends, without going through `dendrad`."""
    message = relay_canon.canonical_message(kind, key, body, miner, height)
    doc = relay_carrier.document_amino(hashlib.sha256(message).digest(), address, ACCT, SEQ)
    der = sk.sign(doc, ec.ECDSA(hashes.SHA256()))
    r, s = utils.decode_dss_signature(der)
    # Match the low-S form emitted by the CLI signer.
    s = min(s, 0xFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFEBAAEDCE6AF48A03BBFD25E8CD0364141 - s)
    return {
        rs.HEADER_MINER: miner, rs.HEADER_HEIGHT: str(height),
        rs.HEADER_PUBKEY: base64.b64encode(pub).decode(),
        rs.HEADER_SIG: base64.b64encode(r.to_bytes(32, "big") + s.to_bytes(32, "big")).decode(),
        rs.HEADER_ACCT: ACCT, rs.HEADER_SEQ: SEQ,
    }


class Registry:
    """The miner registry the relay attributes a signed write against, injected so this file needs no
    chain. A verified signature only says "a key signed this"; it names an operator address, and only
    the registry says which miner_id that address is allowed to write for. Tests that expect a write
    to be accepted must therefore supply one — without it the relay is right to refuse, and the two
    cases below prove it does."""

    def __init__(self, table):
        self._table = table

    def operator(self, miner_id):
        from modea import registry_cache
        return self._table.get(miner_id), registry_cache.FEES


class Relay:
    """A real relay on an ephemeral port, in a chosen regime.

    `registry=None` leaves the relay with no readable registry — the state in which nothing can be
    attributed to anyone, and in which a signed write must be refused."""

    def __init__(self, mode, registry=None):
        os.environ["DENDRA_RELAY_SIGN"] = mode
        os.environ["DENDRA_RELAY_STORE"] = tempfile.mkdtemp(prefix=f"dendra-{mode}-")
        os.environ.pop("DENDRA_RELAY_TOKEN", None)
        self.mod = importlib.reload(importlib.import_module("relay"))
        if registry is not None:
            self.mod.REGISTRY = Registry(registry)
        self.srv = self.mod.ThreadingHTTPServer(("127.0.0.1", 0), self.mod.Handler)
        self.port = self.srv.server_address[1]
        threading.Thread(target=self.srv.serve_forever, daemon=True).start()

    def deposit(self, body=BODY, headers=None, kind=KIND, key=KEY):
        req = urllib.request.Request(f"http://127.0.0.1:{self.port}/{kind}/{key}",
                                     data=body, method="POST",
                                     headers={"Content-Type": "application/json", **(headers or {})})
        try:
            with urllib.request.urlopen(req, timeout=5) as r:
                return r.status, r.read()
        except urllib.error.HTTPError as e:
            return e.code, e.read()

    def stats(self):
        with urllib.request.urlopen(f"http://127.0.0.1:{self.port}/stats", timeout=5) as r:
            return json.load(r)["signature"]

    def __enter__(self):
        return self

    def __exit__(self, *a):
        self.srv.shutdown()
        self.srv.server_close()
        os.environ.pop("DENDRA_RELAY_SIGN", None)


def test_off_changes_nothing():
    """The default must be inert: an unsigned deposit passes exactly as before."""
    with Relay("off") as r:
        assert r.deposit()[0] == 200
        assert r.stats()["mode"] == "off"


def test_observe_measures_without_refusing():
    """The regime that turns "it should work" into a number, before anything can block."""
    sk, pub, address = _identity()
    with Relay("observe") as r:
        assert r.deposit()[0] == 200, "an unsigned deposit must still pass in observe"
        assert r.deposit(headers=_headers(sk, pub, address))[0] == 200
        s = r.stats()
        assert s["unsigned"] == 1 and s["signed_ok"] == 1, s


def test_enforce_refuses_an_unsigned_deposit():
    with Relay("enforce") as r:
        code, payload = r.deposit()
        assert code == 401
        # The refusal names the missing headers: a client that is merely too old must not be sent
        # looking at its key material.
        assert b"missing" in payload and rs.HEADER_SIG.encode() in payload, payload


def test_enforce_accepts_an_honest_write():
    """A guard that refuses everything is not a guard; the witness matters as much as the case."""
    sk, pub, address = _identity()
    with Relay("enforce", registry={"dm1abc": address}) as r:
        assert r.deposit(headers=_headers(sk, pub, address))[0] == 200
        assert r.stats()["signed_ok"] == 1


def test_enforce_refuses_a_signature_that_ATTRIBUTES_TO_NOBODY():
    """The other half of the same rule, and the one that costs a reveal when it is missing: the key is
    valid and the signature verifies, but the registry does not say this address may write for this
    miner. Verifying is not attributing. With no readable registry at all, the answer is the same —
    a guard that cannot identify must refuse rather than open."""
    sk, pub, address = _identity()
    other, _, other_addr = _identity()
    with Relay("enforce", registry={"dm1abc": other_addr}) as r:
        assert r.deposit(headers=_headers(sk, pub, address))[0] == 401
    with Relay("enforce") as r:
        assert r.deposit(headers=_headers(sk, pub, address))[0] == 401


def test_enforce_refuses_a_signature_made_for_ANOTHER_write():
    """The whole point: the signature travels with its write and authorises no other.

    This is the impersonation the shared token allows today — writing under someone else's key.
    """
    sk, pub, address = _identity()
    headers = _headers(sk, pub, address)
    with Relay("enforce") as r:
        assert r.deposit(body=b'{"result":"cheat"}', headers=headers)[0] == 401
        assert r.deposit(key="j1__dm1victim", headers=headers)[0] == 401
        assert r.stats()["signed_ko"] == 2


def test_enforce_refuses_someone_elses_key():
    sk, pub, address = _identity()
    _, other_pub, _ = _identity()
    headers = _headers(sk, pub, address)
    headers[rs.HEADER_PUBKEY] = base64.b64encode(other_pub).decode()
    with Relay("enforce") as r:
        assert r.deposit(headers=headers)[0] == 401


@pytest.mark.parametrize("field", list(rs.HEADERS))
def test_enforce_refuses_an_INCOMPLETE_header_set(field):
    """Each field is load-bearing: dropping any single one must refuse, and say which."""
    sk, pub, address = _identity()
    headers = _headers(sk, pub, address)
    headers.pop(field)
    with Relay("enforce") as r:
        code, payload = r.deposit(headers=headers)
        assert code == 401
        assert field.encode() in payload, f"the refusal must name {field}"


def test_an_unreadable_signature_does_not_BRING_DOWN_the_relay():
    """Malformed input arrives unauthenticated: it must be a verdict, never an outage."""
    sk, pub, address = _identity()
    headers = _headers(sk, pub, address)
    headers[rs.HEADER_SIG] = "not base64 at all !!"
    with Relay("enforce", registry={"dm1abc": address}) as r:
        assert r.deposit(headers=headers)[0] == 401
        assert r.deposit(headers=_headers(sk, pub, address))[0] == 200, "the relay must still serve"


def test_the_mode_is_published_NEXT_TO_its_counters():
    """`signed_ok: 0` means opposite things under `off` and under `enforce`."""
    with Relay("observe") as r:
        assert r.stats()["mode"] == "observe"


def test_an_unknown_mode_refuses_to_START():
    """A typo must not silently mean `off` — that is a disarmed guard nobody can see."""
    os.environ["DENDRA_RELAY_SIGN"] = "enfoce"      # the plausible typo
    try:
        with pytest.raises(SystemExit):
            importlib.reload(importlib.import_module("relay"))
    finally:
        os.environ["DENDRA_RELAY_SIGN"] = "off"
        importlib.reload(importlib.import_module("relay"))

# -- A reveal is signed by its writer and keyed by its reader --------------------------------------
#
# Attribution reads the key, and for `reveal` the key names the wrong party. `_miner_of_key` takes
# the segment after the last `__`, which is right for `res/<jid>__<mid>` (the miner that answers) and
# for `pub`/`attest` (the key is the identifier). A reveal is keyed `<jid>__<recipient>`
# (`reveal_helpers.py` seals one copy per committee member), so the segment names the juror the copy is
# addressed to — while the writer is the primary.
#
# Measured against the shipped server in `enforce`: the primary signing its own reveal gets 401; the
# recipient signing the very same deposit gets 200. The signature path therefore demands the key of the
# party that is supposed to read the artifact.
#
# Not a live outage, and saying otherwise would be the overclaim. `DENDRA_RELAY_SIGN` defaults to
# `off` and nothing under `deploy/` or `docker/` sets it, so today the token gates these writes and
# honest deposits pass. What this pins is a trap laid on the exact upgrade path the design plans: the
# per-route policy exists so a joiner without the shared secret can still work, and its own comment
# says "`reveal` matters most: it is the primary's obligation, and a sampled job with no reveal has no
# artifact to judge, so its held fee never resolves". Turning `enforce` on would strand precisely that.
#
# Pinned, not fixed — the fix needs knowledge the relay does not have. Attributing a reveal to its
# writer means either changing the key shape (and every reader that fetches `<jid>__<my_id>`), or
# learning from the chain which miner is the primary of that job. Accepting "any registered miner"
# instead would let a stranger occupy a reveal key before the primary does, and write-once would then
# lock the honest deposit out — trading a refusal for a squat. When it lands, the first case flips.

def _reveal_identities():
    prim = _identity()
    juror = _identity()
    return prim, juror


def test_enforce_ACCEPTS_the_primary_that_writes_its_own_reveal(monkeypatch=None):
    """A reveal key now names its author as the last segment, so the relay attribution
    (the segment after the last `__`) finally designates the party that writes.

    Before, the key was `<jid>__<recipient>`: signed by the primary, keyed by its reader. The primary
    signing its own reveal got 401, and the recipient signing the same deposit got 200 -- the exact
    inverse of what is needed. Inert while `DENDRA_RELAY_SIGN` is `off`, but it was a trap laid on the
    upgrade path the per-route policy exists to open."""
    (sk_p, pub_p, addr_p), (_, _, addr_j) = _reveal_identities()
    registry_ = {"dm1primary": addr_p, "dm1juror": addr_j}
    key_ = "j1__dm1juror__dm1primary"   # sealed for the juror, written by the primary, which ends it
    with Relay("enforce", registry=registry_) as r:
        code, _ = r.deposit(kind="reveal", key=key_,
                            headers=_headers(sk_p, pub_p, addr_p, kind="reveal", key=key_,
                                             miner="dm1primary"))
        assert code == 200, "the author of a reveal must be able to deposit it through the signed path"


def test_enforce_REFUSES_the_recipient_that_writes_someone_elses_reveal():
    """The counterpart, and the one that makes the fix useful rather than merely different: under the
    old shape the recipient could deposit -- hence squat the slot the primary had to fill, which leaves
    an audit with no judgeable reveal. It no longer can."""
    (_, _, addr_p), (sk_j, pub_j, addr_j) = _reveal_identities()
    registry_ = {"dm1primary": addr_p, "dm1juror": addr_j}
    key_ = "j1__dm1juror__dm1primary"
    with Relay("enforce", registry=registry_) as r:
        code, _ = r.deposit(kind="reveal", key=key_,
                            headers=_headers(sk_j, pub_j, addr_j, kind="reveal", key=key_,
                                             miner="dm1juror"))
        assert code == 401, "the recipient is not the author: it does not fill the slot"

def test_the_attribution_rule_is_UNIFORM_across_kinds():
    """The invariant, pinned once for every kind: the last segment is the author.

    This case replaces the one showing the recipient accepted on a reveal under `<jid>__<mid>`. That
    shape is no longer written by anything, and a case pinning a state the code can
    no longer reach measures nothing: it freezes a fixture, not a behaviour.
    What deserves holding is that the rule has no per-kind exception -- a rule without exceptions
    cannot forget one, and that is the whole gain of the shape change."""
    (sk_p, pub_p, addr_p), (_, _, addr_j) = _reveal_identities()
    registry_ = {"dm1primary": addr_p, "dm1juror": addr_j}
    with Relay("enforce", registry=registry_) as r:
        for kind, key_ in (("res", "j1__dm1primary"),
                          ("reveal", "j1__dm1juror__dm1primary")):
            code, _ = r.deposit(kind=kind, key=key_,
                                headers=_headers(sk_p, pub_p, addr_p, kind=kind, key=key_,
                                                 miner="dm1primary"))
            assert code == 200, (
                "%s: the last segment names the author, so the author deposits" % kind)

def test_the_same_writer_is_accepted_on_a_kind_whose_key_names_it():
    """The control. Identical identity, identical signing code, on `res/<jid>__<mid>` where the key
    segment is the writer: accepted. Without this the two cases above could be read as a broken
    signature path rather than a mismatched key shape."""
    sk, pub, address = _identity()
    with Relay("enforce", registry={"dm1abc": address}) as r:
        assert r.deposit(headers=_headers(sk, pub, address))[0] == 200
