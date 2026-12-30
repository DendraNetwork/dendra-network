#!/usr/bin/env python3
"""List off-chain dependency inputs and check their pins against publication metadata."""

import argparse
from collections import Counter, defaultdict
from concurrent.futures import ThreadPoolExecutor
from dataclasses import dataclass
from datetime import datetime, timedelta, timezone
from functools import lru_cache
import json
import os
from pathlib import Path
import re
import shlex
import subprocess
import time
from urllib.error import HTTPError
from urllib.parse import quote, urlencode, urlsplit
from urllib.request import Request, urlopen


MIN_AGE_DAYS = 14
SHA = r"[0-9a-f]{40}"
DIGEST = r"[0-9a-f]{64}"
IMAGE_REF = re.compile(
    rf"(?P<repo>[a-z0-9][a-z0-9._:/-]*?)(?::(?P<tag>[A-Za-z0-9_][A-Za-z0-9_.-]*))?@(?P<digest>sha256:{DIGEST})"
)
LOCAL_REGISTRY = re.compile(
    rf"[a-z0-9][a-z0-9.-]*[.]invalid(?::[0-9]+)?/[a-z0-9][a-z0-9._/-]*"
    rf"(?::[A-Za-z0-9_][A-Za-z0-9_.-]*)?(?:@sha256:{DIGEST})?"
)
COMPOSITE_IMAGE = re.compile(
    r"(?P<repository>[$][{][A-Za-z_][A-Za-z0-9_]*:?[?][^}]*[}])@sha256:[$][{][A-Za-z_][A-Za-z0-9_]*:?[?][^}]*[}]"
)
VARIABLE = re.compile(r"[$][{]([A-Za-z_][A-Za-z0-9_]*)(?:(:?[?-])([^}]*))?[}]")
ARG_REF = re.compile(r"[$]([A-Za-z_][A-Za-z0-9_]*)")
YAML_KEY = re.compile(r"""(?:["']?)([\w.-]+)(?:["']?):(?:\s+|$)(.*)""")
COMPOSE_SERVICES = re.compile(r"""^["']?services["']?\s*:(?:[ \t]*)(.*)$""", re.M)
COMPOSE_INLINE_BUILD = re.compile(r"""[{,]\s*["']?build["']?\s*:""")
PRERELEASE = re.compile(r"(?:[0-9]|[._-])(?:alpha|beta|preview|pre|rc|dev|a|b)(?:[0-9._-]|$)", re.I)
FLOW_KEY = re.compile(r"""(?:^\s*(?:-\s+)?|[{,]\s*)(?:["']?(uses|image|container|x-[\w-]*image)["']?)\s*:\s*""")
PIP = re.compile(r"pip(?:[0-9.]+)?")
SHELL_SEPARATORS = "|&;()<>"
WORKFLOW_DIRS = {".github/workflows", "public-assets/workflows", "chain/.github/workflows"}
CHAIN_PATHS = ("chain/", "chain/")
# An operator may rebuild long after the live archive has dropped a version.
OPERATOR_DOCKERFILES = {
    "docker/Dockerfile.chain",
    "docker/Dockerfile.miner-go",
    "docker/Dockerfile.node",
}
RELEASE_BASE = "docker/Dockerfile.cloud"
RELEASE_MINER_MANIFESTS = {
    "deploy/mainnet-miner/docker-compose.yml",
    "deploy/mainnet-miner/docker-compose.node.yml",
    # Overlays the installer layers on docker-compose.yml for a node shared by the cards of one machine: the same
    # verified miner image, set by the same installer run.
    "deploy/mainnet-miner/docker-compose.node-link.yml",
    "deploy/mainnet-miner/docker-compose.node-share.yml",
    "deploy/mainnet-node/docker-compose.yml",
}
RELEASE_TELEMETRY_MANIFEST = "deploy/telemetry/compose.yml"
DEBIAN_ARCHITECTURES = {"amd64", "arm64", "all"}
HOST_TOOL = "dendra/ops/hote/mainnet-host/dendra_host.sh"
SITE_TOOL = "deploy/site/deploy_site.sh"
HOST_MANIFEST_DIR = "dendra/ops/hote/mainnet-host"
DEPLOYMENT_IMAGES = {
    **{path: {"DENDRA_MINER_GO_IMAGE"} for path in RELEASE_MINER_MANIFESTS},
    "community/discord-bot/compose.yml": {"DENDRA_BOT_IMAGE_REPOSITORY"},
    f"{HOST_MANIFEST_DIR}/accounts/compose.yml": {"DENDRA_ACCOUNTS_IMAGE"},
    f"{HOST_MANIFEST_DIR}/accounts/workload.yml": {"DENDRA_GATEWAY_IMAGE", "DENDRA_WORKLOAD_IMAGE"},
    f"{HOST_MANIFEST_DIR}/compose/bot.yml": {"DENDRA_BOT_IMAGE"},
    f"{HOST_MANIFEST_DIR}/compose/gateway.yml": {"DENDRA_GATEWAY_IMAGE"},
    f"{HOST_MANIFEST_DIR}/compose/node.yml": {"DENDRA_CHAIN_IMAGE"},
    f"{HOST_MANIFEST_DIR}/compose/relay.yml": {"DENDRA_RELAY_IMAGE"},
    f"{HOST_MANIFEST_DIR}/compose/rpc-gate.yml": {"DENDRA_GATE_IMAGE"},
    f"{HOST_MANIFEST_DIR}/compose/validator.yml": {"DENDRA_CHAIN_IMAGE"},
}
# Official Images archive revisions that recorded digests since replaced under the same tags.
# Each revision must still name the exact digest from the manifest being checked.
OFFICIAL_IMAGE_HISTORY = {
    ("caddy", "2.11.8-alpine"): "e4a6d3138c748100047720412c918926dd45544a",
    ("golang", "1.26.10-bookworm"): "7f748edfc3f5318e3b6deb7bc9839d4a6f9d53b2",
    ("golang", "1.26.11-bookworm"): "2d1d058f9dd4c2772834f3c0b3e81c4f599c7ba1",
    ("golang", "1.26.11-trixie"): "9b7822a09b68f225b7a7d0e5ea8f3cef26994a5d",
    ("golang", "1.26.12-trixie"): "594c4c350dfd7ee00e67213e0019d2e3e1fc5f22",
    ("python", "3.14.10-slim-trixie"): "6974674ed57907a94bd8d53a5b42bd4b0d55e1be",
    ("python", "3.14.11-slim-trixie"): "3350bd332b4d65df2e747e91de2329f8da6a3c81",
}
# Images admitted before MIN_AGE_DAYS for a named security fix (R242), keyed by the exact digest: the same tag
# rebuilt under another digest stays YOUNG. An entry has no effect once its image is mature; remove it then.
IMAGE_SECURITY_ALLOWS = {
    "python:3.14.11-slim-trixie@sha256:4f5e968fa5626f4e8cd05b669f930d985d25643c98017d71e4a013f42c5debe0":
        "CPython 3.14.11 security fixes, expat included (docs.python.org/release/3.14.11/whatsnew/changelog.html)",
}
# Packages of ghcr.io whose authors push the same digest to Docker Hub. GitHub dates a package only for an account that may
# read packages; Docker Hub dates it for anyone, and the digest says that it is the same image.
HUB_TWINS = {"searxng/searxng": "searxng/searxng"}
OLLAMA_NOBLE_DIGEST = "sha256:8262851b2846b87c649eddf3e76beb270c52f4d1bc94559f47efde16b0841551"
UBUNTU_ARCHIVE = "https://api.launchpad.net/1.0/ubuntu"
HUB_MANIFEST_TYPES = ", ".join((
    "application/vnd.oci.image.index.v1+json",
    "application/vnd.oci.image.manifest.v1+json",
    "application/vnd.docker.distribution.manifest.list.v2+json",
    "application/vnd.docker.distribution.manifest.v2+json",
))


