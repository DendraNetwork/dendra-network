"""Private card diagnostics. The CUDA context and all allocations die with the worker."""
import ctypes as ct
import hashlib
import json
import signal
import sys
import time
import uuid

MIB = 1024 * 1024
MARGIN = 256 * MIB
CHUNK = 8 * MIB
DEADLINE = 300
INVERSE = bytes(reversed(range(256)))


def unread(reason):
    return {"state": "not_read", "reason": reason}


def exercise(card, free, margin=MARGIN, chunk=CHUNK):
    target = free - margin
    if target <= 0:
        return unread("budget")
    blocks = []
    remaining = target
    while remaining:
        size = min(chunk, remaining)
        blocks.append((card.allocate(size), size))
        remaining -= size

    def pattern(index, size, inverse):
        data = hashlib.shake_256(index.to_bytes(8, "little")).digest(size)
        return data.translate(INVERSE) if inverse else data

    written = read = 0.0
    for inverse in (False, True):
        # Keep all blocks live until both passes finish. Aliased addresses must disagree.
        for index, (ptr, size) in enumerate(blocks):
            data = pattern(index, size, inverse)
            start = time.monotonic()
            card.write(ptr, data)
            written += time.monotonic() - start
        checked = 0
        for index, (ptr, size) in enumerate(blocks):
            start = time.monotonic()
            data = card.read(ptr, size)
            read += time.monotonic() - start
            if data != pattern(index, size, inverse):
                return {"state": "failed", "bytes_tested": checked + size}
            checked += size
    return {"state": "passed", "bytes_tested": target,
            "write_mb_s": int(2 * target / 1e6 / written), "read_mb_s": int(2 * target / 1e6 / read)}


class Unmeasured(Exception):
    pass


class Cuda:
    def __init__(self, library, expected):
        self.lib = ct.CDLL(library)
        self.call("cuInit", 0)
        count = ct.c_int()
        self.call("cuDeviceGetCount", ct.byref(count))
        if count.value != 1:
            raise Unmeasured("wrong_card")
        device = ct.c_int()
        self.call("cuDeviceGet", ct.byref(device), 0)
        ident = (ct.c_ubyte * 16)()
        self.call("cuDeviceGetUuid", ct.byref(ident), device)
        if "GPU-" + str(uuid.UUID(bytes=bytes(ident))) != expected:
            raise Unmeasured("wrong_card")
        context = ct.c_void_p()
        self.call("cuCtxCreate_v2", ct.byref(context), 0, device)
        free, total = ct.c_size_t(), ct.c_size_t()
        self.call("cuMemGetInfo_v2", ct.byref(free), ct.byref(total))
        if not 0 < free.value <= total.value:
            raise Unmeasured("budget")
        self.free = free.value

    def call(self, name, *args):
        if getattr(self.lib, name)(*args) != 0:
            raise Unmeasured("alloc_refused" if name == "cuMemAlloc_v2" else "no_cuda")

    def allocate(self, size):
        ptr = ct.c_uint64()
        self.call("cuMemAlloc_v2", ct.byref(ptr), ct.c_size_t(size))
        return ptr

    def write(self, ptr, data):
        self.call("cuMemcpyHtoD_v2", ptr, ct.c_char_p(data), ct.c_size_t(len(data)))

    def read(self, ptr, size):
        data = ct.create_string_buffer(size)
        self.call("cuMemcpyDtoH_v2", data, ptr, ct.c_size_t(size))
        return data.raw


def worker(expected, library="libcuda.so.1"):
    try:
        card = Cuda(library, expected)
        return exercise(card, card.free)
    except Unmeasured as error:
        return unread(str(error))
    except (OSError, AttributeError):
        return unread("no_cuda")
    except MemoryError:
        return unread("budget")


if __name__ == "__main__":
    # SIGALRM also bounds a worker whose driver call never returns to Python.
    signal.signal(signal.SIGALRM, signal.SIG_DFL)
    signal.alarm(DEADLINE)
    print(json.dumps(worker(sys.argv[1])))
