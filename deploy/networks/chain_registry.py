#!/usr/bin/env python3
"""Write the public chain and asset declarations, or check their exact bytes."""

import argparse
import json
import re
import sys
from decimal import Decimal
from html.parser import HTMLParser
from pathlib import Path
from urllib.parse import urlsplit


ROOT = Path(__file__).resolve().parents[2]
SCHEMAS = "https://raw.githubusercontent.com/cosmos/chain-registry/master/"
# Integer bound for clients that read JSON numbers as JavaScript numbers.
MAX_GAS_PRICE = (1 << 53) - 1


def declaration(path):
    fields = {}
    for line in path.read_text(encoding="utf-8").splitlines():
        line = line.strip()
        if not line or line.startswith("#"):
            continue
        key, separator, value = (part.strip() for part in line.partition("="))
        if not separator or not key or key in fields:
            raise ValueError(f"{path.name}: malformed or repeated key {key!r}")
        fields[key] = value
    return fields


def read_one(pattern, text, label):
    values = re.findall(pattern, text, re.MULTILINE)
    if len(values) != 1:
        raise ValueError(f"expected one {label}")
    return values[0]


def go_literal(path, name, pattern):
    return read_one(rf"^[ \t]*(?:const[ \t]+)?{name}[ \t]*=[ \t]*{pattern}[ \t]*(?://.*)?$",
                    path.read_text(encoding="utf-8"), f"{name} in {path.name}")


def https_url(value, label):
    url = urlsplit(value)
    if (url.scheme != "https" or not url.hostname or url.username is not None
            or url.query or url.fragment or any(char.isspace() for char in value)):
        raise ValueError(f"{label} must be a public HTTPS URL")
    return value


class WalletEndpoints(HTMLParser):
    def __init__(self):
        super().__init__()
        self.rest = []

    def handle_starttag(self, tag, attrs):
        attrs = dict(attrs)
        if tag == "input" and attrs.get("id") == "rest":
            self.rest.append(attrs["value"])


def gas_price(value, denom):
    number = re.fullmatch(rf"([0-9]+(?:\.[0-9]{{1,18}})?){re.escape(denom)}", value)
    if number is None:
        raise ValueError("min_gas_price must be a plain decimal in the mainnet denomination")
    amount = Decimal(number[1])
    if not 0 < amount <= MAX_GAS_PRICE or Decimal(str(float(amount))) != amount:
        raise ValueError("min_gas_price is outside the exact, positive JSON number range")
    return float(amount)


def registry(path, chain_dir, wallet):
    network = declaration(path)
    app = chain_dir / "app"
    name = go_literal(app / "app.go", "Name", r'"([a-z0-9]+)"')
    prefix = go_literal(app / "app.go", "AccountAddressPrefix", r'"([a-z0-9]+)"')
    coin_type = int(go_literal(app / "app.go", "ChainCoinType", r"([0-9]+)"))
    if coin_type >= 1 << 31:
        raise ValueError("ChainCoinType is outside the BIP-44 coin type range")
    base = go_literal(app / "genesis_mainnet.go", "MainnetDenom", r'"([a-z][a-z0-9]+)"')
    units = chain_dir / "cmd/dendra-miner/internal/units/dndr.go"
    scale = go_literal(units, "PerDNDR", r"([0-9][0-9_]*)").replace("_", "")
    if not re.fullmatch(r"10+", scale):
        raise ValueError("PerDNDR must be a positive power of ten")
    page = wallet.read_text(encoding="utf-8")
    symbol = read_one(r'^const CFG = \{[^\n]*?\bdisplay:"([A-Z0-9]+)"', page, "wallet display symbol")
    display = symbol.lower()
    endpoints = WalletEndpoints()
    endpoints.feed(page)
    if len(endpoints.rest) != 1:
        raise ValueError("expected one wallet REST endpoint")
    chain_id = network["chain_id"]
    if not re.fullmatch(r"[a-z0-9][a-z0-9-]{2,49}", chain_id):
        raise ValueError("chain_id must be a mainnet chain identifier")
    pretty_name = name.capitalize()
    chain = {
        "$schema": SCHEMAS + "chain.schema.json",
        "chain_name": name,
        "chain_id": chain_id,
        "pretty_name": pretty_name,
        "network_type": path.stem,
        "bech32_prefix": prefix,
        "slip44": coin_type,
        "fees": {"fee_tokens": [{
            "denom": base, "fixed_min_gas_price": gas_price(network["min_gas_price"], base),
        }]},
        "staking": {"staking_tokens": [{"denom": base}]},
        "codebase": {"genesis": {"genesis_url": https_url(network["genesis_url"], "genesis_url")}},
        "apis": {
            "rpc": [{"address": https_url(network["node"], "node")}],
            "rest": [{"address": https_url(endpoints.rest[0], "wallet REST endpoint")}],
        },
    }
    assetlist = {
        "$schema": SCHEMAS + "assetlist.schema.json",
        "chain_name": name,
        "assets": [{
            "base": base,
            "name": pretty_name,
            "display": display,
            "symbol": symbol,
            "denom_units": [{"denom": base, "exponent": 0}, {"denom": display, "exponent": len(scale) - 1}],
        }],
    }
    return {"chain.json": chain, "assetlist.json": assetlist}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--check", action="store_true", help="fail if any registry file is missing or differs")
    check = parser.parse_args().check
    wallet = ROOT / "wallet/web"
    chain_dir = ROOT / "chain"
    if not chain_dir.is_dir():
        chain_dir = ROOT / "chain"
    directories = [wallet]
    if (ROOT / "sites").is_dir():
        directories.append(ROOT / "sites/app/wallet")
    try:
        files = registry(ROOT / "deploy/networks/mainnet.conf", chain_dir, wallet / "index.html")
        stale = []
        for directory in directories:
            out = directory / "chain-registry"
            for name, value in files.items():
                path = out / name
                contents = (json.dumps(value, indent=2, allow_nan=False) + "\n").encode("utf-8")
                if check:
                    if not path.is_file() or path.read_bytes() != contents:
                        stale.append(str(path.relative_to(ROOT)))
                else:
                    out.mkdir(parents=True, exist_ok=True)
                    path.write_bytes(contents)
    except (OSError, KeyError, ValueError) as error:
        print(f"Chain registry refused: {error}", file=sys.stderr)
        return 1
    if stale:
        print("Chain registry files differ or are missing: " + ", ".join(stale), file=sys.stderr)
        return 1
    print(f"Chain registry {'checked' if check else 'written'} ({len(files) * len(directories)} files).")
    return 0


if __name__ == "__main__":
    sys.exit(main())
