"""The serve gate of the model registry in Python (modea/registry_gate.py), the twin of the Go kit's
internal/models/serve.go.

What is pinned:
  * The digest of a compute configuration is the chain's (x/modelregistry/types/model.go::ComputeConfig.Digest): the
    vector of x/modelregistry/types/g8_model_test.go::TestComputeDigestVector is read out of that Go file and compared, and so are
    the constants the twin copies (regular expressions, bounds, enum tables, the jobs version of config_hash, the
    rereading delays). A drift of the Go source turns these cases red.
  * Every decision of Gate.check and Gate.verdict: what differs is always refused, what cannot be read is refused while the
    registry is enforced and warned while it is not, an unreadable enforcement parameter is enforced, a registry that
    cannot be read serves nothing armed and is served with a warning disarmed.
  * The weights file is never checked whole: a blob the record lists, of the right size, is unknown, so an enforced
    registry refuses it (the module head says why), and a disarmed one serves it with a warning.
  * The commit flag --config-hash follows the help of this dendrad and the jobs version (>= 4), and is read again.
  * The marker names the judge in force with the registry's weights and configuration.
"""
import ast
import re
import sys
from pathlib import Path

import pytest

from checkout import repo_root

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
sys.path.insert(0, str(Path(__file__).resolve().parent))

from modea import registry_gate as rg  # noqa: E402
import registry_fixtures as fx  # noqa: E402

# The Go sources are read from the tree under test (DENDRA_REPO, set by the battery's clean copy), else from the
# tree this file sits in.
REPO = repo_root()
CHAIN = REPO / "chain"
GO_MODEL = CHAIN / "x/modelregistry/types/model.go"
GO_TEST = CHAIN / "x/modelregistry/types/g8_model_test.go"
GO_PB = CHAIN / "x/modelregistry/types/model.pb.go"
GO_SERVE = CHAIN / "cmd/dendra-miner/internal/models/serve.go"
GO_DECLARE = CHAIN / "cmd/dendra-miner/internal/models/declare.go"
GO_KIT = CHAIN / "cmd/dendra-miner/internal/presence/commit_kit.go"
GO_EPOCH = CHAIN / "cmd/dendra-miner/internal/presence/epoch.go"


def go(path):
    assert path.is_file(), f"{path}: the Go source this twin is compared with is missing"
    return path.read_text(encoding="utf-8")


# -- The chain's own constants ----------------------------------------------------------------------------------------
def test_the_digest_is_the_vector_of_the_go_test():
    src = go(GO_TEST)
    block = src[src.index("func TestComputeDigestVector"):]
    block = block[:block.index("\n}\n")]
    encoding = ast.literal_eval(re.search(r'const encoding = ("(?:[^"\\]|\\.)*")', block).group(1))
    digest = re.search(r'require\.Equal\(t, "([0-9a-f]{64})", c\.Digest\(\)\)', block).group(1)
    c = rg.Compute("ollama-0.34.4", "q8_0", True, 4, 8192)
    assert c.digest() == digest
    assert encoding == "\n".join([rg.COMPUTE_DIGEST_VERSION, "engine=ollama-0.34.4", "kv_cache_type=q8_0",
                                  "speculative=1", "parallel_slots=4", "context_tokens=8192", ""])
    import hashlib
    assert hashlib.sha256(encoding.encode()).hexdigest() == digest
    # Speculative off is written 0.
    off = rg.Compute("ollama-0.34.4", "q8_0", False, 4, 8192)
    assert off.digest() != digest
    assert off.digest() == hashlib.sha256(encoding.replace("speculative=1", "speculative=0").encode()).hexdigest()


def test_every_field_changes_the_digest():
    base = rg.Compute("ollama-0.34.4", "f16", False, 1, 8192)
    seen = {base.digest()}
    for other in (rg.Compute("ollama-0.35.0", "f16", False, 1, 8192), rg.Compute("ollama-0.34.4", "q8_0", False, 1, 8192),
                  rg.Compute("ollama-0.34.4", "f16", True, 1, 8192), rg.Compute("ollama-0.34.4", "f16", False, 2, 8192),
                  rg.Compute("ollama-0.34.4", "f16", False, 1, 8193)):
        assert other.digest() not in seen
        seen.add(other.digest())