class Unverified(ValueError):
    """The source did not establish the pin's publication date."""


class Rejected(ValueError):
    """The source identifies a release barred by policy."""


@dataclass(frozen=True)
class Dependency:
    kind: str
    name: str
    pin: str
    state: str = ""
    note: str = ""
    hashes: tuple = ()


def logical_lines(text):
    pending = ""
    for number, line in enumerate(text.splitlines(), 1):
        if line.lstrip().startswith("#"):
            continue
        if not pending:
            first = number
        if line.rstrip().endswith(chr(92)):
            pending += line.rstrip()[:-1] + " "
            continue
        yield first, pending + line
        pending = ""
    if pending:
        yield first, pending


def yaml_value(text):
    # A Compose interpolation may include spaces, commas and colons inside its braces.
    match = re.match(r"""(?:[^\s,}"']+\s+)?(?P<quoted>["'])""", text)
    if match and (match.start("quoted") == 0 or text.startswith("&")):
        quote_at = match.start("quoted")
        end = text.find(match["quoted"], quote_at + 1)
        if end != -1:
            return text[:quote_at] + text[quote_at + 1:end], text[end + 1:].strip()
    value, _, comment = text.partition(" #")
    prefix = re.match(r"&[\w-]+\s+", value)
    start = prefix.end() if prefix else 0
    return flow_value(value, start), comment


def flow_value(value, start=0):
    """The scalar that begins at `start`, cut at the first comma or closing brace outside any `${...}`.

    A Compose interpolation may hold commas and closing braces of its own (a nested `${A:-${B:?x}}`), and a
    reference may continue after one (`${REPO:?x}@sha256:${DIGEST:?x}`): cutting at the first brace would
    read half of it and call the half unpinned.
    """
    depth = 0
    index = start
    while index < len(value):
        if value.startswith("${", index):
            depth += 1
            index += 2
            continue
        char = value[index]
        if char == "}":
            if not depth:
                break
            depth -= 1
        elif char == "," and not depth:
            break
        index += 1
    return value[:index].strip()


def whole_variable(value):
    """(name, operator, argument) when `value` is exactly one `${...}`, nested braces included, else None."""
    if not value.startswith("${") or not value.endswith("}"):
        return None
    depth = 0
    for index, char in enumerate(value):
        if value.startswith("${", index):
            depth += 1
        elif char == "}":
            depth -= 1
            if not depth and index != len(value) - 1:
                return None
    match = re.fullmatch(r"([A-Za-z_][A-Za-z0-9_]*)(?:(:?[?-])(.*))?", value[2:-1], re.S)
    return match.groups() if match and not depth else None


def yaml_blocks(lines):
    """Yield each direct child line and its indented body from a block mapping."""
    if not lines:
        return
    indent = len(lines[0][1]) - len(lines[0][1].lstrip())
    starts = [index for index, (_, line) in enumerate(lines) if len(line) - len(line.lstrip()) == indent]
    for start, end in zip(starts, starts[1:] + [len(lines)]):
        yield lines[start], lines[start + 1:end]


