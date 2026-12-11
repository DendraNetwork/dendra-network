# -*- coding: utf-8 -*-
"""The miner daemon's loop, driven through main() for many passes on a clock the test moves.

What is pinned, each half with its counterpart:
  * A failing request is remembered (JOB_FAILURES, a file of its own, never the commitment journal): a request whose
    inference always fails costs job_max_attempts() generations (not one per pass) when the engine answers a
    test request after each failure; while the engine itself is silent, nothing is given up, and the retries still
    wait their pauses. A refused deposit keeps its sealed response and replays that deposit, never the inference.
    A refused resumption waits its pause instead of a transaction per pass.
  * The newest requests first, and a stale one is not served: the age is read in `job<milliseconds>`, an illegible
    age is served, and the filter never touches a journalled commitment. A request this machine's clock calls stale
    is judged again by the chain's clock (the latest block's time), and the younger age decides: a machine clock
    running ahead no longer silences a present miner; with no block time read, this machine's clock decides alone.
  * The availability proof first: at start before the first request, between two requests when a new challenge is
    open, on a clock rather than one pass in four -- and never without a test inference that answered and was
    embedded (an engine that cannot embed commits nothing: it neither proves presence nor gives a request up).
    A registry that could not be read at start does not silence a registered miner; a miner known not registered
    proves nothing.
  * Draining (a file `drain` next to the keys): no proof and no new request, while what was committed is finished.
  * Readers without a default: min_stake, a balance and the anchored VRF key, unread, are None -- never 50 000, 0 or
    "no key".
  * The model a commitment was computed with travels in the journal, and a resumption anchors with it; the served
    model is found in /api/tags with its tag; an empty weights_hash is read again.
  * The encryption key anchored on chain is compared with this node's: a mismatch stops the proofs and is logged,
    and nothing is ever rotated here. It is compared again at a late registration and at the half-hourly reading,
    in the same process: a mismatch fixed on chain resumes the proofs.
  * Owner mode: a reading that failed (registry, min_stake) puts nothing off by the reprint delay.
  * The failures file is pruned only after a listing that was read, and a success clears the failure it follows.
  * A draining miner registers nothing, at start (a restart after its exit) or replayed; one the chain still
    records stays registered; the drain removed, the registration is attempted at the next pass.
  * The work queue is read as this miner's slice (`/list?suffix=`), never the whole network's.
  * The client's declared wait judges an answer late or on time; without one, no verdict.
  * The engine's version is in the heartbeat.
  * Consensus epoch 15 (EpochProbe, KitCli, JudgeSeat): no kit_version and no judge declaration before the chain is
    read as epoch 15; after it, the proof carries the kit's number and the declaration follows the judge role, sent
    once against the chain's reading, never again by a restart; a kit dendrad without the verbs is reported once and never
    retried; a proof below the kit floor settles its challenge until the next process.

The chain, the relay, the engine and the keys are replaced; the loop, its readers and its decisions are the shipped
ones. The subject can be a mutated copy (DENDRA_DAEMON_FILE), so a harness shows each case turn red when the
property it pins is removed.

What this bench does not cover, said here rather than hidden behind a name: a real relay's refusal codes, a real
Ollama (its /api/version and /api/tags are served by a stand-in that answers the documented shape; its embedder is
a stand-in that answers or raises), a real chain's inclusion delays and a real `dendrad status` (a document of the
documented shape), and a client clock behind the real time (its requests carry the time it wrote; a client clock
ahead gives a negative age, which is served).
"""
import http.server
import importlib.util
import json
import os
import sys
import threading
import time
import types
from pathlib import Path

import pytest

HERE = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(HERE))

if os.environ.get("DENDRA_DAEMON_FILE"):
    _spec = importlib.util.spec_from_file_location("miner", os.environ["DENDRA_DAEMON_FILE"])
    md = importlib.util.module_from_spec(_spec)
    sys.modules["miner"] = md
    _spec.loader.exec_module(md)
else:
    import miner as md  # noqa: E402

from modea import crypto  # noqa: E402

ADDR = "dendra1bench"
MID = "dm1bench"
SUFFIX = "__" + MID
T0 = 1_800_000_000.0
NL = chr(10)
TXH = "AB" * 32
OK_BCAST = '{"code": 0, "txhash": "ABABABABABABABABABABABABABABABABABABABABABABABABABABABABABABABAB"}'
INCLUDED = '{"code": 0, "height": "42", "txhash": "ABABABABABABABABABABABABABABABABABABABABABABABABABABABABABABABAB"}'
REFUSED = '{"code": 7, "txhash": "ABABABABABABABABABABABABABABABABABABABABABABABABABABABABABABABAB", "raw_log": "unauthorized"}'
VSK, VPK = "a" * 128, "b" * 64
CHAL = "c" * 64


class Stop(Exception):
    pass


def jid_at(t):
    """A request identifier made at the time t, the way client.submit_job makes one."""
    return "job%d" % int(t * 1000)