def test_the_constants_are_the_chains():
    model = go(GO_MODEL)

    def regexp(name):
        return re.search(name + r"\s*=\s*regexp\.MustCompile\(`([^`]*)`\)", model).group(1)

    assert rg.ENGINE_RE.pattern == regexp("engineRe")
    assert rg.KV_CACHE_RE.pattern == regexp("kvCacheTypeRe")
    assert rg.LOWER_HEX64.pattern == regexp("sha256Re")

    def number(name):
        return eval(re.search(r"\b" + name + r"\s*=\s*([0-9 <]+)", model).group(1))

    assert (number("MinParallelSlots"), number("MaxParallelSlots")) == (rg.MIN_PARALLEL_SLOTS, rg.MAX_PARALLEL_SLOTS)
    assert (number("MinContextTokens"), number("MaxContextTokens")) == (rg.MIN_CONTEXT_TOKENS, rg.MAX_CONTEXT_TOKENS)
    assert re.search(r'computeDigestVersion\s*=\s*"([^"]*)"', model).group(1) == rg.COMPUTE_DIGEST_VERSION


def test_the_enum_tables_are_the_generated_ones():
    pb = go(GO_PB)

    def table(name):
        body = re.search(r"var " + name + r" = map\[string\]int32\{(.*?)\n\}", pb, re.S).group(1)
        return {k: int(v) for k, v in re.findall(r'"([A-Z_]+)":\s*([0-9]+)', body)}

    assert table("ModelKind_value") == rg.MODEL_KIND
    assert table("ArtifactRole_value") == rg.ARTIFACT_ROLE


def test_the_delays_and_the_jobs_version_are_the_go_kits():
    assert re.search(r"RecheckEvery = (\d+) \* time\.Minute", go(GO_SERVE)).group(1) == "5"
    assert rg.RECHECK_EVERY_S == 300.0
    assert re.search(r"RetryEvery\s+= time\.Minute", go(GO_DECLARE))
    assert rg.RETRY_EVERY_S == 60.0
    assert re.search(r"EpochRetryEvery = (\d+) \* time\.Second", go(GO_EPOCH)).group(1) == "120"
    assert rg.EPOCH_RETRY_EVERY_S == 120.0
    assert re.search(r"CommitConfigJobsVersion = (\d+)", go(GO_KIT)).group(1) == str(rg.COMMIT_CONFIG_JOBS_VERSION)


def test_the_environment_variables_are_the_go_kits():
    src = go(GO_SERVE)
    for name in (rg.WORK_MODELS_DIR_ENV, rg.WORK_SLOTS_ENV, rg.WORK_KV_ENV, rg.JUDGE_MODELS_DIR_ENV,
                 rg.JUDGE_SLOTS_ENV, rg.JUDGE_KV_ENV):
        assert f'"{name}"' in src, name


# -- The record of a model --------------------------------------------------------------------------------------------
def test_a_record_reads_by_name_or_by_number():
    r = fx.record("m", kind=1)
    r["artifacts"][0]["role"] = 1
    f = rg.read_fiche(r)
    assert not f.unreadable and f.kind == 1 and f.artifacts[0].role == rg.ROLE_WEIGHTS and f.has_compute()
    assert f.compute == rg.Compute(fx.ENGINE, "f16", False, 1, fx.CONTEXT)


@pytest.mark.parametrize("patch, why", [
    ({"kind": "MODEL_KIND_NEW"}, "kind"),
    ({"kind": 9}, "kind"),
    ({"min_mem_mb": "lots"}, "min_mem_mb"),
    ({"engines": "ollama"}, "engines is not a list"),
    ({"compute": "x"}, "compute is not an object"),
    ({"compute": fx.compute(speculative="yes")}, "speculative"),
    ({"compute": fx.compute(parallel_slots="x")}, "whole number of 32 bits"),
    ({"compute": fx.compute(context_tokens=1 << 33)}, "whole number of 32 bits"),
    ({"artifacts": "x"}, "artifacts is not a list"),
])
def test_a_record_the_kit_cannot_read_whole_is_unreadable(patch, why):
    r = fx.record("m")
    r.update(patch)
    f = rg.read_fiche(r)
    assert why in f.unreadable


@pytest.mark.parametrize("patch, why", [
    ({"role": "ARTIFACT_ROLE_NEW"}, "role"),
    ({"role": "ARTIFACT_ROLE_UNSPECIFIED"}, "no role"),
    ({"sha256": "AB" * 32}, "sha256"),
    ({"merkle_root": "ab"}, "merkle root"),
    ({"size_bytes": "0"}, "size"),
    ({"size_bytes": "big"}, "size"),
])
def test_a_weights_artifact_that_does_not_read_makes_the_record_unreadable(patch, why):
    r = fx.record("m")
    r["artifacts"][0].update(patch)
    assert why in rg.read_fiche(r).unreadable


