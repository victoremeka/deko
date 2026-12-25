//go:build darwin && cgo

#import <AVFoundation/AVFoundation.h>
#import <CoreGraphics/CoreGraphics.h>
#import <CoreMedia/CoreMedia.h>
#import <CoreVideo/CoreVideo.h>
#import <Foundation/Foundation.h>
#import <VideoToolbox/VideoToolbox.h>

#include <pthread.h>
#include <stdatomic.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

#include "capture_darwin.h"

struct deko_mac_ctx {
    uintptr_t go_handle;
    int width;
    int height;
    int fps;
    int test_src;

    VTCompressionSessionRef vt_session;
    CVPixelBufferPoolRef test_pool;

    // Retained Objective-C / GCD handles via CFBridgingRetain.
    void *av_session;
    void *av_output;
    void *av_delegate;
    void *capture_queue;
    void *test_timer;

    uint64_t frame_index;
    uint32_t initial_rtp_ts;
    int has_base_pts;
    int64_t base_pts90;
    uint32_t last_rtp_ts;
    uint32_t encode_err_count;

    _Atomic int force_kf;
    _Atomic int pending_kbps;
    _Atomic int stopping;

    pthread_mutex_t out_mu;
    uint8_t *annexb_buf;
    size_t annexb_cap;
    uint8_t *block_tmp;
    size_t block_tmp_cap;
};

static void set_err(char *buf, size_t len, const char *msg) {
    if (buf != NULL && len > 0) {
        snprintf(buf, len, "%s", msg);
    }
}

static int ensure_buf(uint8_t **buf, size_t *cap, size_t need) {
    if (need <= *cap) {
        return 1;
    }
    size_t next = (*cap == 0) ? 65536 : *cap;
    while (next < need) {
        if (next > (SIZE_MAX / 2)) {
            next = need;
            break;
        }
        next *= 2;
    }
    uint8_t *grown = (uint8_t *)realloc(*buf, next);
    if (!grown) {
        return 0;
    }
    *buf = grown;
    *cap = next;
    return 1;
}

static int append_nal_annexb(struct deko_mac_ctx *ctx, size_t *out_len, const uint8_t *nal, size_t nal_len) {
    static const uint8_t start_code[4] = {0x00, 0x00, 0x00, 0x01};
    if (nal_len == 0 || nal_len > (SIZE_MAX - 4 - *out_len)) {
        return 0;
    }
    size_t need = *out_len + 4 + nal_len;
    if (!ensure_buf(&ctx->annexb_buf, &ctx->annexb_cap, need)) {
        return 0;
    }
    memcpy(ctx->annexb_buf + *out_len, start_code, 4);
    memcpy(ctx->annexb_buf + *out_len + 4, nal, nal_len);
    *out_len += 4 + nal_len;
    return 1;
}

static void apply_bitrate(VTCompressionSessionRef session, int bitrate_kbps) {
    if (!session || bitrate_kbps <= 0) {
        return;
    }
    int64_t bps = (int64_t)bitrate_kbps * 1000;
    CFNumberRef bps_num = CFNumberCreate(kCFAllocatorDefault, kCFNumberSInt64Type, &bps);
    if (bps_num) {
        VTSessionSetProperty(session, kVTCompressionPropertyKey_AverageBitRate, bps_num);
        CFRelease(bps_num);
    }

    // Allow 1.5x 1-second burst headroom so IDRs do not starve subsequent P-frames.
    int64_t bytes_per_sec = (bps / 8) * 3 / 2;
    double one_sec = 1.0;
    CFNumberRef limit_bytes = CFNumberCreate(kCFAllocatorDefault, kCFNumberSInt64Type, &bytes_per_sec);
    CFNumberRef limit_dur = CFNumberCreate(kCFAllocatorDefault, kCFNumberDoubleType, &one_sec);
    if (limit_bytes && limit_dur) {
        const void *vals[2] = {limit_bytes, limit_dur};
        CFArrayRef limits = CFArrayCreate(kCFAllocatorDefault, vals, 2, &kCFTypeArrayCallBacks);
        if (limits) {
            VTSessionSetProperty(session, kVTCompressionPropertyKey_DataRateLimits, limits);
            CFRelease(limits);
        }
    }
    if (limit_bytes) CFRelease(limit_bytes);
    if (limit_dur) CFRelease(limit_dur);
}

