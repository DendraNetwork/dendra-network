"""A client address as a counter may hold it: a keyed hash, never the address.

The faucet and the gateway count per address across restarts, so their counters reach a disk, and that disk is in the volume
copies. A hash without a key hides nothing: every IPv4 address can be tried in minutes. The key lives in a file outside the
volume, DENDRA_IP_SALT_FILE, so a copy of the volume cannot test a guess.

Without the variable the key is drawn at start and held in memory: nothing else changes, except that a restart forgets the
per-address counters, while the global caps stay on disk. A variable that names a file that cannot be read stops the service: a
key that silently changes would be read as nothing wrong.
"""
import hashlib
import hmac
import os
import secrets

SALT_ENV = "DENDRA_IP_SALT_FILE"
SALT_MIN_BYTES = 32
PREFIX = "ip-"


def _read_salt():
    path = os.environ.get(SALT_ENV)
    if not path:
        return secrets.token_bytes(SALT_MIN_BYTES)
    try:
        with open(path, "rb") as f:
            salt = f.read(4096)
    except OSError as e:
        raise SystemExit("%s=%s cannot be read (%s)" % (SALT_ENV, path, type(e).__name__)) from e
    if len(salt) < SALT_MIN_BYTES:
        raise SystemExit("%s=%s holds fewer than %d bytes" % (SALT_ENV, path, SALT_MIN_BYTES))
    return salt


_SALT = _read_salt()


def client_key(address):
    """The key that counts `address`. A value that is already a key reads as itself, so a stored counter can be read again."""
    text = str(address)
    if text.startswith(PREFIX):
        return text
    return PREFIX + hmac.new(_SALT, text.encode("utf-8"), hashlib.sha256).hexdigest()[:32]


def stored_key(key):
    """The key a counter written before this module becomes: an address, or the gateway's `acct:<hash>|<address>`."""
    text = str(key)
    head, sep, tail = text.rpartition("|")
    return head + sep + client_key(tail)