class Inventory:
    def __init__(self, root, images, source_tree, release_build, *, check_fallbacks=False):
        self.root = root
        self.images = images
        self.source_tree = source_tree
        self.release_build = release_build
        self.check_fallbacks = source_tree or check_fallbacks
        self.used_images = set()
        self.local_actions = set()
        self.entries = defaultdict(list)

    def read_inside(self, file):
        if not file.resolve().is_relative_to(self.root):
            raise Unverified("dependency input is outside the repository")
        return file.read_text(encoding="utf-8-sig")

    def add(self, where, kind, name, pin="", state="", note="", hashes=()):
        self.entries[Dependency(kind, name, pin, state, note, hashes)].append(where)

    def image(self, where, value, generated=False, *, compose_local=False, allow_local=True):
        # A reference split in two variables (repository and digest) is judged by its repository variable,
        # provided the digest variable is required too: an unset digest makes Compose refuse, never fall back.
        split = COMPOSITE_IMAGE.fullmatch(value)
        if split:
            value = split["repository"]
        variable = whole_variable(value)
        if variable:
            name, operator, argument = variable
            fallback = operator in ("-", ":-") and argument
            path = where.rsplit(":", 1)[0]
            deployment_names = DEPLOYMENT_IMAGES.get(path, ())
            release_input = self.release_build and not split and operator == ":?"
            if name in self.images:
                self.used_images.add(name)
                self.image(where, self.images[name], allow_local=False)
            elif generated or (release_input and path in RELEASE_MINER_MANIFESTS and name == "DENDRA_MINER_GO_IMAGE"):
                self.add(where, "image", name, value, "GENERATED", "same-run release artifact; caller checks its digest")
            elif release_input and path == RELEASE_TELEMETRY_MANIFEST and name == "DENDRA_TELEMETRY_IMAGE":
                self.add(where, "image", name, value, "DEFERRED", "the deployment supplies the private collector image")
            elif operator in ("?", ":?") and self.source_tree and name in deployment_names:
                self.add(where, "image", name, value, "DEFERRED", "provide the deployment reference with --image")
            elif fallback and self.source_tree:
                self.add(where, "image input", name, value, "DEFERRED", "deployment override")
            elif not fallback:
                self.add(where, "image", name, value, "INPUT", "missing deployment reference; use --image")
            if fallback and (self.check_fallbacks or name not in self.images):
                self.image(where, argument, allow_local=allow_local)
            return
        if allow_local and (LOCAL_REGISTRY.fullmatch(value) or compose_local):
            note = "reserved .invalid registry" if not compose_local else "built in this Compose file; pulls disabled"
            self.add(where, "image", value, state="LOCAL", note=note)
            return
        image = IMAGE_REF.fullmatch(value)
        if not image or "$" in value or (image["tag"] or "").lower() == "latest":
            self.add(where, "image", value, state="UNPINNED", note="requires a registry reference with a sha256 digest")
        elif PRERELEASE.search(image["tag"] or ""):
            self.add(where, "image", image["repo"], value, "REJECTED", "pre-release tag")
        else:
            self.add(where, "image", image["repo"], value)

    def yaml(self, path, text, workflow):
        anchors = {}
        local_images = set()
        if not workflow and COMPOSE_SERVICES.search(text):
            local_images = self.compose_local_images(text, self.compose_builds(path, text))
        for number, line in enumerate(text.splitlines(), 1):
            if line.lstrip().startswith("#"):
                continue
            for match in FLOW_KEY.finditer(line):
                key = match[1]
                if not workflow and key in {"uses", "container"}:
                    continue
                where = f"{path}:{number}"
                value, comment = yaml_value(line[match.end():])
                if key == "uses":
                    self.action(where, value, comment)
                    continue
                if key == "container":
                    if value and not value.startswith("{"):
                        self.image(where, value)
                    continue
                if value.startswith("&"):
                    anchor, _, value = value.partition(" ")
                    if anchor in anchors or not value:
                        self.add(where, "image", anchor, state="UNKNOWN", note="ambiguous image anchor")
                    anchors[anchor] = value.lstrip()
                if key != "image":
                    continue
                if value.startswith("*"):
                    if "&" + value[1:] not in anchors:
                        self.add(where, "image", value, state="UNKNOWN", note="image alias has no readable anchor")
                        continue
                    value = anchors["&" + value[1:]]
                self.image(where, value, compose_local=(number, value) in local_images)
        if workflow:
            self.installs(path, text)

    def action(self, where, value, comment):
        if value.startswith("docker://"):
            self.image(where, value.removeprefix("docker://"))
            return
        if value.startswith("./") and "@" not in value:
            target = (self.root / value).resolve()
            if not target.is_relative_to(self.root):
                raise Unverified("local action is outside the repository")
            if target.is_file() and target.parent == self.root / ".github/workflows":
                # The workflow is read by scan(), including when it has no callers.
                return
            metadata = next((target / name for name in ("action.yml", "action.yaml")
                             if (target / name).is_file()), None)
            if metadata is None:
                raise Unverified(f"local action metadata missing for {value}")
            if metadata not in self.local_actions:
                self.local_actions.add(metadata)
                self.yaml(metadata.relative_to(self.root).as_posix(), self.read_inside(metadata), workflow=True)
            return
        name, _, pin = value.partition("@")
        if not re.fullmatch(r"[\w.-]+/[\w.-]+(?:/[\w./-]+)?", name) or not re.fullmatch(SHA, pin):
            self.add(where, "action", name, pin, "UNPINNED", "requires a full Git commit SHA")
            return
        tag = re.match(r"\s*#?\s*(v?[0-9]+[.][0-9]+[.][0-9]+[\w.-]*)(?:\s|$)", comment)
        if tag and PRERELEASE.search(tag[1]):
            self.add(where, "action", name, pin, "REJECTED", "pre-release tag")
        else:
            self.add(where, "action", name, pin, note=tag[1] if tag else "")

    @staticmethod
    def compose_fields(value, rows):
        if value.startswith("{") and value.endswith("}"):
            rows = [(row, []) for row in re.split(r",\s*(?=[\w.'-]+\s*:)", value[1:-1]) if row.strip()]
        elif value:
            raise Unverified("unsupported Compose build mapping")
        for row, children in rows:
            match = YAML_KEY.fullmatch(row.strip())
            if not match:
                raise Unverified("unsupported Compose build property")
            key, raw = match.groups()
            yield key, raw.split(" #", 1)[0].strip(), children

    @staticmethod
    def compose_local_images(text, builds):
        lines = [(number, line) for number, line in enumerate(text.splitlines(), 1)
                 if line.strip() and not line.lstrip().startswith("#")]
        services = [(row, body) for (_, row), body in yaml_blocks(lines) if COMPOSE_SERVICES.fullmatch(row)]
        if len(services) != 1 or yaml_value(services[0][0].split(":", 1)[1])[0]:
            return set()
        service_rows = list(yaml_blocks(services[0][1]))
        names = Counter(yaml_value(row.strip().split(":", 1)[0])[0] for (_, row), _ in service_rows)
        produced = set()
        never_pull = set()
        for (_, row), body in service_rows:
            service = YAML_KEY.fullmatch(row.strip())
            if not service or yaml_value(service[2])[0] or names[service[1]] != 1:
                continue
            fields = defaultdict(list)
            for (number, row), _ in yaml_blocks(body):
                field = YAML_KEY.fullmatch(row.strip())
                if field:
                    fields[field[1]].append((number, yaml_value(field[2])[0]))
            if len(fields["image"]) > 1 or len(fields["build"]) > 1:
                continue
            if fields["build"] and fields["build"][0][0] in builds:
                produced.update(builds[fields["build"][0][0]])
                produced.update(ref for _, ref in fields["image"])
            if not fields["image"]:
                continue
            number, ref = fields["image"][0]
            if not re.fullmatch(r"[a-z0-9][a-z0-9._:/-]*(?::[A-Za-z0-9_][A-Za-z0-9_.-]*)?", ref):
                continue
            if len(fields["pull_policy"]) == 1 and fields["pull_policy"][0][1] == "never":
                never_pull.add((number, ref))
        return {(number, ref) for number, ref in never_pull if ref in produced}

    def compose_builds(self, path, text):
        builds = {}
        lines = [(number, line.rstrip()) for number, line in enumerate(text.splitlines(), 1)
                 if line.strip() and not line.lstrip().startswith("#")]
        for index, (number, line) in enumerate(lines):
            where = f"{path}:{number}"
            if COMPOSE_INLINE_BUILD.search(line):
                self.add(where, "Compose build", "Dockerfile", state="UNKNOWN", note="unsupported inline Compose build")
                continue
            match = re.fullmatch(r"""(\s*)["']?build["']?\s*:(?:\s+(.*)|$)""", line)
            if not match:
                continue
            indent = len(match[1])
            value = (match[2] or "").split(" #", 1)[0].strip()
            if value.startswith("#"):
                value = ""
            children = []
            for _, row in lines[index + 1:]:
                if len(row) - len(row.lstrip()) <= indent:
                    break
                children.append(row)
            if not value and not children:
                continue
            try:
                context, dockerfile = ".", "Dockerfile"
                overrides = {}
                tags = []
                if value and not value.startswith("{"):
                    context = value.strip("'\"")
                else:
                    field_indent = len(children[0]) - len(children[0].lstrip()) if children else 0
                    positions = [i for i, row in enumerate(children)
                                 if len(row) - len(row.lstrip()) == field_indent and not row.lstrip().startswith("- ")]
                    fields = [(children[start], children[start + 1:end])
                              for start, end in zip(positions, positions[1:] + [len(children)])]
                    for field, raw, nested in self.compose_fields(value, fields):
                        if field in {"dockerfile_inline", "additional_contexts"}:
                            raise Unverified(f"unsupported Compose build property {field}")
                        if field in {"context", "dockerfile"}:
                            reference = yaml_value(raw)[0]
                            if field == "context":
                                context = reference
                            else:
                                dockerfile = reference
                        if field == "args":
                            overrides = self.compose_args(raw, nested)
                        if field == "tags" and not raw:
                            tags = [yaml_value(row.lstrip()[2:])[0] for row in nested
                                    if row.lstrip().startswith("- ")]
                if not context or not dockerfile or any(char in context + dockerfile for char in "$~*&!{}[]:"):
                    raise Unverified("cannot resolve the Compose Dockerfile")
                file = (self.root / path).parent / context / dockerfile
                file = file.resolve()
                relative = file.relative_to(self.root).as_posix()
                self.dockerfile(relative, self.read_inside(file), overrides=overrides, compose_where=where)
                builds[number] = tags
            except (OSError, ValueError) as error:
                self.add(where, "Compose build", "Dockerfile", state="UNKNOWN", note=str(error))
        return builds

    def compose_args(self, raw, rows):
        if raw.startswith("[") and raw.endswith("]"):
            rows = ["- " + row.strip() for row in raw[1:-1].split(",") if row.strip()]
            raw = ""
        if raw in {"null", "~"}:
            return {}
        args = {}
        fields = []
        if raw:
            fields = [(key, yaml_value(value)[0]) for key, value, _ in self.compose_fields(raw, [])]
        else:
            for row in rows:
                row = row.strip().split(" #", 1)[0]
                if row.startswith("- "):
                    key, _, value = row[2:].strip("'\"").partition("=")
                else:
                    key, value, _ = next(self.compose_fields("", [(row, [])]))
                    value = yaml_value(value)[0]
                fields.append((key, value))
        for key, value in fields:
            if not re.fullmatch(r"[A-Za-z_][A-Za-z0-9_]*", key) or key in args:
                raise Unverified("unsupported or repeated Compose build argument")
            args[key] = value
        return args

    def dockerfile(self, path, text, overrides=None, compose_where=None):
        stages = {}
        build_args = {}
        stage_count = 0
        copied = {}
        apt_kind = "deb"
        for number, raw in enumerate(text.splitlines(), 1):
            directive = re.match(r"\s*(?:#|//)\s*(syntax|escape)\s*=\s*(\S+)", raw, re.I)
            if directive:
                if directive[1].lower() == "syntax":
                    self.image(f"{path}:{number}", directive[2])
                else:
                    self.add(f"{path}:{number}", "Dockerfile", "escape", directive[2], "UNKNOWN", "unsupported escape directive")
        for number, line in logical_lines(text):
            parts = line.split(maxsplit=1)
            if not parts:
                continue
            instruction = parts[0].upper()
            body = parts[1] if len(parts) == 2 else ""
            where = f"{path}:{number}"
            if instruction == "ARG" and stage_count == 0:
                name, _, default = body.strip().partition("=")
                build_args[name] = default.strip("\"'")
            if instruction == "FROM":
                words = [word for word in body.split() if not word.startswith("--")]
                if len(words) != 1 and not (len(words) == 3 and words[1].upper() == "AS"):
                    self.add(where, "Dockerfile", "FROM", state="UNKNOWN", note="unreadable base")
                    continue
                ref = words[0]
                inherited, apt_kind = stages.get(ref.lower(), ({}, "deb"))
                copied = inherited.copy()
                if ref.lower() not in stages and ref != "scratch":
                    variable = VARIABLE.fullmatch(ref) or ARG_REF.fullmatch(ref)
                    name = variable[1] if variable else None
                    if overrides is not None and name in overrides:
                        value = overrides[name]
                        if not value or value in {"null", "~"} or "$" in value or value.startswith(("*", "&", "!")):
                            self.add(compose_where, "image input", name, value, "INPUT", "requires a literal Compose build argument")
                        else:
                            self.image(compose_where, value)
                        ref = value
                    else:
                        ref = self.docker_base(where, path, ref, name, build_args)
                    apt_kind = self.apt_base(ref)
                stages[str(stage_count)] = (copied, apt_kind)
                if len(words) == 3:
                    stages[words[2].lower()] = (copied, apt_kind)
                stage_count += 1
            if instruction in {"COPY", "RUN"}:
                for source in re.findall(r"(?:^|\s)--from=([^,\s]+)|[ ,]from=([^,\s]+)", body):
                    source = next(value for value in source if value)
                    if source.lower() not in stages:
                        self.image(where, source)
            if instruction == "COPY" and "--from=" not in body:
                copy = re.sub(r"^(?:--[^\s]+\s+)+", "", body)
                words = json.loads(copy) if copy.startswith("[") else shlex.split(copy)
                if len(words) == 2:
                    source, target = words
                    if target.endswith("/"):
                        target += Path(source).name
                    copied[target] = source
            if instruction == "RUN":
                command = re.sub(r"^(?:--[^\s]+\s+)+", "", body)
                if command.startswith("["):
                    command = shlex.join(json.loads(command))
                self.install_line(where, path, command, copied, apt_kind)
        if not stage_count:
            self.add(path, "Dockerfile", "FROM", state="UNKNOWN", note="no readable base")

    def docker_base(self, where, path, ref, name, build_args):
        if name and build_args.get(name):
            default = build_args[name]
            self.image(where, "${" + name + ":-" + default + "}")
            return default
        if ARG_REF.fullmatch(ref):
            ref = "${" + name + "}"
        # The cloud job receives the exact digest from the Go miner job in the same workflow run.
        generated = (path == RELEASE_BASE and ref == "${MINER_GO_IMAGE}" and build_args.get(name) == ""
                     and (self.release_build or self.source_tree))
        self.image(where, ref, generated=generated)
        return ref

    @staticmethod
    def apt_base(ref):
        if re.match(r"(?:debian[:@]|(?:python|golang):[^@]*(?:trixie|bookworm|bullseye))", ref):
            return "Debian"
        image = IMAGE_REF.fullmatch(ref)
        if image and image["repo"] == "ollama/ollama" and image["digest"] == OLLAMA_NOBLE_DIGEST:
            return "Ubuntu"
        return "deb"

    def gomod(self, path, text):
        block = ""
        for number, line in enumerate(text.splitlines(), 1):
            words = line.split("//", 1)[0].split()
            if not words:
                continue
            where = f"{path}:{number}"
            if words == [")"]:
                block = ""
                continue
            if len(words) == 2 and words[1] == "(":
                block = words[0]
                continue
            kind, values = (block, words) if block else (words[0], words[1:])
            if kind == "go":
                self.add(where, "Go language floor", "go", " ".join(values), "CONTEXT", "minimum from go.mod; compiler selected at build")
            elif kind == "toolchain":
                version = " ".join(values)
                state = "" if re.fullmatch(r"go[0-9]+[.][0-9]+[.][0-9]+", version) else "UNPINNED"
                self.add(where, "Go toolchain", "go", version, state, "requires a stable patch release" if state else "")
            elif kind in {"require", "replace"}:
                if kind == "replace" and "=>" in values:
                    values = values[values.index("=>") + 1:]
                if len(values) != 2 or not re.fullmatch(r"[\w./-]+", values[0]):
                    self.add(where, "Go module", " ".join(values), state="UNPINNED", note="requires a versioned module")
                    continue
                name, version = values
                if re.fullmatch(r"v[0-9]+[.][0-9]+[.][0-9]+(?:[+]incompatible)?", version):
                    self.add(where, "Go module", name, version)
                else:
                    self.add(where, "Go module", name, version, "REJECTED", "requires a stable release; pre-release and pseudo-versions are excluded")

    def python(self, where, requirement, hashes=()):
        match = re.fullmatch(r"([A-Za-z0-9][\w.-]*)(?:\[[\w,.-]+\])?==([0-9][\w.+!-]*)", requirement)
        if not match:
            self.add(where, "Python", requirement, state="UNPINNED", note="requires an exact PyPI version")
            return
        name = canonical_pypi(match[1])
        version = match[2]
        if PRERELEASE.search(version):
            self.add(where, "Python", name, version, "REJECTED", "pre-release version")
        elif hashes and any(not re.fullmatch(DIGEST, value) for value in hashes):
            self.add(where, "Python", name, version, "UNPINNED", "requires sha256 file hashes")
        else:
            self.add(where, "Python", name, version, hashes=tuple(sorted(set(hashes))))

    def requirements(self, path, text, require_hashes=False):
        for number, raw in logical_lines(text):
            line = raw.split(" #", 1)[0].strip()
            if not line or line == "--only-binary :all:":
                continue
            # Environment markers narrow the files an installer may select. Review the pin in every case.
            requirement_and_options, _, marker = line.partition(";")
            requirement, *flags = requirement_and_options.split()
            hashes = [flag.removeprefix("--hash=sha256:") for flag in flags]
            where = f"{path}:{number}"
            if any(not flag.startswith("--hash=") for flag in flags) or re.search(r"\s--(?!hash=)", marker):
                self.add(where, "Python", line, state="UNKNOWN", note="unsupported requirement options")
                continue
            hashes += [option.removeprefix("--hash=sha256:") for option in re.findall(r"--hash=\S+", marker)]
            if require_hashes and not hashes:
                self.add(where, "Python", requirement, state="UNPINNED", note="pip requires file hashes for this input")
            self.python(where, requirement, hashes)

    def installs(self, path, text):
        for number, raw in logical_lines(text):
            line = re.sub(r"^\s*(?:-\s+)?run:\s*", "", raw)
            self.install_line(f"{path}:{number}", path, line)

    def debian_snapshot(self, copied, line):
        source = copied.get("/etc/apt/sources.list.d/debian.sources")
        if source != "docker/trixie.sources":
            return ""
        prefix = """candidate() { LC_ALL=C apt-cache policy "$1" | sed -n 's/^  Candidate: //p'; } &&"""
        if not line.startswith(prefix) or not re.match(
                r"\s*apt-get --error-on=any update &&\s*apt-get install ", line[len(prefix):]):
            return ""
        sources = self.read_inside(self.root / source)
        dates = set(re.findall(r"[0-9]{8}T[0-9]{6}Z", sources))
        if len(dates) != 1:
            return ""
        stamp = dates.pop()
        expected = []
        for archive, suites in (("debian", "trixie trixie-updates"), ("debian-security", "trixie-security")):
            expected.append(f"""Types: deb
URIs: http://snapshot.debian.org/archive/{archive}/{stamp}/
Suites: {suites}
Components: main
Signed-By: /usr/share/keyrings/debian-archive-keyring.gpg
Check-Valid-Until: no""")
        return stamp if sources.strip() == "\n\n".join(expected) else ""

    def install_line(self, where, path, line, copied=None, apt_kind="deb"):
        apt_scope = copied is not None or path in {HOST_TOOL, SITE_TOOL}
        pip_scope = re.search(r"\bpip[0-9.]*\s+install\b|\bollama[.]com/install[.]sh", line)
        if not pip_scope and not (apt_scope and re.search(r"\bapt(?:_install\s|(?:-get)?\s+.*\binstall\b)", line)):
            return
        lexer = shlex.shlex(line, posix=True, punctuation_chars=SHELL_SEPARATORS)
        lexer.whitespace_split = True
        words = []
        curl_installer = False
        for token in [*lexer, ";"]:
            if token and all(char in SHELL_SEPARATORS for char in token):
                installer = words[:]
                while words and (words[0] in {"{", "if", "then", "do", "else", "exec"}
                                 or re.match(r"[A-Za-z_][A-Za-z0-9_]*=", words[0])):
                    words.pop(0)
                if words:
                    executable = words[0].rsplit("/", 1)[-1]
                    args = words[1:]
                    if curl_installer and executable in {"sh", "bash"}:
                        kit = self.root / "deploy/mainnet-miner/docker-compose.yml"
                        version = re.fullmatch(r"OLLAMA_VERSION=([0-9]+[.][0-9]+[.][0-9]+)", installer[0])
                        ref = "ollama/ollama:" + version[1] + "@" + OLLAMA_NOBLE_DIGEST if version else ""
                        if (ref and installer[1:] == [executable] and kit.is_file()
                                and f'x-ollama-image: &ollama-image "{ref}"' in self.read_inside(kit).splitlines()):
                            self.image(where, ref)
                        else:
                            self.add(where, "Ollama", "https://ollama.com/install.sh", state="UNPINNED",
                                     note="the installer must receive the kit version")
                    curl_installer = (
                        token == "|" and executable == "curl" and "https://ollama.com/install.sh" in args
                    )
                    if executable.startswith("python") and args[:1] == ["-m"] and len(args) > 1:
                        executable, args = args[1], args[2:]
                    if PIP.fullmatch(executable) and args[:1] == ["install"]:
                        self.pip_command(where, args[1:], copied)
                    if apt_scope and executable == "apt_install":
                        self.apt_command(where, path, args, copied is not None, apt_kind)
                    elif apt_scope and executable in {"apt", "apt-get"} and "install" in args:
                        snapshot = self.debian_snapshot(copied, line) if copied and apt_kind == "Debian" else ""
                        self.apt_command(where, path, args[args.index("install") + 1:], copied is not None, apt_kind, snapshot)
                words = []
            else:
                words.append(token)

    def apt_command(self, where, path, words, docker, apt_kind, snapshot=""):
        for word in words:
            if word.startswith("-") or word.isdecimal():
                continue
            name, equals, version = word.partition("=")
            if not docker and (path not in {HOST_TOOL, SITE_TOOL} or name != "caddy"):
                continue
            kind = apt_kind
            if path == HOST_TOOL or path == SITE_TOOL:
                kind = "Debian" if path == HOST_TOOL or "--target-release=trixie" in words else "Cloudsmith"
            if path in OPERATOR_DOCKERFILES:
                if snapshot and version == f"$(candidate {name})":
                    self.add(where, "Debian snapshot", name, snapshot)
                    continue
                if equals:
                    self.add(where, kind, name, version, "REJECTED",
                             "operator builds use a live apt archive that can remove pinned versions")
                else:
                    self.add(where, kind, name, state="FLOATING",
                             note="apt selects the current package on operator builds")
            elif not version or "$" in version:
                self.add(where, kind, name, state="UNPINNED", note="apt selects the current package")
            else:
                self.add(where, kind, name, version)

    def pip_command(self, where, words, copied):
        locked = False
        direct = []
        index = 0
        while index < len(words):
            word = words[index]
            index += 1
            if word == "--requirement" or word.startswith(("-r", "--requirement=")):
                if word in ("-r", "--requirement"):
                    target = words[index] if index < len(words) else ""
                    index += 1
                else:
                    target = word.split("=", 1)[1] if word.startswith("--") else word[2:]
                source = copied.get(target) if copied is not None else target
                if copied is None:
                    if target.startswith("$HOME/dendra/"):
                        source = target.removeprefix("$HOME/dendra/")
                file = self.root / source if source else None
                if file is None or not file.is_file() or not file.resolve().is_relative_to(self.root):
                    self.add(where, "Python", target, state="UNKNOWN", note="cannot locate the installed requirements file")
                else:
                    self.requirements(file.relative_to(self.root).as_posix(), self.read_inside(file),
                                      require_hashes="--require-hashes" in words)
                locked = True
            elif word == "--only-binary":
                index += 1
            elif word.split("=", 1)[0] in {"--index-url", "-i", "--extra-index-url", "--find-links", "-f", "--no-index"}:
                self.add(where, "Python", word, state="UNPINNED", note="index override cannot be verified against PyPI")
                if word not in {"--no-index"} and "=" not in word:
                    index += 1
            elif word.isdecimal():
                break
            elif not word.startswith("-"):
                direct.append(word)
        if not direct and not locked:
            self.add(where, "Python", " ".join(words), state="UNKNOWN", note="unreadable pip install")
        for value in direct:
            self.python(where, value)
            if "--require-hashes" in words:
                self.add(where, "Python", value, state="UNPINNED", note="pip requires file hashes for this input")
        if "--no-deps" not in words and "--require-hashes" not in words and (locked or direct):
            self.add(where, "Python", "transitive requirements", state="UNPINNED", note="pip may resolve additional versions")

    def scan(self, manifests):
        if manifests:
            paths = [self.root / path for path in manifests]
        elif (self.root / ".git").exists():
            result = subprocess.run(
                ["git", "-C", str(self.root), "ls-files", "-z", "--cached", "--others", "--exclude-standard"],
                check=True, stdout=subprocess.PIPE,
            )
            paths = [self.root / name for name in result.stdout.decode().split(chr(0)) if name]
        else:
            paths = [path for path in self.root.rglob("*") if path.is_file()]
        for file in sorted(set(paths)):
            if manifests and (not file.resolve().is_relative_to(self.root) or not file.is_file()
                              or (file.suffix not in {".yaml", ".yml"} and not file.name.startswith("Dockerfile"))):
                self.add(str(file), "file", file.name, state="UNKNOWN", note="cannot read deployment manifest")
                continue
            path = file.relative_to(self.root).as_posix()
            if path.startswith("docs/"):
                continue
            workflows = file.parent.relative_to(self.root).as_posix() in WORKFLOW_DIRS
            yaml = file.suffix in {".yaml", ".yml"}
            try:
                if yaml and workflows:
                    self.yaml(path, self.read_inside(file), workflow=True)
                elif yaml and not path.startswith(CHAIN_PATHS):
                    self.yaml(path, self.read_inside(file), workflow=False)
                elif file.name.startswith("Dockerfile") and not file.name.endswith(".dockerignore"):
                    self.dockerfile(path, self.read_inside(file))
                elif file.name == "go.mod" and not path.startswith(CHAIN_PATHS):
                    self.gomod(path, self.read_inside(file))
                elif file.name == "go.work" and not path.startswith(CHAIN_PATHS):
                    self.add(path, "Go workspace", file.name, state="UNKNOWN", note="review workspace module replacements")
                elif re.fullmatch(r"[\w.-]*requirements[\w.-]*\.(txt|lock)", file.name):
                    self.requirements(path, self.read_inside(file))
                elif path in {"docker/MINER_IMAGE", "docker/NODE_IMAGE", "docker/CLOUD_IMAGE"}:
                    for number, line in logical_lines(self.read_inside(file)):
                        if re.match(r"DENDRA_(?:MINER(?:_CLOUD)?|NODE)_IMAGE=.", line):
                            self.image(f"{path}:{number}", line.partition("=")[2])
                elif file.suffix == ".sh" and self.install_script(path):
                    self.installs(path, self.read_inside(file))
            except (OSError, ValueError) as error:
                self.add(path, "file", file.name, state="UNKNOWN", note=str(error))
        for name in self.images.keys() - self.used_images:
            self.add("--image", "image input", name, state="UNKNOWN", note="no matching deployment input")

    @staticmethod
    def install_script(path):
        return (
            path.startswith(("deploy/", "docker/", "prototype/", "dendra/ops/hote/", "dendra/onchain-staging/"))
            and not re.search(r"(?:test|gard[e]?|guard|rehearsal)[.]sh$", path)
        )


