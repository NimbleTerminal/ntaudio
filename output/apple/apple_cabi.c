/*
 * Copyright (c) 2026 Neomantra Corp.
 * SPDX-License-Identifier: MIT
 */

//go:build (darwin || ios) && cgo

#include <stdatomic.h>
#include <stdlib.h>
#include <string.h>
#include "../../internal/cring/ntaudio_ring.h"
#include "ntaudio.h"

#define NTAUDIO_MAX_EMITTERS 64
#define NTAUDIO_EMITTER_WORDS (sizeof(ntaudio_emitter) / sizeof(uint32_t))

_Static_assert(sizeof(ntaudio_emitter) == 9 * sizeof(uint32_t), "ntaudio_emitter must be 9 uint32 words");

typedef struct {
    _Atomic uint64_t seq;
    _Atomic uint32_t counts[2];
    _Atomic uint64_t gens[2];
    _Atomic uint32_t words[2][NTAUDIO_MAX_EMITTERS][NTAUDIO_EMITTER_WORDS];
} ntaudio_emitter_table;

typedef struct {
    _Atomic uint64_t        seq;
    _Atomic uint32_t        id;
    _Atomic(ntaudio_ring *) ring;
} ntaudio_stream_slot;

typedef struct {
    _Atomic uint32_t id;
    _Atomic uint64_t underruns;
} ntaudio_saved_stream_underrun;

static _Atomic(ntaudio_ring *)          g_master_ring              = NULL;
static _Atomic uint64_t                 g_ring_epoch               = 1;
static _Atomic uint64_t                 g_write_commit_seq         = 0;
/* Single-writer seqlock mutated exclusively by ntaudio_read_master_planar_stereo_pos_epoch_timed: */
static _Atomic uint64_t                 g_master_cycle_seq         = 0;
static _Atomic uint64_t                 g_master_last_read_before  = 0;
static _Atomic uint64_t                 g_master_last_got          = 0;
static _Atomic uint64_t                 g_master_last_token        = 0;
static _Atomic uint64_t                 g_master_last_ring_epoch   = 0;
static _Atomic uint64_t                 g_saved_master_underruns   = 0;
static ntaudio_stream_slot              g_stream_slots[NTAUDIO_MAX_EMITTERS];
static ntaudio_saved_stream_underrun    g_saved_stream_underruns[NTAUDIO_MAX_EMITTERS];
static _Atomic(ntaudio_emitter_table *) g_emitter_tbl            = NULL;
static _Atomic uint64_t                 g_active_readers         = 0;
static _Thread_local ntaudio_emitter    tl_emitter_snap[NTAUDIO_MAX_EMITTERS];

static inline void ntaudio_spin_pause(void) {
#if defined(__aarch64__) || defined(__arm__)
    __asm__ __volatile__("yield" ::: "memory");
#elif defined(__x86_64__) || defined(__i386__)
    __asm__ __volatile__("pause" ::: "memory");
#else
    atomic_signal_fence(memory_order_seq_cst);
#endif
}

void ntaudio_internal_set_master_ring(ntaudio_ring *r) {
    atomic_fetch_add_explicit(&g_ring_epoch, 1, memory_order_acq_rel);
    atomic_store_explicit(&g_master_ring, r, memory_order_seq_cst);
    atomic_fetch_add_explicit(&g_ring_epoch, 1, memory_order_release);
}

void ntaudio_internal_commit_ring_writes(
    ntaudio_ring *mr,
    uint64_t mr_next,
    uint32_t stream_count,
    ntaudio_ring **srs,
    const uint64_t *sr_nexts
) {
    atomic_fetch_add_explicit(&g_write_commit_seq, 1, memory_order_acq_rel);
    if (mr) {
        ntaudio_ring_set_write(mr, mr_next);
    }
    for (uint32_t i = 0; i < stream_count; i++) {
        if (srs[i]) {
            ntaudio_ring_set_write(srs[i], sr_nexts[i]);
        }
    }
    atomic_fetch_add_explicit(&g_write_commit_seq, 1, memory_order_release);
}

uint64_t ntaudio_internal_ring_epoch(void) {
    return atomic_load_explicit(&g_ring_epoch, memory_order_acquire);
}

