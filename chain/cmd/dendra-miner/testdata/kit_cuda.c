/* A CUDA driver double. Allocations stay live until the worker process exits. */
#include <stdint.h>
#include <stdlib.h>
#include <string.h>

int cuInit(unsigned int flags) { return flags; }
int cuDeviceGetCount(int *n) {
    *n = 1;
    return 0;
}
int cuDeviceGet(int *device, int index) {
    *device = index;
    return index;
}
int cuDeviceGetUuid(unsigned char *id, int device) {
    memset(id, 0, 16);
    id[15] = 1;
    return device;
}
int cuCtxCreate_v2(void **ctx, unsigned int flags, int device) {
    *ctx = (void *)1;
    return flags || device;
}
int cuMemGetInfo_v2(size_t *available, size_t *total) {
    *available = *total = (256 + 12) * 1024 * 1024UL;
    return 0;
}
int cuMemAlloc_v2(uintptr_t *p, size_t bytes) {
    static unsigned char shared[12 * 1024 * 1024];
    if (getenv("ALIAS")) {
        if (bytes > sizeof shared) return 1;
        *p = (uintptr_t)shared;
    } else {
        *p = (uintptr_t)malloc(bytes);
    }
    return !*p;
}
int cuMemcpyHtoD_v2(uintptr_t dst, const void *src, size_t bytes) {
    memcpy((void *)dst, src, bytes);
    return 0;
}
int cuMemcpyDtoH_v2(void *dst, uintptr_t src, size_t bytes) {
    memcpy(dst, (const void *)src, bytes);
    static int reads;
    ++reads;
    if (getenv("BAD_CELL") && reads == 1) {
        ((unsigned char *)dst)[bytes / 2] ^= 1;
    }
    return 0;
}