def canonical_pypi(name):
    return re.sub(r"[-_.]+", "-", name).lower()


def utc_date(value):
    date = datetime.fromisoformat(value)
    if date.tzinfo is None:
        raise Unverified("source timestamp has no timezone")
    return date.astimezone(timezone.utc)


def github_wait(url, error):
    """Wait at most one quota window, and only on a rate limit from the GitHub API."""
    if error.code != 403 or error.url != url or not url.startswith("https://api.github.com/") or not error.headers:
        return 0
    delay = error.headers.get("Retry-After")
    if delay is None and error.headers.get("X-RateLimit-Remaining") == "0":
        reset = error.headers.get("X-RateLimit-Reset")
        if reset and re.fullmatch("[0-9]{1,10}", reset):
            seconds = int(reset) - int(time.time())
            return max(1, seconds) if seconds <= 3600 else 0
    if delay and re.fullmatch("[0-9]{1,4}", delay) and 0 < int(delay) <= 3600:
        return int(delay)
    return 0


class Index:
    @lru_cache(maxsize=256)  # noqa: B019  # main() builds one Index per audit run, so the cache cannot outlive it
    def read(self, url):
        request = Request(url, headers={"User-Agent": "Dendra dependency audit"})
        if url.startswith("https://api.github.com/"):
            token = os.environ.get("DENDRA_DEPS_GITHUB_TOKEN")
            if token:
                request.add_unredirected_header("Authorization", f"Bearer {token}")
        try:
            opened = urlopen(request, timeout=12)
        except HTTPError as error:
            wait = github_wait(url, error)
            if not wait:
                raise
            error.close()
            time.sleep(wait)
            opened = urlopen(request, timeout=12)
        with opened as response:
            payload = response.read(16 * 1024 * 1024 + 1)
        if len(payload) > 16 * 1024 * 1024:
            raise Unverified("index response exceeds the read limit")
        if url == "https://go.dev/doc/devel/release" or url.startswith("https://raw.githubusercontent.com/docker-library/repo-info/"):
            return payload.decode("utf-8")
        return json.loads(payload)

    def date(self, dependency):
        kind, name, pin = dependency.kind, dependency.name, dependency.pin
        if kind == "Go module":
            return self.go_module(name, pin)
        if kind == "Go toolchain":
            url = "https://go.dev/doc/devel/release"
            match = re.search(rf'id="{re.escape(pin)}">\s*{re.escape(pin)}\s*\(released ([0-9-]+)\)', self.read(url))
            if not match:
                raise Unverified("Go release date not found")
            return utc_date(match[1] + "T23:59:59Z"), url
        if kind == "Python":
            return self.pypi(name, pin, dependency.hashes)
        if kind == "action":
            return self.action(name, pin, dependency.note)
        if kind == "image":
            return self.container(pin)
        if kind == "Debian":
            return self.debian(name, pin)
        if kind == "Debian snapshot":
            # This dates the archive. The base image is checked separately by digest.
            return datetime.strptime(pin, "%Y%m%dT%H%M%SZ").replace(tzinfo=timezone.utc), "snapshot.debian.org"
        if kind == "Ubuntu":
            return self.ubuntu(name, pin)
        if kind == "Cloudsmith":
            return self.cloudsmith(name, pin)
        raise Unverified("no index for this kind of dependency")

    def go_module(self, name, version):
        escaped = re.sub("[A-Z]", lambda match: "!" + match[0].lower(), name)
        proxy = self.read(f"https://proxy.golang.org/{escaped}/@v/{version}.info")
        if proxy["Version"] != version:
            raise Unverified("Go proxy returned a different version")
        repo = re.fullmatch(r"github[.]com/([\w.-]+/[\w.-]+)(?:/v(?:[2-9]|[1-9][0-9]+))?", name)
        if not repo:
            raise Unverified("no supported publication index for this Go module")
        origin = proxy.get("Origin", {})
        tag = version.removesuffix("+incompatible")
        if (origin.get("VCS") != "git" or origin.get("URL") != f"https://github.com/{repo[1]}"
                or origin.get("Ref") != f"refs/tags/{tag}" or not re.fullmatch(SHA, origin.get("Hash", ""))):
            raise Unverified("Go proxy did not bind the version to its upstream tag and commit")
        published, url = self.github_release(repo[1], origin["Hash"], tag)
        return max(utc_date(proxy["Time"]), published), url

    def pypi(self, name, version, hashes):
        url = f"https://pypi.org/pypi/{name}/{quote(version, safe='')}/json"
        row = self.read(url)
        if canonical_pypi(row["info"]["name"]) != name or row["info"]["version"] != version:
            raise Unverified("PyPI returned a different release")
        files = row["urls"]
        if hashes:
            files = [file for file in files if file["digests"]["sha256"] in hashes]
            if {file["digests"]["sha256"] for file in files} != set(hashes):
                raise Unverified("PyPI artifact hash not found for this release")
        elif files and any(not file["yanked"] for file in files):
            files = [file for file in files if not file["yanked"]]
        if not files:
            raise Unverified("PyPI release has no files")
        if any(file["yanked"] for file in files):
            raise Rejected("PyPI artifact is yanked")
        return max(utc_date(file["upload_time_iso_8601"]) for file in files), url

    def action(self, name, sha, tag):
        if not tag:
            raise Unverified("add the upstream release tag in a comment beside the action pin")
        return self.github_release("/".join(name.split("/")[:2]), sha, tag)

    def github_release(self, name, sha, tag):
        repo = "/".join(quote(part, safe="") for part in name.split("/"))
        base = f"https://api.github.com/repos/{repo}"
        obj = self.read(f"{base}/git/ref/tags/{tag}")["object"]
        for _ in range(5):
            if obj["type"] != "tag":
                break
            if not re.fullmatch(SHA, obj["sha"]):
                raise Unverified("invalid annotated tag object")
            obj = self.read(f"{base}/git/tags/{obj['sha']}")["object"]
        if obj["type"] != "commit" or obj["sha"] != sha:
            raise Unverified("upstream release tag does not name this commit")
        url = f"{base}/releases/tags/{tag}"
        release = self.read(url)
        if release["tag_name"] != tag or release["draft"] is not False:
            raise Unverified("no published GitHub release for this tag")
        if release["prerelease"]:
            raise Rejected("GitHub marks the release as a pre-release")
        return utc_date(release["published_at"]), url

    def container(self, ref):
        repo, tag, digest = IMAGE_REF.fullmatch(ref).groups()
        host, _, package = repo.partition("/")
        if host == "gcr.io" and package:
            url = f"https://gcr.io/v2/{package}/tags/list"
            response = self.read(url)
            if response["name"] != package or digest not in response["manifest"]:
                raise Unverified("the gcr.io index has no matching digest")
            millis = int(response["manifest"][digest]["timeUploadedMs"])
            if millis <= 0:
                raise Unverified("the gcr.io index has no upload timestamp for this digest")
            return datetime.fromtimestamp(millis / 1000, tz=timezone.utc), url
        if host == "ghcr.io" and package and package.count("/") == 1:
            owner, name = package.split("/")
            account = self.read(f"https://api.github.com/users/{owner}")
            collection = {"Organization": "orgs", "User": "users"}.get(account["type"])
            if not collection or account["login"].lower() != owner:
                raise Unverified("GitHub did not identify this package owner")
            first = f"https://api.github.com/{collection}/{owner}/packages/container/{name}/versions?per_page=100"
            # The newest versions come first, a hundred a page: a package that publishes often pushes the pinned one down.
            for page in range(1, 11):
                url = first if page == 1 else f"{first}&page={page}"
                try:
                    rows = self.read(url)
                except HTTPError as error:
                    if error.code in {401, 403}:
                        if package in HUB_TWINS and tag:
                            return self.container(f"docker.io/{HUB_TWINS[package]}:{tag}@{digest}")
                        raise Unverified(f"GitHub Packages access is required for {repo} (HTTP {error.code})") from error
                    raise
                matching = [row for row in rows if row["name"] == digest]
                if matching or len(rows) < 100:
                    break
            if not matching:
                raise Unverified("GitHub Packages index has no matching digest")
            return min(utc_date(row["created_at"]) for row in matching), url
        if host in {"docker.io", "index.docker.io", "registry-1.docker.io"}:
            repo = package
        elif package and ("." in host or ":" in host):
            raise Unverified("no publication index for this registry")
        namespace, _, name = repo.rpartition("/")
        base = f"https://hub.docker.com/v2/namespaces/{namespace or 'library'}/repositories/{name}/tags"
        if tag:
            url = f"{base}/{tag}"
            try:
                row = self.read(url)
            except HTTPError as error:
                if error.code != 404:
                    raise
            else:
                if row["name"] == tag and row["digest"] == digest:
                    return utc_date(row["tag_last_pushed"]), url
        # A floating alias can move while a dated or versioned alias still names the pinned digest.
        family = re.sub(r"-slim$", "", tag or "")
        query = f"{base}/?name={quote(family, safe='')}&page_size=100"
        url = query
        dates = []
        for _ in range(3):
            page = self.read(url)
            dates.extend(utc_date(row["tag_last_pushed"]) for row in page["results"] if row["digest"] == digest)
            if dates or not page.get("next"):
                break
            next_url = urlsplit(page["next"])
            if next_url.scheme != "https" or next_url.netloc != "hub.docker.com" or next_url.path != urlsplit(query).path:
                raise Unverified("unexpected Docker Hub pagination target")
            url = page["next"]
        if dates:
            return min(dates), url
        if namespace in {"", "library"} and (name, tag) in OFFICIAL_IMAGE_HISTORY:
            date = self.official_image_date(name, tag, digest, OFFICIAL_IMAGE_HISTORY[name, tag])
            self.check_hub_manifest(f"library/{name}", digest)
            return date
        raise Unverified("Docker Hub index has no tag with the pinned digest")

    def official_image_date(self, name, tag, digest, revision):
        commit = self.read(f"https://api.github.com/repos/docker-library/repo-info/commits/{revision}")
        if commit["sha"] != revision:
            raise Unverified("Official Images archive returned a different revision")
        url = f"https://raw.githubusercontent.com/docker-library/repo-info/{revision}/repos/{name}/remote/{tag}.md"
        heading, _, body = self.read(url).partition("\n")
        if heading != f"## `{name}:{tag}`" or f"$ docker pull {name}@{digest}" not in body.splitlines()[:5]:
            raise Unverified("Official Images archive does not name this digest")
        return utc_date(commit["commit"]["committer"]["date"]), url

    def check_hub_manifest(self, repository, digest):
        query = urlencode({"service": "registry.docker.io", "scope": f"repository:{repository}:pull"})
        token = self.read(f"https://auth.docker.io/token?{query}")["token"]
        url = f"https://registry-1.docker.io/v2/{repository}/manifests/{digest}"
        request = Request(url, method="HEAD", headers={"Accept": HUB_MANIFEST_TYPES})
        request.add_unredirected_header("Authorization", f"Bearer {token}")
        with urlopen(request, timeout=12) as response:
            if response.status != 200 or response.headers.get("Docker-Content-Digest") != digest:
                raise Unverified("registry did not confirm the manifest digest")

    def debian(self, name, version):
        release = re.sub(r"~deb[0-9]+u[0-9]+$", "", version)
        if PRERELEASE.search(release) or "~" in release:
            raise Rejected("pre-release Debian version")
        base = "https://snapshot.debian.org/mr"
        url = f"{base}/binary/{name}/{quote(version, safe='')}/binfiles"
        binary = self.read(url)
        if (binary["binary"], binary["binary_version"]) != (name, version):
            raise Unverified("Debian archive returned a different binary version")
        dates = []
        for row in binary["result"]:
            if row["architecture"] not in DEBIAN_ARCHITECTURES:
                continue
            if not re.fullmatch(SHA, row["hash"]):
                raise Unverified("invalid Debian binary hash")
            records = self.read(f"{base}/file/{row['hash']}/info")["result"]
            archive_dates = [
                datetime.strptime(record["first_seen"], "%Y%m%dT%H%M%SZ").replace(tzinfo=timezone.utc)
                for record in records if record["archive_name"] in {"debian", "debian-security"}
            ]
            if not archive_dates:
                raise Unverified(f"no publication date for Debian binary {row['hash']}")
            dates.append(min(archive_dates))
        if not dates:
            raise Unverified("Debian archive has no dated binaries for this version")
        return max(dates), url

    def ubuntu(self, name, version):
        if PRERELEASE.search(version) or "~" in version:
            raise Rejected("pre-release Ubuntu version")
        # The cloud release builds on an amd64 runner from the Ubuntu Noble Ollama image.
        arch = f"{UBUNTU_ARCHIVE}/noble/amd64"
        query = urlencode({
            "ws.op": "getPublishedBinaries", "binary_name": name, "version": version,
            "exact_match": "true", "distro_arch_series": arch, "status": "Published",
        })
        url = f"{UBUNTU_ARCHIVE}/+archive/primary?{query}"
        page = self.read(url)
        rows = page["entries"]
        if not rows or page["total_size"] != len(rows):
            raise Unverified("Ubuntu archive has no complete publication records for this binary")
        dates = []
        for row in rows:
            if (row["binary_package_name"], row["binary_package_version"], row["distro_arch_series_link"],
                    row["status"]) != (name, version, arch, "Published"):
                raise Unverified("Ubuntu archive returned a different binary publication")
            dates.append(utc_date(row["date_published"]))
        return max(dates), url

    def cloudsmith(self, name, version):
        if PRERELEASE.search(version) or "~" in version:
            raise Rejected("pre-release Cloudsmith version")
        base = "https://api.cloudsmith.io/v1/packages/caddy/stable/"
        url = base + "?query=" + quote(f"name:{name} version:{version}", safe="")
        rows = [row for row in self.read(url) if (row["name"], row["version"], row["format"]) == (name, version, "deb")]
        if not rows:
            raise Unverified("Cloudsmith has no Debian package for this exact version")
        return max(utc_date(row["uploaded_at"]) for row in rows), url


