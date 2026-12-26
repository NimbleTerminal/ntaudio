/*
 * Copyright (c) 2026 Neomantra Corp.
 * SPDX-License-Identifier: MIT
 */

//go:build (darwin || linux || windows) && !ios && cgo

#define MA_NO_DECODING
#define MA_NO_ENCODING
#define MA_NO_ENGINE
#define MA_NO_NODE_GRAPH
#define MA_NO_RESOURCE_MANAGER
#define MA_NO_GENERATION
#include "miniaudio.h"
#include "bridge.h"

#include <math.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

#if defined(_WIN32)
#include <windows.h>
static uint64_t ntaudio_mono_ns(void) {
    LARGE_INTEGER freq, cnt;
    QueryPerformanceFrequency(&freq);
    QueryPerformanceCounter(&cnt);
    return (uint64_t)((double)cnt.QuadPart * 1e9 / (double)freq.QuadPart);
}
#else
#include <time.h>
static uint64_t ntaudio_mono_ns(void) {
    struct timespec ts;
    clock_gettime(CLOCK_MONOTONIC, &ts);
    return (uint64_t)ts.tv_sec * 1000000000ULL + (uint64_t)ts.tv_nsec;
}
#endif

#if defined(__APPLE__) && defined(MA_SUPPORT_COREAUDIO)
#include <CoreAudio/CoreAudio.h>

static uint32_t ntaudio_coreaudio_extra_latency_frames(AudioObjectID devID) {
    if (devID == 0 || devID == kAudioObjectUnknown) {
        return 0;
    }
    uint32_t total = 0;
    UInt32 val = 0;
    UInt32 sz = sizeof(val);
    AudioObjectPropertyAddress addr = {
        kAudioDevicePropertyLatency,
        kAudioDevicePropertyScopeOutput,
        kAudioObjectPropertyElementMain
    };
    if (AudioObjectGetPropertyData(devID, &addr, 0, NULL, &sz, &val) == noErr) {
        total += val;
    }
    val = 0;
    sz = sizeof(val);
    addr.mSelector = kAudioDevicePropertySafetyOffset;
    if (AudioObjectGetPropertyData(devID, &addr, 0, NULL, &sz, &val) == noErr) {
        total += val;
    }
    addr.mSelector = kAudioDevicePropertyStreams;
    UInt32 streamsBytes = 0;
    if (AudioObjectGetPropertyDataSize(devID, &addr, 0, NULL, &streamsBytes) == noErr &&
        streamsBytes >= sizeof(AudioStreamID)) {
        AudioStreamID firstStream = 0;
        UInt32 oneSz = sizeof(firstStream);
        if (AudioObjectGetPropertyData(devID, &addr, 0, NULL, &oneSz, &firstStream) == noErr && firstStream != 0) {
            val = 0;
            sz = sizeof(val);
            AudioObjectPropertyAddress sAddr = {
                kAudioStreamPropertyLatency,
                kAudioDevicePropertyScopeOutput,
                kAudioObjectPropertyElementMain
            };
            if (AudioObjectGetPropertyData(firstStream, &sAddr, 0, NULL, &sz, &val) == noErr) {
                total += val;
            }
        }
    }
    return total;
}
#endif

static inline uint32_t ntaudio_f32_bits(float v) {
    uint32_t u = 0;
    memcpy(&u, &v, sizeof(uint32_t));
    return u;
}

extern void ntaudioGoDirectCallback(uint32_t slot, float *out, uint32_t frames);

/* ==========================================================================
 * Playback
 * ========================================================================== */

struct ntaudio_ma_handle {
    ma_context        ctx;
    ma_device         dev;
    ntaudio_ring     *ring;
    int               direct_mode;
    uint32_t          direct_slot;
    uint32_t          sample_rate;
    uint32_t          period_frames;
    uint32_t          latency_frames;
    char              backend_name[64];
    _Atomic int       closing;
    _Atomic int       route_dirty;
    _Atomic uint64_t  callbacks;
    _Atomic uint64_t  played_frames;
    _Atomic uint64_t  max_cb_ns;
};