def iso_utc(t):
    """The time t as CometBFT writes `latest_block_time`: RFC 3339, nanoseconds, `Z`."""
    whole = int(t // 1)
    return time.strftime("%Y-%m-%dT%H:%M:%S", time.gmtime(whole)) + ".%09dZ" % int(round((t - whole) * 1e9))


def fresh_chain_clock():
    """The daemon's chain clock as a process starts it: nothing read, nothing said."""
    return {"block_time": None, "mono_at": 0.0, "tried_at": None, "said": False, "unread_said": False}


class Engine:
    """The served model behind presence_probe: answers while `up`, answers empty while `silent`, else raises."""

    def __init__(self, world):
        self.w = world
        self.endpoint = ""

    def generate(self, prompt, max_out=0, temperature=None, timeout_s=None):
        self.w.events.append(("probe", self.w.now))
        if self.w.engine == "up":
            return "ready"
        if self.w.engine == "silent":
            return ""
        raise ConnectionError("engine down")


class Res:
    def __init__(self, n):
        self.content_embed = "0.5,-0.25,%d" % n
        self.prompt_commit = "0.75,%d" % n
        self.in_tok, self.out_tok = 3, 5
        self.sealed_result = types.SimpleNamespace(nonce=bytes([n % 256]) * 24, ct=bytes([7]) * 8)


class Miner:
    def __init__(self, world):
        self.w = world
        self.backend = Engine(world)

    def handle_job(self, jid, eph, sealed, max_out=0):
        w = self.w
        w.generations.append((jid, w.now))
        w.events.append(("infer", jid, w.now))
        w.now += w.gen_s
        if w.on_infer:
            w.on_infer(jid)
        if w.infer_fails(jid):
            raise RuntimeError("generation failed")
        if w.embedder != "up":           # modea/miner.py::Miner._embed_output raises: no commitment can be made
            raise RuntimeError("no embedding")
        return Res(len(w.generations))


class World:
    """The relay, the chain, the engine and the keys around one miner, on a clock the test moves."""

    def __init__(self, tmp_path, monkeypatch, reqs=(), poll=30.0, vsk=False, challenge="", engine="up",
                 enc_anchored=None):
        self.mp = monkeypatch
        self.now = T0
        self.poll = float(poll)
        self.passes, self.max_passes = 0, 1
        self.keydir = tmp_path / "keys"
        self.keydir.mkdir(parents=True, exist_ok=True)
        self.status = tmp_path / "status.json"
        sk, pub = crypto.gen_keypair()
        crypto.save_sk(sk, str(self.keydir / (MID + ".sk")), "")
        self.mypub = pub.hex()
        self.enc_anchored = self.mypub if enc_anchored is None else enc_anchored
        self.reqs, self.order, self.res = {}, [], []
        self.deposits, self.refuse_res = [], 0
        self.commits, self.commit_calls, self.anchor_refuse = {}, [], 0
        self.proofs, self.chal_reads, self.challenge = [], 0, challenge
        self.events, self.generations = [], []
        self.gen_s, self.on_infer, self.on_sleep = 1.0, None, None
        self.infer_fails = lambda jid: False
        self.engine = engine
        self.embedder = "up"              # the embedding a request needs: "up", or anything else for down
        self.vrf = (VSK, VPK) if vsk else ("", "")
        self.whash = ""
        self.backend_name = "mock"
        self.miner = Miner(self)
        self.reg = md.PRESENT             # the registry: PRESENT, ABSENT or UNREAD (`reg_at`, a callable, wins)
        self.reg_at = None
        self.faucet_calls, self.creates, self.create_registers = [], 0, False
        self.listing_fails = False        # the relay's listing answers its failure value ({})
        self.listing_suffixes = []        # the `suffix` of every listing the loop asked for
        self.chain_offset = None          # the latest block's time minus this clock; None = `dendrad status` unread
        self.status_reads = 0
        # The chain's epoch and this kit's dendrad (miner.EpochProbe, KitCli, JudgeSeat): an epoch 14 chain and
        # an epoch 14 dendrad unless a case says otherwise.
        self.plan_height = 0              # `query upgrade applied`: a height, 0 answers {} (never ran), None fails
        self.jobs_version = 1             # `query upgrade module-versions jobs`; None fails
        self.cli = {"declare-judge": False, "--kit-version": False, "miner-judge": False}
        self.declared = False             # the chain's judge declaration for MID (`query jobs miner-judge`)
        self.declarations, self.proof_flags, self.helps = [], [], []
        self.proof_refuse = ""            # a raw_log the chain refuses every proof with; "" accepts
        for j in reqs:
            self.add(j)
        self._patch()

    def add(self, jid, **extra):
        key = jid + SUFFIX
        body = {"client_eph_pk": "00" * 32, "nonce": "00" * 24, "ct": "00" * 8, "max_out": 0}
        body.update(extra)
        self.reqs[key] = body
        if key not in self.order:
            self.order.append(key)
        return key

    def _patch(self):
        mp = self.mp
        mp.setenv("DENDRA_CONFINE", "0")
        mp.setenv("DENDRA_STATUS_FILE", str(self.status))
        for v in ("DENDRA_JOB_MAX_ATTEMPTS", "DENDRA_REQUEST_MAX_AGE_S", "DENDRA_SLOT", "DENDRA_PRESENCE_PROBE_S",
                  "DENDRA_MINER_JUDGE"):
            mp.delenv(v, raising=False)
        md._STATUS.clear()
        mp.setattr(md, "_STATUS_WARNED", False)
        mp.setattr(md, "_COMMITS", {"commits_anchored": 0, "commits_refused": 0})
        mp.setattr(md, "_COMMITS_SENT", set())
        mp.setattr(md, "_JOB_COUNTS", {k: 0 for k in md._JOB_COUNTS})
        mp.setattr(md, "_ENGINE", {"answered_at": 0.0, "unanswered_at": 0.0})
        mp.setattr(md, "_PROBE_STATE", {"failed_at": 0.0, "said_for": "", "bad_bound_said": False})
        mp.setattr(md, "_ENV_SAID", set())
        mp.setattr(md, "_CHAIN_CLOCK", fresh_chain_clock(), raising=False)
        mp.setattr(md, "answer_embedding", self.embed, raising=False)
        mp.setattr(md, "faucet_fund_classified", self.faucet)
        mp.setattr(md, "PAYOUT_ADDRESS", "")
        mp.setattr(md, "MODEL_ID", "")
        mp.setattr(md, "time", types.SimpleNamespace(time=lambda: self.now, monotonic=lambda: self.now,
                                                     sleep=self.sleep))
        mp.setattr(md, "keys_addr", lambda name, keydir=None: ADDR)
        mp.setattr(md, "align_identity", lambda name, addr, owner="": MID)
        mp.setattr(md, "decide_owner", lambda mid, addr, configured=None, read=None: "")
        mp.setattr(md.relay_signature, "address_from_key", lambda *a, **k: ADDR)
        mp.setattr(md.relay, "set_sign_key", lambda name: None)
        mp.setattr(md.relay, "listing", self.listing)
        mp.setattr(md.relay, "get", self.get)
        mp.setattr(md.relay, "put", self.put)
        mp.setattr(md, "model_weights_hash", lambda: self.whash)
        mp.setattr(md, "vrf_identity", lambda keydir, mid: self.vrf)
        mp.setattr(md, "miner_operator", lambda mid: ADDR)
        mp.setattr(md, "registry_record", self.record)
        mp.setattr(md, "pick_backend", lambda want: self.backend_name)
        # No real memory thread in these benches (it would outlive its main() and read this machine): the cases of
        # the judge's memory install their own (StubWatch).
        mp.setattr(md, "memwatch_for", lambda role_on: None)
        mp.setattr(md, "Miner", lambda *a, **k: self.miner)
        mp.setattr(md, "query", self.query)
        mp.setattr(md, "run", self.run)
        mp.setattr(md, "run_rc", self.run_rc)
        mp.setattr(md, "tx_from", self.tx_from)
        mp.setattr(md, "subprocess", types.SimpleNamespace(
            run=lambda *a, **k: types.SimpleNamespace(returncode=0, stdout="ab" * 80)))

    # -- the embedder and the faucet ----------------------------------------------------------------------
    def embed(self, text, backend=None):
        self.events.append(("embed", self.now))
        if self.embedder != "up":
            raise RuntimeError("DENDRA_EMBED_MODE=backend but the backend provides no embedding")
        return "0.1,0.2"

    def faucet(self, url, addr):
        self.faucet_calls.append(self.now)
        return False, "rate limited", "ip_quota"

    # -- the relay ----------------------------------------------------------------------------------------
    def listing(self, base, suffix=None):
        """relay_client.listing: the whole queue, or the keys ending with `suffix` (every kind named, even empty)."""
        self.listing_suffixes.append(suffix)
        if self.listing_fails:
            return {}
        doc = {"req": list(self.order), "res": list(self.res), "pub": []}
        if suffix:
            doc = {k: [x for x in v if x.endswith(suffix)] for k, v in doc.items()}
        return doc

    def get(self, base, kind, key, retries=1):
        return dict(self.reqs[key]) if kind == "req" and key in self.reqs else None

    def put(self, base, kind, key, obj, **kw):
        if kind != "res":
            return True
        self.deposits.append((key, json.dumps(obj, sort_keys=True), self.now))
        if self.refuse_res > 0:
            self.refuse_res -= 1
            self.events.append(("deposit-refused", key, self.now))
            return False
        if key not in self.res:
            self.res.append(key)
        self.events.append(("deposit", key, self.now))
        return True

    # -- the chain ----------------------------------------------------------------------------------------
    def record(self, mid):
        state = self.reg_at(self.now) if self.reg_at else self.reg
        if state == md.UNREAD:
            return md.UNREAD, {"why": "connection refused"}
        if state == md.ABSENT:
            return md.ABSENT, {}
        return md.PRESENT, {"creator": ADDR, "operator": ADDR, "region": "eu", "stake": 1_000_000,
                            "enc_pubkey": self.enc_anchored, "vrf_pubkey": self.vrf[1]}

    def query(self, sub, *pos, flags=()):
        if sub == "get-avail-challenge":
            self.chal_reads += 1
            return json.dumps({"challenge": self.challenge, "epoch": "3"})
        if sub == "params":
            return json.dumps({"params": {"min_stake": "1000000"}})
        if sub == "get-commit":
            assert flags == ("--output", "json")
            return json.dumps({"commit": {"result_commit": self.commits[pos[0]]}
                               if pos[0] in self.commits else None})
        if sub == "get-miner":
            return json.dumps({"miner": {}})
        return ""

    def run(self, c, t=None, stdin=""):
        if list(c[:3]) == ["dendrad", "query", "tx"]:
            return INCLUDED
        if list(c[:2]) == ["dendrad", "status"]:
            self.status_reads += 1
            if self.chain_offset is None:
                return "Error: post failed: connection refused"
            return json.dumps({"node_info": {}, "sync_info": {
                "latest_block_height": "42", "latest_block_time": iso_utc(self.now + self.chain_offset),
                "catching_up": False}})
        return ""

    def tx_from(self, frm, sub, *pos, flags=()):
        if sub == "create-miner":
            self.creates += 1
            if self.create_registers:
                self.reg = md.PRESENT
                return OK_BCAST
            return ""
        if sub == "create-commit":
            self.commit_calls.append((pos[0], pos, list(flags), self.now))
            self.events.append(("commit", pos[0], self.now))
            if self.anchor_refuse > 0:
                self.anchor_refuse -= 1
                return REFUSED
            self.commits[pos[0]] = pos[2]
            return OK_BCAST
        if sub == "prove-availability":
            self.proofs.append((pos[1], self.now))
            self.proof_flags.append(list(flags))
            self.events.append(("prove", pos[1], self.now))
            if self.proof_refuse:
                return json.dumps({"txhash": TXH, "code": 18, "raw_log": self.proof_refuse})
            return OK_BCAST
        if sub == "declare-judge":
            self.declarations.append((pos[1], self.now))
            self.declared = pos[1] == "true"
            return OK_BCAST
        return ""

    def run_rc(self, c, t=None):
        """miner.run_rc: the help of a verb (the shapes the epoch 14 and 15 binaries print), the upgrade
        module's two answers, and the declaration's read."""
        c = [str(x) for x in c]
        if c[-1] == "--help":
            base, verb = c[1:-2], c[-2]
            self.helps.append(verb)
            if not self.cli.get(verb, True):
                return 0, NL.join(["Usage:", "  " + " ".join(["dendrad"] + base) + " [flags]", ""]), ""
            flags = ["      --kit-version uint"] if verb == "prove-availability" and self.cli["--kit-version"] else []
            return 0, NL.join(["Usage:", "  " + " ".join(["dendrad"] + base + [verb]) + " [flags]", "",
                               "Flags:"] + flags), ""
        if c[1:4] == ["query", "upgrade", "applied"]:
            if self.plan_height is None:
                return 1, "", "post failed: connection refused"
            return 0, json.dumps({"height": str(self.plan_height)} if self.plan_height else {}), ""
        if c[1:4] == ["query", "upgrade", "module-versions"]:
            if self.jobs_version is None:
                return 1, "", "post failed: connection refused"
            return 0, json.dumps({"module_versions": [{"name": "jobs", "version": str(self.jobs_version)}]}), ""
        if c[1:4] == ["query", "jobs", "miner-judge"]:
            return 0, json.dumps({"declared": True, "declared_height": "40"} if self.declared else {}), ""
        return 1, "", "the bench answers no other command"

    # -- the clock ----------------------------------------------------------------------------------------
    def sleep(self, s):
        self.now += s
        if s == self.poll:
            self.passes += 1
            if self.on_sleep:
                self.on_sleep(self.passes)
            if self.passes >= self.max_passes:
                raise Stop()

    def go(self, passes=1, once=False):
        argv = ["miner.py", "--id", MID, "--relay", "http://relay.invalid", "--keydir", str(self.keydir),
                "--poll", str(self.poll)]
        if once:
            argv.append("--once")
        self.mp.setattr(sys, "argv", argv)
        self.passes, self.max_passes = 0, passes
        try:
            md.main()
        except Stop:
            pass
        return self

    def hb(self):
        return json.loads(self.status.read_text(encoding="utf-8"))

    def failures(self):
        p = self.keydir / md.JOB_FAILURES
        return json.loads(p.read_text(encoding="utf-8")) if p.exists() else {}

    def kinds(self, kind):
        return [e for e in self.events if e[0] == kind]


# == A failing request is remembered =======================================================================
def test_an_inference_that_always_fails_costs_max_attempts_generations(tmp_path, monkeypatch, capsys):
    w = World(tmp_path, monkeypatch, reqs=["jobalpha"])
    w.infer_fails = lambda jid: True
    w.go(passes=200)                      # 200 passes of 30 s: well past every pause
    gens = [t for _, t in w.generations]
    assert len(gens) == md.job_max_attempts() == 3, (
        "one generation per failure counted, never one per pass: %d over %d passes" % (len(gens), w.passes))
    assert gens[1] - gens[0] >= md.JOB_RETRY_PAUSES_S[0] and gens[2] - gens[1] >= md.JOB_RETRY_PAUSES_S[1]
    assert len(w.kinds("probe")) == 3, "the engine is asked a test request after each failure"
    hb = w.hb()
    assert (hb["inference_failed"], hb["abandoned"], hb["deposit_refused"]) == (3, 1, 0)
    entry = w.failures()["jobalpha" + SUFFIX]
    assert entry["abandoned"] is True and entry["counted"] == 3 and entry["kind"] == "inference"
    out = capsys.readouterr().out
    assert out.count("abandoned after 3 failed inferences") == 1
    assert md._read_journal(w.keydir) == {}, "a failure is never written into the commitment journal"


def test_DENDRA_JOB_MAX_ATTEMPTS_sets_the_count(tmp_path, monkeypatch):
    w = World(tmp_path, monkeypatch, reqs=["jobalpha"])
    monkeypatch.setenv("DENDRA_JOB_MAX_ATTEMPTS", "2")
    w.infer_fails = lambda jid: True
    w.go(passes=200)
    assert len(w.generations) == 2 and w.hb()["abandoned"] == 1


def test_a_failure_while_the_engine_is_silent_never_gives_the_request_up(tmp_path, monkeypatch, capsys):
    w = World(tmp_path, monkeypatch, reqs=["jobalpha"], engine="down")
    w.infer_fails = lambda jid: True
    w.go(passes=200)                      # 6 000 s
    n = len(w.generations)
    assert w.hb()["abandoned"] == 0 and not w.failures()["jobalpha" + SUFFIX].get("abandoned"), (
        "a failure the engine did not answer around is the engine's: it gives nothing up")
    assert 4 <= n <= 7, "still retried, at the pauses (60, 300, 1800, 1800 s ...): %d generations" % n
    assert n < w.passes / 10, "never one generation per pass"
    assert "so this failure does not count against the request" in capsys.readouterr().out


def test_the_pause_is_read_from_the_file_by_the_next_process(tmp_path, monkeypatch):
    w = World(tmp_path, monkeypatch, reqs=["jobalpha"])
    w.infer_fails = lambda jid: True
    w.go(once=True)
    assert len(w.generations) == 1
    w.now += 10                           # a restart ten seconds later: the pause is not over
    w.go(once=True)
    assert len(w.generations) == 1, "the file kept the pause across the restart"
    w.now += md.JOB_RETRY_PAUSES_S[0]
    w.go(once=True)
    assert len(w.generations) == 2


def test_a_refused_deposit_replays_the_same_sealed_response_never_the_inference(tmp_path, monkeypatch, capsys):
    w = World(tmp_path, monkeypatch, reqs=["jobbeta"])
    w.refuse_res = 1
    w.go(passes=10)
    key = "jobbeta" + SUFFIX
    assert len(w.generations) == 1, "the inference ran once"
    assert len(w.deposits) == 2 and w.deposits[0][1] == w.deposits[1][1], "the same sealed response, twice"
    assert w.deposits[1][2] - w.deposits[0][2] >= md.JOB_RETRY_PAUSES_S[0], "the replay waited its pause"
    assert [c[1][2] for c in w.commit_calls] == [Res(1).content_embed], (
        "the commitment journalled with that response is the one anchored")
    hb = w.hb()
    assert hb["deposit_refused"] == 1 and hb["commits_anchored"] == 1 and hb["inference_failed"] == 0
    assert key not in w.failures() and md._read_journal(w.keydir) == {}
    assert "kept after a refused deposit is now deposited" in capsys.readouterr().out


def test_the_journal_carries_no_retry_schedule(tmp_path, monkeypatch):
    w = World(tmp_path, monkeypatch, reqs=["jobbeta"])
    w.refuse_res = 99
    w.go(once=True)
    key = "jobbeta" + SUFFIX
    assert set(md._pending_commitment(w.keydir, key)) <= {"commit", "pcommit", "ts", "model_id", "weights_hash"}
    entry = w.failures()[key]
    assert entry["kind"] == "deposit" and entry["sealed"]["ct"] == (bytes([7]) * 8).hex()


def test_a_refused_resumption_waits_its_pause(tmp_path, monkeypatch):
    w = World(tmp_path, monkeypatch, poll=3.0)
    key = w.add("jobeps")
    md._journal_commitment(w.keydir, key, "0.1,0.2", "0.3,0.4")
    w.res.append(key)
    w.anchor_refuse = 99
    w.go(passes=30)                       # 90 s
    assert len(w.commit_calls) == 2, "one attempt, then one after the first pause: %r" % (
        [round(c[3] - T0) for c in w.commit_calls],)
    assert md._pending_commitment(w.keydir, key)["commit"] == "0.1,0.2", "the commitment stays journalled"


def test_an_entry_for_a_request_the_relay_dropped_is_pruned(tmp_path, monkeypatch):
    w = World(tmp_path, monkeypatch, reqs=["jobalpha"])
    w.infer_fails = lambda jid: True
    w.go(once=True)
    assert "jobalpha" + SUFFIX in w.failures()
    w.order.clear()
    w.reqs.clear()
    w.go(once=True)
    assert w.failures() == {}


def test_an_unreadable_failures_file_retries_as_before(tmp_path, monkeypatch, capsys):
    (tmp_path / md.JOB_FAILURES).write_text("{not json", encoding="utf-8")
    monkeypatch.setattr(md, "_FAILURES_WARNED", {"read": False, "write": False})
    assert md._read_failures(tmp_path) == {} and md._read_failures(tmp_path) == {}
    assert capsys.readouterr().out.count("could not be read") == 1


def test_the_pauses_and_the_abandon_rule():
    f = {}
    e = md.note_job_failure(f, "k", "inference", "X", 1000.0, counted=True)
    assert (e["failures"], e["counted"], e["next_at"]) == (1, 1, 1060.0) and not e.get("abandoned")
    e = md.note_job_failure(f, "k", "inference", "X", 1100.0, counted=False)
    assert (e["failures"], e["counted"], e["next_at"]) == (2, 1, 1400.0)
    assert md.job_due(e, 1399.0) is False and md.job_due(e, 1400.0) is True
    md.note_job_failure(f, "k", "inference", "X", 1500.0, counted=True)
    e = md.note_job_failure(f, "k", "inference", "X", 3400.0, counted=True)
    assert e["abandoned"] is True and md.job_due(e, 10 ** 12) is False
    e = md.note_job_failure(f, "k", "deposit", "refused", 4000.0, sealed={"ct": "00"})
    assert (e["kind"], e["failures"], e["counted"]) == ("deposit", 1, 0) and not e.get("abandoned")
    for _ in range(9):
        e = md.note_job_failure(f, "k", "deposit", "refused", 5000.0)
    assert not e.get("abandoned") and e["next_at"] == 5000.0 + md.JOB_RETRY_PAUSES_S[-1], (
        "a refused deposit is never given up: its commitment is journalled")


# == The newest first, and a stale request is not served ====================================================
def test_the_keys_are_walked_newest_first_with_an_illegible_age_last():
    keys = [jid_at(T0 - 100) + SUFFIX, "jobzeta" + SUFFIX, jid_at(T0 - 5) + SUFFIX, "other__dm1else",
            jid_at(T0 - 50) + SUFFIX, "jobeta" + SUFFIX]
    assert md.newest_first(keys, SUFFIX) == [jid_at(T0 - 5) + SUFFIX, jid_at(T0 - 50) + SUFFIX,
                                             jid_at(T0 - 100) + SUFFIX, "jobeta" + SUFFIX, "jobzeta" + SUFFIX]


def test_the_age_is_read_only_from_job_and_thirteen_digits():
    assert md.request_age_s(jid_at(T0 - 700), T0) == pytest.approx(700, abs=0.01)
    for other in ("job12345", "jobalpha", "job" + "1" * 14, "x" + jid_at(T0)):
        assert md.request_age_s(other, T0) is None, other
    assert md.request_age_s(jid_at(T0 + 30), T0) < 0, "a client clock ahead is read as it is: not stale"


def test_a_stale_request_is_not_served_and_is_counted_once(tmp_path, monkeypatch, capsys):
    w = World(tmp_path, monkeypatch, reqs=[jid_at(T0 - 700)], poll=3.0)   # `dendrad status` does not answer
    w.go(passes=5)
    assert w.generations == [] and w.hb()["requests_stale"] == 1, "no chain clock read: this machine's decides"
    out = capsys.readouterr().out
    assert out.count("not served, made") == 1
    assert out.count("the chain's clock could not be read") == 1, "the missing second opinion is logged, once"


def test_the_newer_request_is_served_first(tmp_path, monkeypatch):
    old, new = jid_at(T0 - 100), jid_at(T0 - 50)
    w = World(tmp_path, monkeypatch, reqs=[old, new])
    w.go(once=True)
    assert [j for j, _ in w.generations] == [new, old]


def test_an_illegible_age_is_served(tmp_path, monkeypatch):
    w = World(tmp_path, monkeypatch, reqs=["jobgamma", jid_at(T0 - 700)])
    w.go(once=True)
    assert [j for j, _ in w.generations] == ["jobgamma"]


def test_a_journalled_commitment_is_anchored_however_old(tmp_path, monkeypatch):
    w = World(tmp_path, monkeypatch)
    key = w.add(jid_at(T0 - 90_000))
    md._journal_commitment(w.keydir, key, "0.1,0.2", "0.3,0.4")
    w.res.append(key)
    w.go(once=True)
    assert [c[0] for c in w.commit_calls] == [key] and w.hb()["requests_stale"] == 0


def test_the_age_filter_never_touches_a_journalled_request_whatever_its_path(tmp_path, monkeypatch):
    """Two journalled requests made long ago, neither of whose responses reached the relay: one whose refused
    deposit kept its sealed response (replayed), one whose kept response was lost with its file (served again, as
    before the file existed). Neither is dropped as stale: the filter is for new requests only."""
    w = World(tmp_path, monkeypatch)
    kept = w.add(jid_at(T0 - 90_000))
    lost = w.add(jid_at(T0 - 80_000))
    md._journal_commitment(w.keydir, kept, "0.1,0.2", "0.3,0.4")
    md._journal_commitment(w.keydir, lost, "0.5,0.6", "0.7,0.8")
    md._write_failures(w.keydir, {kept: {"kind": "deposit", "failures": 1, "counted": 0, "next_at": 0,
                                         "sealed": {"nonce": "00", "ct": "11", "in_tok": 1, "out_tok": 1}}})
    w.go(once=True)
    sealed = json.dumps({"nonce": "00", "ct": "11", "in_tok": 1, "out_tok": 1}, sort_keys=True)
    assert [d[1] for d in w.deposits if d[0] == kept] == [sealed], "the kept response is deposited, as kept"
    assert [j for j, _ in w.generations] == [lost[: -len(SUFFIX)]], "the lost one is served again, never dropped"
    assert w.hb()["requests_stale"] == 0


def test_DENDRA_REQUEST_MAX_AGE_S_sets_the_age_and_a_bad_value_is_said(tmp_path, monkeypatch, capsys):
    w = World(tmp_path, monkeypatch, reqs=[jid_at(T0 - 700)])
    monkeypatch.setenv("DENDRA_REQUEST_MAX_AGE_S", "1000")
    w.go(once=True)
    assert len(w.generations) == 1
    w2 = World(tmp_path / "b", monkeypatch, reqs=[jid_at(T0 - 700)])
    monkeypatch.setenv("DENDRA_REQUEST_MAX_AGE_S", "ten minutes")
    w2.go(passes=3)
    assert w2.generations == [], "a value that is not a number falls back to the default, not to 'no limit'"
    assert capsys.readouterr().out.count("DENDRA_REQUEST_MAX_AGE_S='ten minutes' is not a positive number") == 1


# == The availability proof first, and never without a probe ================================================
def _order(w):
    return [e[0] for e in w.events if e[0] in ("prove", "infer")]


def test_at_start_the_proof_comes_before_the_first_request(tmp_path, monkeypatch):
    w = World(tmp_path, monkeypatch, reqs=["jobalpha"], vsk=True, challenge=CHAL)
    w.go(once=True)
    assert _order(w) == ["prove", "infer"]
    assert w.hb()["presence"]["result"] == "proven"


def test_a_new_challenge_between_two_requests_is_proven_before_the_next(tmp_path, monkeypatch):
    w = World(tmp_path, monkeypatch, reqs=[jid_at(T0 - 60), jid_at(T0 - 30)], vsk=True, challenge="")
    w.gen_s = md.AVAIL_CHECK_S + 10

    def open_window(jid):
        w.challenge = CHAL
    w.on_infer = open_window
    w.go(once=True)
    assert _order(w) == ["infer", "prove", "infer"], "the new window is proven before the next request"


def test_a_window_opening_while_the_queue_is_empty_is_proven_at_the_head_of_a_pass(tmp_path, monkeypatch):
    w = World(tmp_path, monkeypatch, poll=3.0, vsk=True, challenge="")
    opened = {}

    def open_window(n):
        if n == 2:
            w.challenge, opened["at"] = CHAL, w.now
    w.on_sleep = open_window
    w.go(passes=20)
    assert [c for c, _ in w.proofs] == [CHAL]
    assert w.proofs[0][1] - opened["at"] <= md.AVAIL_CHECK_S + w.poll, "on the clock, with no request to wait for"


def test_no_proof_without_a_test_inference_that_answered(tmp_path, monkeypatch):
    for state in ("silent", "down"):
        w = World(tmp_path / state, monkeypatch, vsk=True, challenge=CHAL, engine=state)
        w.go(passes=20)
        assert w.proofs == [], "%s: a model that does not answer proves no presence" % state
        assert w.kinds("probe"), "%s: the test inference was asked" % state
        assert w.hb()["presence"]["result"] == "model did not answer"


def test_the_challenge_is_read_on_a_clock_not_every_pass(tmp_path, monkeypatch):
    w = World(tmp_path, monkeypatch, poll=3.0, vsk=True, challenge="")
    w.go(passes=40)                      # 120 s
    expected = 1 + int((w.now - T0) // md.AVAIL_CHECK_S)
    assert expected - 1 <= w.chal_reads <= expected, (w.chal_reads, expected)


# == The drain ============================================================================================
def test_draining_proves_nothing_and_takes_no_new_request_but_finishes_its_commitments(tmp_path, monkeypatch,
                                                                                         capsys):
    w = World(tmp_path, monkeypatch, reqs=["jobdelta"], vsk=True, challenge=CHAL)
    pending = w.add("jobeps")
    md._journal_commitment(w.keydir, pending, "0.1,0.2", "0.3,0.4")
    w.res.append(pending)
    (w.keydir / md.DRAIN_FILE).write_text("", encoding="utf-8")
    w.go(passes=4)
    assert w.proofs == [] and w.generations == [], "no proof and no new request while draining"
    assert [c[0] for c in w.commit_calls] == [pending], "a journalled commitment is still anchored"
    hb = w.hb()
    assert hb["draining"] is True and hb["presence"]["result"] == "not attempted"
    assert "starts draining" in capsys.readouterr().out


def test_a_drain_removed_resumes_and_is_said(tmp_path, monkeypatch, capsys):
    w = World(tmp_path, monkeypatch, reqs=["jobdelta"])
    drain = w.keydir / md.DRAIN_FILE
    drain.write_text("", encoding="utf-8")
    w.on_sleep = lambda n: drain.unlink() if n == 2 else None
    w.go(passes=4)
    assert [j for j, _ in w.generations] == ["jobdelta"] and w.hb()["draining"] is False
    assert "no longer draining" in capsys.readouterr().out


def test_drain_state_has_three_answers(tmp_path, monkeypatch):
    assert md.drain_state(tmp_path, prev=True) is False
    (tmp_path / md.DRAIN_FILE).write_text("", encoding="utf-8")
    assert md.drain_state(tmp_path, prev=False) is True
    monkeypatch.setattr(md.os, "lstat", lambda p: (_ for _ in ()).throw(PermissionError("denied")))
    assert md.drain_state(tmp_path, prev=True) is True and md.drain_state(tmp_path, prev=False) is False, (
        "a state that cannot be read keeps the one it had")


# == Readers without a default ============================================================================
@pytest.mark.parametrize("out, want", [
    (json.dumps({"params": {"min_stake": "1000000"}}), 1_000_000),
    (json.dumps({"params": {}}), 0),                                  # read, and proto3 omits a zero
    ('{"params": {"min_stake": "1000", "avail_epoch_blocks": "288"}}', 1000),
    ("params:" + NL + "  allow:" + NL + "  - a" + NL + '  min_stake: "5"', None),   # not flat: not read
    ("Error: rpc error: code = Unavailable desc = connection refused", None),
    ("", None),
    (json.dumps({"params": {"min_stake": "many"}}), None),
])
def test_min_stake_is_read_or_none_never_a_default(monkeypatch, out, want):
    monkeypatch.setattr(md, "query", lambda sub, *p, flags=(): out)
    assert md.chain_min_stake() == want


def test_an_unread_min_stake_registers_nothing_and_asks_the_faucet_nothing(tmp_path, monkeypatch, capsys):
    calls = []
    monkeypatch.setattr(md, "registry_record", lambda mid: (md.ABSENT, {}))
    monkeypatch.setattr(md, "query", lambda sub, *p, flags=(): "Error: connection refused")
    monkeypatch.setattr(md, "faucet_fund_classified", lambda url, addr: calls.append("faucet") or (True, "", ""))
    monkeypatch.setattr(md, "tx_from", lambda *a, **k: calls.append("tx") or "")
    a = types.SimpleNamespace(id=MID, faucet="http://f", keydir=str(tmp_path))
    assert md.register_attempt(a, ADDR, "ab" * 32, "") == (md.UNREAD, "params_unread")
    out = capsys.readouterr().out
    assert calls == [] and "min_stake could not be read" in out
    assert "ready" not in out and "create-miner" not in out, "deploy/join.sh::wait_healthy reads those words"


@pytest.mark.parametrize("out, want", [
    (json.dumps({"balances": [{"denom": "udndr", "amount": "123"}]}), 123),
    (json.dumps({"balances": [{"denom": "other", "amount": "9"}]}), 0),
    (json.dumps({"balances": [], "pagination": {}}), 0),
    (json.dumps({"pagination": {}}), 0),                              # proto3 omits an empty list
    ("Error: rpc error: code = Unavailable", None),
    (json.dumps({"balances": [{"denom": "udndr", "amount": "lots"}]}), None),
])
def test_a_balance_is_read_or_none(monkeypatch, out, want):
    monkeypatch.setattr(md, "run", lambda c, t=None, stdin="": out)
    assert md.bal_token(ADDR) == want


def test_owner_mode_asks_the_faucet_nothing_for_a_balance_it_could_not_read(tmp_path, monkeypatch, capsys):
    faucet, prepared = [], []
    monkeypatch.setenv("DENDRA_STATUS_FILE", str(tmp_path / "status.json"))
    monkeypatch.setattr(md, "registry_record", lambda mid: (md.ABSENT, {}))
    monkeypatch.setattr(md, "bal_token", lambda who: None)
    monkeypatch.setattr(md, "faucet_fund", lambda url, who: faucet.append(who) or (True, ""))
    monkeypatch.setattr(md, "owner_prepare", lambda *a, **k: prepared.append(a[1]) or (True, "         ok"))
    a = types.SimpleNamespace(id=MID, keydir=str(tmp_path), faucet="http://f", once=True)
    monkeypatch.setattr(md, "_registration_stake", lambda: 1000)
    assert md.owner_wait(a, ADDR, "dendra1owner", "ab" * 32, "", sleep=lambda s: None) is False
    assert faucet == [] and prepared == ["create-miner"]
    assert "has no funds" not in capsys.readouterr().out, "an unread balance is not an empty account"
    monkeypatch.setattr(md, "_registration_stake", lambda: None)
    prepared.clear()
    md.owner_wait(a, ADDR, "dendra1owner", "ab" * 32, "", sleep=lambda s: None)
    assert prepared == [] and "min_stake could not be read" in capsys.readouterr().out


def test_an_unread_vrf_key_is_never_announced_missing(monkeypatch):
    monkeypatch.setattr(md, "registry_record", lambda mid: (md.UNREAD, {"why": "node down"}))
    assert md.miner_vrf_onchain(MID) is None
    assert md.vrf_key_notice(MID, VPK, None) == ""
    monkeypatch.setattr(md, "registry_record", lambda mid: (md.PRESENT, {"creator": ADDR, "operator": ADDR}))
    assert md.miner_vrf_onchain(MID) == "", "a record read without the field: proto3's empty string"
    assert "NO VRF KEY anchored on chain" in md.vrf_key_notice(MID, VPK, "")
    assert "VRF key mismatch" in md.vrf_key_notice(MID, VPK, "d" * 64)
    assert md.vrf_key_notice(MID, VPK, VPK.upper()) == ""


def test_main_says_nothing_about_a_vrf_key_it_could_not_read(tmp_path, monkeypatch, capsys):
    w = World(tmp_path, monkeypatch, vsk=True)
    monkeypatch.setattr(md, "miner_vrf_onchain", lambda mid: None)
    w.go(once=True)
    out = capsys.readouterr().out
    assert "NO VRF KEY" not in out and "VRF key mismatch" not in out


# == The model a commitment was computed with =============================================================
def test_a_resumption_anchors_with_the_journalled_model_never_the_current_one(tmp_path, monkeypatch):
    w = World(tmp_path, monkeypatch)
    key = w.add("jobeps")
    md._journal_commitment(w.keydir, key, "0.1,0.2", "0.3,0.4", model_id="m-old", weights_hash="aa" * 32)
    w.res.append(key)
    monkeypatch.setattr(md, "MODEL_ID", "m-new")
    w.go(once=True)
    assert w.commit_calls[0][2] == ["--model-id", "m-old", "--weights-hash", "aa" * 32]


def test_an_entry_journalled_before_the_model_fields_is_anchored_without_them(tmp_path, monkeypatch):
    w = World(tmp_path, monkeypatch)
    key = w.add("jobeps")
    md._journal_commitment(w.keydir, key, "0.1,0.2", "0.3,0.4")
    w.res.append(key)
    monkeypatch.setattr(md, "MODEL_ID", "m-new")
    w.go(once=True)
    assert w.commit_calls[0][2] == []


def test_the_first_attempt_journals_the_flags_it_anchors_with(tmp_path, monkeypatch):
    w = World(tmp_path, monkeypatch, reqs=["jobalpha"])
    monkeypatch.setattr(md, "MODEL_ID", "m-x")
    w.whash = "cc" * 32
    w.anchor_refuse = 3
    w.go(once=True)
    entry = md._pending_commitment(w.keydir, "jobalpha" + SUFFIX)
    assert (entry.get("model_id"), entry.get("weights_hash")) == ("m-x", "cc" * 32)
    assert all(c[2] == md._journal_flags(entry) for c in w.commit_calls) and len(w.commit_calls) == 3


def test_an_empty_weights_hash_is_read_again(tmp_path, monkeypatch):
    w = World(tmp_path, monkeypatch, reqs=["jobone"])
    monkeypatch.setattr(md, "MODEL_ID", "m-x")

    def later(n):
        if n == 3:
            w.whash = "dd" * 32
        if n == 12:                       # 360 s after the start: past WHASH_RETRY_S
            w.add("jobtwo")
    w.on_sleep = later
    w.go(passes=14)
    assert [c[2] for c in w.commit_calls] == [["--model-id", "m-x"],
                                              ["--model-id", "m-x", "--weights-hash", "dd" * 32]]


class _Srv:
    def __init__(self, routes):
        class H(http.server.BaseHTTPRequestHandler):
            def do_GET(self):
                body = routes.get(self.path)
                if body is None:
                    self.send_response(404)
                    self.end_headers()
                    return
                data = json.dumps(body).encode()
                self.send_response(200)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(data)))
                self.end_headers()
                self.wfile.write(data)

            def log_message(self, *a):
                pass
        self.httpd = http.server.ThreadingHTTPServer(("127.0.0.1", 0), H)
        self.url = "http://127.0.0.1:%d" % self.httpd.server_address[1]
        threading.Thread(target=self.httpd.serve_forever, daemon=True).start()

    def close(self):
        self.httpd.shutdown()
        self.httpd.server_close()