def test_an_aux_artifact_needs_no_digest():
    r = fx.record("m")
    r["artifacts"].append({"path": "tokenizer.json", "role": "ARTIFACT_ROLE_AUX"})
    f = rg.read_fiche(r)
    assert not f.unreadable and len(f.payload()) == 1


# -- The enforcement parameter ----------------------------------------------------------------------------------------
@pytest.mark.parametrize("params, want", [
    (fx.armed(True), True), (fx.armed(False), False), (fx.disarmed(), False),
    (None, True),                                             # the read failed
    ({}, True),                                               # no params object
    ({"params": "x"}, True),
    ({"params": {"enforce_model_registry": "false"}}, True),  # not a boolean: never taken as off
    ({"params": {"enforceModelRegistry": False}}, False),     # the JSON name
    ({"params": {"enforce_model_registry": None}}, False),
])
def test_an_unreadable_enforcement_parameter_is_enforced(params, want):
    assert rg.read_armed(fx.Chain(params=params)) is want


# -- The gate ---------------------------------------------------------------------------------------------------------
class Clock:
    def __init__(self):
        self.t = 1000.0

    def __call__(self):
        return self.t


def make_gate(tmp_path, *, version=fx.ENGINE, slots="1", kv="f16", weights=("found", fx.BLOB, "d"), store=True,
              size=fx.SIZE, clock=None, calls=None):
    models_dir = tmp_path / "store"
    if store:
        fx.blob_file(models_dir, size=size)
    m = rg.Machine("http://engine", str(models_dir) if store is not None else "", slots, kv,
                   "DENDRA_ENGINE_PARALLEL_SLOTS", "DENDRA_ENGINE_KV_CACHE_TYPE", "DENDRA_ENGINE_MODELS_DIR")

    def read_version(ep):
        calls.append(("version", ep)) if calls is not None else None
        if isinstance(version, Exception):
            raise version
        return version

    def read_weights(ep, model):
        calls.append(("weights", ep, model)) if calls is not None else None
        return weights

    return rg.Gate(m, m, version=read_version, weights=read_weights, now=clock or Clock())


def chain_for(*records, params=None, **kw):
    cur, models = fx.registry(*records, **kw)
    return fx.Chain(cur, models, params if params is not None else fx.disarmed())


def verdict(tmp_path, armed, gate_kw=None, record=None, model="m"):
    gate = make_gate(tmp_path, **(gate_kw or {}))
    reg = rg.read_registry(chain_for(record or fx.record(model)))
    return gate.check(reg, armed, rg.ROLE_WORK, model, "m:latest")


def test_a_model_that_agrees_is_served_but_never_checked_whole(tmp_path):
    # The weights file is unknown to this twin (the module head): armed refuses, disarmed serves and says so.
    armed = verdict(tmp_path, True)
    assert not armed.serve and armed.config_hash == "" and armed.weights_hash == ""
    assert any("cannot be checked whole by the Python kit" in r for r in armed.refusals)
    off = verdict(tmp_path, False)
    assert off.serve and off.weights_hash == fx.BLOB and off.context_tokens == fx.CONTEXT
    assert off.config_hash == rg.Compute(fx.ENGINE, "f16", False, 1, fx.CONTEXT).digest()
    assert any("cannot be checked whole" in w for w in off.warnings)
    assert off.why().startswith("m (work model) is served without the registry's checks")


@pytest.mark.parametrize("armed", [True, False])
@pytest.mark.parametrize("gate_kw, fragment", [
    ({"version": "ollama-0.99.0"}, "engine: this machine runs ollama-0.99.0, the registry asks ollama-0.34.4"),
    ({"slots": "2"}, "parallel_slots: the engine runs 2, the registry asks 1"),
    ({"kv": "q8_0"}, "kv_cache_type: the engine runs q8_0, the registry asks f16"),
    ({"weights": ("found", "ee" * 32, "d")}, "which are not among the files the registry lists for it"),
    ({"size": fx.SIZE + 1}, f"its weights file is {fx.SIZE + 1} bytes, the registry lists {fx.SIZE} bytes"),
])
def test_what_differs_is_refused_armed_or_not(tmp_path, armed, gate_kw, fragment):
    v = verdict(tmp_path, armed, gate_kw)
    assert not v.serve and v.config_hash == "" and v.weights_hash == ""
    assert any(fragment in r for r in v.refusals), v.refusals