static void ntaudio_ma_data_cb(ma_device *pDevice, void *pOutput, const void *pInput, ma_uint32 frameCount) {
    (void)pInput;
    ntaudio_ma_handle *h = (ntaudio_ma_handle *)pDevice->pUserData;
    float *out = (float *)pOutput;
    if (!h || frameCount == 0) {
        return;
    }
    if (atomic_load_explicit(&h->closing, memory_order_acquire)) {
        if (out) {
            memset(out, 0, (size_t)frameCount * 2 * sizeof(float));
        }
        return;
    }

    uint64_t t0 = ntaudio_mono_ns();
    if (h->direct_mode) {
        ntaudioGoDirectCallback(h->direct_slot, out, (uint32_t)frameCount);
    } else if (h->ring) {
        ntaudio_ring_read(h->ring, out, (uint32_t)frameCount);
    } else {
        memset(out, 0, (size_t)frameCount * 2 * sizeof(float));
    }
    uint64_t dt = ntaudio_mono_ns() - t0;

    uint64_t prev = atomic_load_explicit(&h->max_cb_ns, memory_order_relaxed);
    while (dt > prev && !atomic_compare_exchange_weak_explicit(
            &h->max_cb_ns, &prev, dt, memory_order_relaxed, memory_order_relaxed)) {
    }

    atomic_fetch_add_explicit(&h->played_frames, (uint64_t)frameCount, memory_order_release);
    atomic_fetch_add_explicit(&h->callbacks, 1, memory_order_relaxed);
}

static void ntaudio_ma_notif_cb(const ma_device_notification *pNotification) {
    if (!pNotification || !pNotification->pDevice) {
        return;
    }
    ntaudio_ma_handle *h = (ntaudio_ma_handle *)pNotification->pDevice->pUserData;
    if (!h || atomic_load_explicit(&h->closing, memory_order_acquire)) {
        return;
    }
    if (pNotification->type == ma_device_notification_type_rerouted ||
        pNotification->type == ma_device_notification_type_interruption_ended) {
        atomic_store_explicit(&h->route_dirty, 1, memory_order_release);
    }
}

ntaudio_ma_handle *ntaudio_ma_open(
    int           use_null,
    int           direct_mode,
    uint32_t      direct_slot,
    ntaudio_ring *ring,
    uint32_t      sample_rate,
    uint32_t      period_frames
) {
    ntaudio_ma_handle *h = (ntaudio_ma_handle *)calloc(1, sizeof(ntaudio_ma_handle));
    if (!h) {
        return NULL;
    }
    h->ring = ring;
    h->direct_mode = direct_mode;
    h->direct_slot = direct_slot;
    atomic_init(&h->closing, 0);
    atomic_init(&h->route_dirty, 0);
    atomic_init(&h->callbacks, 0);
    atomic_init(&h->played_frames, 0);
    atomic_init(&h->max_cb_ns, 0);

    ma_backend null_backends[1] = { ma_backend_null };
    ma_result res;
    if (use_null) {
        res = ma_context_init(null_backends, 1, NULL, &h->ctx);
    } else {
        res = ma_context_init(NULL, 0, NULL, &h->ctx);
    }
    if (res != MA_SUCCESS) {
        free(h);
        return NULL;
    }

    const char *bname = ma_get_backend_name(h->ctx.backend);
    if (bname) {
        strncpy(h->backend_name, bname, sizeof(h->backend_name) - 1);
    }

    ma_device_config cfg = ma_device_config_init(ma_device_type_playback);
    cfg.playback.format = ma_format_f32;
    cfg.playback.channels = 2;
    cfg.sampleRate = sample_rate;
    cfg.periodSizeInFrames = period_frames;
    cfg.dataCallback = ntaudio_ma_data_cb;
    cfg.notificationCallback = ntaudio_ma_notif_cb;
    cfg.pUserData = h;
    if (direct_mode) {
        cfg.performanceProfile = ma_performance_profile_low_latency;
    }

    if (ma_device_init(&h->ctx, &cfg, &h->dev) != MA_SUCCESS) {
        ma_context_uninit(&h->ctx);
        free(h);
        return NULL;
    }

    h->sample_rate = h->dev.sampleRate > 0 ? h->dev.sampleRate : sample_rate;
    h->period_frames = h->dev.playback.internalPeriodSizeInFrames > 0
        ? h->dev.playback.internalPeriodSizeInFrames
        : period_frames;

    uint32_t int_period = h->dev.playback.internalPeriodSizeInFrames > 0
        ? h->dev.playback.internalPeriodSizeInFrames
        : period_frames;
    uint32_t periods = h->dev.playback.internalPeriods > 0 ? h->dev.playback.internalPeriods : 1;
    uint64_t internal_lat = (uint64_t)int_period * (uint64_t)periods;
#if defined(MA_SUPPORT_WASAPI)
    if (h->ctx.backend == ma_backend_wasapi &&
        h->dev.wasapi.actualBufferSizeInFramesPlayback > internal_lat) {
        internal_lat = h->dev.wasapi.actualBufferSizeInFramesPlayback;
    }
#endif
#if defined(__APPLE__) && defined(MA_SUPPORT_COREAUDIO)
    if (h->ctx.backend == ma_backend_coreaudio) {
        internal_lat += ntaudio_coreaudio_extra_latency_frames((AudioObjectID)h->dev.coreaudio.deviceObjectIDPlayback);
    }
#endif
    uint32_t int_sr = h->dev.playback.internalSampleRate > 0 ? h->dev.playback.internalSampleRate : h->sample_rate;
    if (int_sr > 0 && h->sample_rate > 0 && int_sr != h->sample_rate) {
        internal_lat = (internal_lat * (uint64_t)h->sample_rate + (int_sr / 2)) / (uint64_t)int_sr;
    }
    if (internal_lat < h->period_frames) {
        internal_lat = h->period_frames;
    }
    if (internal_lat > UINT32_MAX) {
        internal_lat = UINT32_MAX;
    }
    h->latency_frames = (uint32_t)internal_lat;
    return h;
}