@pytest.mark.parametrize("model_id, listed, found", [
    ("mistral-nemo", "mistral-nemo:latest", True),       # an untagged name, listed with Ollama's implicit tag
    ("mistral-nemo:latest", "mistral-nemo:latest", True),
    ("qwen3:14b", "qwen3:14b", True),
    ("qwen3", "qwen3:14b", False),                        # another tag is another model
    ("hf.co/user/model", "hf.co/user/model:latest", True),
    ("registry.local:5000/model", "registry.local:5000/model:latest", True),   # a port is not a tag
])
def test_the_served_model_is_found_with_its_tag(monkeypatch, model_id, listed, found):
    srv = _Srv({"/api/tags": {"models": [{"name": listed, "model": listed, "digest": "sha256:" + "e" * 64}]}})
    try:
        monkeypatch.setenv("OLLAMA_ENDPOINT", srv.url)
        monkeypatch.setattr(md, "MODEL_ID", model_id)
        assert md.model_weights_hash() == ("e" * 64 if found else "")
    finally:
        srv.close()


# == The encryption key anchored =========================================================================
def test_the_encryption_key_has_three_states_and_a_mismatch_is_said_once(tmp_path, monkeypatch, capsys):
    monkeypatch.setenv("DENDRA_STATUS_FILE", str(tmp_path / "status.json"))
    md._STATUS.clear()
    rec = {"enc_pubkey": "ff" * 32}
    monkeypatch.setattr(md, "registry_record", lambda mid: (md.PRESENT, dict(rec)))
    st = md.check_enc_key(MID, "11" * 32)
    out = capsys.readouterr().out
    assert st == md.ENC_MISMATCH and out.count("encryption key mismatch") == 1
    assert "--new-enc-pubkey " + "11" * 32 in out and "never taken for you" in out
    assert json.loads((tmp_path / "status.json").read_text())["enc_key"]["state"] == "mismatch"
    assert md.check_enc_key(MID, "11" * 32, st) == md.ENC_MISMATCH and capsys.readouterr().out == ""
    monkeypatch.setattr(md, "registry_record", lambda mid: (md.UNREAD, {"why": "down"}))
    assert md.check_enc_key(MID, "11" * 32, st) == md.ENC_MISMATCH, "unread changes nothing"
    monkeypatch.setattr(md, "registry_record", lambda mid: (md.ABSENT, {}))
    assert md.check_enc_key(MID, "11" * 32, None) is None
    rec["enc_pubkey"] = ("11" * 32).upper()
    monkeypatch.setattr(md, "registry_record", lambda mid: (md.PRESENT, dict(rec)))
    assert md.check_enc_key(MID, "11" * 32, st) == md.ENC_OK
    assert "proofs resume" in capsys.readouterr().out
    rec["enc_pubkey"] = ""
    assert md.check_enc_key(MID, "11" * 32, md.ENC_OK) == md.ENC_UNANCHORED
    assert "no encryption key anchored" in capsys.readouterr().out


