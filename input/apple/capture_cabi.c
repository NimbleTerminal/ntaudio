/*
 * Copyright (c) 2026 Neomantra Corp.
 * SPDX-License-Identifier: MIT
 */

//go:build (darwin || ios) && cgo

#include <math.h>
#include <stdatomic.h>
#include <string.h>
#include "../../internal/cring/ntaudio_ring.h"
#include "ntaudio_capture.h"

static _Atomic(ntaudio_ring *) g_cap_ring           = NULL;
static _Atomic uint64_t        g_cap_active_writers = 0;
static _Atomic uint64_t        g_cap_frames         = 0;
static _Atomic uint32_t        g_cap_peak_l_bits    = 0;
static _Atomic uint32_t        g_cap_peak_r_bits    = 0;
static _Atomic uint32_t        g_cap_rms_l_bits     = 0;
static _Atomic uint32_t        g_cap_rms_r_bits     = 0;

#define NTAUDIO_CAP_HOST_SLOTS 16

typedef struct {
    ntaudio_capture_start_fn   on_start;
    ntaudio_capture_stop_fn    on_pause;
    ntaudio_capture_stop_fn    on_close;
    ntaudio_capture_release_fn on_release;
    void                      *udata;
    uint32_t                   refs;
} ntaudio_cap_host_slot;

static atomic_flag           g_cap_host_lock = ATOMIC_FLAG_INIT;
static ntaudio_cap_host_slot g_cap_host_slots[NTAUDIO_CAP_HOST_SLOTS];
static int                   g_cap_cur_slot  = -1;
static _Atomic(void *)       g_cap_cur_udata = NULL;

static inline void ntaudio_cap_spin_pause(void) {
#if defined(__aarch64__) || defined(__arm__)
    __asm__ __volatile__("yield" ::: "memory");
#elif defined(__x86_64__) || defined(__i386__)
    __asm__ __volatile__("pause" ::: "memory");
#else
    atomic_signal_fence(memory_order_seq_cst);
#endif
}

static inline uint32_t ntaudio_cap_f32_bits(float v) {
    uint32_t b = 0;
    memcpy(&b, &v, sizeof(uint32_t));
    return b;
}

static inline void ntaudio_cap_lock_host(void) {
    while (atomic_flag_test_and_set_explicit(&g_cap_host_lock, memory_order_acquire)) {
        ntaudio_cap_spin_pause();
    }
}

static inline void ntaudio_cap_unlock_host(void) {
    atomic_flag_clear_explicit(&g_cap_host_lock, memory_order_release);
}

static void ntaudio_cap_release_slot_locked(
    int                         idx,
    ntaudio_capture_release_fn *out_rel,
    void                      **out_udata
) {
    *out_rel = NULL;
    *out_udata = NULL;
    if (idx < 0 || idx >= NTAUDIO_CAP_HOST_SLOTS) {
        return;
    }
    ntaudio_cap_host_slot *slot = &g_cap_host_slots[idx];
    if (slot->refs == 0) {
        return;
    }
    slot->refs--;
    if (slot->refs == 0) {
        *out_rel = slot->on_release;
        *out_udata = slot->udata;
        memset(slot, 0, sizeof(*slot));
    }
}

