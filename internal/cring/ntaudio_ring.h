/*
 * Copyright (c) 2026 Neomantra Corp.
 * SPDX-License-Identifier: MIT
 *
 * Shared lock-free SPSC float32 audio ring buffer header used by both the
 * desktop miniaudio C callback (output/miniaudio) and Apple AVAudioSourceNode
 * render blocks (output/apple + apple/NTAudio).
 *
 * Realtime-safe: never allocates, never locks, never makes syscalls, and never
 * calls into the Go runtime.
 */

#ifndef NTAUDIO_RING_H
#define NTAUDIO_RING_H

#include <math.h>
#include <stdatomic.h>
#include <stddef.h>
#include <stdint.h>
#include <stdlib.h>
#include <string.h>

typedef struct {
    float            *buf;        /* interleaved stereo (channels=2) or mono (channels=1) */
    uint32_t          capacity;   /* frames, power of two */
    uint32_t          channels;   /* 1 or 2 */
    _Atomic uint64_t  write;      /* cumulative frames written by producer */
    _Atomic uint64_t  read;       /* cumulative frames consumed by consumer */
    _Atomic uint64_t  underruns;  /* playback callback underrun events (partial or empty reads) */
    _Atomic uint64_t  overruns;   /* capture dropped frames when ring is full */
} ntaudio_ring;

static inline ntaudio_ring *ntaudio_ring_alloc(uint32_t capacity, uint32_t channels) {
    if (capacity < 2 || (capacity & (capacity - 1)) != 0 || (channels != 1 && channels != 2)) {
        return NULL;
    }
    ntaudio_ring *r = (ntaudio_ring *)calloc(1, sizeof(ntaudio_ring));
    if (!r) {
        return NULL;
    }
    r->buf = (float *)calloc((size_t)capacity * (size_t)channels, sizeof(float));
    if (!r->buf) {
        free(r);
        return NULL;
    }
    r->capacity = capacity;
    r->channels = channels;
    atomic_init(&r->write, 0);
    atomic_init(&r->read, 0);
    atomic_init(&r->underruns, 0);
    atomic_init(&r->overruns, 0);
    return r;
}

static inline void ntaudio_ring_free(ntaudio_ring *r) {
    if (!r) {
        return;
    }
    free(r->buf);
    free(r);
}

/* Must only be called when neither producer nor consumer is concurrently active. */
static inline void ntaudio_ring_reset(ntaudio_ring *r) {
    if (!r || !r->buf) {
        return;
    }
    memset(r->buf, 0, (size_t)r->capacity * (size_t)r->channels * sizeof(float));
    atomic_store_explicit(&r->write, 0, memory_order_relaxed);
    atomic_store_explicit(&r->read, 0, memory_order_relaxed);
    atomic_store_explicit(&r->underruns, 0, memory_order_relaxed);
    atomic_store_explicit(&r->overruns, 0, memory_order_relaxed);
}

static inline uint64_t ntaudio_ring_get_read(const ntaudio_ring *r) {
    return atomic_load_explicit(&((ntaudio_ring *)r)->read, memory_order_acquire);
}

static inline uint64_t ntaudio_ring_get_write(const ntaudio_ring *r) {
    return atomic_load_explicit(&((ntaudio_ring *)r)->write, memory_order_acquire);
}

static inline void ntaudio_ring_set_write(ntaudio_ring *r, uint64_t w) {
    atomic_store_explicit(&r->write, w, memory_order_release);
}

static inline void ntaudio_ring_set_read(ntaudio_ring *r, uint64_t rd) {
    atomic_store_explicit(&r->read, rd, memory_order_release);
}

static inline uint64_t ntaudio_ring_get_underruns(const ntaudio_ring *r) {
    return atomic_load_explicit(&((ntaudio_ring *)r)->underruns, memory_order_relaxed);
}

static inline uint64_t ntaudio_ring_get_overruns(const ntaudio_ring *r) {
    return atomic_load_explicit(&((ntaudio_ring *)r)->overruns, memory_order_relaxed);
}

static inline float ntaudio_ring_clamp_finite(float v) {
    if (!isfinite(v)) {
        return 0.0f;
    }
    if (v > 1.0f) {
        return 1.0f;
    }
    if (v < -1.0f) {
        return -1.0f;
    }
    return v;
}