def test_no_proof_while_the_encryption_key_differs_and_one_once_it_matches(tmp_path, monkeypatch, capsys):
    w = World(tmp_path / "a", monkeypatch, vsk=True, challenge=CHAL, enc_anchored="ff" * 32)
    w.go(passes=3)
    out = capsys.readouterr().out
    assert w.proofs == [] and out.count("encryption key mismatch for " + MID) == 1
    assert "encryption pubkey is not deposited at the relay" in out
    assert w.hb()["presence"]["result"] == "not attempted"
    w2 = World(tmp_path / "b", monkeypatch, vsk=True, challenge=CHAL)
    w2.go(passes=3)
    assert [c for c, _ in w2.proofs] == [CHAL], "the same world with the key anchored proves"


# == The client's declared wait =========================================================================
def test_the_declared_wait_is_a_positive_number_or_none():
    assert md.declared_wait_s({"wait_s": 240}) == 240.0 and md.declared_wait_s({"wait_s": 1.5}) == 1.5
    for body in ({"wait_s": "240"}, {"wait_s": True}, {"wait_s": 0}, {"wait_s": -3}, {"wait_s": float("inf")},
                 {"wait_s": float("nan")}, {}, None, {"max_out": 768}):
        assert md.declared_wait_s(body) is None, body
    assert md.answer_timing(7.0, 5.0) == "late" and md.answer_timing(5.0, 5.0) == "on_time"
    assert md.answer_timing(3.0, None) is None


