"""The serve gate of the model registry (G8): the Python twin of chain/cmd/dendra-miner/internal/models/serve.go.

Once the registry is enforced (jobs parameter enforce_model_registry), a commit names model_id, weights_hash and
config_hash, and x/jobs/keeper/job_models.go::commitModelAllowed refuses it unless weights_hash is the sha256 of a
weights or adapter artifact of the model and config_hash is exactly the digest of its compute configuration
(x/modelregistry/types/model.go::ComputeConfig.Digest, encoding `dendra-compute-v1`). This module decides, before a
model's jobs are taken or a commit is sent on it, whether this machine runs that model, with the same decisions, in the
same order and with the same messages to the operator as the Go kit (Gate.Verdict, Gate.check, Gate.configuration,
Gate.weightsOf, ReadArmed, MarkerJudge, presence.CommitConfigFlags), so that the equivalence benches of
dendra/onchain-staging/miner_equivalence compare the two on the same worlds.

What this twin does not do: it never checks the weights file. The Go gate hashes the file and builds its merkle root
(models/serve.go::measureBlob), and x/modelregistry/types/merkle.go::WeightsMerkleRoot is the one construction of that
tree: its comment forbids any other, so none is written here. The Python gate reads what the engine says it serves
(POST /api/show), refuses at once a blob the record does not list and a file whose size differs from the record's, and
takes every file it cannot check whole as unknown: unknown is refused while the registry is enforced and only warned
while it is not. A registry model the chain enforces is therefore never served by the Python daemon; use the Go kit
(dendra-miner) for it. The equivalence benches count the cases that need the file check apart, as Go-only cases.

A file or a configuration that differs from the record is never served, enforced or not. What cannot be read (a store not
mounted, a setting absent from the environment, an engine that does not answer, a record without compute configuration)
refuses the model while the registry is enforced and serves it with a warning while it is not. An unreadable
enforcement parameter is taken as enforced.
"""
from __future__ import annotations

import hashlib
import json
import os
import re
import subprocess
import sys
import time
import urllib.error
import urllib.request
from dataclasses import dataclass, field as dc_field, replace

from .kit_cli import cli_offers

# -- The chain's own constants, written once here and compared with the Go source by tests/test_registry_gate.py ----
COMPUTE_DIGEST_VERSION = "dendra-compute-v1"        # x/modelregistry/types/model.go::computeDigestVersion
ENGINE_RE = re.compile(r"^[a-z0-9][a-z0-9.+-]{0,31}$")   # model.go::engineRe
KV_CACHE_RE = re.compile(r"^[a-z0-9][a-z0-9_]{0,15}$")   # model.go::kvCacheTypeRe
MIN_PARALLEL_SLOTS, MAX_PARALLEL_SLOTS = 1, 64
MIN_CONTEXT_TOKENS, MAX_CONTEXT_TOKENS = 1, 1 << 20
LOWER_HEX64 = re.compile(r"^[0-9a-f]{64}$")        # model.go::sha256Re

MODEL_KIND = {"MODEL_KIND_UNSPECIFIED": 0, "MODEL_KIND_TEXT": 1, "MODEL_KIND_IMAGE": 2, "MODEL_KIND_JUDGE": 3,
              "MODEL_KIND_EMBEDDING": 4}
ARTIFACT_ROLE = {"ARTIFACT_ROLE_UNSPECIFIED": 0, "ARTIFACT_ROLE_WEIGHTS": 1, "ARTIFACT_ROLE_ADAPTER": 2,
                 "ARTIFACT_ROLE_AUX": 3}
KIND_JUDGE = MODEL_KIND["MODEL_KIND_JUDGE"]
ROLE_WEIGHTS, ROLE_ADAPTER, ROLE_AUX = 1, 2, 3

# The jobs module's consensus version from which MsgCreateCommit carries config_hash (field 81 of
# proto/dendra/jobs/v1/tx.proto): presence/commit_kit.go::CommitConfigJobsVersion.
COMMIT_CONFIG_JOBS_VERSION = 4
# How long a verdict read from the chain is kept, and how long a registry that cannot be read waits for its next
# reading (models/serve.go::RecheckEvery, models/declare.go::RetryEvery); the jobs version of a commit is asked
# again after presence/epoch.go::EpochRetryEvery.
RECHECK_EVERY_S = 300.0
RETRY_EVERY_S = 60.0
EPOCH_RETRY_EVERY_S = 120.0

# The variables of the machine (models/serve.go): the engine's store mounted read-only, and the two server settings of
# each engine.
WORK_MODELS_DIR_ENV, WORK_SLOTS_ENV, WORK_KV_ENV = ("DENDRA_ENGINE_MODELS_DIR", "DENDRA_ENGINE_PARALLEL_SLOTS",
                                                    "DENDRA_ENGINE_KV_CACHE_TYPE")
JUDGE_MODELS_DIR_ENV, JUDGE_SLOTS_ENV, JUDGE_KV_ENV = ("DENDRA_JUDGE_MODELS_DIR", "DENDRA_JUDGE_PARALLEL_SLOTS",
                                                       "DENDRA_JUDGE_KV_CACHE_TYPE")
ROLE_WORK, ROLE_JUDGE = "work", "judge"


