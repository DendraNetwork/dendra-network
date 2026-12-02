"""The miner daemon behind the serve gate of the model registry (modea/registry_gate.py).

What is pinned, in the daemon's loop driven through main():
  * A model the gate refuses takes no job: nothing is inferred, deposited or committed, and the refusal is logged.
  * A model it serves is committed with `--config-hash` after `--model-id` and `--weights-hash`; the digest is the one
    of the verdict the job ran under, journalled with the commitment, and a replay sends that one (an entry of an
    earlier kit carries none, and none is sent).
  * The flag follows the jobs module's version: a chain below 4 gets none, and the commit is otherwise unchanged.
  * The context of the registry record (num_ctx) reaches the backend of every inference, and none without a model.
  * An unreadable enforcement parameter refuses the model (armed), and a registry that cannot be read is served with a
    warning when the chain does not enforce it.

The chain, the relay and the engine are the stand-ins of tests/test_miner_loop.py; the gate, the commit flags
and the daemon's loop are the shipped code.
"""
import json

import pytest

import registry_fixtures as fx
import test_miner_loop as L
from modea import registry_gate as rg

md = L.md
MODEL = "m"
WEIGHTS = fx.BLOB          # the digest the gate read on the engine: what a gated commit names
MANIFEST = "ab" * 32       # the digest of the manifest in /api/tags, which only an ungated commit names
HASH = rg.Compute(fx.ENGINE, "f16", False, 1, fx.CONTEXT).digest()
HELP = "Usage:\n  dendrad tx jobs create-commit [flags]\n\nFlags:\n      --config-hash string\n      --kit-version uint\n"


class GateWorld(L.World):
    """The loop's world with an Ollama backend, a registry on the chain and the commit flags' dendrad."""

    def __init__(self, tmp_path, monkeypatch, reqs=("job1800000000000",), params=None, registry=True, jobs=4,
                 help_text=HELP, **kw):
        super().__init__(tmp_path, monkeypatch, reqs=reqs, **kw)
        self.backend_name = "ollama"
        self.miner.backend.model, self.miner.backend.endpoint = MODEL + ":latest", "http://engine"
        self.params = fx.disarmed() if params is None else params          # "unread" fails the read
        self.registry_docs = fx.registry(fx.record(MODEL), work=(MODEL,)) if registry is True else registry
        self.version = jobs
        self.help_text = help_text
        self.gate_calls = []
        monkeypatch.setattr(md, "MODEL_ID", MODEL)
        self.whash = MANIFEST
        store = tmp_path / "store"
        fx.blob_file(store)
        machine = rg.Machine("http://engine", str(store), "1", "f16", "S", "K", "D")
        gate = rg.Gate(machine, machine, version=lambda ep: fx.ENGINE, weights=lambda ep, m: ("found", fx.BLOB, "d"),
                       now=lambda: self.now)
        monkeypatch.setattr(rg, "process_gate", lambda: gate)
        rg.reset_commit_kit(rg.CommitKit(runner=lambda argv: self.run_rc(argv), node=lambda: [], now=lambda: self.now))

    def run_rc(self, c, t=None):
        c = [str(x) for x in c]
        if c[-1] == "--help" and c[1:4] == ["tx", "jobs", "create-commit"]:
            return (0, self.help_text, "") if self.help_text is not None else (1, "", "no help")
        if c[1:4] == ["query", "upgrade", "module-versions"]:
            return 0, json.dumps({"module_versions": [{"name": "jobs", "version": str(self.version)}]}), ""
        if c[1:3] == ["query", "jobs"] and c[3] == "params":
            self.gate_calls.append("params")
            return (1, "", "unreadable") if self.params == "unread" else (0, json.dumps(self.params), "")
        if c[1:3] == ["query", "modelregistry"]:
            self.gate_calls.append(c[3])
            if self.registry_docs is None:
                return 1, "", "unreadable"
            cur, models = self.registry_docs
            return 0, json.dumps(cur if c[3] == "current-models" else models), ""
        return super().run_rc(c, t)


def committed(w):
    return [flags for _key, _pos, flags, _t in w.commit_calls]


def test_a_served_model_commits_with_its_config_hash_after_the_model_flags(tmp_path, monkeypatch):
    w = GateWorld(tmp_path, monkeypatch).go()
    assert committed(w) == [["--model-id", MODEL, "--weights-hash", WEIGHTS, "--config-hash", HASH]]
    assert len(w.generations) == 1


def test_the_digest_is_journalled_with_the_commitment(tmp_path, monkeypatch):
    w = GateWorld(tmp_path, monkeypatch)
    w.anchor_refuse = 99                        # the anchoring never lands: the entry stays in the journal
    w.go()
    entry = md._pending_commitment(w.keydir, "job1800000000000" + L.SUFFIX)
    assert (entry["model_id"], entry["weights_hash"], entry["config_hash"]) == (MODEL, WEIGHTS, HASH)