def test_an_answer_is_judged_against_the_wait_its_client_declared(tmp_path, monkeypatch, capsys):
    w = World(tmp_path, monkeypatch)
    w.add("jobslow", wait_s=5)
    w.add("jobfree")
    w.gen_s = 7.0
    w.go(once=True)
    hb = w.hb()
    assert (hb["answers_late"], hb["answers_on_time"], hb["answers_wait_undeclared"]) == (1, 0, 1)
    out = capsys.readouterr().out
    assert out.count("past the 5 s its client declared it waits") == 1


def test_the_job_record_carries_the_verdict(tmp_path, monkeypatch):
    w = World(tmp_path, monkeypatch)
    w.add("jobfast", wait_s=240)
    w.go(once=True)
    job = w.hb()["job"]
    assert (job["result"], job["wait_s"], job["late"]) == ("anchored", 240.0, False)
    w2 = World(tmp_path / "b", monkeypatch, reqs=["jobfree"])
    w2.go(once=True)
    job = w2.hb()["job"]
    assert job["wait_s"] is None and job["late"] is None, "no declared wait, no verdict"


# == The engine's version =============================================================================
def test_the_engine_version_is_read_or_said_unread():
    srv = _Srv({"/api/version": {"version": "0.32.1"}})
    try:
        eng = types.SimpleNamespace(endpoint=srv.url)
        assert md.engine_version("ollama", eng) == {"engine": "ollama", "version": "0.32.1"}
    finally:
        srv.close()
    srv = _Srv({"/api/version": {}})
    try:
        got = md.engine_version("ollama", types.SimpleNamespace(endpoint=srv.url))
        assert got["version"] is None and "no version" in got["why"]
    finally:
        srv.close()
    got = md.engine_version("ollama", types.SimpleNamespace(endpoint="http://127.0.0.1:9"), timeout_s=2)
    assert got["version"] is None and got["why"].startswith("not read")
    assert md.engine_version("mock", None)["why"] == "not an Ollama engine"


def test_the_engine_version_is_in_the_heartbeat(tmp_path, monkeypatch, capsys):
    srv = _Srv({"/api/version": {"version": "0.32.1"}})
    try:
        w = World(tmp_path, monkeypatch)
        w.backend_name = "ollama"
        w.miner.backend.endpoint = srv.url
        w.go(once=True)
        assert w.hb()["engine_version"] == {"engine": "ollama", "version": "0.32.1"}
        assert "inference engine: Ollama 0.32.1" in capsys.readouterr().out
    finally:
        srv.close()


# == The heartbeat ======================================================================================
def test_every_new_counter_is_in_the_first_heartbeat_at_zero(tmp_path, monkeypatch):
    w = World(tmp_path, monkeypatch)
    w.go(once=True)
    hb = w.hb()
    assert {k: hb.get(k) for k in md._JOB_COUNTS} == {k: 0 for k in md._JOB_COUNTS}
    assert hb["draining"] is False


# == An unread registry is not an absent miner =============================================================
def test_the_registration_allows_a_proof_in_three_states_not_two():
    assert md.registration_allows_proof(md.REGISTERED, "") is True
    assert md.registration_allows_proof(md.UNREAD, "registry_unread") is True, "unknown is not absent"
    for st, why in ((md.UNREAD, "params_unread"), (md.DEFERRED, "ip_quota"), (md.REFUSED, "chain_refused")):
        assert md.registration_allows_proof(st, why) is False, (st, why)


def test_a_registry_unread_at_start_does_not_silence_a_registered_miner(tmp_path, monkeypatch):
    w = World(tmp_path, monkeypatch, poll=3.0, vsk=True, challenge=CHAL)
    w.reg_at = lambda now: md.UNREAD if now < T0 + 5 else md.PRESENT   # a node that answers a few seconds late
    w.go(passes=10)
    assert w.hb()["registration"]["reason"] == "registry_unread", "the fixture did produce the unread registry"
    assert w.proofs and w.proofs[0][1] - T0 <= md.AVAIL_CHECK_S, (
        "proven at start, not REGISTER_RETRY_S later: %r" % [round(t - T0) for _, t in w.proofs])


@pytest.mark.parametrize("why", ["ip_quota", "params_unread"])
def test_a_miner_known_not_registered_proves_nothing(tmp_path, monkeypatch, why):
    w = World(tmp_path, monkeypatch, vsk=True, challenge=CHAL)
    w.reg = md.ABSENT
    if why == "params_unread":
        monkeypatch.setattr(md, "chain_min_stake", lambda *a, **k: None)
    w.go(passes=30)                       # 900 s: one replayed attempt
    assert w.hb()["registration"]["reason"] == why, "the fixture did produce the absent miner"
    assert w.proofs == [] and w.chal_reads == 0 and not w.kinds("probe"), (
        "no challenge read, no test inference, no proof for a miner the chain is known not to record")


# == Owner mode: a failed reading puts nothing off =======================================================
def _owner_run(tmp_path, monkeypatch, registry, stake, until_s):
    now, prepared = [T0], []

    def sleep(s):
        now[0] += s
        if now[0] - T0 > until_s:
            raise Stop()
    monkeypatch.setenv("DENDRA_STATUS_FILE", str(tmp_path / "status.json"))
    md._STATUS.clear()
    monkeypatch.setattr(md, "time", types.SimpleNamespace(time=lambda: now[0], monotonic=lambda: now[0], sleep=sleep))
    monkeypatch.setattr(md, "registry_record", lambda mid: registry(now[0] - T0))
    monkeypatch.setattr(md, "_registration_stake", lambda: stake(now[0] - T0))
    monkeypatch.setattr(md, "bal_token", lambda who: 10 ** 12)
    monkeypatch.setattr(md, "owner_prepare", lambda keydir, sub, args, owner, mid, extra=():
                        prepared.append((sub, now[0] - T0)) or (True, "         (prepared)"))
    a = types.SimpleNamespace(keydir=str(tmp_path), id=MID, faucet="http://faucet.invalid", once=False)
    try:
        md.owner_wait(a, ADDR, "dendra1owner", "ab" * 32, VPK, sleep=sleep)
    except Stop:
        pass
    return [t for sub, t in prepared if sub == "create-miner"]


def test_owner_mode_an_unread_min_stake_is_read_again_at_the_cadence_it_announces(tmp_path, monkeypatch, capsys):
    got = _owner_run(tmp_path, monkeypatch, lambda t: (md.ABSENT, {}), lambda t: None if t < 5 else 1000, 200)
    out = capsys.readouterr().out
    assert "read again in %.0f s" % md.OWNER_POLL_S in out
    assert got and got[0] <= 2 * md.OWNER_POLL_S, "announced %.0f s, prepared at %r" % (md.OWNER_POLL_S, got)


def test_owner_mode_an_unread_registry_is_read_again_at_the_cadence_it_announces(tmp_path, monkeypatch):
    got = _owner_run(tmp_path, monkeypatch,
                     lambda t: (md.UNREAD, {"why": "node down"}) if t < 5 else (md.ABSENT, {}), lambda t: 1000, 200)
    assert got and got[0] <= 2 * md.OWNER_POLL_S, "prepared at %r" % got