# -- Reading the chain's answers -----------------------------------------------------------------------------------
class ChainUnread(Exception):
    """A query that failed, or answered something that is not a JSON object."""


def uint_value(v):
    """An unsigned integer written as digits (a number or a string), or None: anything else is not a value."""
    if isinstance(v, bool):
        return None
    if isinstance(v, int):
        return v if 0 <= v < 1 << 64 else None
    if isinstance(v, str) and v.isascii() and v.isdigit():
        n = int(v)
        return n if n < 1 << 64 else None
    return None


def field(d, snake, camel):
    """A field of a chain answer under its proto name or its JSON name."""
    if snake in d:
        return d[snake]
    return d.get(camel)


def bounded(s) -> str:
    """One line of at most 200 characters (models/declare.go::bounded)."""
    return " ".join(str(s).split())[:200]


class DendradChain:
    """The reads of a process through its `dendrad`: `read` for `dendrad query ...`, `query` for `query jobs <sub>`.
    The node flags are read from `node` (a callable returning the argv words, as each worker's `_node`)."""

    def __init__(self, node=None, timeout=20, runner=None):
        self._node = node or (lambda: (["--node", os.environ["DENDRA_NODE"]] if os.environ.get("DENDRA_NODE") else []))
        self._timeout = timeout
        self._runner = runner or self._run

    @staticmethod
    def _run(argv, timeout):
        r = subprocess.run(argv, capture_output=True, text=True, timeout=timeout, input="")
        return r.returncode, r.stdout or "", r.stderr or ""

    def _exec(self, argv):
        try:
            rc, out, _err = self._runner(argv, self._timeout)
        except (OSError, subprocess.SubprocessError) as e:
            raise ChainUnread(f"{type(e).__name__}: {e}") from e
        if rc != 0:
            raise ChainUnread(f"exit status {rc}")
        try:
            d = json.loads(out)
        except ValueError as e:
            raise ChainUnread(f"the answer is not JSON ({e})") from e
        if not isinstance(d, dict):
            raise ChainUnread("answer is not an object")
        return d

    def read(self, *args):
        args = list(args)
        i = args.index("--") if "--" in args else len(args)
        return self._exec(["dendrad", *args[:i], *self._node(), *args[i:]])

    def query(self, sub, *pos):
        return self._exec(["dendrad", "query", "jobs", sub, "--output", "json", *self._node(), "--", *pos])


def read_armed(chain) -> bool:
    """The jobs parameter enforce_model_registry: absent is the proto3 false; a parameter that cannot be read is taken
    as enforced, the side on which a commit is never sent unchecked (models/serve.go::ReadArmed)."""
    try:
        d = chain.query("params")
    except ChainUnread:
        return True
    p = d.get("params")
    if not isinstance(p, dict):
        return True
    v = field(p, "enforce_model_registry", "enforceModelRegistry")
    if v is None:
        return False
    if isinstance(v, bool):
        return v
    return True


# -- The compute configuration and its digest --------------------------------------------------------------------
@dataclass(frozen=True)
class Compute:
    engine: str = ""
    kv_cache_type: str = ""
    speculative: bool = False
    parallel_slots: int = 0
    context_tokens: int = 0

    def digest(self) -> str:
        """The config_hash a commit carries: the SHA-256, in 64 lowercase hex digits, of the canonical encoding of
        x/modelregistry/types/model.go::ComputeConfig.Digest, one line per field."""
        enc = "\n".join([COMPUTE_DIGEST_VERSION, "engine=" + self.engine, "kv_cache_type=" + self.kv_cache_type,
                         "speculative=" + ("1" if self.speculative else "0"),
                         "parallel_slots=%d" % self.parallel_slots, "context_tokens=%d" % self.context_tokens, ""])
        return hashlib.sha256(enc.encode()).hexdigest()

    def validate(self, engines) -> str:
        """"" for a configuration that passes ComputeConfig.ValidateBasic, the reason otherwise."""
        if self.engine == "":
            return "compute configuration required (engine is empty)"
        if not ENGINE_RE.match(self.engine):
            return f"compute: engine {json.dumps(self.engine)} must match {ENGINE_RE.pattern}"
        if self.engine not in engines:
            return f"compute: engine {json.dumps(self.engine)} is not one of the model's engines"
        if not KV_CACHE_RE.match(self.kv_cache_type):
            return f"compute: kv_cache_type {json.dumps(self.kv_cache_type)} must match {KV_CACHE_RE.pattern}"
        if not MIN_PARALLEL_SLOTS <= self.parallel_slots <= MAX_PARALLEL_SLOTS:
            return (f"compute: parallel_slots must be {MIN_PARALLEL_SLOTS} to {MAX_PARALLEL_SLOTS}, "
                    f"got {self.parallel_slots}")
        if not MIN_CONTEXT_TOKENS <= self.context_tokens <= MAX_CONTEXT_TOKENS:
            return (f"compute: context_tokens must be {MIN_CONTEXT_TOKENS} to {MAX_CONTEXT_TOKENS}, "
                    f"got {self.context_tokens}")
        return ""


# -- The record of a model (models/fiche.go) ---------------------------------------------------------------------
@dataclass(frozen=True)
class Artifact:
    path: str = ""
    role: int = 0
    sha256: str = ""
    size_bytes: int = 0
    merkle_root: str = ""


