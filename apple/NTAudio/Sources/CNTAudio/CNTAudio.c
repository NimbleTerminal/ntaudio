/*
 * Copyright (c) 2026 Neomantra Corp.
 * SPDX-License-Identifier: MIT
 */

#include "include/CNTAudio.h"
#include "../../../../output/apple/ntaudio.h"
#include "../../../../input/apple/ntaudio_capture.h"

#include <stdatomic.h>
#include <string.h>

#define CNTAUDIO_MAX_STREAMS 64
#define CNTAUDIO_UNITY_BITS  0x3F800000u /* IEEE-754 float 1.0f */

static _Atomic uint64_t g_played_frames       = 0;
static _Atomic uint64_t g_clock_reset_gen     = 0;
static _Atomic uint64_t g_clock_seq           = 0;
static _Atomic uint64_t g_clock_min_valid_seq = 0;
static _Atomic uint64_t g_last_flushed_seq    = 0;
static _Atomic uint64_t g_clock_read_pos      = 0;
static _Atomic uint64_t g_clock_host_time     = 0;
static _Atomic uint64_t g_clock_snap_gen      = 0;
static _Atomic uint64_t g_clock_ring_epoch    = 0;
static _Atomic int      g_clock_valid         = 0;
static atomic_flag      g_flush_busy          = ATOMIC_FLAG_INIT;
static _Atomic int64_t  g_last_rate_hz        = 0;
static _Atomic uint64_t g_telemetry_epoch     = 0;
static _Atomic int      g_interrupted         = 0;
static _Atomic uint64_t g_next_owner_id       = 1;
static atomic_flag      g_int_lock            = ATOMIC_FLAG_INIT;
static uint64_t         g_int_owners[16];
static int              g_unowned_interrupted = 0;
static _Atomic int      g_force_contention    = 0;
static _Atomic int      g_force_acquire_fail  = 0;
/* Each boost slot packs ((uint64_t)stream_id << 32) | (uint64_t)boost_bits into
 * a single atomic 64-bit word (0 == empty), making realtime boost lookups 100%
 * wait-free with zero seqlock retries or contention fallbacks. */
static _Atomic uint64_t g_boost_slots[CNTAUDIO_MAX_STREAMS];

/* Invalidates prior clock snapshots from the control side without touching
 * g_clock_seq (keeping g_clock_seq strictly single-writer on the master render thread).
 * Bumping g_clock_reset_gen before reading g_clock_seq also rejects any render
 * callback that read its ring cursor prior to invalidation before bumping g_clock_seq. */
static inline void cntaudio_invalidate_clock_snapshot(void) {
    atomic_fetch_add_explicit(&g_clock_reset_gen, 1, memory_order_acq_rel);
    uint64_t cur = atomic_load_explicit(&g_clock_seq, memory_order_acquire);
    uint64_t min_next = (cur & 1ULL) ? (cur + 3ULL) : (cur + 2ULL);
    atomic_store_explicit(&g_clock_min_valid_seq, min_next, memory_order_release);
    atomic_store_explicit(&g_last_flushed_seq, 0, memory_order_release);
}

static inline uint32_t cntaudio_float_to_bits(float v) {
    uint32_t bits;
    memcpy(&bits, &v, sizeof(bits));
    return bits;
}

static inline float cntaudio_bits_to_float(uint32_t bits) {
    float v;
    memcpy(&v, &bits, sizeof(v));
    return v;
}

static inline float cntaudio_lookup_stream_boost(uint32_t stream_id) {
    if (stream_id == 0) {
        return 1.0f;
    }
    for (int i = 0; i < CNTAUDIO_MAX_STREAMS; i++) {
        uint64_t packed = atomic_load_explicit(&g_boost_slots[i], memory_order_acquire);
        if ((uint32_t)(packed >> 32) == stream_id) {
            return cntaudio_bits_to_float((uint32_t)(packed & 0xFFFFFFFFULL));
        }
    }
    return 1.0f;
}