int ntaudio_ma_start(ntaudio_ma_handle *h) {
    if (!h) {
        return -1;
    }
    return ma_device_start(&h->dev) == MA_SUCCESS ? 0 : -1;
}

void ntaudio_ma_close(ntaudio_ma_handle *h) {
    if (!h) {
        return;
    }
    atomic_store_explicit(&h->closing, 1, memory_order_release);
    ma_device_uninit(&h->dev);
    ma_context_uninit(&h->ctx);
    free(h);
}

const char *ntaudio_ma_backend_name(ntaudio_ma_handle *h) {
    return h ? h->backend_name : "";
}

int ntaudio_ma_is_null(ntaudio_ma_handle *h) {
    return !h || h->ctx.backend == ma_backend_null;
}

uint32_t ntaudio_ma_sample_rate(ntaudio_ma_handle *h) {
    return h ? h->sample_rate : 0;
}

uint32_t ntaudio_ma_period_frames(ntaudio_ma_handle *h) {
    return h ? h->period_frames : 0;
}

uint32_t ntaudio_ma_output_latency_frames(ntaudio_ma_handle *h) {
    return h ? h->latency_frames : 0;
}

uint64_t ntaudio_ma_callbacks(ntaudio_ma_handle *h) {
    return h ? atomic_load_explicit(&h->callbacks, memory_order_relaxed) : 0;
}

uint64_t ntaudio_ma_played_frames(ntaudio_ma_handle *h) {
    return h ? atomic_load_explicit(&h->played_frames, memory_order_acquire) : 0;
}

uint64_t ntaudio_ma_max_cb_ns(ntaudio_ma_handle *h) {
    return h ? atomic_load_explicit(&h->max_cb_ns, memory_order_relaxed) : 0;
}

int ntaudio_ma_take_route_dirty(ntaudio_ma_handle *h) {
    if (!h) {
        return 0;
    }
    return atomic_exchange_explicit(&h->route_dirty, 0, memory_order_acq_rel);
}

void ntaudio_ma_trigger_route_dirty(ntaudio_ma_handle *h) {
    if (h) {
        atomic_store_explicit(&h->route_dirty, 1, memory_order_release);
    }
}

/* ==========================================================================
 * Capture
 * ========================================================================== */

static void ntaudio_encode_device_id(const ma_device_id *id, char *dst, size_t dst_cap) {
    static const char hex[] = "0123456789abcdef";
    const unsigned char *raw = (const unsigned char *)id;
    size_t n = sizeof(ma_device_id);
    /* Trim trailing zero bytes so IDs stay compact while remaining lossless: */
    while (n > 1 && raw[n - 1] == 0) {
        n--;
    }
    if (n * 2 + 1 > dst_cap) {
        n = (dst_cap - 1) / 2;
    }
    for (size_t i = 0; i < n; i++) {
        dst[i * 2] = hex[(raw[i] >> 4) & 0x0F];
        dst[i * 2 + 1] = hex[raw[i] & 0x0F];
    }
    dst[n * 2] = '\0';
}

