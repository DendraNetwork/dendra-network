"""Find the checkout for tests that read files outside the services tree."""

import os
from pathlib import Path


def repo_root():
    named = os.environ.get("DENDRA_REPO")
    if named:
        return Path(named)
    for parent in Path(__file__).resolve().parents:
        if (parent / "chain" / "go.mod").is_file():
            return parent
    raise FileNotFoundError("Set DENDRA_REPO to the checkout that contains the chain module")