uint32_t cntaudio_pull_master_stereo_timed(float *left, float *right, uint32_t frames, uint64_t host_time, uint64_t cycle_token) {
    if (frames == 0) {
        return 0;
    }
    uint64_t rgen = atomic_load_explicit(&g_clock_reset_gen, memory_order_acquire);
    uint64_t read_before = 0;
    uint64_t ring_epoch = 0;
    int has_ring = 0;
    uint32_t got = ntaudio_read_master_planar_stereo_pos_epoch_timed(left, right, frames, &read_before, &has_ring, &ring_epoch, cycle_token);
    if (got > 0) {
        atomic_fetch_add_explicit(&g_played_frames, (uint64_t)got, memory_order_release);
    }
    if (has_ring && ring_epoch != 0) {
        /* Pair the exact ring cursor at frame 0 of this render block (`read_before`)
         * with `host_time` (the presentation host timestamp of frame 0). When
         * `host_time == 0` (offline manual rendering where hostTimeValid is false),
         * record `read_before + got` so manual render flushes reflect all rendered frames. */
        uint64_t sample_pos = (host_time != 0) ? read_before : (read_before + (uint64_t)got);
        atomic_fetch_add_explicit(&g_clock_seq, 1, memory_order_acq_rel);
        atomic_store_explicit(&g_clock_read_pos, sample_pos, memory_order_relaxed);
        atomic_store_explicit(&g_clock_host_time, host_time, memory_order_relaxed);
        atomic_store_explicit(&g_clock_snap_gen, rgen, memory_order_relaxed);
        atomic_store_explicit(&g_clock_ring_epoch, ring_epoch, memory_order_relaxed);
        atomic_store_explicit(&g_clock_valid, 1, memory_order_relaxed);
        atomic_fetch_add_explicit(&g_clock_seq, 1, memory_order_release);
    }
    return got;
}

uint32_t cntaudio_pull_master_stereo(float *left, float *right, uint32_t frames, uint64_t host_time) {
    return cntaudio_pull_master_stereo_timed(left, right, frames, host_time, host_time);
}

uint32_t cntaudio_pull_stream_mono_timed(uint32_t stream_id, float *mono, uint32_t frames, uint64_t cycle_token) {
    if (frames == 0) {
        return 0;
    }
    uint32_t got = ntaudio_read_stream_mono_timed(stream_id, mono, frames, cycle_token);
    if (got > 0) {
        float boost = cntaudio_lookup_stream_boost(stream_id);
        if (boost != 1.0f) {
            for (uint32_t i = 0; i < got; i++) {
                mono[i] *= boost;
            }
        }
    }
    return got;
}

int cntaudio_acquire_stream_ring(uint32_t stream_id) {
    if (atomic_load_explicit(&g_force_acquire_fail, memory_order_acquire) != 0) {
        return 0;
    }
    return ntaudio_ensure_stream_ring(stream_id);
}

void cntaudio_force_stream_acquire_failure_for_testing(int force) {
    atomic_store_explicit(&g_force_acquire_fail, force != 0 ? 1 : 0, memory_order_release);
}

void cntaudio_set_stream_boost(uint32_t stream_id, float boost) {
    if (stream_id == 0) {
        return;
    }
    if (!(boost >= 0.0f)) {
        boost = 0.0f;
    } else if (boost > 4.0f) {
        boost = 4.0f;
    }
    uint32_t bits = cntaudio_float_to_bits(boost);
    uint64_t target = ((uint64_t)stream_id << 32) | (uint64_t)bits;
    for (int i = 0; i < CNTAUDIO_MAX_STREAMS; i++) {
        uint64_t cur = atomic_load_explicit(&g_boost_slots[i], memory_order_acquire);
        while ((uint32_t)(cur >> 32) == stream_id) {
            if (cur == target) {
                return;
            }
            if (atomic_compare_exchange_weak_explicit(
                    &g_boost_slots[i],
                    &cur,
                    target,
                    memory_order_release,
                    memory_order_acquire)) {
                return;
            }
        }
    }
    if (bits == CNTAUDIO_UNITY_BITS) {
        return;
    }
    for (int i = 0; i < CNTAUDIO_MAX_STREAMS; i++) {
        uint64_t expected = 0;
        if (atomic_compare_exchange_strong_explicit(
                &g_boost_slots[i],
                &expected,
                target,
                memory_order_release,
                memory_order_acquire)) {
            return;
        }
        while ((uint32_t)(expected >> 32) == stream_id) {
            if (expected == target) {
                return;
            }
            if (atomic_compare_exchange_weak_explicit(
                    &g_boost_slots[i],
                    &expected,
                    target,
                    memory_order_release,
                    memory_order_acquire)) {
                return;
            }
        }
    }
}

void cntaudio_clear_stream_boost(uint32_t stream_id) {
    if (stream_id == 0) {
        return;
    }
    for (int i = 0; i < CNTAUDIO_MAX_STREAMS; i++) {
        uint64_t cur = atomic_load_explicit(&g_boost_slots[i], memory_order_acquire);
        while ((uint32_t)(cur >> 32) == stream_id) {
            if (atomic_compare_exchange_weak_explicit(
                    &g_boost_slots[i],
                    &cur,
                    0ULL,
                    memory_order_release,
                    memory_order_acquire)) {
                break;
            }
        }
    }
}

