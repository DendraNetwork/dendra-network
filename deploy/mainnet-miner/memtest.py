"""Private card diagnostics. The CUDA context and all allocations die with the worker."""
import ctypes as ct
import hashlib
import json
import math
import signal
import sys
import time
import uuid

MIB = 1024 * 1024
MARGIN = 256 * MIB
CHUNK = 8 * MIB
DEADLINE = 3600
MAX_BYTES = 256 << 30
INVERSE = bytes(reversed(range(256)))


def unread(reason):
    return {"state": "not_read", "reason": reason}


def deadline(target, sample, elapsed):
    # Two round trips, twice the measured cost, and room for driver overhead.
    return min(DEADLINE, 30 + math.ceil(4 * target * elapsed / sample))


def exercise(card, free, margin=MARGIN, chunk=CHUNK, alarm=None):
    target = free - margin
    if not 0 < target <= MAX_BYTES or target > 65536 * chunk:
        return unread("budget")
    blocks = []
    remaining = target
    started = time.monotonic()
    # Slide the window by a byte per block. Stamp every cache line so even an
    # overlap at a multiple of the page size cannot reproduce another block.
    seed = bytearray(hashlib.shake_256(b"dendra-card").digest(min(chunk, target) + target // chunk))

    def pattern(index, size, inverse):
        data = seed[index:index + size]
        for offset, tag in enumerate((index ^ (65535 if inverse else 0)).to_bytes(2, "little")):
            data[offset::64] = bytes([tag]) * ((size + 63 - offset) // 64)
        return data

    while remaining:
        size = min(chunk, remaining)
        blocks.append((card.allocate(size), size))
        remaining -= size
        if alarm and len(blocks) == min(2, math.ceil(target / chunk)):
            start = time.monotonic()
            for index, (ptr, length) in enumerate(blocks):
                card.write(ptr, pattern(index, length, False))
                if card.read(ptr, length) != pattern(index, length, False):
                    return {"state": "failed", "bytes_tested": min(target, (index + 1) * chunk)}
            now = time.monotonic()
            budget = deadline(target, target - remaining, now - start)
            alarm(max(1, budget - math.ceil(now - started)))

    written = read = 0.0
    for inverse in (False, True):
        if inverse:
            seed = seed.translate(INVERSE)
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
    if min(read, written) <= 0:
        return unread("budget")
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
        self.call("cuMemcpyHtoD_v2", ptr, (ct.c_char * len(data)).from_buffer(data), ct.c_size_t(len(data)))

    def read(self, ptr, size):
        data = ct.create_string_buffer(size)
        self.call("cuMemcpyDtoH_v2", data, ptr, ct.c_size_t(size))
        return data.raw


def worker(expected, library="libcuda.so.1", alarm=None, serving=False):
    try:
        card = Cuda(library, expected)
        margin = 1024 * MIB if serving else MARGIN
        if serving and card.free < margin + CHUNK:
            return unread("budget")
        return exercise(card, card.free, margin=margin, alarm=alarm)
    except Unmeasured as error:
        return unread(str(error))
    except (OSError, AttributeError):
        return unread("no_cuda")
    except MemoryError:
        return unread("budget")


if __name__ == "__main__":
    # SIGALRM also bounds a worker whose driver call never returns to Python.
    signal.signal(signal.SIGALRM, signal.SIG_DFL)
    signal.alarm(60)
    print(json.dumps(worker(sys.argv[1], alarm=signal.alarm, serving="--serving" in sys.argv[2:])))