struct ntaudio_ma_cap_handle {
    ma_context        ctx;
    ma_device         dev;
    ntaudio_ring     *ring;
    int               use_null;
    double            null_synth_hz;
    double            null_phase;
    uint32_t          sample_rate;
    uint32_t          channels;
    uint32_t          period_frames;
    char              backend_name[64];
    char              device_name[256];
    _Atomic int       closing;
    _Atomic int       route_dirty;
    _Atomic uint64_t  callbacks;
    _Atomic uint64_t  captured_frames;
    _Atomic uint32_t  peak_l_bits;
    _Atomic uint32_t  peak_r_bits;
    _Atomic uint32_t  rms_l_bits;
    _Atomic uint32_t  rms_r_bits;
};

static _Atomic uint32_t g_active_cap_handles = 0;

/* Error codes returned via out_err_code / ntaudio_ma_cap_start:
 *  -1: generic init/start failure
 *  -2: requested device_id not found
 *  -4: no capture hardware present (MA_NO_DEVICE / MA_DEVICE_NOT_EXIST / 0 devices)
 *  -5: permission / access denied (MA_ACCESS_DENIED)
 *  -6: device busy / exclusive in-use (MA_DEVICE_IN_USE / MA_BUSY)
 *  -7: backend unsupported (MA_NO_BACKEND / MA_API_NOT_FOUND)
 */
static int ntaudio_ma_map_result(ma_result r) {
    switch (r) {
    case MA_ACCESS_DENIED:
        return -5;
    case MA_ALREADY_IN_USE:
    case MA_BUSY:
        return -6;
    case MA_NO_DEVICE:
    case MA_DOES_NOT_EXIST:
        return -4;
    case MA_NO_BACKEND:
    case MA_API_NOT_FOUND:
    case MA_DEVICE_TYPE_NOT_SUPPORTED:
        return -7;
    default:
        return -3;
    }
}

int ntaudio_ma_list_capture_devices(
    int                      use_null,
    ntaudio_ma_cap_dev_info *out,
    uint32_t                 max_count
) {
    if (use_null) {
        if (out && max_count > 0) {
            memset(&out[0], 0, sizeof(ntaudio_ma_cap_dev_info));
            strncpy(out[0].id_hex, "null-capture", sizeof(out[0].id_hex) - 1);
            strncpy(out[0].name, "Null Synthetic Microphone", sizeof(out[0].name) - 1);
            out[0].is_default = 1;
            out[0].min_channels = 1;
            out[0].max_channels = 2;
        }
        return 1;
    }

    ma_context ctx;
    if (ma_context_init(NULL, 0, NULL, &ctx) != MA_SUCCESS) {
        return -1;
    }

    ma_device_info *pCaptureInfos = NULL;
    ma_uint32 captureCount = 0;
    if (ma_context_get_devices(&ctx, NULL, NULL, &pCaptureInfos, &captureCount) != MA_SUCCESS) {
        ma_context_uninit(&ctx);
        return -1;
    }

    uint32_t copyCount = captureCount;
    if (copyCount > max_count) {
        copyCount = max_count;
    }
    if (out) {
        for (uint32_t i = 0; i < copyCount; i++) {
            memset(&out[i], 0, sizeof(ntaudio_ma_cap_dev_info));
            ntaudio_encode_device_id(&pCaptureInfos[i].id, out[i].id_hex, sizeof(out[i].id_hex));
            strncpy(out[i].name, pCaptureInfos[i].name, sizeof(out[i].name) - 1);
            out[i].is_default = pCaptureInfos[i].isDefault ? 1 : 0;
            out[i].min_channels = 1;
            out[i].max_channels = 2;
            if (pCaptureInfos[i].nativeDataFormatCount > 0) {
                uint32_t minCh = 0xFFFFFFFFu;
                uint32_t maxCh = 0;
                for (ma_uint32 f = 0; f < pCaptureInfos[i].nativeDataFormatCount; f++) {
                    ma_uint32 ch = pCaptureInfos[i].nativeDataFormats[f].channels;
                    if (ch > 0 && ch < minCh) minCh = ch;
                    if (ch > maxCh) maxCh = ch;
                }
                if (maxCh > 0) {
                    out[i].min_channels = minCh;
                    out[i].max_channels = maxCh;
                }
            }
        }
    }

    ma_context_uninit(&ctx);
    return (int)captureCount;
}