void ntaudio_internal_reset_saved_underruns(void) {
    atomic_store_explicit(&g_saved_master_underruns, 0, memory_order_release);
    for (int i = 0; i < NTAUDIO_MAX_EMITTERS; i++) {
        atomic_store_explicit(&g_saved_stream_underruns[i].underruns, 0, memory_order_relaxed);
        atomic_store_explicit(&g_saved_stream_underruns[i].id, 0, memory_order_release);
    }
}

void ntaudio_internal_save_master_underruns(uint64_t count) {
    if (count > 0) {
        atomic_fetch_add_explicit(&g_saved_master_underruns, count, memory_order_acq_rel);
    }
}

void ntaudio_internal_save_stream_underruns(uint32_t stream_id, uint64_t count) {
    if (stream_id == 0 || count == 0) {
        return;
    }
    for (int i = 0; i < NTAUDIO_MAX_EMITTERS; i++) {
        uint32_t cur = atomic_load_explicit(&g_saved_stream_underruns[i].id, memory_order_acquire);
        if (cur == stream_id) {
            atomic_fetch_add_explicit(&g_saved_stream_underruns[i].underruns, count, memory_order_acq_rel);
            return;
        }
    }
    for (int i = 0; i < NTAUDIO_MAX_EMITTERS; i++) {
        uint32_t expected = 0;
        if (atomic_compare_exchange_strong_explicit(
                &g_saved_stream_underruns[i].id,
                &expected,
                stream_id,
                memory_order_acq_rel,
                memory_order_acquire)) {
            atomic_store_explicit(&g_saved_stream_underruns[i].underruns, count, memory_order_release);
            return;
        }
        if (expected == stream_id) {
            atomic_fetch_add_explicit(&g_saved_stream_underruns[i].underruns, count, memory_order_acq_rel);
            return;
        }
    }
}

void ntaudio_internal_clear_saved_stream_underruns(uint32_t stream_id) {
    if (stream_id == 0) {
        return;
    }
    for (int i = 0; i < NTAUDIO_MAX_EMITTERS; i++) {
        uint32_t cur = atomic_load_explicit(&g_saved_stream_underruns[i].id, memory_order_acquire);
        if (cur == stream_id) {
            atomic_store_explicit(&g_saved_stream_underruns[i].underruns, 0, memory_order_relaxed);
            atomic_store_explicit(&g_saved_stream_underruns[i].id, 0, memory_order_release);
        }
    }
}

/* Stream-slot writers are serialized under Output.mu on the Go control side;
 * each slot carries its own odd/even seqlock counter so ntaudio_stream_ring
 * on the audio thread can never pair an old stream_id with a newly reused ring. */
void ntaudio_internal_remove_stream_ring(uint32_t stream_id) {
    if (stream_id == 0) {
        return;
    }
    for (int i = 0; i < NTAUDIO_MAX_EMITTERS; i++) {
        uint32_t cur = atomic_load_explicit(&g_stream_slots[i].id, memory_order_acquire);
        if (cur == stream_id) {
            atomic_fetch_add_explicit(&g_stream_slots[i].seq, 1, memory_order_acq_rel);
            atomic_store_explicit(&g_stream_slots[i].ring, NULL, memory_order_relaxed);
            atomic_store_explicit(&g_stream_slots[i].id, 0, memory_order_relaxed);
            atomic_fetch_add_explicit(&g_stream_slots[i].seq, 1, memory_order_seq_cst);
        }
    }
}