def test_a_replay_sends_the_digest_journalled_when_the_job_ran(tmp_path, monkeypatch):
    w = GateWorld(tmp_path, monkeypatch, reqs=())
    key = "job1800000000000" + L.SUFFIX
    md._journal_commitment(w.keydir, key, "0.1,0.2", "0.3,0.4", model_id="m-old", weights_hash="cc" * 32,
                           config_hash="ee" * 32)
    assert md._journal_flags(md._pending_commitment(w.keydir, key)) == [
        "--model-id", "m-old", "--weights-hash", "cc" * 32, "--config-hash", "ee" * 32]


def test_an_entry_of_an_earlier_kit_replays_without_a_digest(tmp_path, monkeypatch):
    w = GateWorld(tmp_path, monkeypatch, reqs=())
    key = "job1800000000000" + L.SUFFIX
    md._journal_commitment(w.keydir, key, "0.1,0.2", "0.3,0.4", model_id="m-old", weights_hash="cc" * 32)
    entry = md._pending_commitment(w.keydir, key)
    assert "config_hash" not in entry
    assert md._journal_flags(entry) == ["--model-id", "m-old", "--weights-hash", "cc" * 32]


def test_the_replay_follows_the_flag_rule_whatever_the_journal_says(tmp_path, monkeypatch):
    GateWorld(tmp_path, monkeypatch, reqs=(), jobs=3)
    assert md._journal_flags({"model_id": "m", "config_hash": HASH}) == ["--model-id", "m"]
    GateWorld(tmp_path / "b", monkeypatch, reqs=(), help_text=L.NL.join(["Usage:", "  dendrad tx jobs create-commit [flags]"]))
    assert md._journal_flags({"model_id": "m", "config_hash": HASH}) == ["--model-id", "m"]


def test_a_chain_below_jobs_version_4_gets_no_config_hash(tmp_path, monkeypatch):
    w = GateWorld(tmp_path, monkeypatch, jobs=3).go()
    assert committed(w) == [["--model-id", MODEL, "--weights-hash", WEIGHTS]]


def test_a_model_the_gate_refuses_takes_no_job(tmp_path, monkeypatch, capsys):
    docs = fx.registry(fx.record(MODEL, compute=fx.compute(parallel_slots=2)), work=(MODEL,))
    w = GateWorld(tmp_path, monkeypatch, registry=docs).go()
    assert w.generations == [] and w.commit_calls == [] and w.deposits == []
    assert "[daemon] m (work model) is not served: parallel_slots: the engine runs 1, the registry asks 2" in capsys.readouterr().err


def test_an_unreadable_enforcement_parameter_refuses_the_model(tmp_path, monkeypatch, capsys):
    w = GateWorld(tmp_path, monkeypatch, params="unread").go()
    assert w.generations == [] and w.commit_calls == []
    assert "(work model) is not served" in capsys.readouterr().err


def test_an_enforced_registry_refuses_a_model_whose_file_this_twin_cannot_check(tmp_path, monkeypatch, capsys):
    w = GateWorld(tmp_path, monkeypatch, params=fx.armed()).go()
    assert w.generations == [] and w.commit_calls == []
    assert "cannot be checked whole by the Python kit" in capsys.readouterr().err


def test_a_registry_that_cannot_be_read_is_served_with_a_warning_when_not_enforced(tmp_path, monkeypatch, capsys):
    w = GateWorld(tmp_path, monkeypatch, registry=None).go()
    assert committed(w) == [["--model-id", MODEL]]          # the gate read no weights, and the manifest's is not named
    assert "the model registry could not be read" in capsys.readouterr().err


def test_a_registry_that_cannot_be_read_is_refused_when_the_parameter_is_too(tmp_path, monkeypatch):
    w = GateWorld(tmp_path, monkeypatch, registry=None, params="unread").go()
    assert w.generations == [] and w.commit_calls == []


def test_the_context_of_the_record_reaches_the_backend(tmp_path, monkeypatch):
    w = GateWorld(tmp_path, monkeypatch).go()
    assert w.miner.backend.num_ctx == fx.CONTEXT


def test_no_model_no_gate_no_context(tmp_path, monkeypatch):
    w = GateWorld(tmp_path, monkeypatch)
    monkeypatch.setattr(md, "MODEL_ID", "")
    w.whash = ""
    w.go()
    assert w.gate_calls == [] and getattr(w.miner.backend, "num_ctx", 0) == 0
    assert committed(w) == [[]]


def test_the_mock_backend_is_not_gated(tmp_path, monkeypatch):
    w = GateWorld(tmp_path, monkeypatch)
    w.backend_name = "mock"
    w.go()
    assert w.gate_calls == [] and committed(w) == [["--model-id", MODEL, "--weights-hash", MANIFEST]]


def test_a_draining_miner_does_not_ask_the_gate(tmp_path, monkeypatch):
    w = GateWorld(tmp_path, monkeypatch)
    (w.keydir / md.DRAIN_FILE).write_text("")
    w.go()
    assert w.gate_calls == [] and w.generations == []


@pytest.mark.parametrize("n", [2])
def test_the_gate_is_asked_for_each_job_and_the_registry_read_once_in_the_window(tmp_path, monkeypatch, n):
    w = GateWorld(tmp_path, monkeypatch, reqs=("job1800000000000", "job1800000000001")).go()
    assert len(w.generations) == n
    assert w.gate_calls.count("current-models") == 1           # kept five minutes
