#ifndef DEKO_CAPTURE_DARWIN_H
#define DEKO_CAPTURE_DARWIN_H

#include <stddef.h>
#include <stdint.h>

typedef struct deko_mac_ctx deko_mac_ctx;

deko_mac_ctx *deko_mac_start(
    uintptr_t go_handle,
    int width,
    int height,
    int fps,
    int bitrate_kbps,
    int test_src,
    uint32_t initial_rtp_ts,
    int *out_hw,
    char *err_buf,
    size_t err_len
);

void deko_mac_force_keyframe(deko_mac_ctx *ctx);
void deko_mac_set_bitrate(deko_mac_ctx *ctx, int bitrate_kbps);
void deko_mac_stop(deko_mac_ctx *ctx);

extern void dekoDarwinOnFrame(
    uintptr_t handle,
    uint8_t *data,
    int length,
    int is_key,
    uint32_t pts90k
);

#endif
