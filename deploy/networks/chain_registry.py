#!/usr/bin/env python3
"""Write the public chain and asset declarations, or check their exact bytes.

The values come from this tree, or from a signed release tag with --from-tag. The two files are the ones the wallet
page serves; --submission prepares the folder the public Cosmos chain registry expects. Nothing is ever sent.
"""

import argparse
import io
import json
import os
import re
import subprocess
import sys
import tarfile
import tempfile
from decimal import Decimal
from html.parser import HTMLParser
from http.client import HTTPException
from pathlib import Path
from urllib.parse import urlsplit
from urllib.request import HTTPRedirectHandler, Request, build_opener


ROOT = Path(__file__).resolve().parents[2]
SCHEMAS = "https://raw.githubusercontent.com/cosmos/chain-registry/master/"
PINNED_SCHEMAS = ROOT / "deploy/networks/chain-registry-schemas"
LOGO = Path("deploy/app/dendra.svg")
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
        self.website = []

    def handle_starttag(self, tag, attrs):
        attrs = dict(attrs)
        if tag == "input" and attrs.get("id") == "rest":
            self.rest.append(attrs["value"])
        if tag == "a" and attrs.get("class") == "brand":
            self.website.append(attrs["href"])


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
    if len(endpoints.website) != 1:
        raise ValueError("expected one website link in the wallet page's header")
    modules = (chain_dir / "go.mod").read_text(encoding="utf-8")
    repository = read_one(r"^module (github\.com/[\w.-]+/[\w.-]+?)(?:/[\w./-]+)?$", modules, "module path in go.mod")
    # A chain built on the Cosmos SDK is in the "cosmos" namespace of the registry's chain types.
    read_one(r"^\t(github\.com/cosmos/cosmos-sdk) v[0-9]", modules, "cosmos-sdk version in go.mod")
    daemon = name + read_one(r'^\s*Use:\s*app\.Name \+ "([a-z]+)",$',
                             (chain_dir / "cmd/dendrad/cmd/root.go").read_text(encoding="utf-8"), "daemon name")
    key_algo = read_one(r"\bhd\.([A-Z][a-z0-9]+)\.Derive\(\)",
                        (chain_dir / "cmd/dendra-miner/internal/wallet/words.go").read_text(encoding="utf-8"),
                        "key algorithm of the wallet words").lower()
    # The declaration is filled at genesis, from the files the running network serves.
    if not re.fullmatch(r"[0-9a-f]{64}", network["genesis_sha256"]):
        raise ValueError("genesis_sha256 is not filled: the network is not live")
    price = gas_price(network["min_gas_price"], base)
    chain_id = network["chain_id"]
    if not re.fullmatch(r"[a-z0-9][a-z0-9-]{2,49}", chain_id):
        raise ValueError("chain_id must be a mainnet chain identifier")
    pretty_name = name.capitalize()
    chain = {
        "$schema": SCHEMAS + "chain.schema.json",
        "chain_name": name,
        "chain_type": "cosmos",
        "chain_id": chain_id,
        "pretty_name": pretty_name,
        "website": https_url(endpoints.website[0], "website"),
        "status": "live",
        "network_type": path.stem,
        "bech32_prefix": prefix,
        "daemon_name": daemon,
        "key_algos": [key_algo],
        "slip44": coin_type,
        # The network declares one price: every step is that price, and none is guessed.
        "fees": {"fee_tokens": [{
            "denom": base, "fixed_min_gas_price": price,
            "low_gas_price": price, "average_gas_price": price, "high_gas_price": price,
        }]},
        "staking": {"staking_tokens": [{"denom": base}]},
        "codebase": {
            "git_repo": https_url("https://" + repository, "source repository"),
            "genesis": {"genesis_url": https_url(network["genesis_url"], "genesis_url")},
        },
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
            "type_asset": "sdk.coin",
        }],
    }
    return {"chain.json": chain, "assetlist.json": assetlist}


def generate(root):
    chain_dir = root / "chain"
    if not chain_dir.is_dir():
        chain_dir = root / "chain"
    return registry(root / "deploy/networks/mainnet.conf", chain_dir, root / "wallet/web/index.html")


def render(value):
    return (json.dumps(value, indent=2, allow_nan=False) + "\n").encode("utf-8")