int cntaudio_try_copy_emitters(cntaudio_emitter *dst, uint32_t max_count, uint32_t *out_count, uint64_t *out_generation) {
    if (atomic_load_explicit(&g_force_contention, memory_order_acquire) != 0) {
        if (out_count) *out_count = 0;
        if (out_generation) *out_generation = 0;
        return -1;
    }
    return ntaudio_try_copy_emitters((ntaudio_emitter *)dst, max_count, out_count, out_generation);
}

void cntaudio_force_emitter_contention_for_testing(int force) {
    atomic_store_explicit(&g_force_contention, force != 0 ? 1 : 0, memory_order_release);
}

uint32_t cntaudio_copy_emitters(cntaudio_emitter *dst, uint32_t max_count, uint64_t *generation) {
    return ntaudio_copy_emitters((ntaudio_emitter *)dst, max_count, generation);
}

const cntaudio_emitter *cntaudio_read_emitters(uint32_t *count, uint64_t *generation) {
    return (const cntaudio_emitter *)ntaudio_emitters(count, generation);
}

void cntaudio_set_output_format(double sample_rate, uint32_t max_frames) {
    int64_t sr_hz = (sample_rate > 0.0 && sample_rate < 1e9) ? (int64_t)(sample_rate + 0.5) : 0;
    int rate_changed = 0;
    if (sr_hz > 0) {
        int64_t prev = atomic_exchange_explicit(&g_last_rate_hz, sr_hz, memory_order_acq_rel);
        rate_changed = (prev != 0 && prev != sr_hz) ? 1 : 0;
    }
    if (rate_changed) {
        atomic_fetch_add_explicit(&g_telemetry_epoch, 1, memory_order_acq_rel);
        cntaudio_invalidate_clock_snapshot();
    }
    ntaudio_set_output_format(sample_rate, max_frames);
    if (rate_changed) {
        atomic_fetch_add_explicit(&g_telemetry_epoch, 1, memory_order_acq_rel);
    }
}

void cntaudio_set_output_latency_ns(int64_t latency_ns) {
    ntaudio_set_output_latency_ns(latency_ns);
}

void cntaudio_flush_clock_telemetry(void) {
    if (atomic_load_explicit(&g_interrupted, memory_order_acquire) != 0) {
        return;
    }
    /* Non-blocking serialization so concurrent 8 ms timer and 90 Hz head-pose
     * flushes never deliver snapshots out of order: */
    if (atomic_flag_test_and_set_explicit(&g_flush_busy, memory_order_acquire)) {
        return;
    }
    uint64_t e1 = atomic_load_explicit(&g_telemetry_epoch, memory_order_acquire);
    uint64_t rgen1 = atomic_load_explicit(&g_clock_reset_gen, memory_order_acquire);
    uint64_t min_seq = atomic_load_explicit(&g_clock_min_valid_seq, memory_order_acquire);
    uint64_t snap_seq = 0;
    uint64_t sample_pos = 0;
    uint64_t ht = 0;
    uint64_t snap_rgen = 0;
    uint64_t snap_ring_epoch = 0;
    int valid = 0;
    int ok = 0;
    for (int attempt = 0; attempt < 64; attempt++) {
        uint64_t s1 = atomic_load_explicit(&g_clock_seq, memory_order_acquire);
        if (s1 & 1) {
            continue;
        }
        sample_pos = atomic_load_explicit(&g_clock_read_pos, memory_order_relaxed);
        ht = atomic_load_explicit(&g_clock_host_time, memory_order_relaxed);
        snap_rgen = atomic_load_explicit(&g_clock_snap_gen, memory_order_relaxed);
        snap_ring_epoch = atomic_load_explicit(&g_clock_ring_epoch, memory_order_relaxed);
        valid = atomic_load_explicit(&g_clock_valid, memory_order_relaxed);
        atomic_thread_fence(memory_order_acquire);
        uint64_t s2 = atomic_load_explicit(&g_clock_seq, memory_order_acquire);
        if (s1 == s2) {
            snap_seq = s1;
            ok = 1;
            break;
        }
    }
    if (!ok || !valid || snap_seq == 0 || snap_seq < min_seq || snap_rgen != rgen1 || snap_ring_epoch == 0) {
        atomic_flag_clear_explicit(&g_flush_busy, memory_order_release);
        return;
    }
    uint64_t last_flushed = atomic_load_explicit(&g_last_flushed_seq, memory_order_relaxed);
    if (snap_seq <= last_flushed) {
        atomic_flag_clear_explicit(&g_flush_busy, memory_order_release);
        return;
    }
    uint64_t cur_read = 0;
    uint64_t cur_ring_epoch = 0;
    if (!ntaudio_master_ring_read_pos_epoch(&cur_read, &cur_ring_epoch) || cur_ring_epoch != snap_ring_epoch || sample_pos > cur_read) {
        atomic_flag_clear_explicit(&g_flush_busy, memory_order_release);
        return;
    }
    uint64_t e2 = atomic_load_explicit(&g_telemetry_epoch, memory_order_acquire);
    uint64_t rgen2 = atomic_load_explicit(&g_clock_reset_gen, memory_order_acquire);
    if (e1 != e2 || rgen1 != rgen2 || atomic_load_explicit(&g_interrupted, memory_order_acquire) != 0) {
        atomic_flag_clear_explicit(&g_flush_busy, memory_order_release);
        return;
    }
    atomic_store_explicit(&g_last_flushed_seq, snap_seq, memory_order_relaxed);
    ntaudio_report_played_epoch(sample_pos, ht, snap_ring_epoch);
    atomic_flag_clear_explicit(&g_flush_busy, memory_order_release);
}