def test_a_record_that_asks_speculative_decoding_is_refused_always(tmp_path):
    rec = fx.record("m", compute=fx.compute(speculative=True))
    for armed in (True, False):
        v = verdict(tmp_path, armed, record=rec)
        assert not v.serve and any("speculative decoding" in r for r in v.refusals)


def test_an_invalid_compute_configuration_is_refused_always(tmp_path):
    rec = fx.record("m", compute=fx.compute(parallel_slots=99))
    v = verdict(tmp_path, False, record=rec)
    assert not v.serve and any("invalid compute configuration" in r for r in v.refusals)


def test_an_unreadable_record_is_refused_always(tmp_path):
    rec = fx.record("m", kind="MODEL_KIND_NEW")
    v = verdict(tmp_path, False, record=rec)
    assert not v.serve and any("unreadable by this kit" in r for r in v.refusals)


@pytest.mark.parametrize("gate_kw, fragment", [
    ({"version": ValueError("http://engine/api/version did not answer")}, "the version of the engine at http://engine"),
    ({"slots": ""}, "DENDRA_ENGINE_PARALLEL_SLOTS is not set in the miner's environment"),
    ({"slots": "many"}, "is not a whole number"),
    ({"kv": ""}, "DENDRA_ENGINE_KV_CACHE_TYPE is not set in the miner's environment"),
    ({"kv": "Q8!"}, "is not a cache type"),
    ({"weights": ("absent", "", "m:latest is not held by http://engine")}, "its weights could not be read on the engine"),
    ({"store": False}, "its weights file"),
    ({"store": None}, "the engine's model store is not mounted in the miner"),
])
def test_what_cannot_be_read_is_refused_armed_and_warned_disarmed(tmp_path, gate_kw, fragment):
    armed = verdict(tmp_path, True, gate_kw)
    assert not armed.serve and any(fragment in r for r in armed.refusals), armed.refusals
    off = verdict(tmp_path, False, gate_kw)
    assert off.serve and any(fragment in w for w in off.warnings), off.warnings


def test_a_model_the_registry_does_not_hold_is_unknown(tmp_path):
    gate = make_gate(tmp_path)
    reg = rg.read_registry(chain_for(fx.record("other")))
    armed = gate.check(reg, True, rg.ROLE_WORK, "m", "m:latest")
    assert not armed.serve and "the model registry holds no model \"m\"" in armed.refusals[0]
    off = gate.check(reg, False, rg.ROLE_WORK, "m", "m:latest")
    assert off.serve and off.config_hash == "" and off.context_tokens == 0


def test_a_record_without_compute_configuration_sends_no_config_hash(tmp_path):
    rec = fx.record("m")
    del rec["compute"]
    off = verdict(tmp_path, False, record=rec)
    assert off.serve and off.config_hash == "" and off.context_tokens == 0
    assert any("names no compute configuration" in w for w in off.warnings)
    assert not verdict(tmp_path, True, record=rec).serve


def test_a_refused_model_keeps_the_context_of_its_record(tmp_path):
    # Go: ContextTokens is set from the record whether or not the model is served (serve.go::check).
    v = verdict(tmp_path, True)
    assert not v.serve and v.context_tokens == fx.CONTEXT


def test_the_calls_to_the_engine_are_the_version_then_the_weights(tmp_path):
    calls = []
    gate = make_gate(tmp_path, calls=calls)
    gate.verdict(chain_for(fx.record("m")), rg.ROLE_WORK, "m", "m:latest")
    assert calls == [("version", "http://engine"), ("weights", "http://engine", "m:latest")]


# -- The registry that cannot be read -----------------------------------------------------------------------------
@pytest.mark.parametrize("unread", [("current-models",), ("models",)])
def test_a_registry_that_cannot_be_read_is_refused_armed_and_served_with_a_warning_disarmed(tmp_path, unread):
    cur, models = fx.registry(fx.record("m"))
    gate = make_gate(tmp_path)
    v = gate.verdict(fx.Chain(cur, models, fx.armed(), unread), rg.ROLE_WORK, "m", "m:latest")
    assert not v.serve and v.armed and "the model registry could not be read (" in v.refusals[0]
    assert "it is read again in a minute" in v.refusals[0]
    gate = make_gate(tmp_path)
    v = gate.verdict(fx.Chain(cur, models, fx.disarmed(), unread), rg.ROLE_WORK, "m", "m:latest")
    assert v.serve and not v.armed and v.config_hash == "" and v.context_tokens == 0
    assert "the model registry could not be read (" in v.warnings[0]


