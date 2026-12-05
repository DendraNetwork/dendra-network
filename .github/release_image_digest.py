#!/usr/bin/env python3
"""Read a pushed tag from the registry and verify it against the tested image ID."""
import json
import re
import subprocess
import sys


DIGEST = re.compile(r"sha256:[0-9a-f]{64}")


def inspect(*args):
    result = subprocess.run(["docker", "buildx", "imagetools", "inspect", *args],
                            check=True, stdout=subprocess.PIPE, timeout=120)
    data = json.loads(result.stdout)
    if not isinstance(data, dict):
        raise ValueError("unreadable registry response (?)")
    return data


def verified_ref(tag, image_id):
    repository, sep, version = tag.rpartition(":")
    if not sep or not version or not re.fullmatch(r"ghcr\.io/[\w.-]+/[\w.-]+", repository):
        raise ValueError("unreadable release tag (?)")
    if not DIGEST.fullmatch(image_id):
        raise ValueError("unreadable tested image ID (?)")
    descriptor = inspect(tag, "--format", "{{json .Manifest}}")
    digest = descriptor.get("digest")
    if not isinstance(digest, str) or not DIGEST.fullmatch(digest):
        raise ValueError("unreadable registry manifest digest (?)")
    ref = f"{repository}@{digest}"
    # The containerd store uses the manifest or index digest as the image ID.
    if digest == image_id:
        return ref
    # The classic store uses the image configuration digest as the image ID.
    manifest = inspect("--raw", ref)
    config = manifest.get("config")
    if manifest.get("schemaVersion") != 2 or not isinstance(manifest.get("layers"), list) or "manifests" in manifest:
        raise ValueError("unreadable single-platform image manifest (?)")
    if not isinstance(config, dict) or config.get("digest") != image_id:
        raise ValueError("the registry tag does not identify the tested image configuration")
    return ref


if __name__ == "__main__":
    try:
        print(verified_ref(*sys.argv[1:]))
    except (OSError, ValueError, TypeError, subprocess.SubprocessError) as error:
        sys.exit(f"image digest readback failed: {error}")