static uint32_t ntaudio_ma_cap_observe_and_write(ntaudio_ma_cap_handle *h, const float *src, uint32_t frames) {
    if (!h || !src || frames == 0) {
        return 0;
    }
    uint32_t ch = h->channels;
    float pL = 0.0f, pR = 0.0f;
    double sL = 0.0, sR = 0.0;

    if (ch == 1) {
        for (uint32_t i = 0; i < frames; i++) {
            float v = ntaudio_ring_clamp_finite(src[i]);
            float av = v < 0.0f ? -v : v;
            if (av > pL) pL = av;
            sL += (double)v * (double)v;
        }
        pR = pL;
        sR = sL;
    } else {
        for (uint32_t i = 0; i < frames; i++) {
            float lv = ntaudio_ring_clamp_finite(src[(size_t)i * 2]);
            float rv = ntaudio_ring_clamp_finite(src[(size_t)i * 2 + 1]);
            float al = lv < 0.0f ? -lv : lv;
            float ar = rv < 0.0f ? -rv : rv;
            if (al > pL) pL = al;
            if (ar > pR) pR = ar;
            sL += (double)lv * (double)lv;
            sR += (double)rv * (double)rv;
        }
    }

    float rL = (float)sqrt(sL / (double)frames);
    float rR = (float)sqrt(sR / (double)frames);
    atomic_store_explicit(&h->peak_l_bits, ntaudio_f32_bits(pL), memory_order_relaxed);
    atomic_store_explicit(&h->peak_r_bits, ntaudio_f32_bits(pR), memory_order_relaxed);
    atomic_store_explicit(&h->rms_l_bits, ntaudio_f32_bits(rL), memory_order_relaxed);
    atomic_store_explicit(&h->rms_r_bits, ntaudio_f32_bits(rR), memory_order_relaxed);

    uint32_t written = 0;
    if (h->ring) {
        written = ntaudio_ring_write(h->ring, src, frames);
    }
    return written;
}

static void ntaudio_ma_cap_data_cb(ma_device *pDevice, void *pOutput, const void *pInput, ma_uint32 frameCount) {
    (void)pOutput;
    ntaudio_ma_cap_handle *h = (ntaudio_ma_cap_handle *)pDevice->pUserData;
    if (!h || frameCount == 0 || atomic_load_explicit(&h->closing, memory_order_acquire)) {
        return;
    }

    uint64_t written_total = 0;
    if (h->use_null && h->null_synth_hz > 0.0) {
        float scratch[256 * 2];
        double step = (2.0 * 3.14159265358979323846 * h->null_synth_hz) / (double)(h->sample_rate > 0 ? h->sample_rate : 48000);
        uint32_t rem = (uint32_t)frameCount;
        while (rem > 0) {
            uint32_t chunk = rem > 256 ? 256 : rem;
            for (uint32_t i = 0; i < chunk; i++) {
                float s = (float)(0.35 * sin(h->null_phase));
                h->null_phase += step;
                if (h->null_phase >= 6.28318530717958647692) {
                    h->null_phase -= 6.28318530717958647692;
                }
                if (h->channels == 1) {
                    scratch[i] = s;
                } else {
                    scratch[i * 2] = s;
                    scratch[i * 2 + 1] = -0.7f * s;
                }
            }
            written_total += (uint64_t)ntaudio_ma_cap_observe_and_write(h, scratch, chunk);
            rem -= chunk;
        }
    } else if (pInput != NULL) {
        written_total = (uint64_t)ntaudio_ma_cap_observe_and_write(h, (const float *)pInput, (uint32_t)frameCount);
    }

    if (written_total > 0) {
        atomic_fetch_add_explicit(&h->captured_frames, written_total, memory_order_release);
    }
    atomic_fetch_add_explicit(&h->callbacks, 1, memory_order_relaxed);
}

static void ntaudio_ma_cap_notif_cb(const ma_device_notification *pNotification) {
    if (!pNotification || !pNotification->pDevice) {
        return;
    }
    ntaudio_ma_cap_handle *h = (ntaudio_ma_cap_handle *)pNotification->pDevice->pUserData;
    if (!h || atomic_load_explicit(&h->closing, memory_order_acquire)) {
        return;
    }
    if (pNotification->type == ma_device_notification_type_rerouted ||
        pNotification->type == ma_device_notification_type_stopped ||
        pNotification->type == ma_device_notification_type_interruption_ended) {
        atomic_store_explicit(&h->route_dirty, 1, memory_order_release);
    }
}