def export_tag(repository, tag, signers, target):
    """Write the tree of a release tag into target, once its signature is good. Return the tag's commit.

    The signers file is the caller's. The one the tag carries is chosen by whoever made the tag, so it proves nothing.
    The files are the signed bytes: neither the settings of the clone nor the user's change them.
    """
    if not signers.is_file():
        raise ValueError(f"the signers file {signers} does not exist")
    env = {key: value for key, value in os.environ.items() if not key.startswith("GIT_")}
    # Only an SSH signature counts, checked by ssh-keygen whatever the repository's own configuration says.
    base = ["git", "--no-replace-objects", "-C", str(repository), "-c", "gpg.openpgp.program=/bin/false",
            "-c", "gpg.x509.program=/bin/false", "-c", "gpg.ssh.program=ssh-keygen",
            "-c", f"gpg.ssh.allowedSignersFile={signers.resolve()}"]

    def git(*args):
        return subprocess.run([*base, *args], env=env, capture_output=True, check=False)

    found = git("rev-parse", "--verify", "--quiet", "--end-of-options", f"refs/tags/{tag}")
    if found.returncode:
        raise ValueError(f"no tag {tag} in {repository}")
    # From here on the object id is used, so the name cannot move between the check and the export.
    object_id = found.stdout.decode().strip()
    if git("cat-file", "-t", object_id).stdout.strip() != b"tag":
        raise ValueError(f"{tag} is not an annotated tag, so it carries no signature")
    fence = b"-" * 5  # composed here, so no key-block marker is written in this file
    if b"\n" + fence + b"BEGIN SSH SIGNATURE" + fence + b"\n" not in git("cat-file", "tag", object_id).stdout:
        raise ValueError(f"{tag} carries no SSH signature")
    verified = git("verify-tag", "--format=%(tag) %(*objecttype)", object_id)
    if verified.returncode:
        raise ValueError(f"{tag} does not verify with {signers}")
    own_name, _, kind = verified.stdout.decode().strip().rpartition(" ")
    if own_name != tag:
        raise ValueError(f"the signed object behind {tag} names itself {own_name}")
    if kind != "commit":
        raise ValueError(f"{tag} does not point to a commit")
    resolved = git("rev-parse", "--verify", f"{object_id}^{{commit}}")
    if resolved.returncode:
        raise ValueError(f"{repository} does not hold the signed objects of {tag}: {resolved.stderr.decode(errors='replace').strip()}")
    commit = resolved.stdout.decode().strip()
    folder = git("rev-parse", "--path-format=absolute", "--git-common-dir").stdout.decode().strip()
    # git rewrites the files it exports as the attributes and the configuration say: a filter can change a value, and
    # core.autocrlf, usual on Windows, the line endings. An empty repository has neither. The commit is fetched into it,
    # not borrowed: git recomputes the digest of what it receives, never of what it reads in the clone.
    env.update(GIT_CONFIG_GLOBAL=os.devnull, GIT_CONFIG_NOSYSTEM="1", GIT_ATTR_NOSYSTEM="1")
    with tempfile.TemporaryDirectory(prefix="dendra-registry-") as empty:
        bare = ["git", "-C", empty, "-c", f"core.attributesFile={os.devnull}"]
        subprocess.run([*bare, "init", "--quiet", "--bare", "--template="], env=env, capture_output=True, check=True)
        received = subprocess.run([*bare, "-c", "fetch.fsckObjects=true", "fetch", "--quiet", "--depth=1", "--no-tags", folder, commit],
                                  env=env, capture_output=True, check=False)
        if received.returncode:
            raise ValueError(f"{repository} does not hold the signed objects of {tag}: {received.stderr.decode(errors='replace').strip()}")
        tree = subprocess.run([*bare, "archive", "--format=tar", commit], env=env, capture_output=True, check=False)
    if tree.returncode:
        raise ValueError(f"git could not export {tag}: {tree.stderr.decode(errors='replace').strip()}")
    with tarfile.open(fileobj=io.BytesIO(tree.stdout)) as archive:
        archive.extractall(target, filter="data")
    return commit


class NoRedirect(HTTPRedirectHandler):
    def redirect_request(self, *args):
        return None


def read_node(url):
    request = Request(url, headers={"User-Agent": "chain-registry-check", "Accept": "application/json"})
    with build_opener(NoRedirect).open(request, timeout=15) as response:
        return json.loads(response.read(1 << 20))


def live(files):
    """Compare the chain id and the minimum gas price with the public node: equal, different or not measured."""
    chain = files["chain.json"]
    [fee] = chain["fees"]["fee_tokens"]

    def chain_id():
        value = read_node(chain["apis"]["rpc"][0]["address"] + "/status")["result"]["node_info"]["network"]
        if not isinstance(value, str) or not value:
            raise ValueError("no chain id in the answer")
        return value, value == chain["chain_id"]

    def minimum_gas_price():
        value = read_node(chain["apis"]["rest"][0]["address"] + "/cosmos/base/node/v1beta1/config")["minimum_gas_price"]
        prices = {}
        for part in filter(None, value.split(",")):
            number = re.fullmatch(r"([0-9]+(?:\.[0-9]+)?)([a-zA-Z][\w/:.-]*)", part)
            if number is None:
                raise ValueError("a price of an unknown form")
            prices[number[2]] = Decimal(number[1])
        return value, prices == {fee["denom"]: Decimal(str(fee["fixed_min_gas_price"]))}

    answers = set()
    for label, measure in (("chain id", chain_id), ("minimum gas price", minimum_gas_price)):
        try:
            value, same = measure()
        except (OSError, HTTPException, ValueError, KeyError, TypeError, AttributeError) as error:
            answers.add("not measured")
            print(f"{label}: not measured ({type(error).__name__}: {error})")
            continue
        answers.add("equal" if same else "different")
        print(f"{label}: {'equal' if same else 'different'} (the node answers {value!r})")
    return 1 if "different" in answers else 3 if "not measured" in answers else 0