def toolchain_security_allows(root):
    """Toolchain versions the chain policy admits early for a security fix (R242), with their reasons.

    The single source is chain/deps-policy.json, entries of "allow" whose module is "toolchain". A missing or
    unreadable file admits nothing, so a young Go image stays YOUNG.
    """
    try:
        policy = json.loads((root / "chain/deps-policy.json").read_text(encoding="utf-8"))
        rows = policy.get("allow", []) if isinstance(policy, dict) else []
        return {row["version"]: row["reason"] for row in rows if isinstance(row, dict) and row.get("module") == "toolchain"
                and isinstance(row.get("version"), str) and isinstance(row.get("reason"), str) and row["reason"].strip()}
    except (OSError, ValueError):
        return {}


def go_image_version(dependency):
    """The Go release a pin builds with: v1.26.12 for the toolchain go1.26.12 or for the official golang image tagged 1.26.12-trixie."""
    toolchain = re.fullmatch(r"go([0-9]+\.[0-9]+\.[0-9]+)", dependency.pin)
    if toolchain:
        return f"v{toolchain.group(1)}"
    reference = dependency.pin.partition("@")[0]
    repository, _, tag = reference.rpartition(":")
    if repository not in {"golang", "library/golang", "docker.io/library/golang"}:
        return ""
    match = re.fullmatch(r"([0-9]+\.[0-9]+\.[0-9]+)(?:-[a-z0-9.]+)?", tag)
    return f"v{match.group(1)}" if match else ""