def test_an_unreadable_parameter_with_an_unreadable_registry_is_armed(tmp_path):
    gate = make_gate(tmp_path)
    v = gate.verdict(fx.Chain(None, None, None), rg.ROLE_WORK, "m", "m:latest")
    assert v.armed and not v.serve


def test_the_unread_registry_is_read_again_after_a_minute_and_the_verdict_kept_between(tmp_path):
    clock = Clock()
    cur, models = fx.registry(fx.record("m"))
    chain = fx.Chain(None, models, fx.disarmed())
    gate = make_gate(tmp_path, clock=clock)
    assert gate.verdict(chain, rg.ROLE_WORK, "m", "m:latest").config_hash == ""
    n = len(chain.reads)
    clock.t += 59
    gate.verdict(chain, rg.ROLE_WORK, "m", "m:latest")
    assert len(chain.reads) == n                     # kept
    chain.current = cur
    clock.t += 2
    v = gate.verdict(chain, rg.ROLE_WORK, "m", "m:latest")
    assert v.serve and v.config_hash                 # read again, and now read
    assert len(chain.reads) > n


class CheckedGate(rg.Gate):
    """A gate whose weights check is complete (as the Go kit's is for a good file), so its verdict carries no unknown.
    The Python kit never reads a file whole: its own verdicts always carry one (see the tests of RETRY_EVERY_S)."""

    def _weights_of(self, f, m, engine_model):
        return fx.BLOB, [], []


def test_a_verdict_is_kept_five_minutes_and_a_registry_lost_afterwards_keeps_it(tmp_path):
    clock = Clock()
    chain = chain_for(fx.record("m"))
    base = make_gate(tmp_path, clock=clock)
    gate = CheckedGate(base.work, base.judge, version=base._version, weights=base._weights, now=clock)
    first = gate.verdict(chain, rg.ROLE_WORK, "m", "m:latest")
    n = len(chain.reads)
    clock.t += 299
    assert gate.verdict(chain, rg.ROLE_WORK, "m", "m:latest") == first and len(chain.reads) == n
    clock.t += 2
    chain.current = None                             # the node stops answering
    v = gate.verdict(chain, rg.ROLE_WORK, "m", "m:latest")
    assert v.config_hash == first.config_hash and v.serve == first.serve   # the last verdict stands
    assert len(chain.reads) > n


def test_each_role_and_engine_model_has_its_verdict(tmp_path):
    gate = make_gate(tmp_path)
    chain = chain_for(fx.record("m"))
    a = gate.verdict(chain, rg.ROLE_WORK, "m", "m:latest")
    n = len(chain.reads)
    gate.verdict(chain, rg.ROLE_JUDGE, "m", "m:latest")
    gate.verdict(chain, rg.ROLE_WORK, "m", "other:latest")
    assert len(chain.reads) > n and a.role == rg.ROLE_WORK


# -- The operator's lines ---------------------------------------------------------------------------------------------
def test_the_operator_lines_are_the_go_kits(tmp_path):
    go_src = go(GO_SERVE)
    v = verdict(tmp_path, True, {"slots": "2"})
    assert not v.serve
    assert go_src.count("is not served: %s") == 1 and v.why().startswith("m (work model) is not served: parallel_slots:")
    # Both say the value read and the value asked. The way out differs: the kit names the command that writes its settings
    # again on this machine (internal/hostcmd), the reference names the line of the .env.
    for fragment in ("the engine runs %d, the registry asks %d (%s). Write the ",
                     'kit\'s settings again with "+hostcmd.Reinstall("--yes"), slots, want.ParallelSlots, m.SlotsVar)'):
        assert go_src.count(fragment) == 1
    assert "the engine runs 2, the registry asks 1: " in v.why()
    assert "set DENDRA_ENGINE_PARALLEL_SLOTS=1 in the .env beside the settings file, then restart (docker compose up -d)" in v.why()
    assert "is served without the registry's checks, which the chain does not enforce yet: %s" in go_src


def test_serving_says_a_changed_verdict_once(tmp_path, capsys):
    s = rg.Serving(make_gate(tmp_path))
    chain = chain_for(fx.record("m"))
    assert s.check(chain, rg.ROLE_WORK, "m", "m:latest", "miner") is True       # disarmed: served with a warning
    assert s.check(chain, rg.ROLE_WORK, "m", "m:latest", "miner") is True
    err = capsys.readouterr().err
    assert err.count("[miner] m (work model) is served without the registry's checks") == 1


