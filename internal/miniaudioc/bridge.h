/*
 * Copyright (c) 2026 Neomantra Corp.
 * SPDX-License-Identifier: MIT
 */

#ifndef NTAUDIO_MINIAUDIOC_BRIDGE_H
#define NTAUDIO_MINIAUDIOC_BRIDGE_H

#include <stdatomic.h>
#include <stddef.h>
#include <stdint.h>
#include "../cring/ntaudio_ring.h"

/* ---------------- Playback ---------------- */

typedef struct ntaudio_ma_handle ntaudio_ma_handle;

ntaudio_ma_handle *ntaudio_ma_open(
    int           use_null,
    int           direct_mode,
    uint32_t      direct_slot,
    ntaudio_ring *ring,
    uint32_t      sample_rate,
    uint32_t      period_frames
);

int         ntaudio_ma_start(ntaudio_ma_handle *h);
void        ntaudio_ma_close(ntaudio_ma_handle *h);
const char *ntaudio_ma_backend_name(ntaudio_ma_handle *h);
int         ntaudio_ma_is_null(ntaudio_ma_handle *h);
uint32_t    ntaudio_ma_sample_rate(ntaudio_ma_handle *h);
uint32_t    ntaudio_ma_period_frames(ntaudio_ma_handle *h);
uint32_t    ntaudio_ma_output_latency_frames(ntaudio_ma_handle *h);
uint64_t    ntaudio_ma_callbacks(ntaudio_ma_handle *h);
uint64_t    ntaudio_ma_played_frames(ntaudio_ma_handle *h);
uint64_t    ntaudio_ma_max_cb_ns(ntaudio_ma_handle *h);
int         ntaudio_ma_take_route_dirty(ntaudio_ma_handle *h);
void        ntaudio_ma_trigger_route_dirty(ntaudio_ma_handle *h);

/* ---------------- Capture ---------------- */

typedef struct {
    char     id_hex[520];
    char     name[256];
    int      is_default;
    uint32_t min_channels;
    uint32_t max_channels;
} ntaudio_ma_cap_dev_info;

typedef struct ntaudio_ma_cap_handle ntaudio_ma_cap_handle;

int ntaudio_ma_list_capture_devices(
    int                      use_null,
    ntaudio_ma_cap_dev_info *out,
    uint32_t                 max_count
);

ntaudio_ma_cap_handle *ntaudio_ma_cap_open(
    int           use_null,
    const char   *device_id_or_name,
    ntaudio_ring *ring,
    uint32_t      sample_rate,
    uint32_t      channels,
    uint32_t      period_frames,
    double        null_synth_hz,
    int          *out_err_code
);

int         ntaudio_ma_cap_start(ntaudio_ma_cap_handle *h);
void        ntaudio_ma_cap_close(ntaudio_ma_cap_handle *h);
const char *ntaudio_ma_cap_backend_name(ntaudio_ma_cap_handle *h);
const char *ntaudio_ma_cap_device_name(ntaudio_ma_cap_handle *h);
uint32_t    ntaudio_ma_cap_sample_rate(ntaudio_ma_cap_handle *h);
uint32_t    ntaudio_ma_cap_channels(ntaudio_ma_cap_handle *h);
uint32_t    ntaudio_ma_cap_period_frames(ntaudio_ma_cap_handle *h);
uint64_t    ntaudio_ma_cap_callbacks(ntaudio_ma_cap_handle *h);
uint64_t    ntaudio_ma_cap_captured_frames(ntaudio_ma_cap_handle *h);
void        ntaudio_ma_cap_levels(ntaudio_ma_cap_handle *h, uint32_t *pk_l, uint32_t *pk_r, uint32_t *rms_l, uint32_t *rms_r);
int         ntaudio_ma_cap_take_route_dirty(ntaudio_ma_cap_handle *h);
void        ntaudio_ma_cap_trigger_route_dirty(ntaudio_ma_cap_handle *h);
uint32_t    ntaudio_ma_active_capture_handles(void);

#endif /* NTAUDIO_MINIAUDIOC_BRIDGE_H */
