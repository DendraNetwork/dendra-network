"""Publish the last measured decode for the single-engine pod observer."""

import json
import os
import tempfile
import time


def note_decode(model, tokens, nanos, path="/tmp/dendra-pod-decode.json"):
    if not isinstance(model, str) or not 0 < len(model) <= 120:
        return
    if type(tokens) is not int or not 0 < tokens <= 2**31:
        return
    if type(nanos) is not int or not 0 < nanos <= 86400 * 10**9:
        return
    tmp = None
    try:
        # A pod has one inference worker. A process restart starts a new sample.
        with tempfile.NamedTemporaryFile(mode="w", dir=os.path.dirname(path), delete=False) as out:
            tmp = out.name
            json.dump({model: {"Tokens": tokens, "Nanos": nanos, "At": int(time.time())}}, out)
        os.replace(tmp, path)
    except OSError:
        if tmp is not None:
            try:
                os.unlink(tmp)
            except OSError:
                pass