static uint32_t next_rtp_timestamp_locked(struct deko_mac_ctx *ctx, CMTime pts) {
    uint32_t step = (uint32_t)(90000 / (ctx->fps > 0 ? ctx->fps : 60));
    if (step == 0) step = 1500;

    if (CMTIME_IS_NUMERIC(pts)) {
        CMTime pts90 = CMTimeConvertScale(pts, 90000, kCMTimeRoundingMethod_Default);
        if (CMTIME_IS_NUMERIC(pts90)) {
            if (!ctx->has_base_pts) {
                ctx->base_pts90 = pts90.value;
                ctx->has_base_pts = 1;
                ctx->last_rtp_ts = ctx->initial_rtp_ts;
                return ctx->last_rtp_ts;
            }
            int64_t delta = pts90.value - ctx->base_pts90;
            if (delta >= 0) {
                uint32_t ts = ctx->initial_rtp_ts + (uint32_t)((uint64_t)delta & 0xFFFFFFFFu);
                if ((int32_t)(ts - ctx->last_rtp_ts) > 0) {
                    ctx->last_rtp_ts = ts;
                    return ts;
                }
            }
        }
    }

    if (!ctx->has_base_pts) {
        ctx->has_base_pts = 1;
        ctx->last_rtp_ts = ctx->initial_rtp_ts;
        return ctx->last_rtp_ts;
    }
    ctx->last_rtp_ts += step;
    return ctx->last_rtp_ts;
}