@dataclass(frozen=True)
class Fiche:
    """What the kit reads of one registry record. Rule of zero: a field the record omits is the zero of its type; a
    field present and unreadable is never a default (an enum this kit does not know, a compute configuration or a weights
    artifact that does not read makes the record `unreadable`, and the gate serves no unreadable model)."""
    kind: int = 0
    min_mem_mb: int = 0
    engines: tuple = ()
    compute: Compute = dc_field(default_factory=Compute)
    artifacts: tuple = ()
    unreadable: str = ""

    def has_compute(self) -> bool:
        return self.compute != Compute()

    def payload(self) -> list:
        """The weights and adapter artifacts, the files a commit's weights_hash can name."""
        return [a for a in self.artifacts if a.role in (ROLE_WEIGHTS, ROLE_ADAPTER)]


def _enum_of(v, by_name):
    """(value, ok): an enum printed by name or by number; absent is the zero value."""
    if v is None:
        return 0, True
    if isinstance(v, str) and v in by_name:
        return by_name[v], True
    n = uint_value(v)
    if n is None or n > 0x7FFFFFFF or n not in by_name.values():
        return 0, False
    return n, True


def _text_of(d, snake, camel):
    v = field(d, snake, camel)
    if v is None:
        return "", True
    return (v, True) if isinstance(v, str) else ("", False)


def _uint_of(d, snake, camel, limit):
    v = field(d, snake, camel)
    if v is None:
        return 0, True
    n = uint_value(v)
    return (n, True) if n is not None and n <= limit else (0, False)


def read_fiche(m: dict) -> Fiche:
    """One record of `query modelregistry models` (models/fiche.go::ReadFiche)."""
    def bad(why):
        return Fiche(unreadable=why)

    kind, ok = _enum_of(m.get("kind"), MODEL_KIND)
    if not ok:
        return bad(f"kind {m.get('kind')} is not one this kit knows")
    min_mem, ok = _uint_of(m, "min_mem_mb", "minMemMb", (1 << 64) - 1)
    if not ok:
        return bad(f"min_mem_mb {field(m, 'min_mem_mb', 'minMemMb')} is not a whole number")
    engines = []
    raw = m.get("engines")
    if raw is not None:
        if not isinstance(raw, list):
            return bad("engines is not a list")
        for e in raw:
            if not isinstance(e, str):
                return bad(f"an engine is not a name: {e}")
            engines.append(e)
    compute = Compute()
    raw = m.get("compute")
    if raw is not None:
        if not isinstance(raw, dict):
            return bad("compute is not an object")
        engine, ok = _text_of(raw, "engine", "engine")
        if not ok:
            return bad("compute.engine is not a name")
        kv, ok = _text_of(raw, "kv_cache_type", "kvCacheType")
        if not ok:
            return bad("compute.kv_cache_type is not a name")
        spec = raw.get("speculative")
        if spec is not None and not isinstance(spec, bool):
            return bad("compute.speculative is not true or false")
        slots, slots_ok = _uint_of(raw, "parallel_slots", "parallelSlots", (1 << 32) - 1)
        context, context_ok = _uint_of(raw, "context_tokens", "contextTokens", (1 << 32) - 1)
        if not slots_ok or not context_ok:
            return bad("compute.parallel_slots or compute.context_tokens is not a whole number of 32 bits")
        compute = Compute(engine, kv, bool(spec), slots, context)
    artifacts = []
    raw = m.get("artifacts")
    if raw is not None:
        if not isinstance(raw, list):
            return bad("artifacts is not a list")
        for i, x in enumerate(raw):
            a, why = _read_artifact(x if isinstance(x, dict) else None)
            if why:
                return bad(f"artifact {i + 1}: {why}")
            artifacts.append(a)
    return Fiche(kind, min_mem, tuple(engines), compute, tuple(artifacts))


def _read_artifact(d):
    """(artifact, why): why is "" when it reads. A weights or adapter artifact needs every field the kit checks a
    download against: its sha256 and merkle root as 64 lowercase hex digits, its size above zero."""
    if d is None:
        return Artifact(), "not an object"
    role, ok = _enum_of(d.get("role"), ARTIFACT_ROLE)
    if not ok:
        return Artifact(), f"role {d.get('role')} is not one this kit knows"
    if role == 0:
        return Artifact(role=role), "it has no role"
    path, _ = _text_of(d, "path", "path")
    if role == ROLE_AUX:
        return Artifact(path=path, role=role), ""
    sha, ok_sha = _text_of(d, "sha256", "sha256")
    root, ok_root = _text_of(d, "merkle_root", "merkleRoot")
    size, ok_size = _uint_of(d, "size_bytes", "sizeBytes", (1 << 64) - 1)
    if not ok_sha or not LOWER_HEX64.match(sha):
        return Artifact(path=path, role=role), "the sha256 of a weights file is not 64 lowercase hex digits"
    # An absent root (a record from before G8) is an unknown of the gate, never an unreadable record; a root that is
    # present and malformed is unreadable.
    if not ok_root or (root.strip() != "" and not LOWER_HEX64.match(root.strip())):
        return Artifact(path=path, role=role), "the merkle root of a weights file is not 64 lowercase hex digits"
    if not ok_size or size == 0:
        return Artifact(path=path, role=role), "the size of a weights file is not a whole number above zero"
    return Artifact(path, role, sha, size, root.strip()), ""


