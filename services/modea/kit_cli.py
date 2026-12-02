"""What the help of this kit's dendrad says it offers: one reader, for the daemon (miner.KitCli) and for the
commit flags every worker sends (modea/registry_gate.py::CommitKit)."""


def cli_offers(rc, out, err, base, verb, flag=None):
    """True when the help of `dendrad <base> <verb>` shows the verb (and `flag` among its flags), False when it shows
    the parent's help instead (or the verb without the flag), None when no help was read."""
    if rc != 0:
        return None
    lines = [ln.strip() for ln in (out or "").splitlines() + (err or "").splitlines()]
    if "Usage:" not in lines:
        return None
    usage = next((ln for ln in lines[lines.index("Usage:") + 1:] if ln), "")
    own = " ".join(("dendrad", *base, verb))
    parent = " ".join(("dendrad", *base))
    if usage != own and not usage.startswith(own + " "):
        return False if usage.startswith(parent + " ") else None
    if flag is None:
        return True
    return any(ln.split(" ")[0] == flag for ln in lines)