static void vt_output_callback(
    void *output_callback_ref_con,
    void *source_frame_ref_con,
    OSStatus status,
    VTEncodeInfoFlags info_flags,
    CMSampleBufferRef sample_buffer
) {
    (void)source_frame_ref_con;
    (void)info_flags;

    struct deko_mac_ctx *ctx = (struct deko_mac_ctx *)output_callback_ref_con;
    if (!ctx || atomic_load_explicit(&ctx->stopping, memory_order_acquire)) {
        return;
    }
    if (status != noErr || !sample_buffer || !CMSampleBufferDataIsReady(sample_buffer)) {
        return;
    }

    int is_key = 1;
    CFArrayRef attachments = CMSampleBufferGetSampleAttachmentsArray(sample_buffer, false);
    if (attachments && CFArrayGetCount(attachments) > 0) {
        CFDictionaryRef dict = (CFDictionaryRef)CFArrayGetValueAtIndex(attachments, 0);
        if (dict) {
            CFBooleanRef not_sync = (CFBooleanRef)CFDictionaryGetValue(dict, kCMSampleAttachmentKey_NotSync);
            if (not_sync == kCFBooleanTrue) {
                is_key = 0;
            }
        }
    }

    CMFormatDescriptionRef fmt = CMSampleBufferGetFormatDescription(sample_buffer);
    CMBlockBufferRef block = CMSampleBufferGetDataBuffer(sample_buffer);
    if (!fmt || !block) {
        return;
    }

    int nal_header_len = 4;
    size_t ps_count = 0;
    if (CMVideoFormatDescriptionGetH264ParameterSetAtIndex(fmt, 0, NULL, NULL, &ps_count, &nal_header_len) != noErr) {
        nal_header_len = 4;
        ps_count = 0;
    }
    if (nal_header_len != 1 && nal_header_len != 2 && nal_header_len != 4) {
        return;
    }

    pthread_mutex_lock(&ctx->out_mu);
    size_t out_len = 0;

    if (is_key && ps_count > 0) {
        for (size_t i = 0; i < ps_count; i++) {
            const uint8_t *ps_ptr = NULL;
            size_t ps_len = 0;
            if (CMVideoFormatDescriptionGetH264ParameterSetAtIndex(fmt, i, &ps_ptr, &ps_len, NULL, NULL) == noErr) {
                if (!append_nal_annexb(ctx, &out_len, ps_ptr, ps_len)) {
                    pthread_mutex_unlock(&ctx->out_mu);
                    return;
                }
            }
        }
    }

    size_t total_len = 0;
    size_t len_at_offset = 0;
    char *raw_ptr = NULL;
    const uint8_t *src = NULL;
    OSStatus blk_err = CMBlockBufferGetDataPointer(block, 0, &len_at_offset, &total_len, &raw_ptr);
    if (blk_err != noErr || total_len == 0) {
        pthread_mutex_unlock(&ctx->out_mu);
        return;
    }

    if (len_at_offset >= total_len && raw_ptr != NULL) {
        src = (const uint8_t *)raw_ptr;
    } else {
        if (!ensure_buf(&ctx->block_tmp, &ctx->block_tmp_cap, total_len)) {
            pthread_mutex_unlock(&ctx->out_mu);
            return;
        }
        if (CMBlockBufferCopyDataBytes(block, 0, total_len, ctx->block_tmp) != kCMBlockBufferNoErr) {
            pthread_mutex_unlock(&ctx->out_mu);
            return;
        }
        src = ctx->block_tmp;
    }

    size_t offset = 0;
    int parsed_nals = 0;
    while (total_len - offset >= (size_t)nal_header_len) {
        uint32_t nal_len = 0;
        for (int b = 0; b < nal_header_len; b++) {
            nal_len = (nal_len << 8) | src[offset + b];
        }
        offset += (size_t)nal_header_len;
        if (nal_len == 0 || nal_len > total_len - offset) {
            pthread_mutex_unlock(&ctx->out_mu);
            return;
        }
        if (!append_nal_annexb(ctx, &out_len, src + offset, nal_len)) {
            pthread_mutex_unlock(&ctx->out_mu);
            return;
        }
        offset += nal_len;
        parsed_nals++;
    }

    if (parsed_nals > 0 && out_len > 0 && out_len <= (size_t)INT32_MAX &&
        !atomic_load_explicit(&ctx->stopping, memory_order_acquire)) {
        CMTime pts = CMSampleBufferGetPresentationTimeStamp(sample_buffer);
        uint32_t rtp_ts = next_rtp_timestamp_locked(ctx, pts);
        dekoDarwinOnFrame(ctx->go_handle, ctx->annexb_buf, (int)out_len, is_key, rtp_ts);
    }

    pthread_mutex_unlock(&ctx->out_mu);
}

static void encode_pixel_buffer(struct deko_mac_ctx *ctx, CVPixelBufferRef pb, CMTime pts, CMTime dur) {
    if (!ctx || !ctx->vt_session || !pb || atomic_load_explicit(&ctx->stopping, memory_order_acquire)) {
        return;
    }

    int new_kbps = atomic_exchange_explicit(&ctx->pending_kbps, 0, memory_order_acq_rel);
    if (new_kbps > 0) {
        apply_bitrate(ctx->vt_session, new_kbps);
    }

    int want_kf = atomic_exchange_explicit(&ctx->force_kf, 0, memory_order_acq_rel);
    CFDictionaryRef frame_props = NULL;
    if (want_kf) {
        const void *keys[1] = {kVTEncodeFrameOptionKey_ForceKeyFrame};
        const void *vals[1] = {kCFBooleanTrue};
        frame_props = CFDictionaryCreate(
            kCFAllocatorDefault, keys, vals, 1,
            &kCFTypeDictionaryKeyCallBacks, &kCFTypeDictionaryValueCallBacks
        );
    }

    OSStatus st = VTCompressionSessionEncodeFrame(ctx->vt_session, pb, pts, dur, frame_props, NULL, NULL);
    if (frame_props) {
        CFRelease(frame_props);
    }
    if (st != noErr) {
        if (want_kf) {
            atomic_store_explicit(&ctx->force_kf, 1, memory_order_release);
        }
        ctx->encode_err_count++;
        if (ctx->encode_err_count == 1 || ctx->encode_err_count % 60 == 0) {
            fprintf(stderr, "[enc] VTCompressionSessionEncodeFrame error (status=%d, count=%u)\n", (int)st, ctx->encode_err_count);
        }
    }
}