# -- The registry (models/declare.go::ReadRegistry) --------------------------------------------------------------
class RegistryUnread(Exception):
    """The registry could not be read whole: never an empty registry."""


@dataclass(frozen=True)
class Model:
    id: str
    fiche: Fiche
    judge: bool = False
    activate_height: int = 0
    sunset_height: int = 0
    revoked: int = 0


@dataclass(frozen=True)
class Registry:
    height: int = 0
    judge: str = ""
    embedder: str = ""
    models: dict = dc_field(default_factory=dict)


def _height(d, snake, camel):
    v = field(d, snake, camel)
    if v is None:
        return 0
    n = uint_value(v)
    if n is None or n > 1 << 62:
        raise RegistryUnread(f"{snake} is not a height: {v}")
    return n


def _in_force(d, name):
    raw = d.get(name)
    if raw is None:
        return ""
    if not isinstance(raw, dict):
        raise RegistryUnread(f"current models unreadable: {name} is not an object")
    m = raw.get("model")
    if not isinstance(m, dict):
        raise RegistryUnread(f"current models unreadable: {name} has no model")
    mid = m.get("id")
    if not isinstance(mid, str) or not mid.strip():
        raise RegistryUnread(f"current models unreadable: {name} has no model id")
    return mid


def _work_in_force(d):
    raw = d.get("work")
    if raw is None:
        return []
    if not isinstance(raw, list):
        raise RegistryUnread("current models unreadable: work is not a list")
    ids = []
    for x in raw:
        model = (x.get("model") if isinstance(x, dict) else None)
        mid = model.get("id") if isinstance(model, dict) else None
        if not isinstance(mid, str) or not mid.strip():
            raise RegistryUnread("current models unreadable: a work model has no id")
        ids.append(mid)
    return ids


def read_registry(chain) -> Registry:
    """`query modelregistry current-models 0` for the height and the models in force, `query modelregistry models` for
    every record. Any answer it cannot read is an error, never an empty registry."""
    try:
        cur = chain.read("query", "modelregistry", "current-models", "0", "--output", "json")
    except ChainUnread as e:
        raise RegistryUnread(f"current models unread: {e}") from e
    height = _height(cur, "height", "height")
    if height < 1:
        raise RegistryUnread(f"current models unreadable: height {height}")
    judge = _in_force(cur, "judge")
    embedder = _in_force(cur, "embedder")
    try:
        allm = chain.read("query", "modelregistry", "models", "--output", "json")
    except ChainUnread as e:
        raise RegistryUnread(f"registered models unread: {e}") from e
    models = {}
    raw = allm.get("models")
    if raw is not None and not isinstance(raw, list):
        raise RegistryUnread("registered models unreadable: models is not a list")
    for m in raw or []:
        mid = m.get("id") if isinstance(m, dict) else None
        if not isinstance(mid, str) or not mid.strip():
            raise RegistryUnread("registered models unreadable: a record has no id")
        fiche = read_fiche(m)
        models[mid] = Model(mid, fiche, fiche.kind == KIND_JUDGE, _height(m, "activate_height", "activateHeight"),
                            _height(m, "sunset_height", "sunsetHeight"), _height(m, "revoked_height", "revokedHeight"))
    # The two answers must agree: a model in force that the record list lacks is a node behind or a partial answer.
    for mid in [*_work_in_force(cur), judge, embedder]:
        if mid and mid not in models:
            raise RegistryUnread(f"registry answers disagree: {mid} is in force and not among the registered models")
    return Registry(height, judge, embedder, models)


def marker_judge(chain):
    """(id, weights, config) of the model an epoch marker names: the judge in force, the sha256 of its first weights
    artifact (its first adapter when it has no weights) and the digest of its compute configuration, as the registry
    holds them (models/marker.go::MarkerJudge). Raises RegistryUnread for a registry that does not read, a judge
    whose record does not read, or none in force."""
    reg = read_registry(chain)
    if not reg.judge:
        raise RegistryUnread("no judge model is in force on the chain: the marker names no model")
    f = reg.models[reg.judge].fiche
    if f.unreadable:
        raise RegistryUnread(f"the registry record of the judge {reg.judge} is unreadable by this kit ({f.unreadable}): "
                             f"update the kit (install.sh)")
    weights = ""
    for a in f.payload():
        if a.role == ROLE_WEIGHTS:
            weights = a.sha256
            break
        if not weights:
            weights = a.sha256
    config = f.compute.digest() if f.has_compute() and not f.compute.validate(f.engines) else ""
    return reg.judge, weights, config


# -- The engine ---------------------------------------------------------------------------------------------------
OLLAMA_VERSION = re.compile(r"^[0-9][0-9a-z.+-]{0,24}$")
WEIGHTS_BLOB = re.compile(r"(?:^|[/\\])blobs[/\\]sha256[-:]([0-9a-fA-F]{64})$")
WEIGHTS_FOUND, WEIGHTS_ABSENT, WEIGHTS_UNREADABLE = "found", "absent", "unreadable"