void ntaudio_internal_set_stream_ring(uint32_t stream_id, ntaudio_ring *r) {
    if (stream_id == 0) {
        return;
    }
    if (!r) {
        ntaudio_internal_remove_stream_ring(stream_id);
        return;
    }
    for (int i = 0; i < NTAUDIO_MAX_EMITTERS; i++) {
        uint32_t cur = atomic_load_explicit(&g_stream_slots[i].id, memory_order_acquire);
        if (cur == stream_id) {
            ntaudio_ring *prev = atomic_load_explicit(&g_stream_slots[i].ring, memory_order_relaxed);
            if (prev == r) {
                return;
            }
            atomic_fetch_add_explicit(&g_stream_slots[i].seq, 1, memory_order_acq_rel);
            atomic_store_explicit(&g_stream_slots[i].ring, r, memory_order_relaxed);
            atomic_fetch_add_explicit(&g_stream_slots[i].seq, 1, memory_order_release);
            return;
        }
    }
    for (int i = 0; i < NTAUDIO_MAX_EMITTERS; i++) {
        uint32_t cur = atomic_load_explicit(&g_stream_slots[i].id, memory_order_acquire);
        if (cur == 0) {
            atomic_fetch_add_explicit(&g_stream_slots[i].seq, 1, memory_order_acq_rel);
            atomic_store_explicit(&g_stream_slots[i].id, stream_id, memory_order_relaxed);
            atomic_store_explicit(&g_stream_slots[i].ring, r, memory_order_relaxed);
            atomic_fetch_add_explicit(&g_stream_slots[i].seq, 1, memory_order_release);
            return;
        }
    }
}

void ntaudio_internal_clear_stream_rings(void) {
    for (int i = 0; i < NTAUDIO_MAX_EMITTERS; i++) {
        uint32_t cur = atomic_load_explicit(&g_stream_slots[i].id, memory_order_relaxed);
        ntaudio_ring *prev = atomic_load_explicit(&g_stream_slots[i].ring, memory_order_relaxed);
        if (cur == 0 && prev == NULL) {
            continue;
        }
        atomic_fetch_add_explicit(&g_stream_slots[i].seq, 1, memory_order_acq_rel);
        atomic_store_explicit(&g_stream_slots[i].ring, NULL, memory_order_relaxed);
        atomic_store_explicit(&g_stream_slots[i].id, 0, memory_order_relaxed);
        atomic_fetch_add_explicit(&g_stream_slots[i].seq, 1, memory_order_seq_cst);
    }
}

void ntaudio_internal_wait_readers(void) {
    atomic_thread_fence(memory_order_seq_cst);
    while (atomic_load_explicit(&g_active_readers, memory_order_seq_cst) != 0) {
        ntaudio_spin_pause();
    }
}

void ntaudio_internal_enter_reader_for_test(void) {
    atomic_fetch_add_explicit(&g_active_readers, 1, memory_order_seq_cst);
}

void ntaudio_internal_exit_reader_for_test(void) {
    atomic_fetch_sub_explicit(&g_active_readers, 1, memory_order_release);
}

ntaudio_emitter_table *ntaudio_internal_emitter_table_alloc(void) {
    ntaudio_emitter_table *t = (ntaudio_emitter_table *)calloc(1, sizeof(ntaudio_emitter_table));
    if (t) {
        atomic_init(&t->seq, 0);
    }
    return t;
}

void ntaudio_internal_set_emitter_table(ntaudio_emitter_table *t) {
    atomic_store_explicit(&g_emitter_tbl, t, memory_order_seq_cst);
}

void ntaudio_internal_clear_emitter_table_if(ntaudio_emitter_table *expected) {
    ntaudio_emitter_table *cur = expected;
    atomic_compare_exchange_strong_explicit(&g_emitter_tbl, &cur, NULL, memory_order_seq_cst, memory_order_relaxed);
}

void ntaudio_internal_emitter_table_add_seq(ntaudio_emitter_table *t, uint64_t delta) {
    if (!t) return;
    atomic_fetch_add_explicit(&t->seq, delta, memory_order_acq_rel);
}

void ntaudio_internal_emitter_table_publish(ntaudio_emitter_table *t, const ntaudio_emitter *src, uint32_t count, uint64_t gen) {
    if (!t) return;
    if (count > NTAUDIO_MAX_EMITTERS) count = NTAUDIO_MAX_EMITTERS;
    uint64_t cur = atomic_load_explicit(&t->seq, memory_order_relaxed);
    uint64_t nextIdx = ((cur >> 1) + 1) & 1;
    atomic_fetch_add_explicit(&t->seq, 1, memory_order_acq_rel);
    atomic_store_explicit(&t->counts[nextIdx], count, memory_order_relaxed);
    atomic_store_explicit(&t->gens[nextIdx], gen, memory_order_relaxed);
    if (count > 0 && src) {
        for (uint32_t i = 0; i < count; i++) {
            uint32_t tmp[NTAUDIO_EMITTER_WORDS];
            memcpy(tmp, &src[i], sizeof(ntaudio_emitter));
            for (size_t w = 0; w < NTAUDIO_EMITTER_WORDS; w++) {
                atomic_store_explicit(&t->words[nextIdx][i][w], tmp[w], memory_order_relaxed);
            }
        }
    }
    atomic_fetch_add_explicit(&t->seq, 1, memory_order_release);
}