@interface DekoCaptureDelegate : NSObject <AVCaptureVideoDataOutputSampleBufferDelegate>
@property (nonatomic, assign) struct deko_mac_ctx *ctx;
@end

@implementation DekoCaptureDelegate
- (void)captureOutput:(AVCaptureOutput *)output
didOutputSampleBuffer:(CMSampleBufferRef)sampleBuffer
       fromConnection:(AVCaptureConnection *)connection {
    (void)output;
    (void)connection;
    struct deko_mac_ctx *ctx = self.ctx;
    if (!ctx || atomic_load_explicit(&ctx->stopping, memory_order_acquire)) {
        return;
    }
    CVImageBufferRef img = CMSampleBufferGetImageBuffer(sampleBuffer);
    if (!img) {
        return;
    }
    CMTime pts = CMSampleBufferGetPresentationTimeStamp(sampleBuffer);
    CMTime dur = CMTimeMake(1, ctx->fps);
    encode_pixel_buffer(ctx, (CVPixelBufferRef)img, pts, dur);
}
@end

static void render_test_frame(struct deko_mac_ctx *ctx) {
    if (!ctx || !ctx->test_pool || atomic_load_explicit(&ctx->stopping, memory_order_acquire)) {
        return;
    }
    CVPixelBufferRef pb = NULL;
    if (CVPixelBufferPoolCreatePixelBuffer(kCFAllocatorDefault, ctx->test_pool, &pb) != kCVReturnSuccess || !pb) {
        return;
    }
    if (CVPixelBufferLockBaseAddress(pb, 0) == kCVReturnSuccess) {
        uint8_t *y_plane = (uint8_t *)CVPixelBufferGetBaseAddressOfPlane(pb, 0);
        size_t y_stride = CVPixelBufferGetBytesPerRowOfPlane(pb, 0);
        size_t y_height = CVPixelBufferGetHeightOfPlane(pb, 0);
        size_t y_width = CVPixelBufferGetWidthOfPlane(pb, 0);

        uint8_t *uv_plane = (uint8_t *)CVPixelBufferGetBaseAddressOfPlane(pb, 1);
        size_t uv_stride = CVPixelBufferGetBytesPerRowOfPlane(pb, 1);
        size_t uv_height = CVPixelBufferGetHeightOfPlane(pb, 1);

        if (y_plane && uv_plane && y_width > 0 && y_height > 0 && y_stride >= y_width) {
            size_t bar_w = y_width / 12;
            if (bar_w < 16) bar_w = 16;
            if (bar_w > y_width) bar_w = y_width;
            size_t span = (y_width > bar_w) ? (y_width - bar_w) : 1;
            size_t bar_x = (size_t)((ctx->frame_index * 16) % span);

            for (size_t y = 0; y < y_height; y++) {
                uint8_t *row = y_plane + y * y_stride;
                memset(row, 28, y_width);
                memset(row + bar_x, 235, bar_w);
            }
            for (size_t y = 0; y < uv_height; y++) {
                memset(uv_plane + y * uv_stride, 128, uv_stride);
            }
        }
        CVPixelBufferUnlockBaseAddress(pb, 0);
    }

    CMTime pts = CMTimeMake((int64_t)ctx->frame_index, ctx->fps);
    CMTime dur = CMTimeMake(1, ctx->fps);
    ctx->frame_index++;
    encode_pixel_buffer(ctx, pb, pts, dur);
    CVPixelBufferRelease(pb);
}

