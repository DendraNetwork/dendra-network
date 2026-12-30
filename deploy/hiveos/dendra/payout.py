"""Check the account and checksum on the rig before the miner is installed."""

import hashlib

_CHARSET = "qpzry9x8gf2tvdw0s3jn54khce6mua7l"


def _polymod(values):
    gen = (0x3B6A57B2, 0x26508E6D, 0x1EA119FA, 0x3D4233DD, 0x2A1462B3)
    chk = 1
    for v in values:
        top = chk >> 25
        chk = ((chk & 0x1FFFFFF) << 5) ^ v
        for i in range(5):
            chk ^= gen[i] if ((top >> i) & 1) else 0
    return chk


def _hrp_expand(hrp: str):
    return [ord(c) >> 5 for c in hrp] + [0] + [ord(c) & 31 for c in hrp]


def _convertbits(data, frombits, tobits, pad=True):
    """Regroup bits. Returns `None` on malformed input — never an approximate result."""
    acc, bits, ret = 0, 0, []
    maxv = (1 << tobits) - 1
    max_acc = (1 << (frombits + tobits - 1)) - 1
    for b in data:
        if b < 0 or (b >> frombits):
            return None
        acc = ((acc << frombits) | b) & max_acc
        bits += frombits
        while bits >= tobits:
            bits -= tobits
            ret.append((acc >> bits) & maxv)
    if pad:
        if bits:
            ret.append((acc << (tobits - bits)) & maxv)
    elif bits >= frombits or ((acc << (tobits - bits)) & maxv):
        return None
    return ret


def bech32_encode(hrp: str, data_5bit) -> str:
    combined = list(data_5bit)
    chk = _polymod(_hrp_expand(hrp) + combined + [0, 0, 0, 0, 0, 0]) ^ 1
    checksum = [(chk >> 5 * (5 - i)) & 31 for i in range(6)]
    return hrp + "1" + "".join(_CHARSET[d] for d in combined + checksum)


def bech32_decode(addr: str):
    """Return (hrp, 5-bit data) or `None`. Rejects anything not strictly conformant: mixed case, a
    character outside the alphabet, a wrong checksum. Nothing is "repaired"."""
    if any(ord(c) < 33 or ord(c) > 126 for c in addr):
        return None
    if addr.lower() != addr and addr.upper() != addr:
        return None
    addr = addr.lower()
    pos = addr.rfind("1")
    if pos < 1 or pos + 7 > len(addr) or len(addr) > 90:
        return None
    hrp, data = addr[:pos], addr[pos + 1:]
    if any(c not in _CHARSET for c in data):
        return None
    dec = [_CHARSET.find(c) for c in data]
    if _polymod(_hrp_expand(hrp) + dec) != 1:
        return None
    return hrp, dec[:-6]


BLOCKED_MODULES = ("fee_collector", "distribution", "bonded_tokens_pool", "not_bonded_tokens_pool", "nft")


def module_address(name: str) -> str:
    return bech32_encode("dendra", _convertbits(hashlib.sha256(name.encode()).digest()[:20], 8, 5))


BLOCKED_ADDRESSES = frozenset(module_address(n) for n in BLOCKED_MODULES)


def payable_address(addr: str) -> str:
    """'' when `addr` can receive a transfer, else why not.

    Bech32 is case-insensitive (mixed case is invalid, and `bech32_decode` refuses it), so DENDRA1... in
    capitals names the same account as dendra1...: the blocked set is compared on the lowercase form,
    or a module account written in capitals would pass."""
    if not isinstance(addr, str):
        return "not a dendra1... address"
    dec = bech32_decode(addr)
    if dec is None or dec[0] != "dendra":
        return "not a dendra1... address"
    raw = _convertbits(dec[1], 5, 8, False)
    if raw is None or len(raw) not in (20, 32):
        return "not an account address (wrong length)"
    if addr.lower() in BLOCKED_ADDRESSES:
        return "a module account the chain refuses to credit"
    return ""