def _http(method, url, body=None, timeout=10.0):
    """(status, bytes), or None when the engine did not answer."""
    data = None if body is None else json.dumps(body).encode()
    req = urllib.request.Request(url, data=data, method=method, headers={"Content-Type": "application/json"})
    try:
        with urllib.request.urlopen(req, timeout=timeout) as r:
            return r.status, r.read()
    except urllib.error.HTTPError as e:
        try:
            return e.code, e.read()
        except OSError:
            return e.code, b""
    except (OSError, ValueError):
        return None


def engine_version(endpoint) -> str:
    """The engine's name as a registry compute configuration writes it: "ollama-" and the version the engine answers on
    GET /api/version (internal/engine/version.go::Version). Raises ValueError, with the reason, for no answer."""
    ep = str(endpoint or "").strip().rstrip("/")
    if not ep:
        raise ValueError("no engine endpoint is set")
    got = _http("GET", ep + "/api/version")
    if got is None:
        raise ValueError(f"{ep}/api/version did not answer")
    status, raw = got
    if status != 200:
        raise ValueError(f"{ep}/api/version answered HTTP {status}")
    try:
        d = json.loads(raw)
    except ValueError:
        d = None
    if not isinstance(d, dict):
        raise ValueError(f"{ep}/api/version did not answer a JSON object")
    v = d.get("version")
    if not isinstance(v, str) or not OLLAMA_VERSION.match(v):
        raise ValueError(f"{ep}/api/version answered no version this kit reads")
    return "ollama-" + v


def model_ref(name) -> str:
    """A model reference with its tag: an untagged name is the engine's `<name>:latest` (internal/engine::ModelRef)."""
    n = str(name or "").strip()
    if not n:
        return ""
    return n if ":" in n.split("/")[-1] else n + ":latest"


def read_weights(endpoint, model):
    """(state, digest, detail): the SHA-256 of the weights file of `model` on the engine at `endpoint`, read from the FROM
    line of POST /api/show (internal/engine/weights.go::ReadWeights). Nothing is guessed: a modelfile without exactly one
    FROM line, or a FROM line that names a model or a file instead of a blob, is unreadable."""
    want = model_ref(model)
    if not want:
        return WEIGHTS_ABSENT, "", "no model is named"
    ep = str(endpoint or "").strip().rstrip("/")
    if not ep:
        return WEIGHTS_UNREADABLE, "", "no engine endpoint is set"
    got = _http("POST", ep + "/api/show", {"model": want})
    if got is None:
        return WEIGHTS_UNREADABLE, "", ep + "/api/show could not be read"
    status, raw = got
    if status == 404:
        return WEIGHTS_ABSENT, "", f"{want} is not held by {ep}"
    if status != 200:
        return WEIGHTS_UNREADABLE, "", f"{ep}/api/show answered HTTP {status} for {want}"
    try:
        d = json.loads(raw)
    except ValueError:
        d = None
    if not isinstance(d, dict):
        return WEIGHTS_UNREADABLE, "", ep + "/api/show did not answer a JSON object"
    modelfile = d.get("modelfile")
    if not isinstance(modelfile, str):
        return WEIGHTS_UNREADABLE, "", f"{ep}/api/show carries no modelfile for {want}"
    frm = []
    for line in modelfile.split("\n"):
        line = line.strip()
        words = line.split()
        if words and words[0].upper() == "FROM":
            frm.append(line[len(words[0]):].strip().strip('"'))
    if not frm:
        return WEIGHTS_UNREADABLE, "", f"{want}'s modelfile has no FROM line"
    if len(frm) > 1:
        return WEIGHTS_UNREADABLE, "", f"{want}'s modelfile has {len(frm)} FROM lines"
    m = WEIGHTS_BLOB.search(frm[0])
    if m is None:
        return WEIGHTS_UNREADABLE, "", f"{want}'s FROM line names no weights blob"
    return WEIGHTS_FOUND, m.group(1), f"{want}'s weights blob, named by {ep}/api/show"


# -- The gate ------------------------------------------------------------------------------------------------------
@dataclass(frozen=True)
class Machine:
    """One engine as the miner sees it."""
    endpoint: str = ""
    models_dir: str = ""
    slots: str = ""
    kv_cache: str = ""
    slots_var: str = ""
    kv_cache_var: str = ""
    models_dir_var: str = ""


@dataclass(frozen=True)
class Verdict:
    """The gate's answer for one model on one role."""
    model: str = ""
    role: str = ""
    serve: bool = False
    armed: bool = False
    unknown: bool = False       # a check could not be made (not a difference): the verdict is read again after RETRY_EVERY_S
    weights_hash: str = ""      # the digest of the blob the engine serves, "" when not read or when it differs
    config_hash: str = ""       # the digest of the configuration this machine runs, "" when a part is unknown or differs
    context_tokens: int = 0     # the context every inference on the model is asked to run with (num_ctx), 0 for none
    refusals: tuple = ()
    warnings: tuple = ()
    next_at: float = 0.0

    def why(self) -> str:
        """The line for the operator: "" for a model served with every check passed."""
        if not self.serve:
            return f"{self.model} ({self.role} model) is not served: " + "; ".join(self.refusals)
        if self.warnings:
            return (f"{self.model} ({self.role} model) is served without the registry's checks, which the chain does "
                    f"not enforce yet: " + "; ".join(self.warnings))
        return ""