def judge(dependency, index, now, inventory_only, security_allows=None):
    if dependency.state:
        return dependency.state, dependency.note
    if inventory_only:
        return "PINNED", "publication age not checked"
    try:
        published, url = index.date(dependency)
        if published > now:
            raise Unverified(f"future publication timestamp from {url}")
        age = now - published
        status = "YOUNG" if age < timedelta(days=MIN_AGE_DAYS) else "MATURE"
        version = go_image_version(dependency) if status == "YOUNG" else ""
        if version and version in (security_allows or {}):
            return "ALLOWED", (f"{age.days} days; security exception of chain/deps-policy.json for toolchain {version}: "
                               f"{security_allows[version]}; {published.isoformat()} {url}")
        if status == "YOUNG" and dependency.kind == "image" and dependency.pin in IMAGE_SECURITY_ALLOWS:
            return "ALLOWED", (f"{age.days} days; security exception for this exact image digest: "
                               f"{IMAGE_SECURITY_ALLOWS[dependency.pin]}; {published.isoformat()} {url}")
        return status, f"{age.days} days; {published.isoformat()} {url}"
    except Rejected as error:
        return "REJECTED", str(error)
    except (OSError, ValueError, LookupError, TypeError, AttributeError, OverflowError) as error:
        return "UNKNOWN", str(error)