/* Realtime-safe pure C ABI accessors (never enter Go): */

static ntaudio_ring *ntaudio_lookup_stream_ring_slot(uint32_t stream_id, int *out_slot) {
    if (stream_id == 0) {
        return NULL;
    }
    for (int i = 0; i < NTAUDIO_MAX_EMITTERS; i++) {
        for (int attempt = 0; attempt < 1024; attempt++) {
            uint64_t s1 = atomic_load_explicit(&g_stream_slots[i].seq, memory_order_seq_cst);
            if (s1 & 1) {
                ntaudio_spin_pause();
                continue;
            }
            uint32_t cur = atomic_load_explicit(&g_stream_slots[i].id, memory_order_relaxed);
            ntaudio_ring *r = atomic_load_explicit(&g_stream_slots[i].ring, memory_order_relaxed);
            atomic_thread_fence(memory_order_acquire);
            uint64_t s2 = atomic_load_explicit(&g_stream_slots[i].seq, memory_order_acquire);
            if (s1 == s2) {
                if (cur == stream_id) {
                    if (out_slot) {
                        *out_slot = i;
                    }
                    return r;
                }
                break;
            }
        }
    }
    return NULL;
}

static ntaudio_ring *ntaudio_lookup_stream_ring(uint32_t stream_id) {
    return ntaudio_lookup_stream_ring_slot(stream_id, NULL);
}

uint32_t ntaudio_read_master_planar_stereo_pos_epoch_timed(
    float *left,
    float *right,
    uint32_t frames,
    uint64_t *out_read_before,
    int *out_has_ring,
    uint64_t *out_ring_epoch,
    uint64_t cycle_token
) {
    if (frames == 0) {
        if (out_has_ring) {
            *out_has_ring = 0;
        }
        if (out_ring_epoch) {
            *out_ring_epoch = 0;
        }
        return 0;
    }
    atomic_fetch_add_explicit(&g_active_readers, 1, memory_order_seq_cst);
    uint64_t ep = atomic_load_explicit(&g_ring_epoch, memory_order_acquire);
    ntaudio_ring *r = atomic_load_explicit(&g_master_ring, memory_order_seq_cst);
    uint32_t got = 0;
    if (!r) {
        if (out_has_ring) {
            *out_has_ring = 0;
        }
        if (out_ring_epoch) {
            *out_ring_epoch = 0;
        }
        memset(left, 0, (size_t)frames * sizeof(float));
        memset(right, 0, (size_t)frames * sizeof(float));
    } else {
        if (out_has_ring) {
            *out_has_ring = 1;
        }
        if (out_ring_epoch) {
            *out_ring_epoch = ep;
        }
        uint64_t read_before = 0;
        got = ntaudio_ring_read_planar_stereo_pos(r, left, right, frames, &read_before);
        if (out_read_before) {
            *out_read_before = read_before;
        }
        atomic_fetch_add_explicit(&g_master_cycle_seq, 1, memory_order_acq_rel);
        atomic_store_explicit(&g_master_last_read_before, read_before, memory_order_relaxed);
        atomic_store_explicit(&g_master_last_got, (uint64_t)got, memory_order_relaxed);
        atomic_store_explicit(&g_master_last_token, cycle_token, memory_order_relaxed);
        atomic_store_explicit(&g_master_last_ring_epoch, ep, memory_order_relaxed);
        atomic_fetch_add_explicit(&g_master_cycle_seq, 1, memory_order_release);
    }
    atomic_fetch_sub_explicit(&g_active_readers, 1, memory_order_release);
    return got;
}