def gate_from_env(get=os.environ.get):
    """The two machines from the environment. The judge's engine is DENDRA_JUDGE_ENDPOINT, or the work engine when it is
    not set, and then the judge machine is the work one."""
    ep = (get("OLLAMA_ENDPOINT") or "").strip().rstrip("/") or "http://localhost:11434"
    work = Machine(ep, get(WORK_MODELS_DIR_ENV) or "", get(WORK_SLOTS_ENV) or "", get(WORK_KV_ENV) or "",
                   WORK_SLOTS_ENV, WORK_KV_ENV, WORK_MODELS_DIR_ENV)
    judge = work
    jep = (get("DENDRA_JUDGE_ENDPOINT") or "").strip().rstrip("/")
    if jep:
        judge = Machine(jep, get(JUDGE_MODELS_DIR_ENV) or "", get(JUDGE_SLOTS_ENV) or "", get(JUDGE_KV_ENV) or "",
                        JUDGE_SLOTS_ENV, JUDGE_KV_ENV, JUDGE_MODELS_DIR_ENV)
    return Gate(work, judge)


class Gate:
    """Checks the models of one process; its verdicts are kept for RECHECK_EVERY_S."""

    def __init__(self, work, judge, *, version=None, weights=None, now=None):
        self.work, self.judge = work, judge
        self._version = version or engine_version
        self._weights = weights or read_weights
        self._now = now or time.monotonic
        self._last = {}

    def machine(self, role):
        return self.judge if role == ROLE_JUDGE else self.work

    def verdict(self, chain, role, model_id, engine_model) -> Verdict:
        """The verdict on `model_id` for `role`, `engine_model` being the name the engine serves it under; it reads the
        registry and enforce_model_registry, and is kept for RECHECK_EVERY_S. A registry that cannot be read keeps the
        last verdict, or when there is none refuses the model if enforce_model_registry is (or may be) set and serves it
        with a warning otherwise, and is read again after RETRY_EVERY_S."""
        key = (role, model_id, engine_model)
        now = self._now()
        v = self._last.get(key)
        if v is not None and now < v.next_at:
            return v
        try:
            reg = read_registry(chain)
        except RegistryUnread as e:
            if v is None:
                why = f"the model registry could not be read ({bounded(e)}): it is read again in a minute"
                armed = read_armed(chain)
                v = Verdict(model=model_id, role=role, armed=armed, serve=not armed,
                            refusals=(why,) if armed else (), warnings=() if armed else (why,))
            v = replace(v, next_at=now + RETRY_EVERY_S)
            self._last[key] = v
            return v
        v = self.check(reg, read_armed(chain), role, model_id, engine_model)
        v = replace(v, next_at=now + (RETRY_EVERY_S if v.unknown else RECHECK_EVERY_S))
        self._last[key] = v
        return v

    def check(self, reg, armed, role, model_id, engine_model) -> Verdict:
        differs, unknown = [], []
        config = weights = ""
        context = 0
        rec = reg.models.get(model_id)
        if rec is None:
            unknown.append(f"the model registry holds no model {json.dumps(model_id)}: name a registered model in the "
                           f"models= line of the settings file (dendrad query modelregistry models)")
        elif rec.fiche.unreadable:
            differs.append(f"its registry record is unreadable by this kit ({rec.fiche.unreadable}): update the kit "
                           f"(install.sh), whose reader is older than the chain's records")
        else:
            m = self.machine(role)
            config, d, u = self._configuration(rec.fiche, m)
            differs += d
            unknown += u
            weights, d, u = self._weights_of(rec.fiche, m, engine_model)
            differs += d
            unknown += u
            if rec.fiche.has_compute():
                context = rec.fiche.compute.context_tokens
        refusals = list(differs) + (list(unknown) if armed else [])
        serve = not refusals
        if not serve:
            config, weights = "", ""
        return Verdict(model=model_id, role=role, serve=serve, armed=armed, unknown=bool(unknown), weights_hash=weights,
                       config_hash=config, context_tokens=context, refusals=tuple(refusals),
                       warnings=() if armed else tuple(unknown))

    def _configuration(self, f, m):
        """(digest, differs, unknown): the digest of the configuration machine `m` runs for record `f`, "" unless every
        field is read and equal to the record's, with what differs and what could not be read."""
        if not f.has_compute():
            return "", [], ["its registry record names no compute configuration, so no config_hash can be sent"]
        want = f.compute
        err = want.validate(f.engines)
        if err:
            return "", [f"its registry record holds an invalid compute configuration ({err})"], []
        if want.speculative:
            return "", ["its registry record asks for speculative decoding, which Ollama, the engine of this kit, does "
                        "not run: this machine cannot serve it"], []
        differs, unknown = [], []
        # The kit imposes the context on every inference (num_ctx), and Ollama runs no speculative decoding.
        run_engine, run_slots, run_kv = "", 0, ""
        try:
            name = self._version(m.endpoint)
        except ValueError as e:
            unknown.append(f"engine: the version of the engine at {m.endpoint} could not be read ({e}): start the "
                           f"engine (docker compose up -d) and check the engine= line of the settings file")
        else:
            run_engine = name
            if name != want.engine:
                differs.append(f"engine: this machine runs {name}, the registry asks {want.engine}: update the kit "
                               f"(install.sh), whose compose file pins the engine")
        raw_slots = m.slots.strip()
        slots = int(raw_slots) if raw_slots.isascii() and raw_slots.isdigit() and int(raw_slots) < 1 << 32 else None
        if raw_slots == "":
            unknown.append(f"parallel_slots: {m.slots_var} is not set in the miner's environment: update the kit's compose "
                           f"file (install.sh), which gives it to the engine and the miner (the registry asks "
                           f"{want.parallel_slots})")
        elif slots is None:
            unknown.append(f"parallel_slots: {m.slots_var}={json.dumps(m.slots)} is not a whole number: set "
                           f"{m.slots_var}={want.parallel_slots} in the .env beside the settings file, then restart "
                           f"(docker compose up -d)")
        else:
            run_slots = slots
            if slots != want.parallel_slots:
                differs.append(f"parallel_slots: the engine runs {slots}, the registry asks {want.parallel_slots}: set "
                               f"{m.slots_var}={want.parallel_slots} in the .env beside the settings file, then restart "
                               f"(docker compose up -d)")
        kv = m.kv_cache.strip()
        if kv == "":
            unknown.append(f"kv_cache_type: {m.kv_cache_var} is not set in the miner's environment: update the kit's compose "
                           f"file (install.sh), which gives it to the engine and the miner (the registry asks "
                           f"{want.kv_cache_type})")
        elif not KV_CACHE_RE.match(kv):
            unknown.append(f"kv_cache_type: {m.kv_cache_var}={json.dumps(m.kv_cache)} is not a cache type: set "
                           f"{m.kv_cache_var}={want.kv_cache_type} in the .env beside the settings file, then restart "
                           f"(docker compose up -d)")
        else:
            run_kv = kv
            if kv != want.kv_cache_type:
                differs.append(f"kv_cache_type: the engine runs {kv}, the registry asks {want.kv_cache_type}: set "
                               f"{m.kv_cache_var}={want.kv_cache_type} in the .env beside the settings file, then restart "
                               f"(docker compose up -d)")
        if differs or unknown:
            return "", differs, unknown
        return Compute(run_engine, run_kv, False, run_slots, want.context_tokens).digest(), [], []

    def _weights_of(self, f, m, engine_model):
        """(digest, differs, unknown): the digest of the blob machine `m` serves for `engine_model`, with what differs
        from the record and what could not be checked. The file is never read whole here (see the head of this module):
        a blob the record lists, of the size the record lists, is unknown. A digest that could not be checked against the
        file is still returned: the registry is then not enforced, and the commit names it."""
        state, d, detail = self._weights(m.endpoint, engine_model)
        if state != WEIGHTS_FOUND:
            return "", [], [f"its weights could not be read on the engine ({detail}): wait for the download to finish "
                            f"(docker compose logs model-init), or pull the model again"]
        d = d.lower()
        payload = f.payload()
        want = None
        for a in payload:
            if a.sha256 == d:
                want = a
        pull_again = (f"remove the model from the engine and pull it again (docker compose exec ollama ollama rm "
                      f"{engine_model}, then docker compose up -d)")
        if not payload:
            return d, [], ["its registry record names no weights file to check the engine's against"]
        if want is None:
            return "", [f"the engine serves weights {d}, which are not among the files the registry lists for it: "
                        f"{pull_again}"], []
        if not m.models_dir.strip():
            return d, [], [f"the engine's model store is not mounted in the miner ({m.models_dir_var} is not set): update "
                           f"the kit's compose file (install.sh), which mounts it read-only"]
        path = os.path.join(m.models_dir, "models", "blobs", "sha256-" + d)
        try:
            st = os.stat(path)
            if not os.path.isfile(path):
                raise OSError("not a regular file")
        except OSError as e:
            return d, [], [f"its weights file {path} could not be read ({e}): check that {m.models_dir_var} names the "
                           f"engine's store, mounted read-only"]
        if st.st_size != want.size_bytes:
            return "", [f"its weights file is {st.st_size} bytes, the registry lists {want.size_bytes} bytes: "
                        f"{pull_again}"], []
        if want.merkle_root == "":
            return d, [], ["its registry record lists no merkle root for the weights file (a record from before the "
                           "registry's checks), so the file cannot be checked whole"]
        return d, [], [f"its weights file {path} cannot be checked whole by the Python kit, which has no reader of the "
                       f"merkle root (x/modelregistry/types/merkle.go::WeightsMerkleRoot has one construction, in Go): "
                       f"serve this model with the Go kit (dendra-miner)"]