/*
 * Interleaved writer (used by input/miniaudio and input/apple capture callbacks).
 * Copies up to `frames` interleaved frames (frames * r->channels floats) from `in`
 * into `r->buf`, clamping samples to finite [-1, +1] and publishing `r->write`
 * with release ordering. Never blocks; any excess frames increment `r->overruns`.
 */
static inline uint32_t ntaudio_ring_write(ntaudio_ring *r, const float *in, uint32_t frames) {
    if (frames == 0 || !r || !r->buf || r->capacity == 0 || !in) {
        return 0;
    }
    uint64_t w = atomic_load_explicit(&r->write, memory_order_relaxed);
    uint64_t rd = atomic_load_explicit(&r->read, memory_order_acquire);
    uint64_t used = (w >= rd) ? (w - rd) : 0;
    uint64_t free_frames = (used < (uint64_t)r->capacity) ? ((uint64_t)r->capacity - used) : 0;
    uint32_t take = (uint64_t)frames <= free_frames ? frames : (uint32_t)free_frames;
    uint32_t mask = r->capacity - 1;
    uint32_t ch = r->channels;
    for (uint32_t i = 0; i < take; i++) {
        size_t dst_base = (size_t)((w + i) & mask) * ch;
        size_t src_base = (size_t)i * ch;
        for (uint32_t c = 0; c < ch; c++) {
            r->buf[dst_base + c] = ntaudio_ring_clamp_finite(in[src_base + c]);
        }
    }
    if (take > 0) {
        atomic_store_explicit(&r->write, w + take, memory_order_release);
    }
    if (take < frames) {
        atomic_fetch_add_explicit(&r->overruns, (uint64_t)(frames - take), memory_order_relaxed);
    }
    return take;
}

/*
 * Non-blocking interleaved reader (used by Go capture consumers).
 * Reads up to `max_frames` currently available frames into `out` without
 * zero-filling any tail or touching `r->underruns`.
 */
static inline uint32_t ntaudio_ring_read_avail(ntaudio_ring *r, float *out, uint32_t max_frames) {
    if (max_frames == 0 || !r || !r->buf || r->capacity == 0 || !out) {
        return 0;
    }
    uint64_t w = atomic_load_explicit(&r->write, memory_order_acquire);
    uint64_t rd = atomic_load_explicit(&r->read, memory_order_relaxed);
    uint64_t avail = (w >= rd) ? (w - rd) : 0;
    uint32_t take = avail < (uint64_t)max_frames ? (uint32_t)avail : max_frames;
    if (take == 0) {
        return 0;
    }
    uint32_t mask = r->capacity - 1;
    uint32_t ch = r->channels;
    uint32_t idx = (uint32_t)(rd & mask);
    uint32_t first = r->capacity - idx;
    if (first > take) {
        first = take;
    }
    memcpy(out, r->buf + (size_t)idx * ch, (size_t)first * ch * sizeof(float));
    if (take > first) {
        memcpy(out + (size_t)first * ch, r->buf, (size_t)(take - first) * ch * sizeof(float));
    }
    atomic_store_explicit(&r->read, rd + take, memory_order_release);
    return take;
}

/*
 * Interleaved reader (used by output/miniaudio).
 * Copies up to `frames` frames into `out` (frames * r->channels floats).
 * Zero-fills any missing tail frames and increments r->underruns by 1 on underrun.
 */
static inline uint32_t ntaudio_ring_read(ntaudio_ring *r, float *out, uint32_t frames) {
    if (frames == 0) {
        return 0;
    }
    if (!r || !r->buf || r->capacity == 0) {
        return 0;
    }
    uint64_t w = atomic_load_explicit(&r->write, memory_order_acquire);
    uint64_t rd = atomic_load_explicit(&r->read, memory_order_relaxed);
    uint64_t avail = (w >= rd) ? (w - rd) : 0;
    uint32_t take = avail < (uint64_t)frames ? (uint32_t)avail : frames;
    uint32_t mask = r->capacity - 1;
    uint32_t ch = r->channels;
    if (take > 0) {
        uint32_t idx = (uint32_t)(rd & mask);
        uint32_t first = r->capacity - idx;
        if (first > take) {
            first = take;
        }
        memcpy(out, r->buf + (size_t)idx * ch, (size_t)first * ch * sizeof(float));
        if (take > first) {
            memcpy(out + (size_t)first * ch, r->buf, (size_t)(take - first) * ch * sizeof(float));
        }
        atomic_store_explicit(&r->read, rd + take, memory_order_release);
    }
    if (take < frames) {
        memset(out + (size_t)take * ch, 0, (size_t)(frames - take) * ch * sizeof(float));
        atomic_fetch_add_explicit(&r->underruns, 1, memory_order_relaxed);
    }
    return take;
}