uint32_t ntaudio_read_master_planar_stereo_pos_epoch(float *left, float *right, uint32_t frames, uint64_t *out_read_before, int *out_has_ring, uint64_t *out_ring_epoch) {
    return ntaudio_read_master_planar_stereo_pos_epoch_timed(left, right, frames, out_read_before, out_has_ring, out_ring_epoch, 0);
}

uint32_t ntaudio_read_master_planar_stereo_pos(float *left, float *right, uint32_t frames, uint64_t *out_read_before, int *out_has_ring) {
    return ntaudio_read_master_planar_stereo_pos_epoch_timed(left, right, frames, out_read_before, out_has_ring, NULL, 0);
}

uint32_t ntaudio_read_master_planar_stereo(float *left, float *right, uint32_t frames) {
    return ntaudio_read_master_planar_stereo_pos_epoch_timed(left, right, frames, NULL, NULL, NULL, 0);
}

static uint32_t ntaudio_read_stream_cycle_coupled(
    ntaudio_ring *sr,
    float *mono,
    uint32_t frames,
    uint64_t cycle_token
) {
    if (!sr || !sr->buf || sr->capacity == 0 || sr->channels != 1) {
        return ntaudio_ring_read_mono(sr, mono, frames);
    }
    uint64_t ep = atomic_load_explicit(&g_ring_epoch, memory_order_acquire);
    ntaudio_ring *mr = atomic_load_explicit(&g_master_ring, memory_order_seq_cst);
    if (!mr) {
        return ntaudio_ring_read_mono(sr, mono, frames);
    }

    uint64_t last_rb = 0;
    uint64_t last_got = 0;
    uint64_t last_tok = 0;
    uint64_t last_ep = 0;
    int cycle_consistent = 0;
    for (int attempt = 0; attempt < 256; attempt++) {
        uint64_t c1 = atomic_load_explicit(&g_master_cycle_seq, memory_order_acquire);
        if (c1 & 1) {
            ntaudio_spin_pause();
            continue;
        }
        last_rb = atomic_load_explicit(&g_master_last_read_before, memory_order_relaxed);
        last_got = atomic_load_explicit(&g_master_last_got, memory_order_relaxed);
        last_tok = atomic_load_explicit(&g_master_last_token, memory_order_relaxed);
        last_ep = atomic_load_explicit(&g_master_last_ring_epoch, memory_order_relaxed);
        atomic_thread_fence(memory_order_acquire);
        uint64_t c2 = atomic_load_explicit(&g_master_cycle_seq, memory_order_acquire);
        if (c1 == c2) {
            cycle_consistent = 1;
            break;
        }
    }
    if (!cycle_consistent) {
        return ntaudio_ring_read_mono(sr, mono, frames);
    }

    uint64_t mr_r = ntaudio_ring_get_read(mr);
    uint64_t cycle_mr_r = mr_r;
    int master_pulled_this_cycle = 0;
    uint64_t master_take = 0;

    if (last_ep == ep && last_tok == cycle_token) {
        master_pulled_this_cycle = 1;
        cycle_mr_r = last_rb;
        master_take = last_got;
    }

    uint64_t mr_w = 0;
    uint64_t sr_w = 0;
    int write_consistent = 0;
    for (int k = 0; k < 256; k++) {
        uint64_t w1 = atomic_load_explicit(&g_write_commit_seq, memory_order_acquire);
        if (w1 & 1) {
            ntaudio_spin_pause();
            continue;
        }
        mr_w = ntaudio_ring_get_write(mr);
        sr_w = ntaudio_ring_get_write(sr);
        atomic_thread_fence(memory_order_acquire);
        uint64_t w2 = atomic_load_explicit(&g_write_commit_seq, memory_order_acquire);
        if (w1 == w2) {
            write_consistent = 1;
            break;
        }
    }
    if (!write_consistent) {
        return ntaudio_ring_read_mono(sr, mono, frames);
    }

    uint64_t want = (mr_w >= cycle_mr_r) ? (mr_w - cycle_mr_r) : 0;
    uint64_t cap_want = want;
    if (master_pulled_this_cycle && master_take < cap_want) {
        cap_want = master_take;
    }
    uint32_t target_total = (cap_want < (uint64_t)frames) ? (uint32_t)cap_want : frames;

    uint64_t sr_r = ntaudio_ring_get_read(sr);
    uint64_t stream_avail = (sr_w >= sr_r) ? (sr_w - sr_r) : 0;
    if (stream_avail > want) {
        sr_r += (stream_avail - want);
        atomic_store_explicit(&sr->read, sr_r, memory_order_release);
        stream_avail = want;
    }

    uint32_t lead_zeros = 0;
    if (want > stream_avail) {
        uint64_t deficit = want - stream_avail;
        lead_zeros = (deficit < (uint64_t)target_total) ? (uint32_t)deficit : target_total;
    }
    uint32_t read_count = target_total - lead_zeros;
    if ((uint64_t)read_count > stream_avail) {
        read_count = (uint32_t)stream_avail;
    }

    if (lead_zeros > 0) {
        memset(mono, 0, (size_t)lead_zeros * sizeof(float));
    }
    if (read_count > 0) {
        uint32_t mask = sr->capacity - 1;
        uint32_t idx = (uint32_t)(sr_r & mask);
        uint32_t first = sr->capacity - idx;
        if (first > read_count) {
            first = read_count;
        }
        memcpy(mono + lead_zeros, sr->buf + idx, (size_t)first * sizeof(float));
        if (read_count > first) {
            memcpy(mono + lead_zeros + first, sr->buf, (size_t)(read_count - first) * sizeof(float));
        }
        atomic_store_explicit(&sr->read, sr_r + read_count, memory_order_release);
    }

    uint32_t delivered = lead_zeros + read_count;
    if (delivered < frames) {
        memset(mono + delivered, 0, (size_t)(frames - delivered) * sizeof(float));
        atomic_fetch_add_explicit(&sr->underruns, 1, memory_order_relaxed);
    }
    return delivered;
}