ntaudio_ma_cap_handle *ntaudio_ma_cap_open(
    int           use_null,
    const char   *device_id_or_name,
    ntaudio_ring *ring,
    uint32_t      sample_rate,
    uint32_t      channels,
    uint32_t      period_frames,
    double        null_synth_hz,
    int          *out_err_code
) {
    if (out_err_code) *out_err_code = 0;
    if (channels != 1 && channels != 2) {
        if (out_err_code) *out_err_code = -1;
        return NULL;
    }

    ntaudio_ma_cap_handle *h = (ntaudio_ma_cap_handle *)calloc(1, sizeof(ntaudio_ma_cap_handle));
    if (!h) {
        if (out_err_code) *out_err_code = -1;
        return NULL;
    }
    h->ring = ring;
    h->use_null = use_null;
    h->null_synth_hz = null_synth_hz;
    h->channels = channels;
    atomic_init(&h->closing, 0);
    atomic_init(&h->route_dirty, 0);
    atomic_init(&h->callbacks, 0);
    atomic_init(&h->captured_frames, 0);
    atomic_init(&h->peak_l_bits, 0);
    atomic_init(&h->peak_r_bits, 0);
    atomic_init(&h->rms_l_bits, 0);
    atomic_init(&h->rms_r_bits, 0);

    ma_backend null_backends[1] = { ma_backend_null };
    ma_result res = use_null
        ? ma_context_init(null_backends, 1, NULL, &h->ctx)
        : ma_context_init(NULL, 0, NULL, &h->ctx);
    if (res != MA_SUCCESS) {
        free(h);
        if (out_err_code) *out_err_code = ntaudio_ma_map_result(res);
        return NULL;
    }

    const char *bname = ma_get_backend_name(h->ctx.backend);
    if (bname) {
        strncpy(h->backend_name, bname, sizeof(h->backend_name) - 1);
    }

    ma_device_id selected_id;
    int has_selected_id = 0;
    if (use_null) {
        if (device_id_or_name && device_id_or_name[0] != '\0' &&
            strcmp(device_id_or_name, "null-capture") != 0 &&
            strcmp(device_id_or_name, "Null Synthetic Microphone") != 0) {
            ma_context_uninit(&h->ctx);
            free(h);
            if (out_err_code) *out_err_code = -2;
            return NULL;
        }
        strncpy(h->device_name, "Null Synthetic Microphone", sizeof(h->device_name) - 1);
    } else {
        ma_device_info *pCaptureInfos = NULL;
        ma_uint32 captureCount = 0;
        ma_result enumRes = ma_context_get_devices(&h->ctx, NULL, NULL, &pCaptureInfos, &captureCount);
        if (enumRes != MA_SUCCESS) {
            ma_context_uninit(&h->ctx);
            free(h);
            if (out_err_code) *out_err_code = ntaudio_ma_map_result(enumRes);
            return NULL;
        }
        if (captureCount == 0) {
            ma_context_uninit(&h->ctx);
            free(h);
            if (out_err_code) *out_err_code = -4;
            return NULL;
        }
        if (device_id_or_name && device_id_or_name[0] != '\0') {
            char cand_hex[520];
            for (ma_uint32 i = 0; i < captureCount; i++) {
                ntaudio_encode_device_id(&pCaptureInfos[i].id, cand_hex, sizeof(cand_hex));
                if (strcmp(cand_hex, device_id_or_name) == 0 || strcmp(pCaptureInfos[i].name, device_id_or_name) == 0) {
                    selected_id = pCaptureInfos[i].id;
                    has_selected_id = 1;
                    strncpy(h->device_name, pCaptureInfos[i].name, sizeof(h->device_name) - 1);
                    break;
                }
            }
            if (!has_selected_id) {
                ma_context_uninit(&h->ctx);
                free(h);
                if (out_err_code) *out_err_code = -2;
                return NULL;
            }
        }
    }

    ma_device_config cfg = ma_device_config_init(ma_device_type_capture);
    if (has_selected_id) {
        cfg.capture.pDeviceID = &selected_id;
    }
    cfg.capture.format = ma_format_f32;
    cfg.capture.channels = channels;
    cfg.sampleRate = sample_rate;
    cfg.periodSizeInFrames = period_frames;
    cfg.dataCallback = ntaudio_ma_cap_data_cb;
    cfg.notificationCallback = ntaudio_ma_cap_notif_cb;
    cfg.pUserData = h;

    ma_result initRes = ma_device_init(&h->ctx, &cfg, &h->dev);
    if (initRes != MA_SUCCESS) {
        ma_context_uninit(&h->ctx);
        free(h);
        if (out_err_code) *out_err_code = ntaudio_ma_map_result(initRes);
        return NULL;
    }

    atomic_fetch_add_explicit(&g_active_cap_handles, 1, memory_order_acq_rel);

    if (h->device_name[0] == '\0') {
        ma_device_info info;
        if (ma_device_get_info(&h->dev, ma_device_type_capture, &info) == MA_SUCCESS && info.name[0] != '\0') {
            strncpy(h->device_name, info.name, sizeof(h->device_name) - 1);
        } else {
            strncpy(h->device_name, "Default Microphone", sizeof(h->device_name) - 1);
        }
    }

    h->sample_rate = h->dev.sampleRate > 0 ? h->dev.sampleRate : sample_rate;
    h->period_frames = h->dev.capture.internalPeriodSizeInFrames > 0
        ? h->dev.capture.internalPeriodSizeInFrames
        : period_frames;
    return h;
}