/*
 * Planar stereo reader (used by AVAudioSourceNode non-interleaved AudioBufferList).
 * De-interleaves from r->buf (channels == 2) into `left` and `right`.
 * If `out_read_before` is non-NULL and `r` is valid, stores the ring read cursor
 * corresponding to frame 0 of this read (before advancing `r->read`).
 */
static inline uint32_t ntaudio_ring_read_planar_stereo_pos(ntaudio_ring *r, float *left, float *right, uint32_t frames, uint64_t *out_read_before) {
    if (!r || !r->buf || r->capacity == 0 || r->channels != 2) {
        if (frames > 0) {
            memset(left, 0, (size_t)frames * sizeof(float));
            memset(right, 0, (size_t)frames * sizeof(float));
        }
        return 0;
    }
    uint64_t rd = atomic_load_explicit(&r->read, memory_order_relaxed);
    if (out_read_before) {
        *out_read_before = rd;
    }
    if (frames == 0) {
        return 0;
    }
    uint64_t w = atomic_load_explicit(&r->write, memory_order_acquire);
    uint64_t avail = (w >= rd) ? (w - rd) : 0;
    uint32_t take = avail < (uint64_t)frames ? (uint32_t)avail : frames;
    uint32_t mask = r->capacity - 1;
    for (uint32_t i = 0; i < take; i++) {
        size_t base = (size_t)((rd + i) & mask) * 2;
        left[i] = r->buf[base];
        right[i] = r->buf[base + 1];
    }
    if (take > 0) {
        atomic_store_explicit(&r->read, rd + take, memory_order_release);
    }
    if (take < frames) {
        memset(left + take, 0, (size_t)(frames - take) * sizeof(float));
        memset(right + take, 0, (size_t)(frames - take) * sizeof(float));
        atomic_fetch_add_explicit(&r->underruns, 1, memory_order_relaxed);
    }
    return take;
}

static inline uint32_t ntaudio_ring_read_planar_stereo(ntaudio_ring *r, float *left, float *right, uint32_t frames) {
    return ntaudio_ring_read_planar_stereo_pos(r, left, right, frames, NULL);
}

/*
 * Mono reader (used by AVAudioSourceNode per-emitter mono streams).
 */
static inline uint32_t ntaudio_ring_read_mono(ntaudio_ring *r, float *mono, uint32_t frames) {
    if (frames == 0) {
        return 0;
    }
    if (!r || !r->buf || r->capacity == 0 || r->channels != 1) {
        memset(mono, 0, (size_t)frames * sizeof(float));
        return 0;
    }
    uint64_t w = atomic_load_explicit(&r->write, memory_order_acquire);
    uint64_t rd = atomic_load_explicit(&r->read, memory_order_relaxed);
    uint64_t avail = (w >= rd) ? (w - rd) : 0;
    uint32_t take = avail < (uint64_t)frames ? (uint32_t)avail : frames;
    uint32_t mask = r->capacity - 1;
    if (take > 0) {
        uint32_t idx = (uint32_t)(rd & mask);
        uint32_t first = r->capacity - idx;
        if (first > take) {
            first = take;
        }
        memcpy(mono, r->buf + idx, (size_t)first * sizeof(float));
        if (take > first) {
            memcpy(mono + first, r->buf, (size_t)(take - first) * sizeof(float));
        }
        atomic_store_explicit(&r->read, rd + take, memory_order_release);
    }
    if (take < frames) {
        memset(mono + take, 0, (size_t)(frames - take) * sizeof(float));
        atomic_fetch_add_explicit(&r->underruns, 1, memory_order_relaxed);
    }
    return take;
}

#endif /* NTAUDIO_RING_H */