static int init_vt_session(struct deko_mac_ctx *ctx, int bitrate_kbps, int *out_hw, char *err_buf, size_t err_len) {
    const void *spec_keys[1] = {kVTVideoEncoderSpecification_EnableHardwareAcceleratedVideoEncoder};
    const void *spec_vals[1] = {kCFBooleanTrue};
    CFDictionaryRef enc_spec = CFDictionaryCreate(
        kCFAllocatorDefault, spec_keys, spec_vals, 1,
        &kCFTypeDictionaryKeyCallBacks, &kCFTypeDictionaryValueCallBacks
    );

    OSStatus st = VTCompressionSessionCreate(
        kCFAllocatorDefault,
        ctx->width,
        ctx->height,
        kCMVideoCodecType_H264,
        enc_spec,
        NULL,
        NULL,
        vt_output_callback,
        ctx,
        &ctx->vt_session
    );
    if (enc_spec) CFRelease(enc_spec);
    if (st != noErr || !ctx->vt_session) {
        snprintf(err_buf, err_len, "VTCompressionSessionCreate failed (status=%d)", (int)st);
        return 0;
    }

    VTSessionSetProperty(ctx->vt_session, kVTCompressionPropertyKey_RealTime, kCFBooleanTrue);
    VTSessionSetProperty(ctx->vt_session, kVTCompressionPropertyKey_AllowFrameReordering, kCFBooleanFalse);
    VTSessionSetProperty(ctx->vt_session, kVTCompressionPropertyKey_ProfileLevel, kVTProfileLevel_H264_ConstrainedBaseline_AutoLevel);

    int max_delay = 0;
    CFNumberRef delay_num = CFNumberCreate(kCFAllocatorDefault, kCFNumberIntType, &max_delay);
    if (delay_num) {
        VTSessionSetProperty(ctx->vt_session, kVTCompressionPropertyKey_MaxFrameDelayCount, delay_num);
        CFRelease(delay_num);
    }

    int key_int = ctx->fps * 10;
    if (key_int < 300) key_int = 300;
    if (key_int > 1024) key_int = 1024;
    CFNumberRef kf_num = CFNumberCreate(kCFAllocatorDefault, kCFNumberIntType, &key_int);
    if (kf_num) {
        VTSessionSetProperty(ctx->vt_session, kVTCompressionPropertyKey_MaxKeyFrameInterval, kf_num);
        CFRelease(kf_num);
    }

    double kf_dur = 10.0;
    CFNumberRef kf_dur_num = CFNumberCreate(kCFAllocatorDefault, kCFNumberDoubleType, &kf_dur);
    if (kf_dur_num) {
        VTSessionSetProperty(ctx->vt_session, kVTCompressionPropertyKey_MaxKeyFrameIntervalDuration, kf_dur_num);
        CFRelease(kf_dur_num);
    }

    CFNumberRef fps_num = CFNumberCreate(kCFAllocatorDefault, kCFNumberIntType, &ctx->fps);
    if (fps_num) {
        VTSessionSetProperty(ctx->vt_session, kVTCompressionPropertyKey_ExpectedFrameRate, fps_num);
        CFRelease(fps_num);
    }

    const void *pt_keys[1] = {kVTPixelTransferPropertyKey_ScalingMode};
    const void *pt_vals[1] = {kVTScalingMode_Letterbox};
    CFDictionaryRef pt_props = CFDictionaryCreate(
        kCFAllocatorDefault, pt_keys, pt_vals, 1,
        &kCFTypeDictionaryKeyCallBacks, &kCFTypeDictionaryValueCallBacks
    );
    if (pt_props) {
        VTSessionSetProperty(ctx->vt_session, kVTCompressionPropertyKey_PixelTransferProperties, pt_props);
        CFRelease(pt_props);
    }

    apply_bitrate(ctx->vt_session, bitrate_kbps);

    st = VTCompressionSessionPrepareToEncodeFrames(ctx->vt_session);
    if (st != noErr) {
        snprintf(err_buf, err_len, "VTCompressionSessionPrepareToEncodeFrames failed (status=%d)", (int)st);
        return 0;
    }

    if (out_hw) {
        CFTypeRef using_hw = NULL;
        *out_hw = 0;
        if (VTSessionCopyProperty(
                ctx->vt_session,
                kVTCompressionPropertyKey_UsingHardwareAcceleratedVideoEncoder,
                kCFAllocatorDefault,
                &using_hw
            ) == noErr && using_hw) {
            if (CFGetTypeID(using_hw) == CFBooleanGetTypeID()) {
                *out_hw = CFBooleanGetValue((CFBooleanRef)using_hw) ? 1 : 0;
            }
            CFRelease(using_hw);
        }
    }
    return 1;
}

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
) {
    @autoreleasepool {
        struct deko_mac_ctx *ctx = (struct deko_mac_ctx *)calloc(1, sizeof(struct deko_mac_ctx));
        if (!ctx) {
            set_err(err_buf, err_len, "out of memory");
            return NULL;
        }
        ctx->go_handle = go_handle;
        ctx->width = width;
        ctx->height = height;
        ctx->fps = fps > 0 ? fps : 60;
        ctx->test_src = test_src;
        ctx->initial_rtp_ts = initial_rtp_ts;
        pthread_mutex_init(&ctx->out_mu, NULL);

        if (!init_vt_session(ctx, bitrate_kbps, out_hw, err_buf, err_len)) {
            deko_mac_stop(ctx);
            return NULL;
        }

        dispatch_queue_attr_t attr = dispatch_queue_attr_make_with_qos_class(
            DISPATCH_QUEUE_SERIAL, QOS_CLASS_USER_INTERACTIVE, 0
        );
        dispatch_queue_t q = dispatch_queue_create("deko.capture", attr);
        if (!q) {
            set_err(err_buf, err_len, "dispatch_queue_create failed");
            deko_mac_stop(ctx);
            return NULL;
        }
        ctx->capture_queue = (void *)CFBridgingRetain(q);

        if (test_src) {
            NSDictionary *poolAttrs = @{
                (id)kCVPixelBufferPixelFormatTypeKey: @(kCVPixelFormatType_420YpCbCr8BiPlanarVideoRange),
                (id)kCVPixelBufferWidthKey: @(width),
                (id)kCVPixelBufferHeightKey: @(height),
            };
            if (CVPixelBufferPoolCreate(kCFAllocatorDefault, NULL, (__bridge CFDictionaryRef)poolAttrs, &ctx->test_pool) != kCVReturnSuccess) {
                set_err(err_buf, err_len, "CVPixelBufferPoolCreate failed");
                deko_mac_stop(ctx);
                return NULL;
            }
            dispatch_source_t timer = dispatch_source_create(DISPATCH_SOURCE_TYPE_TIMER, 0, 0, q);
            if (!timer) {
                set_err(err_buf, err_len, "dispatch_source_create failed");
                deko_mac_stop(ctx);
                return NULL;
            }
            uint64_t interval_ns = (uint64_t)(NSEC_PER_SEC / ctx->fps);
            dispatch_source_set_timer(timer, dispatch_time(DISPATCH_TIME_NOW, 0), interval_ns, interval_ns / 10);
            dispatch_source_set_event_handler(timer, ^{
                render_test_frame(ctx);
            });
            ctx->test_timer = (void *)CFBridgingRetain(timer);
            dispatch_resume(timer);
            return ctx;
        }

        if (!CGPreflightScreenCaptureAccess()) {
            CGRequestScreenCaptureAccess();
            fprintf(
                stderr,
                "[capture] macOS Screen Recording permission required — allow your terminal in "
                "System Settings > Privacy & Security > Screen Recording and restart deko if the stream is blank.\n"
            );
        }

#pragma clang diagnostic push
#pragma clang diagnostic ignored "-Wdeprecated-declarations"
        AVCaptureSession *session = [[AVCaptureSession alloc] init];
        session.sessionPreset = AVCaptureSessionPresetHigh;

        AVCaptureScreenInput *input = [[AVCaptureScreenInput alloc] initWithDisplayID:CGMainDisplayID()];
        if (!input) {
            set_err(err_buf, err_len, "AVCaptureScreenInput failed for main display");
            deko_mac_stop(ctx);
            return NULL;
        }
        input.minFrameDuration = CMTimeMake(1, ctx->fps);
        input.capturesCursor = YES;
        input.capturesMouseClicks = NO;

        if (![session canAddInput:input]) {
            set_err(err_buf, err_len, "AVCaptureSession cannot add screen input");
            deko_mac_stop(ctx);
            return NULL;
        }
        [session addInput:input];

        AVCaptureVideoDataOutput *output = [[AVCaptureVideoDataOutput alloc] init];
        output.alwaysDiscardsLateVideoFrames = YES;
        output.videoSettings = @{
            (id)kCVPixelBufferPixelFormatTypeKey: @(kCVPixelFormatType_420YpCbCr8BiPlanarVideoRange),
        };

        DekoCaptureDelegate *delegate = [[DekoCaptureDelegate alloc] init];
        delegate.ctx = ctx;
        [output setSampleBufferDelegate:delegate queue:q];

        if (![session canAddOutput:output]) {
            [output setSampleBufferDelegate:nil queue:NULL];
            set_err(err_buf, err_len, "AVCaptureSession cannot add video output");
            deko_mac_stop(ctx);
            return NULL;
        }
        [session addOutput:output];
#pragma clang diagnostic pop

        ctx->av_delegate = (void *)CFBridgingRetain(delegate);
        ctx->av_output = (void *)CFBridgingRetain(output);
        ctx->av_session = (void *)CFBridgingRetain(session);
        [session startRunning];
        if (!session.isRunning) {
            set_err(err_buf, err_len, "AVCaptureSession failed to start (check Screen Recording permission)");
            deko_mac_stop(ctx);
            return NULL;
        }
        return ctx;
    }
}