def main(argv=None, *, now=None):
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--root", type=Path, default=Path(__file__).resolve().parents[2])
    parser.add_argument("--source-tree", action="store_true", help="defer required deployment inputs and the same-run cloud base")
    parser.add_argument("--release-build", action="store_true", help="check shipped fallbacks and account for images built or deferred by the release workflow")
    parser.add_argument("--inventory", action="store_true", help="list pins without querying publication indexes")
    parser.add_argument("--manifest", action="append", default=[], metavar="PATH", help="check only the selected deployment manifests, relative to --root")
    parser.add_argument("--image", action="append", default=[], metavar="NAME=REF", help="supply a deployment image to check")
    args = parser.parse_args(argv)
    if args.manifest and args.source_tree:
        parser.error("--manifest checks deployment inputs and cannot be combined with --source-tree")
    try:
        images = json.loads(os.environ.get("DENDRA_DEPS_IMAGES") or "{}", object_pairs_hook=unique_image_inputs)
    except ValueError as error:
        parser.error(f"invalid DENDRA_DEPS_IMAGES: {error}")
    if not isinstance(images, dict) or any(not valid_image_input(name, value) for name, value in images.items()):
        parser.error("DENDRA_DEPS_IMAGES requires a JSON object of image names and literal references")
    for item in args.image:
        name, equal, value = item.partition("=")
        if not equal or not valid_image_input(name, value) or name in images:
            parser.error("--image requires a unique NAME=REF without shell interpolation")
        images[name] = value
    scan = Inventory(args.root.resolve(), images, args.source_tree, args.release_build and not args.manifest,
                     check_fallbacks=args.release_build and not args.manifest)
    try:
        scan.scan(args.manifest)
    except (OSError, ValueError, subprocess.CalledProcessError) as error:
        print(f"UNKNOWN cannot enumerate dependency inputs: {error}")
        return 2
    if not scan.entries:
        print("UNKNOWN no dependency inputs found")
        return 2
    now = now or datetime.now(timezone.utc)
    print(f"Off-chain dependency report at {now.isoformat()} (minimum {MIN_AGE_DAYS} days)")
    index = Index()
    counts = Counter()
    with ThreadPoolExecutor(max_workers=8) as pool:
        entries = list(scan.entries)
        allows = toolchain_security_allows(args.root.resolve())
        results = pool.map(lambda entry: judge(entry, index, now, args.inventory, allows), entries)
        for entry, (status, detail) in zip(entries, results):
            counts[status] += 1
            identity = " ".join(part for part in (entry.kind, entry.name, entry.pin) if part)
            locations = ", ".join(sorted(set(scan.entries[entry])))
            print(f"{status:9} {identity} | {detail} | {locations}")
    print("OFFCHAIN_DEPS " + " ".join(f"{key.lower()}={counts[key]}" for key in
                                    ("MATURE", "PINNED", "UNPINNED", "FLOATING", "YOUNG", "REJECTED",
                                     "UNKNOWN", "INPUT", "DEFERRED", "GENERATED", "LOCAL", "CONTEXT", "ALLOWED")))
    if counts["UNKNOWN"] or counts["INPUT"]:
        return 2
    return int(bool(counts["UNPINNED"] or counts["FLOATING"] or counts["YOUNG"] or counts["REJECTED"]))


def valid_image_input(name, value):
    return re.fullmatch(r"[A-Za-z_][A-Za-z0-9_]*", name) and isinstance(value, str) and value and "$" not in value


def unique_image_inputs(pairs):
    result = dict(pairs)
    if len(result) != len(pairs):
        raise ValueError("duplicate image name")
    return result


if __name__ == "__main__":
    raise SystemExit(main())
