#!/usr/bin/env python3
"""The description each published image carries, in one table.

GitHub fills the package page of an image (description, source repository, licence) from OCI metadata, and reads it
from two places, never from the image name:

  * for a single image, the labels of its configuration;
  * for an image index, which is what every image published here is (the platform image and its attestation, or the
    two platforms of the node image), the annotations of the index itself. A label does not reach the page then.

So each image gets both, with the same six keys. The release workflow calls this file, so the table is read in one
place and the workflow carries no copy of a sentence:

  image_annotations.py build-args <name> <version> <commit> <ref>   the arguments of `docker build` (labels, and the
                                                            `--output` that puts the annotations on the index)
  image_annotations.py create-args <name> <version> <commit>      the `--annotation` arguments of
                                                            `docker buildx imagetools create` (the node image)
  image_annotations.py check <name> <version> <commit>            reads the raw index of a pushed reference on stdin and
                                                            refuses it unless it carries exactly these annotations
  image_annotations.py check-labels <name> <version> <commit>     reads the JSON of the labels of a built image on stdin
                                                            (`docker image inspect --format '{{json .Config.Labels}}'`)
                                                            and refuses it unless it carries the six labels

A caller reads the arguments from a variable (`out="$(image_annotations.py build-args ...)"`, then `mapfile -t`), never
from `mapfile < <(...)`: a process substitution hides the exit status of the script, and a refusal would pass.
Each argument is one line on stdout (read with `mapfile -t`). The source repository comes from the runner's own
GITHUB_SERVER_URL and GITHUB_REPOSITORY: a missing or odd value is a refusal, never a guess.
"""
import json
import os
import re
import sys

LICENSE = "Apache-2.0"
HOST_NOTE = "Published so that anyone can check what the network's host runs; you do not need it to mine."

# name -> (title, description). Descriptions are plain text, at most 512 characters (GitHub's limit), with no quote
# or line break: they are passed on a command line and inside a comma-separated option.
IMAGES = {
    "dendra-miner-go": (
        "Dendra miner",
        "The Dendra miner. The kit's installer picks this image by digest, so a miner never pulls it by hand.",
    ),
    "dendra-node": (
        "Dendra node",
        "A full node of the Dendra chain, for linux/amd64 and linux/arm64. The kit's installer picks this image by "
        "digest.",
    ),
    "dendra-miner-cloud": (
        "Dendra cloud miner",
        "The Dendra miner and its model server in one container, for a rented GPU pod.",
    ),
    "dendra-gateway": (
        "Dendra gateway",
        "Project server: the public API of Dendra, which takes requests. " + HOST_NOTE,
    ),
    "dendra-relay": (
        "Dendra relay",
        "Project server: carries the encrypted messages between the Dendra gateway and the miners, without reading "
        "them. " + HOST_NOTE,
    ),
    "dendra-rpc-gate": (
        "Dendra RPC gate",
        "Project server: filters the public access to the Dendra chain's node. " + HOST_NOTE,
    ),
    "dendra-accounts": (
        "Dendra accounts",
        "Project server: opens the on-chain account of a new machine, so it can sign its first transaction. " + HOST_NOTE,
    ),
}

VERSION_RE = re.compile(r"v[0-9]+[.][0-9]+[.][0-9]+")
COMMIT_RE = re.compile(r"[0-9a-f]{40}")
SERVER_RE = re.compile(r"https://github[.]com")
REPO_RE = re.compile(r"[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+")
PREFIX = "org.opencontainers.image."


def source(env):
    server, repo = env.get("GITHUB_SERVER_URL", ""), env.get("GITHUB_REPOSITORY", "")
    if not SERVER_RE.fullmatch(server) or not REPO_RE.fullmatch(repo):
        raise ValueError("GITHUB_SERVER_URL=%r GITHUB_REPOSITORY=%r: the source repository is unreadable" % (server, repo))
    return "%s/%s" % (server, repo)


def annotations(name, version, commit, env=os.environ):
    """The six annotations of one image, in the order they are written."""
    if name not in IMAGES:
        raise ValueError("no description for the image %r" % name)
    if not VERSION_RE.fullmatch(version):
        raise ValueError("unreadable release tag %r" % version)
    if not COMMIT_RE.fullmatch(commit):
        raise ValueError("unreadable commit %r" % commit)
    title, description = IMAGES[name]
    if len(description) > 512 or any(c in description + title for c in '"\n\r'):
        raise ValueError("the description of %s breaks GitHub's limit or carries a quote or a line break" % name)
    return {
        PREFIX + "title": title,
        PREFIX + "description": description,
        PREFIX + "source": source(env),
        PREFIX + "version": version,
        PREFIX + "revision": commit,
        PREFIX + "licenses": LICENSE,
    }


def build_args(name, version, commit, ref, env=os.environ):
    ann = annotations(name, version, commit, env)
    if not re.fullmatch(r"[A-Za-z0-9._/-]+:[A-Za-z0-9._-]+", ref):
        raise ValueError("unreadable image reference %r" % ref)
    args = ["--label=%s=%s" % kv for kv in ann.items()]
    # The --output value is comma separated: each annotation is one quoted field, so a comma in a sentence is safe.
    fields = ["type=image", "name=" + ref] + ['"annotation-index.%s=%s"' % kv for kv in ann.items()]
    return args + ["--output", ",".join(fields)]


def create_args(name, version, commit, env=os.environ):
    args = []
    for kv in annotations(name, version, commit, env).items():
        args += ["--annotation", "index:%s=%s" % kv]
    return args


def check_index(raw, name, version, commit, env=os.environ):
    """Refuse an index whose annotations are not exactly the expected six; return nothing."""
    if not isinstance(raw, dict):
        raise ValueError("the pushed reference is not an index document")
    want = annotations(name, version, commit, env)
    got = raw.get("annotations")
    if not isinstance(got, dict):
        raise ValueError("the pushed index carries no annotations: GitHub would show no description for %s" % name)
    wrong = sorted(k for k in want if got.get(k) != want[k])
    if wrong:
        raise ValueError("the pushed index of %s differs from the table on: %s" % (name, ", ".join(wrong)))


def check_labels(raw, name, version, commit, env=os.environ):
    """Refuse a built image whose labels (the JSON of .Config.Labels, `null` when it has none) do not carry the six
    values of the table; labels of the base image beyond the six are not judged. Return nothing."""
    if not isinstance(raw, dict):
        raise ValueError("the built image carries no labels: its package page would show no description for %s" % name)
    want = annotations(name, version, commit, env)
    wrong = sorted(k for k in want if raw.get(k) != want[k])
    if wrong:
        raise ValueError("the labels of the built %s differ from the table on: %s" % (name, ", ".join(wrong)))


def main(argv):
    try:
        if len(argv) == 6 and argv[1] == "build-args":
            out = build_args(*argv[2:6])
        elif len(argv) == 5 and argv[1] == "create-args":
            out = create_args(*argv[2:5])
        elif len(argv) == 5 and argv[1] == "check":
            check_index(json.load(sys.stdin), *argv[2:5])
            out = []
        elif len(argv) == 5 and argv[1] == "check-labels":
            check_labels(json.load(sys.stdin), *argv[2:5])
            out = []
        else:
            raise ValueError("usage: image_annotations.py build-args <name> <version> <commit> <ref> | create-args <name> <version> <commit> | check <name> <version> <commit> | check-labels <name> <version> <commit>")
    except (ValueError, json.JSONDecodeError) as error:
        sys.exit("image annotations: %s" % error)
    for line in out:
        print(line)


if __name__ == "__main__":
    main(sys.argv)