def test_serving_without_a_gate_or_a_model_checks_nothing(tmp_path):
    chain = fx.Chain(None, None, None)
    s = rg.Serving(None)
    assert s.check(chain, rg.ROLE_WORK, "m", "m", "miner") is True and s.verdict == rg.Verdict()
    s = rg.Serving(make_gate(tmp_path))
    assert s.check(chain, rg.ROLE_WORK, " ", "m", "miner") is True and s.verdict.config_hash == ""
    assert chain.reads == []


def test_the_gate_reads_its_machines_from_the_environment():
    env = {"OLLAMA_ENDPOINT": "http://work/", "DENDRA_ENGINE_PARALLEL_SLOTS": "2", "DENDRA_ENGINE_KV_CACHE_TYPE": "q8_0",
           "DENDRA_ENGINE_MODELS_DIR": "/engine", "DENDRA_JUDGE_ENDPOINT": "http://judge/ ",
           "DENDRA_JUDGE_PARALLEL_SLOTS": "3", "DENDRA_JUDGE_KV_CACHE_TYPE": "f16", "DENDRA_JUDGE_MODELS_DIR": "/judge"}
    g = rg.gate_from_env(env.get)
    assert (g.work.endpoint, g.work.slots, g.work.kv_cache, g.work.models_dir) == ("http://work", "2", "q8_0", "/engine")
    assert (g.judge.endpoint, g.judge.slots, g.judge.kv_cache, g.judge.models_dir) == ("http://judge", "3", "f16", "/judge")
    alone = rg.gate_from_env({"OLLAMA_ENDPOINT": "http://work", "DENDRA_ENGINE_PARALLEL_SLOTS": "2"}.get)
    assert alone.judge == alone.work                  # the judge's engine is the work one when none is named
    assert rg.gate_from_env({}.get).work.endpoint == "http://localhost:11434"


# -- The registry's reading -------------------------------------------------------------------------------------------
def test_the_two_answers_must_agree():
    cur, models = fx.registry(fx.record("m"), judge="gone")
    with pytest.raises(rg.RegistryUnread, match="registry answers disagree: gone"):
        rg.read_registry(fx.Chain(cur, models))


@pytest.mark.parametrize("cur", [{"height": "0"}, {"height": "x"}, {}, {"height": "5", "judge": "m"},
                                 {"height": "5", "judge": {"model": {}}}, {"height": "5", "work": "m"},
                                 {"height": "5", "work": [{"model": {"id": " "}}]}])
def test_a_current_models_answer_that_does_not_read_is_an_unread_registry(cur):
    with pytest.raises(rg.RegistryUnread):
        rg.read_registry(fx.Chain(cur, {"models": [fx.record("m")]}))


@pytest.mark.parametrize("models", [{"models": "x"}, {"models": [{"kind": "MODEL_KIND_TEXT"}]},
                                    {"models": [fx.record("m", activate_height="x")]}])
def test_a_models_answer_that_does_not_read_is_an_unread_registry(models):
    with pytest.raises(rg.RegistryUnread):
        rg.read_registry(fx.Chain({"height": "5"}, models))


# -- The commit's --config-hash ---------------------------------------------------------------------------------------
HASH = rg.Compute(fx.ENGINE, "f16", False, 1, fx.CONTEXT).digest()
HELP_WITH = "Usage:\n  dendrad tx jobs create-commit [flags]\n\nFlags:\n      --config-hash string\n      --kit-version uint\n"
HELP_WITHOUT = "Usage:\n  dendrad tx jobs create-commit [flags]\n\nFlags:\n      --kit-version uint\n"


class Cli:
    """The dendrad of a commit's flags: the help of create-commit and the jobs version, counted."""

    def __init__(self, help_text=HELP_WITH, version=4):
        self.help_text, self.version, self.helps, self.versions = help_text, version, 0, 0

    def __call__(self, argv):
        if argv[-1] == "--help":
            self.helps += 1
            return (0, self.help_text, "") if self.help_text is not None else (1, "", "boom")
        assert argv[:4] == ["dendrad", "query", "upgrade", "module-versions"] and argv[-2:] == ["--", "jobs"], argv
        self.versions += 1
        if self.version is None:
            return 1, "", "connection refused"
        return 0, '{"module_versions": [{"name": "jobs", "version": "%s"}]}' % self.version, ""


def kit_with(cli, clock=None):
    return rg.CommitKit(runner=cli, node=lambda: ["--node", "tcp://x:1"], now=clock or Clock())