void cntaudio_prepare_start_telemetry(void) {
    atomic_fetch_add_explicit(&g_telemetry_epoch, 1, memory_order_acq_rel);
    atomic_store_explicit(&g_force_contention, 0, memory_order_release);
    atomic_store_explicit(&g_played_frames, 0, memory_order_relaxed);
    atomic_store_explicit(&g_last_rate_hz, 0, memory_order_relaxed);
    cntaudio_invalidate_clock_snapshot();
    atomic_fetch_add_explicit(&g_telemetry_epoch, 1, memory_order_acq_rel);
    for (int i = 0; i < CNTAUDIO_MAX_STREAMS; i++) {
        atomic_store_explicit(&g_boost_slots[i], 0ULL, memory_order_release);
    }
}

void cntaudio_reset_telemetry(void) {
    atomic_store_explicit(&g_force_acquire_fail, 0, memory_order_release);
    cntaudio_prepare_start_telemetry();
    cntaudio_clear_interruption_if_active();
}

static inline void cntaudio_lock_interruption(void) {
    while (atomic_flag_test_and_set_explicit(&g_int_lock, memory_order_acquire)) {
#if defined(__aarch64__) || defined(__arm__)
        __asm__ __volatile__("yield" ::: "memory");
#elif defined(__x86_64__) || defined(__i386__)
        __asm__ __volatile__("pause" ::: "memory");
#endif
    }
}

static inline void cntaudio_unlock_interruption(void) {
    atomic_flag_clear_explicit(&g_int_lock, memory_order_release);
}

uint64_t cntaudio_next_owner_id(void) {
    uint64_t id = atomic_fetch_add_explicit(&g_next_owner_id, 1, memory_order_relaxed);
    return id == 0 ? 1 : id;
}

void cntaudio_interruption_owned(uint64_t owner_id, int began) {
    if (!began) {
        cntaudio_clear_interruption_if_owned(owner_id);
        return;
    }
    cntaudio_lock_interruption();
    if (owner_id == 0) {
        g_unowned_interrupted = 1;
    } else {
        int exists = 0;
        int empty_slot = -1;
        for (int i = 0; i < 16; i++) {
            if (g_int_owners[i] == owner_id) {
                exists = 1;
                break;
            }
            if (empty_slot < 0 && g_int_owners[i] == 0) {
                empty_slot = i;
            }
        }
        if (!exists) {
            if (empty_slot >= 0) {
                g_int_owners[empty_slot] = owner_id;
            } else {
                g_unowned_interrupted = 1;
            }
        }
    }
    atomic_store_explicit(&g_interrupted, 1, memory_order_release);
    cntaudio_unlock_interruption();

    atomic_fetch_add_explicit(&g_telemetry_epoch, 1, memory_order_acq_rel);
    cntaudio_invalidate_clock_snapshot();
    ntaudio_interruption(1);
}