void deko_mac_force_keyframe(deko_mac_ctx *ctx) {
    if (ctx) {
        atomic_store_explicit(&ctx->force_kf, 1, memory_order_release);
    }
}

void deko_mac_set_bitrate(deko_mac_ctx *ctx, int bitrate_kbps) {
    if (ctx && bitrate_kbps > 0) {
        atomic_store_explicit(&ctx->pending_kbps, bitrate_kbps, memory_order_release);
    }
}

void deko_mac_stop(deko_mac_ctx *ctx) {
    if (!ctx) {
        return;
    }
    @autoreleasepool {
        atomic_store_explicit(&ctx->stopping, 1, memory_order_release);

        if (ctx->test_timer) {
            dispatch_source_t timer = (__bridge_transfer dispatch_source_t)ctx->test_timer;
            ctx->test_timer = NULL;
            dispatch_source_cancel(timer);
        }
        if (ctx->av_output) {
            AVCaptureVideoDataOutput *output = (__bridge_transfer AVCaptureVideoDataOutput *)ctx->av_output;
            ctx->av_output = NULL;
            [output setSampleBufferDelegate:nil queue:NULL];
        }
        if (ctx->av_session) {
            AVCaptureSession *session = (__bridge_transfer AVCaptureSession *)ctx->av_session;
            ctx->av_session = NULL;
            [session stopRunning];
        }
        DekoCaptureDelegate *delegate = nil;
        if (ctx->av_delegate) {
            delegate = (__bridge_transfer DekoCaptureDelegate *)ctx->av_delegate;
            ctx->av_delegate = NULL;
        }
        if (ctx->capture_queue) {
            dispatch_queue_t q = (__bridge_transfer dispatch_queue_t)ctx->capture_queue;
            ctx->capture_queue = NULL;
            dispatch_sync(q, ^{
                if (delegate) {
                    delegate.ctx = NULL;
                }
            });
        } else if (delegate) {
            delegate.ctx = NULL;
        }
        if (ctx->vt_session) {
            VTCompressionSessionCompleteFrames(ctx->vt_session, kCMTimeInvalid);
            VTCompressionSessionInvalidate(ctx->vt_session);
            CFRelease(ctx->vt_session);
            ctx->vt_session = NULL;
        }
        if (ctx->test_pool) {
            CVPixelBufferPoolRelease(ctx->test_pool);
            ctx->test_pool = NULL;
        }

        pthread_mutex_lock(&ctx->out_mu);
        free(ctx->annexb_buf);
        ctx->annexb_buf = NULL;
        free(ctx->block_tmp);
        ctx->block_tmp = NULL;
        pthread_mutex_unlock(&ctx->out_mu);
        pthread_mutex_destroy(&ctx->out_mu);
        free(ctx);
    }
}