int ntaudio_ma_cap_start(ntaudio_ma_cap_handle *h) {
    if (!h) {
        return -1;
    }
    ma_result r = ma_device_start(&h->dev);
    return r == MA_SUCCESS ? 0 : ntaudio_ma_map_result(r);
}

void ntaudio_ma_cap_close(ntaudio_ma_cap_handle *h) {
    if (!h) {
        return;
    }
    atomic_store_explicit(&h->closing, 1, memory_order_release);
    ma_device_uninit(&h->dev);
    ma_context_uninit(&h->ctx);
    atomic_fetch_sub_explicit(&g_active_cap_handles, 1, memory_order_acq_rel);
    free(h);
}

uint32_t ntaudio_ma_active_capture_handles(void) {
    return atomic_load_explicit(&g_active_cap_handles, memory_order_acquire);
}

const char *ntaudio_ma_cap_backend_name(ntaudio_ma_cap_handle *h) {
    return h ? h->backend_name : "";
}

const char *ntaudio_ma_cap_device_name(ntaudio_ma_cap_handle *h) {
    return h ? h->device_name : "";
}

uint32_t ntaudio_ma_cap_sample_rate(ntaudio_ma_cap_handle *h) {
    return h ? h->sample_rate : 0;
}

uint32_t ntaudio_ma_cap_channels(ntaudio_ma_cap_handle *h) {
    return h ? h->channels : 0;
}

uint32_t ntaudio_ma_cap_period_frames(ntaudio_ma_cap_handle *h) {
    return h ? h->period_frames : 0;
}

uint64_t ntaudio_ma_cap_callbacks(ntaudio_ma_cap_handle *h) {
    return h ? atomic_load_explicit(&h->callbacks, memory_order_relaxed) : 0;
}

uint64_t ntaudio_ma_cap_captured_frames(ntaudio_ma_cap_handle *h) {
    return h ? atomic_load_explicit(&h->captured_frames, memory_order_acquire) : 0;
}

void ntaudio_ma_cap_levels(ntaudio_ma_cap_handle *h, uint32_t *pk_l, uint32_t *pk_r, uint32_t *rms_l, uint32_t *rms_r) {
    if (!h) {
        if (pk_l) *pk_l = 0;
        if (pk_r) *pk_r = 0;
        if (rms_l) *rms_l = 0;
        if (rms_r) *rms_r = 0;
        return;
    }
    if (pk_l) *pk_l = atomic_load_explicit(&h->peak_l_bits, memory_order_relaxed);
    if (pk_r) *pk_r = atomic_load_explicit(&h->peak_r_bits, memory_order_relaxed);
    if (rms_l) *rms_l = atomic_load_explicit(&h->rms_l_bits, memory_order_relaxed);
    if (rms_r) *rms_r = atomic_load_explicit(&h->rms_r_bits, memory_order_relaxed);
}

int ntaudio_ma_cap_take_route_dirty(ntaudio_ma_cap_handle *h) {
    if (!h) {
        return 0;
    }
    return atomic_exchange_explicit(&h->route_dirty, 0, memory_order_acq_rel);
}

void ntaudio_ma_cap_trigger_route_dirty(ntaudio_ma_cap_handle *h) {
    if (h) {
        atomic_store_explicit(&h->route_dirty, 1, memory_order_release);
    }
}
