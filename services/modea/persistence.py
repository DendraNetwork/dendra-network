"""Finish an atomic file replacement on systems that support directory sync."""
import os
from pathlib import Path


def sync_parent(path):
    """Sync the renamed directory entry on Unix; Windows supports process-crash recovery only here."""
    if os.name == 'nt':
        return
    fd = os.open(str(Path(path).parent), os.O_RDONLY | os.O_DIRECTORY)
    try:
        os.fsync(fd)
    finally:
        os.close(fd)