def test_the_flag_goes_out_with_a_digest_a_listing_dendrad_and_a_chain_at_4_or_more():
    for version in (4, 5):
        assert kit_with(Cli(version=version)).config_flags(HASH) == ["--config-hash", HASH]


@pytest.mark.parametrize("bad", ["", "ABC", HASH.upper(), HASH[:-1], HASH + "0", None, " " + HASH])
def test_a_digest_that_is_not_64_lowercase_hex_digits_sends_nothing_and_asks_nothing(bad):
    cli = Cli()
    assert kit_with(cli).config_flags(bad) == [] and (cli.helps, cli.versions) == (0, 0)


def test_a_dendrad_that_does_not_list_the_flag_sends_nothing_and_does_not_ask_the_chain():
    cli = Cli(HELP_WITHOUT)
    assert kit_with(cli).config_flags(HASH) == [] and cli.versions == 0


@pytest.mark.parametrize("version", [3, 2, 0])
def test_a_chain_below_jobs_version_4_gets_no_flag(version):
    assert kit_with(Cli(version=version)).config_flags(HASH) == []


def test_an_unread_chain_gets_no_flag_and_is_asked_again_after_two_minutes():
    clock, cli = Clock(), Cli(version=None)
    kit = kit_with(cli, clock)
    assert kit.config_flags(HASH) == [] and cli.versions == 1
    clock.t += 119
    assert kit.config_flags(HASH) == [] and cli.versions == 1          # not asked yet
    cli.version = 4
    clock.t += 2
    assert kit.config_flags(HASH) == ["--config-hash", HASH] and cli.versions == 2


def test_a_chain_below_4_is_asked_again_and_a_chain_at_4_never_again():
    clock, cli = Clock(), Cli(version=3)
    kit = kit_with(cli, clock)
    assert kit.config_flags(HASH) == []
    cli.version = 4
    clock.t += 121
    assert kit.config_flags(HASH) == ["--config-hash", HASH]
    for _ in range(3):
        assert kit.config_flags(HASH) == ["--config-hash", HASH]
    assert cli.versions == 2 and cli.helps == 1


def test_an_unread_help_is_asked_again_and_a_read_one_kept():
    cli = Cli(None)
    kit = kit_with(cli)
    assert kit.config_flags(HASH) == [] and kit.config_flags(HASH) == [] and cli.helps == 2
    cli.help_text = HELP_WITH
    assert kit.config_flags(HASH) == ["--config-hash", HASH]
    kit.config_flags(HASH)
    assert cli.helps == 3


def test_the_jobs_version_is_asked_at_the_node_before_the_positional():
    seen = []

    def runner(argv):
        seen.append(argv)
        return 0, '{"module_versions": [{"name": "jobs"}]}', ""

    assert rg.read_jobs_version(runner, ["--node", "tcp://x:1"]) == (0, "")
    assert seen == [["dendrad", "query", "upgrade", "module-versions", "--output", "json", "--node", "tcp://x:1", "--",
                     "jobs"]]


@pytest.mark.parametrize("out, want", [
    ('{"module_versions": [{"name": "jobs", "version": "7"}]}', 7),
    ('{"module_versions": [{"name": "bank", "version": "7"}]}', None),
    ('{"module_versions": [{"name": "jobs", "version": "x"}]}', None),
    ('{"module_versions": "jobs"}', None), ("not json", None),
])
def test_the_jobs_version_reads_or_is_none(out, want):
    assert rg.read_jobs_version(lambda argv: (0, out, ""))[0] == want


# -- The marker -------------------------------------------------------------------------------------------------------
def test_the_marker_names_the_judge_in_force_with_the_registry_values():
    judge = fx.record("judge-j", kind="MODEL_KIND_JUDGE")
    cur, models = fx.registry(fx.record("m"), judge, judge="judge-j", work=("m",))
    mid, weights, config = rg.marker_judge(fx.Chain(cur, models))
    assert (mid, weights, config) == ("judge-j", fx.BLOB, HASH)


def test_the_marker_takes_the_first_weights_artifact_or_the_first_adapter():
    r = fx.record("judge-j", kind="MODEL_KIND_JUDGE")
    first = r["artifacts"][0]
    adapter = dict(first, role="ARTIFACT_ROLE_ADAPTER", sha256="aa" * 32)
    weights = dict(first, sha256="bb" * 32)
    r["artifacts"] = [adapter, weights]
    assert rg.marker_judge(fx.Chain(*fx.registry(r, judge="judge-j")))[1] == "bb" * 32
    r["artifacts"] = [adapter]
    assert rg.marker_judge(fx.Chain(*fx.registry(r, judge="judge-j")))[1] == "aa" * 32