void ntaudio_capture_set_host_callbacks(
    ntaudio_capture_start_fn   on_start,
    ntaudio_capture_stop_fn    on_pause,
    ntaudio_capture_stop_fn    on_close,
    ntaudio_capture_release_fn on_release,
    void                      *user_data
) {
    ntaudio_capture_release_fn old_rel = NULL;
    void *old_udata = NULL;
    ntaudio_capture_release_fn dup_rel = NULL;
    void *dup_udata = NULL;

    ntaudio_cap_lock_host();
    if (g_cap_cur_slot >= 0 && user_data != NULL && g_cap_host_slots[g_cap_cur_slot].udata == user_data) {
        ntaudio_cap_host_slot *cur = &g_cap_host_slots[g_cap_cur_slot];
        cur->on_start = on_start;
        cur->on_pause = on_pause;
        cur->on_close = on_close;
        if (cur->on_release != NULL && on_release != NULL) {
            dup_rel = on_release;
            dup_udata = user_data;
        } else if (on_release != NULL) {
            cur->on_release = on_release;
        }
    } else {
        if (g_cap_cur_slot >= 0) {
            int old_idx = g_cap_cur_slot;
            g_cap_cur_slot = -1;
            atomic_store_explicit(&g_cap_cur_udata, NULL, memory_order_release);
            ntaudio_cap_release_slot_locked(old_idx, &old_rel, &old_udata);
        }
        if (on_start != NULL || on_pause != NULL || on_close != NULL || user_data != NULL) {
            int free_idx = -1;
            for (int i = 0; i < NTAUDIO_CAP_HOST_SLOTS; i++) {
                if (g_cap_host_slots[i].refs == 0) {
                    free_idx = i;
                    break;
                }
            }
            if (free_idx >= 0) {
                g_cap_host_slots[free_idx].on_start = on_start;
                g_cap_host_slots[free_idx].on_pause = on_pause;
                g_cap_host_slots[free_idx].on_close = on_close;
                g_cap_host_slots[free_idx].on_release = on_release;
                g_cap_host_slots[free_idx].udata = user_data;
                g_cap_host_slots[free_idx].refs = 1;
                g_cap_cur_slot = free_idx;
                atomic_store_explicit(&g_cap_cur_udata, user_data, memory_order_release);
            } else if (on_release != NULL) {
                dup_rel = on_release;
                dup_udata = user_data;
            }
        }
    }
    ntaudio_cap_unlock_host();

    if (old_rel) {
        old_rel(old_udata);
    }
    if (dup_rel) {
        dup_rel(dup_udata);
    }
}

void ntaudio_capture_clear_host_callbacks_if(void *expected_user_data) {
    ntaudio_capture_release_fn old_rel = NULL;
    void *old_udata = NULL;

    ntaudio_cap_lock_host();
    if (g_cap_cur_slot >= 0 && g_cap_host_slots[g_cap_cur_slot].udata == expected_user_data) {
        int old_idx = g_cap_cur_slot;
        g_cap_cur_slot = -1;
        atomic_store_explicit(&g_cap_cur_udata, NULL, memory_order_release);
        ntaudio_cap_release_slot_locked(old_idx, &old_rel, &old_udata);
    }
    ntaudio_cap_unlock_host();

    if (old_rel) {
        old_rel(old_udata);
    }
}

int ntaudio_capture_is_current_host(void *user_data) {
    if (user_data == NULL) {
        return 0;
    }
    return (atomic_load_explicit(&g_cap_cur_udata, memory_order_acquire) == user_data) ? 1 : 0;
}

int ntaudio_capture_has_current_host(void) {
    ntaudio_cap_lock_host();
    int has = (g_cap_cur_slot >= 0) ? 1 : 0;
    ntaudio_cap_unlock_host();
    return has;
}

void ntaudio_capture_set_format_from(void *host_user_data, double sample_rate, uint32_t channels) {
    if (host_user_data != NULL && !ntaudio_capture_is_current_host(host_user_data)) {
        return;
    }
    ntaudio_capture_set_format(sample_rate, channels);
}

void ntaudio_capture_set_state_from(void *host_user_data, uint32_t state_code) {
    if (host_user_data != NULL && !ntaudio_capture_is_current_host(host_user_data)) {
        return;
    }
    ntaudio_capture_set_state(state_code);
}

void ntaudio_capture_notify_host_started_from(void *host_user_data) {
    if (host_user_data != NULL && !ntaudio_capture_is_current_host(host_user_data)) {
        return;
    }
    ntaudio_capture_notify_host_started();
}

int ntaudio_internal_invoke_host_start(double sample_rate, uint32_t channels, int echo_cancellation, int *out_has_host) {
    ntaudio_cap_lock_host();
    int idx = g_cap_cur_slot;
    ntaudio_capture_start_fn fn = (idx >= 0) ? g_cap_host_slots[idx].on_start : NULL;
    void *udata = (idx >= 0) ? g_cap_host_slots[idx].udata : NULL;
    if (fn) {
        g_cap_host_slots[idx].refs++;
    }
    ntaudio_cap_unlock_host();

    if (!fn) {
        if (out_has_host) *out_has_host = 0;
        return 0;
    }
    if (out_has_host) *out_has_host = 1;
    int rc = fn(sample_rate, channels, echo_cancellation, udata);

    ntaudio_capture_release_fn rel = NULL;
    void *rel_udata = NULL;
    ntaudio_cap_lock_host();
    ntaudio_cap_release_slot_locked(idx, &rel, &rel_udata);
    ntaudio_cap_unlock_host();
    if (rel) {
        rel(rel_udata);
    }
    return rc;
}