uint32_t ntaudio_read_stream_mono_timed(uint32_t stream_id, float *mono, uint32_t frames, uint64_t cycle_token) {
    if (frames == 0) {
        return 0;
    }
    if (cycle_token == 0) {
        memset(mono, 0, (size_t)frames * sizeof(float));
        return 0;
    }
    atomic_fetch_add_explicit(&g_active_readers, 1, memory_order_seq_cst);
    ntaudio_ring *r = ntaudio_lookup_stream_ring(stream_id);
    uint32_t got = 0;
    if (!r) {
        memset(mono, 0, (size_t)frames * sizeof(float));
    } else {
        got = ntaudio_read_stream_cycle_coupled(r, mono, frames, cycle_token);
    }
    atomic_fetch_sub_explicit(&g_active_readers, 1, memory_order_release);
    return got;
}

int ntaudio_master_ring_read_pos_epoch(uint64_t *out_read, uint64_t *out_ring_epoch) {
    atomic_fetch_add_explicit(&g_active_readers, 1, memory_order_seq_cst);
    uint64_t ep = atomic_load_explicit(&g_ring_epoch, memory_order_acquire);
    ntaudio_ring *r = atomic_load_explicit(&g_master_ring, memory_order_seq_cst);
    int ok = 0;
    if (r) {
        if (out_read) {
            *out_read = ntaudio_ring_get_read(r);
        }
        if (out_ring_epoch) {
            *out_ring_epoch = ep;
        }
        ok = 1;
    }
    atomic_fetch_sub_explicit(&g_active_readers, 1, memory_order_release);
    return ok;
}

int ntaudio_master_ring_read_pos(uint64_t *out_read) {
    return ntaudio_master_ring_read_pos_epoch(out_read, NULL);
}

uint64_t ntaudio_master_ring_underruns(void) {
    atomic_fetch_add_explicit(&g_active_readers, 1, memory_order_seq_cst);
    uint64_t saved = atomic_load_explicit(&g_saved_master_underruns, memory_order_acquire);
    ntaudio_ring *r = atomic_load_explicit(&g_master_ring, memory_order_seq_cst);
    uint64_t u = saved + (r ? ntaudio_ring_get_underruns(r) : 0);
    atomic_fetch_sub_explicit(&g_active_readers, 1, memory_order_release);
    return u;
}