void cntaudio_clear_interruption_if_owned(uint64_t owner_id) {
    cntaudio_lock_interruption();
    int removed = 0;
    int any_left = 0;
    if (owner_id == 0) {
        if (g_unowned_interrupted != 0) {
            g_unowned_interrupted = 0;
            removed = 1;
        }
        for (int i = 0; i < 16; i++) {
            if (g_int_owners[i] != 0) {
                g_int_owners[i] = 0;
                removed = 1;
            }
        }
    } else {
        if (g_unowned_interrupted != 0) {
            g_unowned_interrupted = 0;
            removed = 1;
        }
        for (int i = 0; i < 16; i++) {
            if (g_int_owners[i] == owner_id) {
                g_int_owners[i] = 0;
                removed = 1;
            } else if (g_int_owners[i] != 0) {
                any_left = 1;
            }
        }
    }
    if (!removed || any_left) {
        cntaudio_unlock_interruption();
        return;
    }
    int was_interrupted = atomic_exchange_explicit(&g_interrupted, 0, memory_order_acq_rel);
    cntaudio_unlock_interruption();

    if (was_interrupted != 0) {
        atomic_fetch_add_explicit(&g_telemetry_epoch, 1, memory_order_acq_rel);
        cntaudio_invalidate_clock_snapshot();
        ntaudio_interruption(0);
        atomic_fetch_add_explicit(&g_telemetry_epoch, 1, memory_order_acq_rel);
    }
}

void cntaudio_interruption(int began) {
    if (began) {
        cntaudio_interruption_owned(0, 1);
    } else {
        cntaudio_clear_interruption_if_owned(0);
    }
}

void cntaudio_clear_interruption_if_active(void) {
    cntaudio_clear_interruption_if_owned(0);
}

int cntaudio_is_interrupted_for_testing(void) {
    return atomic_load_explicit(&g_interrupted, memory_order_acquire);
}

uint64_t cntaudio_master_underruns(void) {
    return ntaudio_master_ring_underruns();
}

uint64_t cntaudio_stream_underruns(uint32_t stream_id) {
    return ntaudio_stream_ring_underruns(stream_id);
}

uint64_t cntaudio_played_frames(void) {
    return atomic_load_explicit(&g_played_frames, memory_order_acquire);
}

int cntaudio_pcm_write_f32(uint32_t source_id, const float *interleaved, uint32_t frames, uint32_t channels, uint64_t generation, int64_t pts_ns, uint32_t discontinuity) {
    return ntaudio_pcm_write_f32(source_id, (float *)interleaved, frames, channels, generation, pts_ns, discontinuity);
}

void cntaudio_pcm_flush(uint32_t source_id, uint64_t generation) {
    ntaudio_pcm_flush(source_id, generation);
}

void cntaudio_pcm_set_paused(uint32_t source_id, int paused) {
    ntaudio_pcm_set_paused(source_id, paused);
}

void cntaudio_pcm_set_gain(uint32_t source_id, float gain) {
    ntaudio_pcm_set_gain(source_id, gain);
}

int cntaudio_pcm_audible_time_ns(uint32_t source_id, int64_t *pts_ns_out, uint64_t *gen_out) {
    return ntaudio_pcm_audible_time_ns(source_id, pts_ns_out, gen_out);
}

uint32_t cntaudio_capture_write_f32(const float *interleaved, uint32_t frames, uint32_t channels) {
    return ntaudio_capture_write_f32(interleaved, frames, channels);
}

uint32_t cntaudio_capture_write_planar_f32(const float *ch0, const float *ch1, uint32_t frames, uint32_t channels) {
    return ntaudio_capture_write_planar_f32(ch0, ch1, frames, channels);
}

void cntaudio_capture_set_host_callbacks(
    cntaudio_capture_start_fn   on_start,
    cntaudio_capture_stop_fn    on_pause,
    cntaudio_capture_stop_fn    on_close,
    cntaudio_capture_release_fn on_release,
    void                       *user_data
) {
    ntaudio_capture_set_host_callbacks(on_start, on_pause, on_close, on_release, user_data);
}

void cntaudio_capture_clear_host_callbacks_if(void *expected_user_data) {
    ntaudio_capture_clear_host_callbacks_if(expected_user_data);
}

int cntaudio_capture_is_current_host(void *user_data) {
    return ntaudio_capture_is_current_host(user_data);
}

int cntaudio_capture_has_current_host(void) {
    return ntaudio_capture_has_current_host();
}

void cntaudio_capture_set_format(double sample_rate, uint32_t channels) {
    ntaudio_capture_set_format(sample_rate, channels);
}

void cntaudio_capture_set_format_from(void *host_user_data, double sample_rate, uint32_t channels) {
    ntaudio_capture_set_format_from(host_user_data, sample_rate, channels);
}

void cntaudio_capture_set_state(uint32_t state_code) {
    ntaudio_capture_set_state(state_code);
}

void cntaudio_capture_set_state_from(void *host_user_data, uint32_t state_code) {
    ntaudio_capture_set_state_from(host_user_data, state_code);
}

void cntaudio_capture_notify_host_started_from(void *host_user_data) {
    ntaudio_capture_notify_host_started_from(host_user_data);
}