void ntaudio_internal_invoke_host_pause(void) {
    ntaudio_cap_lock_host();
    int idx = g_cap_cur_slot;
    ntaudio_capture_stop_fn fn = (idx >= 0) ? g_cap_host_slots[idx].on_pause : NULL;
    void *udata = (idx >= 0) ? g_cap_host_slots[idx].udata : NULL;
    if (fn) {
        g_cap_host_slots[idx].refs++;
    }
    ntaudio_cap_unlock_host();

    if (!fn) {
        return;
    }
    fn(udata);

    ntaudio_capture_release_fn rel = NULL;
    void *rel_udata = NULL;
    ntaudio_cap_lock_host();
    ntaudio_cap_release_slot_locked(idx, &rel, &rel_udata);
    ntaudio_cap_unlock_host();
    if (rel) {
        rel(rel_udata);
    }
}

void ntaudio_internal_invoke_host_close(void) {
    ntaudio_cap_lock_host();
    int idx = g_cap_cur_slot;
    ntaudio_capture_stop_fn fn = (idx >= 0) ? g_cap_host_slots[idx].on_close : NULL;
    void *udata = (idx >= 0) ? g_cap_host_slots[idx].udata : NULL;
    if (fn) {
        g_cap_host_slots[idx].refs++;
    }
    ntaudio_cap_unlock_host();

    if (!fn) {
        return;
    }
    fn(udata);

    ntaudio_capture_release_fn rel = NULL;
    void *rel_udata = NULL;
    ntaudio_cap_lock_host();
    ntaudio_cap_release_slot_locked(idx, &rel, &rel_udata);
    ntaudio_cap_unlock_host();
    if (rel) {
        rel(rel_udata);
    }
}

void ntaudio_internal_set_capture_ring(ntaudio_ring *r) {
    atomic_store_explicit(&g_cap_ring, r, memory_order_seq_cst);
}

void ntaudio_internal_wait_capture_writers(void) {
    atomic_thread_fence(memory_order_seq_cst);
    while (atomic_load_explicit(&g_cap_active_writers, memory_order_seq_cst) != 0) {
        ntaudio_cap_spin_pause();
    }
}

void ntaudio_internal_reset_capture_meters(void) {
    atomic_store_explicit(&g_cap_frames, 0, memory_order_release);
    atomic_store_explicit(&g_cap_peak_l_bits, 0, memory_order_release);
    atomic_store_explicit(&g_cap_peak_r_bits, 0, memory_order_release);
    atomic_store_explicit(&g_cap_rms_l_bits, 0, memory_order_release);
    atomic_store_explicit(&g_cap_rms_r_bits, 0, memory_order_release);
}

void ntaudio_internal_clear_capture_levels(void) {
    atomic_store_explicit(&g_cap_peak_l_bits, 0, memory_order_release);
    atomic_store_explicit(&g_cap_peak_r_bits, 0, memory_order_release);
    atomic_store_explicit(&g_cap_rms_l_bits, 0, memory_order_release);
    atomic_store_explicit(&g_cap_rms_r_bits, 0, memory_order_release);
}

uint64_t ntaudio_internal_capture_frames(void) {
    return atomic_load_explicit(&g_cap_frames, memory_order_acquire);
}

void ntaudio_internal_capture_levels(
    uint32_t *out_peak_l,
    uint32_t *out_peak_r,
    uint32_t *out_rms_l,
    uint32_t *out_rms_r
) {
    if (out_peak_l) *out_peak_l = atomic_load_explicit(&g_cap_peak_l_bits, memory_order_relaxed);
    if (out_peak_r) *out_peak_r = atomic_load_explicit(&g_cap_peak_r_bits, memory_order_relaxed);
    if (out_rms_l)  *out_rms_l  = atomic_load_explicit(&g_cap_rms_l_bits, memory_order_relaxed);
    if (out_rms_r)  *out_rms_r  = atomic_load_explicit(&g_cap_rms_r_bits, memory_order_relaxed);
}