class Serving:
    """The last verdict on one model and the line last said about it (the daemon's and the judge's `serving`)."""

    def __init__(self, gate=None):
        self.gate, self.verdict, self.said = gate, Verdict(), ""

    def check(self, chain, role, model_id, engine_model, who) -> bool:
        """Asks the gate about `model_id`, served by the engine as `engine_model`, says a verdict that changed, and
        reports whether the model is served. Without a gate (the mock backend) or without a model named, nothing is
        checked and the commit carries no config_hash, as before the gate."""
        if self.gate is None or not str(model_id or "").strip():
            self.verdict = Verdict()
            return True
        self.verdict = self.gate.verdict(chain, role, model_id, engine_model)
        why = self.verdict.why()
        if why != self.said:
            self.said = why
            if why == "":
                print(f"[{who}] {model_id} ({role} model): its weights and its configuration agree with the model "
                      f"registry", flush=True)
            else:
                print(f"[{who}] {why}", file=sys.stderr, flush=True)
        return self.verdict.serve


# -- The commit's --config-hash (presence/commit_kit.go::CommitConfigFlags) ----------------------------------------------
def read_jobs_version(runner, node=()):
    """(version, why): the consensus version the chain records for its jobs module, `query upgrade module-versions
    jobs` (presence/epoch.go::readJobsVersion). None when it was not read; an omitted version reads 0."""
    rc, out, err = runner(["dendrad", "query", "upgrade", "module-versions", "--output", "json", *node, "--", "jobs"])
    if rc != 0:
        return None, "`dendrad query upgrade module-versions jobs` failed"
    try:
        d = json.loads(out.strip())
    except ValueError:
        d = None
    rows = d.get("module_versions") if isinstance(d, dict) else None
    if not isinstance(rows, list):
        return None, "the answer of `dendrad query upgrade module-versions jobs` is not its response"
    for r in rows:
        if isinstance(r, dict) and r.get("name") == "jobs":
            if "version" not in r:
                return 0, ""
            v = uint_value(r["version"])
            if v is None:
                return None, f"the jobs module's version is not an integer ({r['version']!r})"
            return v, ""
    return None, "the answer of `dendrad query upgrade module-versions jobs` names no jobs module"