def test_owner_mode_a_long_outage_is_said_once_per_reprint_not_at_every_pass(tmp_path, monkeypatch, capsys):
    got = _owner_run(tmp_path, monkeypatch, lambda t: (md.ABSENT, {}), lambda t: None, 7000)
    said = capsys.readouterr().out.count("min_stake could not be read")
    assert got == [], "nothing prepared without a stake that was read"
    assert said == 1 + int(7000 // md.OWNER_REPRINT_S), "said %d times over 7 000 s" % said


# == Two clocks judge a request stale ===================================================================
def test_a_block_time_is_read_as_cometbft_writes_it_or_not_at_all():
    assert md.rfc3339_epoch("2020-01-01T00:00:00.123456789Z") == pytest.approx(1577836800.123456789, abs=1e-6)
    assert md.rfc3339_epoch("2020-01-01T02:00:00+02:00") == 1577836800
    assert md.rfc3339_epoch("2019-12-31T22:00:00-02:00") == 1577836800
    assert md.rfc3339_epoch(iso_utc(T0 + 0.5)) == pytest.approx(T0 + 0.5, abs=1e-6)
    for bad in ("2020-01-01T00:00:00", "2020-13-01T00:00:00Z", "2020-02-30T00:00:00Z", "yesterday", "", None, 5):
        assert md.rfc3339_epoch(bad) is None, bad


def test_the_chain_clock_carries_its_last_reading_forward(monkeypatch):
    clock, reads, answers = [1000.0], [], [T0, None]
    monkeypatch.setattr(md, "time", types.SimpleNamespace(time=lambda: clock[0], monotonic=lambda: clock[0]))
    monkeypatch.setattr(md, "_CHAIN_CLOCK", fresh_chain_clock())
    monkeypatch.setattr(md, "chain_block_time", lambda: reads.append(clock[0]) or answers[len(reads) - 1])
    assert md.chain_now() == T0
    clock[0] += 10
    assert md.chain_now() == T0 + 10 and reads == [1000.0], "within CHAIN_CLOCK_READ_S: not read again"
    clock[0] += md.CHAIN_CLOCK_READ_S
    assert md.chain_now() == T0 + 10 + md.CHAIN_CLOCK_READ_S, "a reading that failed keeps the previous one"
    assert len(reads) == 2
    monkeypatch.setattr(md, "_CHAIN_CLOCK", fresh_chain_clock())
    monkeypatch.setattr(md, "chain_block_time", lambda: None)
    assert md.chain_now() is None, "never read: no chain clock at all"


def test_a_miner_clock_ahead_of_the_chain_serves_fresh_requests_and_says_so(tmp_path, monkeypatch, capsys):
    w = World(tmp_path, monkeypatch, poll=3.0, vsk=True, challenge=CHAL)
    w.chain_offset = -700.0               # this machine's clock runs 700 s ahead of the chain's
    for i in range(3):
        w.add(jid_at(T0 - 700 - i))       # made a few seconds ago by the client's clock, which keeps the chain's time
    w.go(passes=20)
    assert w.proofs, "the miner is present"
    assert len(w.generations) == 3 and w.hb()["requests_stale"] == 0, "and it serves"
    assert 690 <= w.hb()["clock_ahead_of_chain_s"] <= 710
    assert capsys.readouterr().out.count("ahead of the chain's latest block") == 1


def test_a_request_both_clocks_call_stale_is_not_served(tmp_path, monkeypatch):
    w = World(tmp_path, monkeypatch, poll=3.0)
    w.chain_offset = 0.0
    for i in range(4):
        w.add(jid_at(T0 - 900 - i))
    w.go(passes=40)                       # 120 s
    assert w.generations == [] and w.hb()["requests_stale"] == 4
    assert 1 <= w.status_reads <= 1 + int((w.now - T0) // md.CHAIN_CLOCK_READ_S), (
        "the chain's clock read on a clock, not once per request and pass: %d" % w.status_reads)
    w2 = World(tmp_path / "b", monkeypatch, poll=3.0, reqs=[jid_at(T0 - 30)])
    w2.chain_offset = 0.0
    w2.go(passes=10)
    assert len(w2.generations) == 1 and w2.status_reads == 0, "a request this clock calls fresh asks the chain nothing"


# == An engine that answers but cannot embed serves nothing ============================================
def test_the_serving_probe_embeds_only_what_an_engine_answered():
    asked = []

    def emb(text):
        asked.append(text)
        return "0.1,0.2"

    def ok():
        return md.PROBE_ANSWERED, "", 0.2

    def silent():
        return md.PROBE_SILENT, "empty", 0.1
    assert md.serving_probe(ok, emb) == (md.PROBE_ANSWERED, "", 0.2) and asked == [md.PRESENCE_PROBE_PROMPT]
    assert md.serving_probe(silent, emb)[0] == md.PROBE_SILENT and len(asked) == 1, "no embedding of a silence"
    st, why, _ = md.serving_probe(ok, lambda t: (_ for _ in ()).throw(RuntimeError("no embedding")))
    assert st == md.PROBE_SILENT and "embedding" in why
    assert md.serving_probe(ok, lambda t: "")[0] == md.PROBE_SILENT
    assert md.serving_probe(ok, None) == (md.PROBE_ANSWERED, "", 0.2)


def test_an_embedder_down_gives_no_request_up_and_proves_nothing_until_it_is_back(tmp_path, monkeypatch):
    w = World(tmp_path, monkeypatch, reqs=["jobalpha"], vsk=True, challenge=CHAL)
    w.embedder = "down"
    back = {}

    def comes_back(n):
        if n == 150:                      # 4 500 s
            w.embedder, back["at"] = "up", w.now
    w.on_sleep = comes_back
    w.go(passes=200)                      # 6 000 s
    before = [t for _, t in w.generations if t < back["at"]]
    assert 4 <= len(before) <= 7, "retried at the pauses while the embedder is down: %d" % len(before)
    assert not [t for _, t in w.proofs if t < back["at"]], "no presence while no answer can be committed"
    hb = w.hb()
    assert hb["abandoned"] == 0, "a failure the engine could not embed around is the engine's: nothing given up"
    assert hb["commits_anchored"] == 1 and w.proofs, "once the embedder is back: served, and present"


# == What the loop already did right, now pinned =========================================================
def test_a_listing_that_was_not_read_prunes_nothing(tmp_path, monkeypatch):
    w = World(tmp_path, monkeypatch, reqs=["jobalpha"])
    w.infer_fails = lambda jid: True
    w.go(once=True)
    assert "jobalpha" + SUFFIX in w.failures()
    w.listing_fails = True                # a relay hiccup: the listing's failure value
    w.go(once=True)
    assert "jobalpha" + SUFFIX in w.failures(), "an unread listing is not a relay that dropped the request"


def test_a_success_clears_the_failure_it_follows(tmp_path, monkeypatch):
    w = World(tmp_path, monkeypatch, reqs=["jobalpha"])
    n = []
    w.infer_fails = lambda jid: (n.append(jid) or len(n)) == 1
    w.go(passes=10)                       # 300 s: past the first pause
    assert len(w.generations) == 2 and w.hb()["commits_anchored"] == 1
    assert "jobalpha" + SUFFIX not in w.failures()


def test_a_mismatch_fixed_on_chain_resumes_the_proofs_in_the_same_process(tmp_path, monkeypatch, capsys):
    w = World(tmp_path, monkeypatch, vsk=True, challenge=CHAL, enc_anchored="ff" * 32)

    def rotated(n):
        if n == 20:                       # 600 s: the owner anchors this node's key
            w.enc_anchored = w.mypub
    w.on_sleep = rotated
    w.go(passes=80)                       # 2 400 s: past the half-hourly reading
    assert w.proofs and w.proofs[0][1] - T0 >= 1800, "proven after the half-hourly reading, without a restart"
    assert "proofs resume" in capsys.readouterr().out


@pytest.mark.parametrize("anchored", ["mismatch", "match"])
def test_a_late_registration_checks_the_encryption_key_before_any_proof(tmp_path, monkeypatch, capsys, anchored):
    w = World(tmp_path, monkeypatch, vsk=True, challenge=CHAL,
              enc_anchored=("ff" * 32) if anchored == "mismatch" else None)
    monkeypatch.setattr(md, "REGISTER_RETRY_S", 600.0)
    w.reg = md.ABSENT

    def recorded(n):
        if n == 5:                        # the chain records the miner (a create-miner included late)
            w.reg = md.PRESENT
    w.on_sleep = recorded
    w.go(passes=45)                       # 1 350 s: the replayed attempt, before the half-hourly reading
    assert w.hb()["registration"]["state"] == md.REGISTERED, "the fixture did register the miner late"
    if anchored == "mismatch":
        assert w.proofs == [] and "encryption key mismatch for " + MID in capsys.readouterr().out
    else:
        assert w.proofs and w.proofs[0][1] - T0 >= 600, "registered late, then proven"


def test_a_draining_miner_replays_no_registration(tmp_path, monkeypatch):
    w = World(tmp_path, monkeypatch)
    monkeypatch.setattr(md, "REGISTER_RETRY_S", 600.0)
    w.reg = md.ABSENT
    (w.keydir / md.DRAIN_FILE).write_text("", encoding="utf-8")
    w.go(passes=50)                       # 1 500 s: two attempts would have been replayed
    assert w.faucet_calls == [] and w.creates == 0, (
        "no registration, at start or replayed, while draining: %r" % [round(t - T0) for t in w.faucet_calls])


def test_a_draining_miner_restarted_after_its_exit_does_not_register_again(tmp_path, monkeypatch, capsys):
    # The restart that brought this case: the exit took the miner out of the registry, the drain is still set
    # (exit-miner.sh keeps it on a running miner), and the process starts again -- `restart: unless-stopped`, a
    # reboot, the hourly re-run of join.sh. A create-miner that would succeed is what is at stake: it stakes again.
    w = World(tmp_path, monkeypatch, vsk=True, challenge=CHAL)
    w.reg, w.create_registers = md.ABSENT, True
    (w.keydir / md.DRAIN_FILE).write_text("", encoding="utf-8")
    w.go(passes=10)
    assert w.creates == 0 and w.faucet_calls == [], "a drained daemon restarted sent create-miner %d time(s)" % w.creates
    assert w.reg == md.ABSENT and w.proofs == []
    hb = w.hb()
    assert hb["registration"]["reason"] == "draining" and hb["draining"] is True
    out = capsys.readouterr().out
    assert "is not registered, and it is draining" in out
    assert "create-miner" not in out and " ready " not in out, "join.sh::wait_healthy reads those words as a registration"


def test_a_draining_miner_the_chain_still_records_stays_registered_at_start(tmp_path, monkeypatch):
    w = World(tmp_path, monkeypatch)
    (w.keydir / md.DRAIN_FILE).write_text("", encoding="utf-8")
    w.go(once=True)
    assert w.hb()["registration"] == {"state": md.REGISTERED, "reason": "", "retry_at": 0}
    assert w.faucet_calls == [] and w.creates == 0


def test_once_the_drain_is_removed_the_registration_is_attempted_at_the_next_pass(tmp_path, monkeypatch):
    w = World(tmp_path, monkeypatch)
    monkeypatch.setattr(md, "REGISTER_RETRY_S", 600.0)
    w.reg = md.ABSENT
    drain = w.keydir / md.DRAIN_FILE
    drain.write_text("", encoding="utf-8")
    gone = {}

    def undrain(n):
        if n == 3:
            drain.unlink()
            gone["at"] = w.now
    w.on_sleep = undrain
    w.go(passes=6)
    assert w.faucet_calls and min(w.faucet_calls) >= gone["at"], (
        "asked only once the drain was gone, and at once: %r" % [round(t - T0) for t in w.faucet_calls])
    assert min(w.faucet_calls) - gone["at"] <= 2 * w.poll


# == The work queue is read as this miner's slice =========================================================
def test_the_loop_reads_the_queue_filtered_on_its_own_suffix(tmp_path, monkeypatch):
    # relay.py::_list_suffix serves `/list?suffix=`; a loop that never asks for it carries every key of the
    # network on every round. Another miner's request in the queue is never served either way.
    w = World(tmp_path, monkeypatch, reqs=["jobalpha"])
    w.reqs["jobother__dm1someone"] = {"client_eph_pk": "00" * 32, "nonce": "00" * 24, "ct": "00" * 8, "max_out": 0}
    w.order.append("jobother__dm1someone")
    w.go(passes=3)
    assert w.listing_suffixes and set(w.listing_suffixes) == {SUFFIX}, w.listing_suffixes
    assert [j for j, _ in w.generations] == ["jobalpha"]


# == Consensus epoch 15: the proof's kit_version and the judge declaration (EpochProbe, KitCli, JudgeSeat) ==========
# The same loop on both chains. The epoch 14 binary refuses at decode a proof that carries kit_version and has no
# declare-judge, so neither leaves this daemon before the chain is read as epoch 15; after it, the proof carries the
# kit's number and the declaration follows the judge role, sent once against the chain's reading.
def epoch15(w, tmp_path, monkeypatch, judge="1", kit="7", cli=True, read=True):
    """The world after the upgrade: the plan applied, an epoch 15 dendrad (`cli`), the declaration's read (`read`)."""
    w.plan_height, w.jobs_version = 900, 2
    w.cli = {"declare-judge": cli, "--kit-version": cli, "miner-judge": read}
    if judge is not None:
        monkeypatch.setenv("DENDRA_MINER_JUDGE", judge)
    f = tmp_path / "KIT_VERSION"
    f.write_text(kit + NL, encoding="utf-8")
    monkeypatch.setenv("DENDRA_KIT_VERSION_FILE", str(f))
    return w


def test_on_the_epoch_14_chain_no_proof_carries_kit_version_and_nothing_is_declared(tmp_path, monkeypatch):
    # An epoch 15 kit's dendrad on the epoch 14 chain, a judge role on: the chain decodes neither, so neither is sent,
    # and this dendrad's help is not even asked.
    w = epoch15(World(tmp_path, monkeypatch, vsk=True, challenge=CHAL), tmp_path, monkeypatch)
    w.plan_height, w.jobs_version = 0, 1
    w.go(passes=50)
    assert w.proofs and w.proof_flags == [[]], w.proof_flags
    assert w.declarations == [] and w.helps == []
    hb = w.hb()
    assert hb["chain_epoch"]["acting"] == md.EPOCH_NOT_APPLIED and hb["chain_epoch"]["jobs_version"] == 1


def test_after_the_upgrade_the_proof_carries_the_kit_number(tmp_path, monkeypatch):
    w = epoch15(World(tmp_path, monkeypatch, vsk=True, challenge=CHAL), tmp_path, monkeypatch, kit="7")
    w.go(passes=3)
    assert w.proof_flags == [["--kit-version", "7"]]
    assert w.hb()["chain_epoch"]["plan_height"] == 900


def test_a_chain_started_on_the_epoch_15_binary_reads_as_epoch_15(tmp_path, monkeypatch):
    # A fresh genesis, or a restore by export, records no plan height: the jobs module's version says which rules run.
    w = epoch15(World(tmp_path, monkeypatch, vsk=True, challenge=CHAL), tmp_path, monkeypatch)
    w.plan_height = 0
    w.go(passes=3)
    assert w.proof_flags == [["--kit-version", "7"]]
    assert [v for v, _ in w.declarations] == ["true"]


def test_the_upgrade_is_seen_on_the_probe_period_and_said(tmp_path, monkeypatch, capsys):
    w = epoch15(World(tmp_path, monkeypatch, vsk=True, challenge=CHAL), tmp_path, monkeypatch)
    w.plan_height, w.jobs_version = 0, 1
    seen = {}

    def chain(n):
        if n == 5:
            w.plan_height, w.jobs_version, seen["up"] = 900, 2, w.now
        if n == 30:
            w.challenge, seen["chal"] = "d" * 64, w.now
    w.on_sleep = chain
    w.go(passes=40)
    assert w.proof_flags == [[], ["--kit-version", "7"]], w.proof_flags
    first_true = [t for v, t in w.declarations if v == "true"]
    assert len(first_true) == 1 and first_true[0] - seen["up"] <= md.EPOCH_PROBE_S + w.poll
    out = capsys.readouterr().out
    assert out.count("consensus epoch 14:") == 1 and out.count("consensus epoch 15:") == 1


def test_an_unread_epoch_keeps_the_last_reading(tmp_path, monkeypatch, capsys):
    w = epoch15(World(tmp_path, monkeypatch, vsk=True, challenge=CHAL), tmp_path, monkeypatch, judge=None)

    def chain(n):
        if n == 2:
            w.plan_height = w.jobs_version = None
        if n == 30:
            w.challenge = "d" * 64
    w.on_sleep = chain
    w.go(passes=40)
    assert w.proof_flags == [["--kit-version", "7"], ["--kit-version", "7"]], w.proof_flags
    ce = w.hb()["chain_epoch"]
    assert (ce["read"], ce["acting"]) == (md.EPOCH_UNKNOWN, md.EPOCH_APPLIED)
    out = capsys.readouterr().out
    assert out.count("consensus epoch not read") == 1 and "acts as on epoch 15" in out


def test_a_judge_is_declared_once_and_a_restart_does_not_declare_again(tmp_path, monkeypatch):
    w = epoch15(World(tmp_path, monkeypatch), tmp_path, monkeypatch)
    w.go(passes=60)                                       # three declaration turns
    assert [v for v, _ in w.declarations] == ["true"]
    w.go(passes=60)                                       # a second process on the same chain
    assert [v for v, _ in w.declarations] == ["true"], "a second `true` would clear the missed draws"
    assert w.hb()["judge_declaration"]["state"] == md.JUDGE_DECLARED


def test_a_judge_the_chain_already_holds_is_never_declared_again(tmp_path, monkeypatch):
    w = epoch15(World(tmp_path, monkeypatch), tmp_path, monkeypatch)
    w.declared = True
    w.go(passes=60)
    assert w.declarations == []


def _excluded_world(tmp_path, monkeypatch, holds_model, worker=True):
    """An epoch 15 world whose chain holds this judge's declaration with its missed draws at the compiled cap, the jobs
    params read (no judge field: the compiled limits) and the node's height read; the judge engine lists the judge model
    when `holds_model`, and the memory guard (StubWatch) is open. A judge worker runs with that model when `worker`
    (the reading of its live process is the unit file's, test_miner_judge_return.py). A `true` that lands clears the
    count, as on chain."""
    w = epoch15(_judge_world(tmp_path, monkeypatch, True), tmp_path, monkeypatch)
    w.declared, w.missed, w.chain_offset = True, md.JUDGE_MISSED_DRAWS_MAX_COMPILED, 0
    monkeypatch.setenv("DENDRA_JUDGE_STATE_FILE", str(tmp_path / "no-judge-state.json"))
    monkeypatch.setenv("DENDRA_JUDGE_MODEL_ID", "bench-judge")
    monkeypatch.setattr(md, "_judge_worker_model", lambda: ("bench-judge", "env", None) if worker else (
        None, None, "the judge state names process 77, which does not run: it was written by an earlier worker"))
    w.engine_asked = []
    monkeypatch.setattr(md.memwatch, "engine_lists",
                        lambda ep, model, timeout=5.0: w.engine_asked.append((ep, model)) or holds_model)
    base_rc, base_tx = w.run_rc, w.tx_from

    def run_rc(c, t=None):
        c = [str(x) for x in c]
        if c[-1] == "--help":
            return base_rc(c, t)
        if c[1:4] == ["query", "jobs", "params"]:
            return 0, json.dumps({"params": {"min_stake": "1000000"}}), ""
        if c[1:4] == ["query", "jobs", "miner-judge"] and w.declared:
            return 0, json.dumps({"declared": True, "declared_height": "40", "missed_draws": str(w.missed)}), ""
        return base_rc(c, t)

    def tx_from(frm, sub, *pos, flags=()):
        if sub == "declare-judge" and pos[1] == "true":
            w.missed = 0
        return base_tx(frm, sub, *pos, flags=flags)
    monkeypatch.setattr(md, "run_rc", run_rc)
    monkeypatch.setattr(md, "tx_from", tx_from)
    return w


def test_a_judge_the_chain_excluded_is_declared_again_once_its_judge_can_answer(tmp_path, monkeypatch, capsys):
    w = _excluded_world(tmp_path, monkeypatch, True)
    w.go(passes=60)                                       # three declaration turns
    assert [v for v, _ in w.declarations] == ["true"], "once: the count is cleared, and the judge is a candidate again"
    assert w.engine_asked == [(JUDGE_EP, "bench-judge")] and w.watch.gates >= 1
    out = capsys.readouterr().out
    assert out.count("the chain no longer draws this judge") == 1 and out.count("judge declared on chain") == 1
    assert w.hb()["judge_declaration"]["state"] == md.JUDGE_DECLARED


def test_a_judge_the_chain_excluded_is_not_declared_again_while_its_engine_lacks_the_model(tmp_path, monkeypatch,
                                                                                          capsys):
    w = _excluded_world(tmp_path, monkeypatch, False)
    w.go(passes=60)
    assert w.declarations == [] and len(w.engine_asked) == 3, "read at each turn, never sent"
    out = capsys.readouterr().out
    assert out.count("it is not declared again") == 1, "said once, not at every turn"
    jd = w.hb()["judge_declaration"]
    assert jd["state"] == md.JUDGE_DECLARED and jd["exclusion"]["state"] == md.EXCLUDED_MISSED
    assert jd["exclusion"]["judge"] == "not_ready" and "does not hold" in jd["why"]


def test_a_judge_the_chain_excluded_is_not_declared_again_while_no_judge_worker_runs(tmp_path, monkeypatch, capsys):
    # The engine lists the model and the guard is open, but no judge_worker.py runs (no key after the wait, or a
    # worker that keeps stopping): a seat would be mute, so nothing is sent and the engine is not asked.
    w = _excluded_world(tmp_path, monkeypatch, True, worker=False)
    w.go(passes=60)
    assert w.declarations == [] and w.engine_asked == []
    out = capsys.readouterr().out
    assert out.count("it is not declared again") == 1
    jd = w.hb()["judge_declaration"]
    assert jd["exclusion"]["judge"] == "unknown" and "no running judge worker" in jd["why"]


@pytest.mark.parametrize("role", ["0", "", None, "yes"])
def test_a_role_off_withdraws_a_declaration_once_and_declares_nothing_else(tmp_path, monkeypatch, role):
    # Only DENDRA_MINER_JUDGE=1 starts the judge worker (docker/entrypoint-services.sh); any other value is no role.
    w = epoch15(World(tmp_path / "held", monkeypatch), tmp_path, monkeypatch, judge=role)
    if role is None:
        monkeypatch.delenv("DENDRA_MINER_JUDGE", raising=False)
    w.declared = True
    w.go(passes=60)
    assert [v for v, _ in w.declarations] == ["false"]
    w2 = epoch15(World(tmp_path / "none", monkeypatch), tmp_path, monkeypatch, judge=role)
    if role is None:
        monkeypatch.delenv("DENDRA_MINER_JUDGE", raising=False)
    w2.go(passes=60)
    assert w2.declarations == []


def test_the_drain_withdraws_the_declaration_at_the_next_pass(tmp_path, monkeypatch, capsys):
    w = epoch15(World(tmp_path, monkeypatch), tmp_path, monkeypatch)
    drained = {}

    def drain(n):
        if n == 4:
            (w.keydir / md.DRAIN_FILE).write_text("", encoding="utf-8")
            drained["at"] = w.now
    w.on_sleep = drain
    w.go(passes=30)
    assert [v for v, _ in w.declarations] == ["true", "false"]
    assert w.declarations[1][1] - drained["at"] <= w.poll
    assert "this miner is draining" in capsys.readouterr().out


def test_a_kit_dendrad_without_the_verbs_is_said_once_and_never_retried(tmp_path, monkeypatch, capsys):
    # The epoch 14 image after the chain upgraded: no declare-judge, no --kit-version. One help per verb, one line
    # each, no transaction, and the proofs still go out without the field.
    w = epoch15(World(tmp_path, monkeypatch, vsk=True, challenge=CHAL), tmp_path, monkeypatch, cli=False, read=False)

    def new_challenge(n):
        if n == 20:
            w.challenge = "d" * 64
    w.on_sleep = new_challenge
    w.go(passes=80)
    assert w.declarations == [] and w.proof_flags == [[], []]
    assert w.helps.count("declare-judge") == 1 and w.helps.count("prove-availability") == 1
    assert "miner-judge" not in w.helps, "no reading is made for a declaration that cannot be sent"
    out = capsys.readouterr().out
    assert out.count("the kit's dendrad predates the plan") == 2
    hb = w.hb()
    assert hb["judge_declaration"]["state"] == "kit_cli_predates_plan"
    assert len(hb["kit_cli"]["predates_plan"]) == 2


@pytest.mark.parametrize("judge,declared", [("1", False), ("0", True)])
def test_without_the_read_nothing_is_declared_either_way(tmp_path, monkeypatch, capsys, judge, declared):
    w = epoch15(World(tmp_path, monkeypatch), tmp_path, monkeypatch, judge=judge, read=False)
    w.declared = declared
    w.go(passes=60)
    assert w.declarations == []
    assert w.helps.count("miner-judge") == 1
    assert capsys.readouterr().out.count("the read of a miner's judge declaration") == 1
    assert w.hb()["judge_declaration"]["state"] == "no_read"


def test_a_miner_the_chain_does_not_record_declares_nothing(tmp_path, monkeypatch):
    w = epoch15(World(tmp_path, monkeypatch), tmp_path, monkeypatch)
    w.reg = md.ABSENT
    w.go(passes=30)
    assert w.declarations == [] and "declare-judge" not in w.helps


def test_a_proof_below_the_kit_floor_settles_its_challenge_until_a_restart(tmp_path, monkeypatch, capsys):
    w = epoch15(World(tmp_path, monkeypatch, vsk=True, challenge=CHAL), tmp_path, monkeypatch, judge=None)
    w.proof_refuse = "kit_version 7 is below min_kit_version 8: this proof writes no presence, update the kit"
    w.go(passes=30)
    assert len(w.proofs) == 1, "one refusal, then no proof per tick for a kit that cannot change in this process"
    assert w.hb()["presence"]["result"] == "kit below the chain's floor"
    assert "below the chain's min_kit_version" in capsys.readouterr().out
    w.go(passes=3)                                        # a new process, the kit updated or not, tries once more
    assert len(w.proofs) == 2


# == The judge's memory (modea/memwatch.py) =================================================================
# The daemon is the one authority on the judge's mode: with the judge role, its heartbeat carries `judge_memory`
# from the first write. On a machine whose miner serves the judge model (OLLAMA_ENDPOINT is DENDRA_JUDGE_ENDPOINT),
# every inference may load that model, so the test inference and each request first pass the memory check.
JUDGE_EP = "http://ollama-cpu:11434"


class StubWatch:
    """memwatch.Watcher as the loop sees it: a document, a start, and the check before a load."""

    def __init__(self, world, open_=True):
        self.w, self.open = world, open_
        self.conf = {"period_s": 5.0}
        self.started, self.gates, self.ooms = False, 0, []

    def doc(self):
        return {"at": None, "mode": "on-demand", "mode_why": "a desktop starts on demand", "gate": None}

    def start(self):
        self.started = True
        return self

    def load_gate(self):
        self.gates += 1
        self.w.events.append(("gate", self.w.now))
        return (True, "room") if self.open else (False, "9952 MiB free beside the warm cache, the model needs 19456 MiB")

    def note_oom(self, who="the engine"):
        self.ooms.append(who)

    def stop(self):
        self.stopped = True


def _judge_world(tmp_path, monkeypatch, open_, cardless=True, **kw):
    w = World(tmp_path, monkeypatch, **kw)
    monkeypatch.setenv("DENDRA_MINER_JUDGE", "1")
    monkeypatch.setenv("DENDRA_JUDGE_ENDPOINT", JUDGE_EP)
    w.miner.backend.endpoint = JUDGE_EP if cardless else "http://ollama:11434"
    w.watch = StubWatch(w, open_)
    monkeypatch.setattr(md, "memwatch_for", lambda role_on: w.watch if role_on else None)
    return w


def test_the_judge_memory_is_in_the_first_heartbeat_with_the_role_and_absent_without(tmp_path, monkeypatch):
    writes = []
    real = md.hb.write_atomic
    monkeypatch.setattr(md.hb, "write_atomic", lambda p, d: (writes.append(json.loads(json.dumps(d))), real(p, d)))
    w = _judge_world(tmp_path / "judge", monkeypatch, True)
    w.go(once=True)
    assert writes[0]["phase"] == "starting" and writes[0]["judge_memory"]["mode"] == "on-demand"
    assert w.watch.started
    writes.clear()
    monkeypatch.setattr(md, "memwatch_for", lambda role_on: None)
    monkeypatch.delenv("DENDRA_MINER_JUDGE")
    w2 = World(tmp_path / "plain", monkeypatch)
    w2.go(once=True)
    assert all("judge_memory" not in d for d in writes), "absent: no judge role, never a healthy memory"


def test_without_room_no_test_inference_and_no_request_run_and_none_counts_as_failed(tmp_path, monkeypatch):
    w = _judge_world(tmp_path, monkeypatch, False, reqs=["jobalpha"], vsk=True, challenge=CHAL)
    w.go(passes=3)
    assert w.kinds("probe") == [] and w.kinds("infer") == [], "a closed check loads nothing"
    assert w.proofs == []
    h = w.hb()
    assert h["presence"]["result"] == "held by the memory guard" and "needs 19456 MiB" in h["presence"]["why"]
    assert h["inference_failed"] == 0 and w.failures() == {}
    assert h["job"]["result"] == "held by the memory guard"


def test_with_room_the_check_comes_first_then_the_probe_and_the_request(tmp_path, monkeypatch):
    w = _judge_world(tmp_path, monkeypatch, True, reqs=["jobalpha"], vsk=True, challenge=CHAL)
    w.go(once=True)
    kinds = [e[0] for e in w.events if e[0] in ("gate", "probe", "infer")]
    assert kinds[:2] == ["gate", "probe"] and kinds[-2:] == ["gate", "infer"], kinds
    assert w.hb()["presence"]["result"] == "proven"


def test_a_machine_with_a_card_checks_nothing_before_its_own_engine(tmp_path, monkeypatch):
    w = _judge_world(tmp_path, monkeypatch, False, cardless=False, reqs=["jobalpha"], vsk=True, challenge=CHAL)
    w.go(once=True)
    assert w.watch.gates == 0 and w.kinds("infer") and w.proofs, "the card's engine is not the judge's"


def test_an_out_of_memory_request_is_reported_to_the_watch(tmp_path, monkeypatch):
    w = _judge_world(tmp_path, monkeypatch, True, reqs=["jobalpha"])
    w.infer_fails = lambda jid: True
    real = w.miner.handle_job

    def oom(*a, **k):
        try:
            return real(*a, **k)
        except RuntimeError:
            raise RuntimeError("500 Server Error (the engine said: llama runner process has terminated: signal: killed)")
    w.miner.handle_job = oom
    w.go(once=True)
    assert w.watch.ooms == ["a served request"]


def test_the_start_probe_on_the_judges_engine_reads_its_list_and_loads_nothing(monkeypatch):
    monkeypatch.setenv("DENDRA_JUDGE_ENDPOINT", JUDGE_EP)
    calls = []

    class B:
        endpoint, model = JUDGE_EP, "bench-judge"

        def generate(self, *a, **k):
            calls.append("generate")
            return "ok"
    monkeypatch.setattr(md, "Miner", lambda *a, **k: types.SimpleNamespace(backend=B()))
    monkeypatch.setattr(md.memwatch, "engine_lists", lambda ep, model, timeout=5.0: calls.append(("tags", ep)) or True)
    assert md.pick_backend("ollama") == "ollama"
    assert calls == [("tags", JUDGE_EP)]
    monkeypatch.setattr(md.memwatch, "engine_lists", lambda ep, model, timeout=5.0: False)
    monkeypatch.setenv("DENDRA_SERVE_GUARD_WAIT_S", "0")
    with pytest.raises(SystemExit):
        md.pick_backend("ollama")
    monkeypatch.delenv("DENDRA_JUDGE_ENDPOINT")
    calls.clear()
    assert md.pick_backend("ollama") == "ollama" and calls == ["generate"]


def test_the_start_probe_on_the_judges_engine_waits_for_it_within_the_serve_guards_bound(monkeypatch):
    """After a reboot Docker starts the containers without the order of depends_on: the judge's engine may answer after
    the miner starts. The probe reads its model list again within DENDRA_SERVE_GUARD_WAIT_S before it exits 3."""
    monkeypatch.setenv("DENDRA_JUDGE_ENDPOINT", JUDGE_EP)

    class B:
        endpoint, model = JUDGE_EP, "bench-judge"

        def generate(self, *a, **k):
            raise AssertionError("the judge's engine is never asked to generate at start")
    monkeypatch.setattr(md, "Miner", lambda *a, **k: types.SimpleNamespace(backend=B()))
    clock, slept, answers = [0.0], [], []

    def sleep(s):
        slept.append(s)
        clock[0] += s
    monkeypatch.setattr(md.time, "sleep", sleep)
    monkeypatch.setattr(md.time, "monotonic", lambda: clock[0])

    def lists(ep, model, timeout=5.0):
        answers.append(clock[0])
        if len(answers) < 3:
            raise ConnectionRefusedError("the engine is not listening yet")
        return True
    monkeypatch.setattr(md.memwatch, "engine_lists", lists)
    monkeypatch.setenv("DENDRA_SERVE_GUARD_WAIT_S", "60")
    assert md.pick_backend("ollama") == "ollama"
    assert answers == [0.0, 5.0, 10.0] and slept == [5.0, 5.0]
    # An engine that never answers: read until the bound, then exit 3.
    answers.clear()
    slept.clear()
    clock[0] = 0.0

    def down(ep, model, timeout=5.0):
        answers.append(clock[0])
        raise OSError("down")
    monkeypatch.setattr(md.memwatch, "engine_lists", down)
    with pytest.raises(SystemExit) as e:
        md.pick_backend("ollama")
    assert e.value.code == 3 and answers[-1] <= 60.0 and len(answers) == 13, answers
    ok, why = md.judge_engine_ready(JUDGE_EP, "bench-judge", 0, sleep=sleep, clock=lambda: clock[0])
    assert ok is False and "did not answer (OSError)" in why and "within 0 s" in why, why


def test_a_request_held_by_a_pause_that_began_after_the_check_is_not_a_failure(tmp_path, monkeypatch):
    w = _judge_world(tmp_path, monkeypatch, True, reqs=["jobalpha"])

    def held(*a, **k):
        raise md.memwatch.Held("the judge model is not loaded and a memory pause runs until 1")
    w.miner.handle_job = held
    w.go(once=True)
    h = w.hb()
    assert h["inference_failed"] == 0 and w.failures() == {}
    assert h["job"]["result"] == "held by the memory guard"


def test_a_test_inference_held_by_the_check_before_a_load_is_held_not_silent():
    """The test inference on the judge's engine raises memwatch.Held when the check before a load closed after the
    daemon's gate: the proof is held back, said as held, never as an engine that did not answer."""
    class B:
        def generate(self, *a, **k):
            raise md.memwatch.Held("the judge model is not loaded, and 9952 MiB free", md.memwatch.STAGE)
    st, why, _secs = md.presence_probe(B(), bound_s=5)
    assert st == md.PROBE_UNMEASURED and why.startswith(md.memwatch.PRESENCE_HELD), why


def test_the_shipped_memory_thread_writes_judge_memory_without_moving_the_loops_timestamp(tmp_path, monkeypatch):
    monkeypatch.setenv("DENDRA_STATUS_FILE", str(tmp_path / "status.json"))
    monkeypatch.setattr(md, "_STATUS", {"written_at": 7})
    assert md.memwatch_for(False) is None
    w = md.memwatch_for(True)
    assert isinstance(w, md.memwatch.Watcher) and w._thread is None, "made, not started"
    w.publish(w.doc())
    doc = json.loads((tmp_path / "status.json").read_text())
    assert doc["written_at"] == 7 and doc["judge_memory"]["mode"] in ("resident", "on-demand")