def submission(files, logo, out, tag, commit):
    """Write the folder a person can copy into a clone of the public registry."""
    try:
        from jsonschema import Draft7Validator
    except ImportError as error:
        raise ValueError("the Python package jsonschema is needed to check the files, and it is absent") from error
    if out.exists() and (not out.is_dir() or any(out.iterdir())):
        raise ValueError(f"{out} is not empty")
    chain, assetlist = files["chain.json"], files["assetlist.json"]
    name = chain["chain_name"]
    image = f"{name}/images/{logo.name}"
    for holder in (chain, assetlist["assets"][0]):
        holder["logo_URIs"] = {"svg": SCHEMAS + image}
    contents = {image: logo.read_bytes()}
    for file, value in files.items():
        schema = file.replace(".json", ".schema.json")
        value["$schema"] = "../" + schema
        errors = [error.message for error in
                  Draft7Validator(json.loads((PINNED_SCHEMAS / schema).read_bytes())).iter_errors(value)]
        if errors:
            raise ValueError(f"{file} does not fit the public schema: " + "; ".join(errors))
        contents[f"{name}/{file}"] = render(value)
    contents["REQUEST.md"] = f"""# Add {chain["pretty_name"]}

This adds the {chain["pretty_name"]} {chain["network_type"]}: `{name}/chain.json`, `{name}/assetlist.json` and its logo.

- Chain id: `{chain["chain_id"]}`
- Website: {chain["website"]}
- Source: {chain["codebase"]["git_repo"]}
- RPC: {chain["apis"]["rpc"][0]["address"]}
- REST: {chain["apis"]["rest"][0]["address"]}

The values come from the signed release tag `{tag}` (commit `{commit}`).
Both files were checked against a copy of this registry's `chain.schema.json` and `assetlist.schema.json`.
""".encode("utf-8")
    for path, content in contents.items():
        (out / path).parent.mkdir(parents=True, exist_ok=True)
        (out / path).write_bytes(content)


def main():
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    action = parser.add_mutually_exclusive_group()
    action.add_argument("--check", action="store_true", help="fail if any registry file is missing or differs")
    action.add_argument("--live", action="store_true",
                        help="compare the chain id and the minimum gas price with the public node, and write nothing "
                             "(exit 0 equal, 1 different, 3 not measured)")
    action.add_argument("--submission", type=Path, metavar="DIR",
                        help="write the public registry's folder and the text of the request; needs --from-tag")
    parser.add_argument("--from-tag", metavar="TAG", help="read the values from this signed release tag")
    parser.add_argument("--signers", type=Path, metavar="FILE",
                        help="the signers file that must verify the tag, from a checkout you already trust")
    parser.add_argument("--repository", type=Path, default=ROOT, metavar="DIR",
                        help="the clone that holds the tag (default: this one)")
    options = parser.parse_args()
    if options.from_tag is not None and options.signers is None:
        parser.error("--from-tag needs --signers: name the signers file of a checkout you already trust")
    if options.submission is not None and options.from_tag is None:
        parser.error("--submission needs --from-tag: a request is made from a signed release")
    directories = [ROOT / "wallet/web"]
    if (ROOT / "sites").is_dir():
        directories.append(ROOT / "sites/wallet")
        # The old address of the wallet, until sites/app/_redirects sends it to the new one.
        if (ROOT / "sites/app/wallet").is_dir():
            directories.append(ROOT / "sites/app/wallet")
    try:
        if options.from_tag is None:
            files = generate(ROOT)
        else:
            with tempfile.TemporaryDirectory(prefix="chain-registry-") as tree:
                commit = export_tag(options.repository, options.from_tag, options.signers, Path(tree))
                files = generate(Path(tree))
                print(f"Values read from the signed tag {options.from_tag} (commit {commit}).")
                if options.submission is not None:
                    submission(files, Path(tree) / LOGO, options.submission, options.from_tag, commit)
        if options.submission is not None:
            print(f"Submission folder written in {options.submission}. Nothing was sent.")
            return 0
        if options.live:
            return live(files)
        stale = []
        for directory in directories:
            out = directory / "chain-registry"
            for name, value in files.items():
                path = out / name
                contents = render(value)
                if options.check:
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
    print(f"Chain registry {'checked' if options.check else 'written'} ({len(files) * len(directories)} files).")
    return 0


if __name__ == "__main__":
    sys.exit(main())
