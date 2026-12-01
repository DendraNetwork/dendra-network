"""The registry answers the gate tests and the daemon, judge and reveal tests serve: documents in the shape of
`dendrad query modelregistry models` and `current-models` (uint64 as strings, enums by name)."""
import copy
import hashlib
import json

ENGINE = "ollama-0.34.4"
BLOB = hashlib.sha256(b"weights of the served model").hexdigest()
ROOT = hashlib.sha256(b"merkle root of those weights").hexdigest()
SIZE = 4096
CONTEXT = 8192


def compute(**kw):
    c = {"engine": ENGINE, "kv_cache_type": "f16", "parallel_slots": 1, "context_tokens": CONTEXT}
    c.update(kw)
    return c


def record(model_id, kind="MODEL_KIND_TEXT", **kw):
    r = {"id": model_id, "kind": kind, "min_mem_mb": "6000", "engines": [ENGINE],
         "artifacts": [{"path": "model.gguf", "role": "ARTIFACT_ROLE_WEIGHTS", "sha256": BLOB,
                        "size_bytes": str(SIZE), "merkle_root": ROOT}],
         "compute": compute(), "activate_height": "100"}
    r.update(kw)
    return r


def registry(*records, judge="", work=(), embedder=""):
    """(current-models, models) answers for the records."""
    cur = {"height": "200"}
    if work:
        cur["work"] = [{"model": {"id": w}} for w in work]
    if judge:
        cur["judge"] = {"model": {"id": judge}}
    if embedder:
        cur["embedder"] = {"model": {"id": embedder}}
    return cur, {"models": [copy.deepcopy(r) for r in records]}


class Chain:
    """A chain whose reads answer from documents: `current`, `models`, and `params` (None: the read fails)."""

    def __init__(self, current=None, models=None, params=None, unread=()):
        from modea import registry_gate as rg
        self.rg = rg
        self.current, self.models, self.params = current, models, params
        self.unread = set(unread)
        self.reads = []

    def read(self, *args):
        self.reads.append(args[:3])
        which = args[2]
        doc = self.current if which == "current-models" else self.models
        if doc is None or which in self.unread:
            raise self.rg.ChainUnread("exit status 1")
        return copy.deepcopy(doc)

    def query(self, sub, *pos):
        self.reads.append(("query", "jobs", sub))
        assert sub == "params", sub
        if self.params is None:
            raise self.rg.ChainUnread("exit status 1")
        return copy.deepcopy(self.params)


def armed(on=True):
    return {"params": {"enforce_model_registry": on}}


def disarmed():
    return {"params": {"min_stake": "1000000"}}


def blob_file(models_dir, digest=BLOB, size=SIZE):
    """The engine's store with one blob of `size` bytes."""
    p = models_dir / "models" / "blobs" / ("sha256-" + digest)
    p.parent.mkdir(parents=True, exist_ok=True)
    p.write_bytes(b"\0" * size)
    return p


def show(blob=BLOB):
    """What POST /api/show answers for a model held as a blob."""
    return {"modelfile": "# Modelfile\nFROM /root/.ollama/models/blobs/sha256-%s\nPARAMETER stop x\n" % blob}


def dump(d):
    return json.dumps(d)


HELP_WITH_CONFIG = chr(10).join(["Usage:", "  dendrad tx jobs create-commit [flags]", "", "Flags:",
                                 "      --config-hash string", "      --kit-version uint", ""])


class Runner:
    """A `dendrad` that answers a worker's `run_rc(argv, t)` from documents: the registry (`registry(...)` answers, None
    when it cannot be read), the jobs parameters (`params`, None when unreadable), the jobs module's version and the
    help of `tx jobs create-commit`. Every other command fails, as a dendrad does not know it."""

    def __init__(self, reg=None, params=None, jobs=4, help_text=HELP_WITH_CONFIG):
        self.reg, self.params, self.jobs, self.help_text = reg, params, jobs, help_text
        self.calls = []

    def __call__(self, argv, t=60):
        c = [str(x) for x in argv]
        self.calls.append(c)
        if c[-1] == "--help" and c[1:4] == ["tx", "jobs", "create-commit"]:
            return 0, self.help_text, ""
        if c[1:4] == ["query", "upgrade", "module-versions"]:
            return 0, json.dumps({"module_versions": [{"name": "jobs", "version": str(self.jobs)}]}), ""
        if c[1:4] == ["query", "jobs", "params"]:
            return (1, "", "unreadable") if self.params is None else (0, json.dumps(self.params), "")
        if c[1:3] == ["query", "modelregistry"]:
            if self.reg is None:
                return 1, "", "unreadable"
            cur, models = self.reg
            return 0, json.dumps(cur if c[3] == "current-models" else models), ""
        return 1, "", "the bench answers no other command"