static uint32_t ntaudio_capture_write_core(
    const float *interleaved,
    const float *planar_ch0,
    const float *planar_ch1,
    uint32_t     frames,
    uint32_t     channels
) {
    if (frames == 0 || (channels != 1 && channels != 2)) {
        return 0;
    }
    atomic_fetch_add_explicit(&g_cap_active_writers, 1, memory_order_seq_cst);
    ntaudio_ring *r = atomic_load_explicit(&g_cap_ring, memory_order_seq_cst);
    uint32_t take = 0;
    if (r && r->buf && r->capacity > 0 && (r->channels == 1 || r->channels == 2)) {
        uint64_t w = atomic_load_explicit(&r->write, memory_order_relaxed);
        uint64_t rd = atomic_load_explicit(&r->read, memory_order_acquire);
        uint64_t used = (w >= rd) ? (w - rd) : 0;
        uint64_t free_frames = (used < (uint64_t)r->capacity) ? ((uint64_t)r->capacity - used) : 0;
        take = (uint64_t)frames <= free_frames ? frames : (uint32_t)free_frames;
        uint32_t mask = r->capacity - 1;
        uint32_t dst_ch = r->channels;

        float peak_l = 0.0f, peak_r = 0.0f;
        double sum_sq_l = 0.0, sum_sq_r = 0.0;

        for (uint32_t i = 0; i < frames; i++) {
            float lv, rv;
            if (interleaved) {
                lv = ntaudio_ring_clamp_finite(interleaved[(size_t)i * channels]);
                rv = (channels > 1) ? ntaudio_ring_clamp_finite(interleaved[(size_t)i * channels + 1]) : lv;
            } else {
                lv = ntaudio_ring_clamp_finite(planar_ch0[i]);
                rv = (channels > 1 && planar_ch1) ? ntaudio_ring_clamp_finite(planar_ch1[i]) : lv;
            }
            float al = lv < 0.0f ? -lv : lv;
            float ar = rv < 0.0f ? -rv : rv;
            if (al > peak_l) peak_l = al;
            if (ar > peak_r) peak_r = ar;
            sum_sq_l += (double)lv * (double)lv;
            sum_sq_r += (double)rv * (double)rv;

            if (i < take) {
                size_t dst_idx = (size_t)((w + i) & mask) * dst_ch;
                if (dst_ch == 1) {
                    r->buf[dst_idx] = (channels > 1) ? (0.5f * (lv + rv)) : lv;
                } else {
                    r->buf[dst_idx] = lv;
                    r->buf[dst_idx + 1] = rv;
                }
            }
        }

        if (take > 0) {
            atomic_store_explicit(&r->write, w + take, memory_order_release);
            atomic_fetch_add_explicit(&g_cap_frames, (uint64_t)take, memory_order_release);
        }
        if (take < frames) {
            atomic_fetch_add_explicit(&r->overruns, (uint64_t)(frames - take), memory_order_relaxed);
        }

        float rms_l = (float)sqrt(sum_sq_l / (double)frames);
        float rms_r = (float)sqrt(sum_sq_r / (double)frames);
        atomic_store_explicit(&g_cap_peak_l_bits, ntaudio_cap_f32_bits(peak_l), memory_order_relaxed);
        atomic_store_explicit(&g_cap_peak_r_bits, ntaudio_cap_f32_bits(peak_r), memory_order_relaxed);
        atomic_store_explicit(&g_cap_rms_l_bits, ntaudio_cap_f32_bits(rms_l), memory_order_relaxed);
        atomic_store_explicit(&g_cap_rms_r_bits, ntaudio_cap_f32_bits(rms_r), memory_order_relaxed);
    }
    atomic_fetch_sub_explicit(&g_cap_active_writers, 1, memory_order_release);
    return take;
}

uint32_t ntaudio_capture_write_f32(const float *interleaved, uint32_t frames, uint32_t channels) {
    if (!interleaved) {
        return 0;
    }
    return ntaudio_capture_write_core(interleaved, NULL, NULL, frames, channels);
}

uint32_t ntaudio_capture_write_planar_f32(const float *ch0, const float *ch1, uint32_t frames, uint32_t channels) {
    if (!ch0) {
        return 0;
    }
    return ntaudio_capture_write_core(NULL, ch0, ch1, frames, channels);
}