uint64_t ntaudio_stream_ring_underruns(uint32_t stream_id) {
    atomic_fetch_add_explicit(&g_active_readers, 1, memory_order_seq_cst);
    uint64_t saved = 0;
    if (stream_id != 0) {
        for (int i = 0; i < NTAUDIO_MAX_EMITTERS; i++) {
            if (atomic_load_explicit(&g_saved_stream_underruns[i].id, memory_order_acquire) == stream_id) {
                saved = atomic_load_explicit(&g_saved_stream_underruns[i].underruns, memory_order_acquire);
                break;
            }
        }
    }
    ntaudio_ring *r = ntaudio_lookup_stream_ring(stream_id);
    uint64_t u = saved + (r ? ntaudio_ring_get_underruns(r) : 0);
    atomic_fetch_sub_explicit(&g_active_readers, 1, memory_order_release);
    return u;
}

int ntaudio_try_copy_emitters(ntaudio_emitter *dst, uint32_t max_count, uint32_t *out_count, uint64_t *out_generation) {
    atomic_fetch_add_explicit(&g_active_readers, 1, memory_order_seq_cst);
    ntaudio_emitter_table *t = atomic_load_explicit(&g_emitter_tbl, memory_order_seq_cst);
    if (!t) {
        atomic_fetch_sub_explicit(&g_active_readers, 1, memory_order_release);
        if (out_count) *out_count = 0;
        if (out_generation) *out_generation = 0;
        return 0;
    }
    for (int attempt = 0; attempt < 1024; attempt++) {
        uint64_t v1 = atomic_load_explicit(&t->seq, memory_order_acquire);
        if (v1 & 1) {
            ntaudio_spin_pause();
            continue;
        }
        uint64_t idx = (v1 >> 1) & 1;
        uint32_t c = atomic_load_explicit(&t->counts[idx], memory_order_relaxed);
        if (c > NTAUDIO_MAX_EMITTERS) c = NTAUDIO_MAX_EMITTERS;
        uint64_t g = atomic_load_explicit(&t->gens[idx], memory_order_relaxed);
        uint32_t copyN = c;
        if (copyN > max_count) copyN = max_count;
        if (dst && copyN > 0) {
            for (uint32_t i = 0; i < copyN; i++) {
                uint32_t tmp[NTAUDIO_EMITTER_WORDS];
                for (size_t w = 0; w < NTAUDIO_EMITTER_WORDS; w++) {
                    tmp[w] = atomic_load_explicit(&t->words[idx][i][w], memory_order_relaxed);
                }
                memcpy(&dst[i], tmp, sizeof(ntaudio_emitter));
            }
        }
        atomic_thread_fence(memory_order_acquire);
        uint64_t v2 = atomic_load_explicit(&t->seq, memory_order_acquire);
        if (v1 == v2) {
            atomic_fetch_sub_explicit(&g_active_readers, 1, memory_order_release);
            if (out_count) *out_count = copyN;
            if (out_generation) *out_generation = g;
            return 1;
        }
        ntaudio_spin_pause();
    }
    atomic_fetch_sub_explicit(&g_active_readers, 1, memory_order_release);
    if (out_count) *out_count = 0;
    if (out_generation) *out_generation = 0;
    return -1;
}

uint32_t ntaudio_copy_emitters(ntaudio_emitter *dst, uint32_t max_count, uint64_t *generation) {
    uint32_t n = 0;
    if (ntaudio_try_copy_emitters(dst, max_count, &n, generation) == 1) {
        return n;
    }
    if (generation) *generation = 0;
    return 0;
}

const ntaudio_emitter *ntaudio_emitters(uint32_t *count, uint64_t *generation) {
    uint64_t gen = 0;
    uint32_t n = 0;
    int st = ntaudio_try_copy_emitters(tl_emitter_snap, NTAUDIO_MAX_EMITTERS, &n, &gen);
    if (count) *count = n;
    if (generation) *generation = gen;
    if (st <= 0) {
        return NULL;
    }
    return tl_emitter_snap;
}