def test_a_judge_without_a_compute_configuration_is_named_without_a_config():
    r = fx.record("judge-j", kind="MODEL_KIND_JUDGE")
    del r["compute"]
    assert rg.marker_judge(fx.Chain(*fx.registry(r, judge="judge-j")))[2] == ""
    r["compute"] = fx.compute(parallel_slots=0)           # invalid: no digest of it is named
    assert rg.marker_judge(fx.Chain(*fx.registry(r, judge="judge-j")))[2] == ""


@pytest.mark.parametrize("chain, why", [
    (fx.Chain(None, None), "current models unread"),
    (fx.Chain(*fx.registry(fx.record("m"))), "no judge model is in force"),
    (fx.Chain(*fx.registry(fx.record("j", kind="MODEL_KIND_NEW"), judge="j")), "unreadable by this kit"),
])
def test_a_marker_without_a_readable_judge_names_no_model(chain, why):
    with pytest.raises(rg.RegistryUnread, match=why):
        rg.marker_judge(chain)


def test_a_verdict_that_carries_an_unknown_is_read_again_after_a_minute_not_five(tmp_path):
    clock = Clock()
    chain = chain_for(fx.record("m"))
    gate = make_gate(tmp_path, clock=clock)
    v = gate.verdict(chain, rg.ROLE_WORK, "m", "m:latest")
    assert v.unknown and v.next_at == clock.t + rg.RETRY_EVERY_S
    n = len(chain.reads)
    clock.t += rg.RETRY_EVERY_S - 1
    gate.verdict(chain, rg.ROLE_WORK, "m", "m:latest")
    assert len(chain.reads) == n
    clock.t += 2
    gate.verdict(chain, rg.ROLE_WORK, "m", "m:latest")
    assert len(chain.reads) > n


def test_a_verdict_without_an_unknown_is_kept_five_minutes(tmp_path):
    clock = Clock()
    chain = chain_for(fx.record("m"))
    base = make_gate(tmp_path, clock=clock)
    gate = CheckedGate(base.work, base.judge, version=base._version, weights=base._weights, now=clock)
    v = gate.verdict(chain, rg.ROLE_WORK, "m", "m:latest")
    assert not v.unknown and v.next_at == clock.t + rg.RECHECK_EVERY_S


def test_a_difference_alone_is_not_an_unknown(tmp_path):
    clock = Clock()
    base = make_gate(tmp_path, clock=clock, slots="2")
    gate = CheckedGate(base.work, base.judge, version=base._version, weights=base._weights, now=clock)
    v = gate.verdict(chain_for(fx.record("m")), rg.ROLE_WORK, "m", "m:latest")
    assert not v.serve and not v.unknown and v.next_at == clock.t + rg.RECHECK_EVERY_S


def test_a_weights_artifact_without_a_merkle_root_is_an_unknown_not_an_unreadable_record(tmp_path):
    r = fx.record("m")
    del r["artifacts"][0]["merkle_root"]
    f = rg.read_fiche(r)
    assert f.unreadable == "" and f.payload()[0].merkle_root == ""
    off = verdict(tmp_path, False, record=r)
    on = verdict(tmp_path, True, record=r)
    assert off.serve and off.unknown and any("merkle root" in w for w in off.warnings)
    assert not on.serve and any("merkle root" in x for x in on.refusals)


def test_a_record_without_compute_is_an_unknown_and_the_judge_stays_recognised(tmp_path):
    r = fx.record("judge-j", kind="MODEL_KIND_JUDGE")
    del r["compute"]
    del r["artifacts"][0]["merkle_root"]
    f = rg.read_fiche(r)
    assert f.unreadable == "" and not f.has_compute()
    mid, weights, config = rg.marker_judge(fx.Chain(*fx.registry(r, judge="judge-j")))
    assert (mid, weights, config) == ("judge-j", fx.BLOB, "")
    assert rg.read_registry(fx.Chain(*fx.registry(r, judge="judge-j"))).models["judge-j"].judge
    off = verdict(tmp_path, False, record=r, model="judge-j")
    on = verdict(tmp_path, True, record=r, model="judge-j")
    assert off.serve and off.unknown and not on.serve
    assert any("no compute configuration" in w for w in off.warnings)