def _run_rc(argv, timeout=60):
    try:
        r = subprocess.run(argv, capture_output=True, text=True, timeout=timeout, input="")
    except (OSError, subprocess.SubprocessError):
        return 1, "", ""
    return r.returncode, r.stdout or "", r.stderr or ""


class CommitKit:
    """What this process's dendrad and the chain say about the fields of a create-commit, read once and kept: the help of
    `tx jobs create-commit` for the life of the process (a dendrad cannot change while it runs), the jobs module's version
    until it reaches the one a field needs (an epoch never goes back), asked again after EPOCH_RETRY_EVERY_S otherwise."""

    def __init__(self, runner=None, node=None, now=None):
        self._runner = runner or _run_rc
        self._node = node or (lambda: (["--node", os.environ["DENDRA_NODE"]] if os.environ.get("DENDRA_NODE") else []))
        self._now = now or time.monotonic
        self._has = {}
        self._jobs, self._jobs_at = 0, None

    def _lists(self, flag):
        """True when the help of `tx jobs create-commit` lists `flag`; None when no help was read."""
        if flag not in self._has:
            rc, out, err = self._runner(["dendrad", "tx", "jobs", "create-commit", "--help"])
            ans = cli_offers(rc, out, err, ("tx", "jobs"), "create-commit", flag)
            if ans is None:
                return None
            self._has[flag] = ans
        return self._has[flag]

    def _epoch_allows(self, from_version):
        if self._jobs >= from_version:
            return True
        now = self._now()
        if self._jobs_at is not None and now - self._jobs_at < EPOCH_RETRY_EVERY_S:
            return False
        self._jobs_at = now
        v, _why = read_jobs_version(self._runner, self._node())
        if v is None:
            return False
        self._jobs = v
        return v >= from_version

    def config_flags(self, digest) -> list:
        """`--config-hash <digest>` when `digest` is a digest of a compute configuration, this process's dendrad lists
        the flag on `tx jobs create-commit` and the chain's jobs module reads it (COMMIT_CONFIG_JOBS_VERSION); none
        otherwise. An empty or malformed digest reads nothing and sends nothing."""
        if not isinstance(digest, str) or not LOWER_HEX64.match(digest):
            return []
        if self._lists("--config-hash") is not True or not self._epoch_allows(COMMIT_CONFIG_JOBS_VERSION):
            return []
        return ["--config-hash", digest]


_COMMIT_KIT = CommitKit()


def model_flags(model, weights, config) -> list:
    """The model flags of one create-commit, in the order every kit sends them: `--model-id`, `--weights-hash`, then
    `--config-hash` (when this dendrad and the chain take it). An empty `model` sends none; an empty `weights` no
    digest."""
    if not str(model or "").strip():
        return []
    out = ["--model-id", str(model)]
    if weights:
        out += ["--weights-hash", str(weights)]
    return out + commit_config_flags(config)


def commit_config_flags(digest) -> list:
    """The configuration flag of one create-commit, through this process's reading (CommitKit.config_flags)."""
    return _COMMIT_KIT.config_flags(digest)


def reset_commit_kit(kit=None):
    """Replaces the process's reading (the tests do)."""
    global _COMMIT_KIT
    _COMMIT_KIT = kit or CommitKit()


_PROCESS = {}


def process_gate() -> Gate:
    """The gate of this process, built from its environment at the first call."""
    if "gate" not in _PROCESS:
        _PROCESS["gate"] = gate_from_env()
    return _PROCESS["gate"]
