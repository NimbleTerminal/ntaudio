/*
 * Copyright (c) 2026 Neomantra Corp.
 * SPDX-License-Identifier: MIT
 *
 * Swift-clean C header for apple/NTAudio (no _Atomic types exposed to Swift's
 * ClangImporter; all realtime ring and atomic operations live in CNTAudio.c).
 */

#ifndef CNTAUDIO_H
#define CNTAUDIO_H

#include <stdint.h>

#ifdef __cplusplus
extern "C" {
#endif

typedef struct {
    float    pos[3];
    float    gain;
    float    ref_dist;
    float    max_dist;
    float    rolloff;
    uint32_t stream_id;
    uint32_t flags;
} cntaudio_emitter;

/* Realtime-safe audio-thread C readers (never call Go or allocate).
 * Pair cntaudio_pull_master_stereo_timed and cntaudio_pull_stream_mono_timed
 * with a shared non-zero cycle_token whenever spatial emitter streams are active: */
uint32_t cntaudio_pull_master_stereo(float *left, float *right, uint32_t frames, uint64_t host_time);
uint32_t cntaudio_pull_master_stereo_timed(float *left, float *right, uint32_t frames, uint64_t host_time, uint64_t cycle_token);
uint32_t cntaudio_pull_stream_mono_timed(uint32_t stream_id, float *mono, uint32_t frames, uint64_t cycle_token);

/* Control / timer queue helpers (called off the audio thread): */
int      cntaudio_acquire_stream_ring(uint32_t stream_id);
void     cntaudio_force_stream_acquire_failure_for_testing(int force);
void     cntaudio_set_stream_boost(uint32_t stream_id, float boost);
void     cntaudio_clear_stream_boost(uint32_t stream_id);
int      cntaudio_try_copy_emitters(cntaudio_emitter *dst, uint32_t max_count, uint32_t *out_count, uint64_t *out_generation);
void     cntaudio_force_emitter_contention_for_testing(int force);
uint32_t cntaudio_copy_emitters(cntaudio_emitter *dst, uint32_t max_count, uint64_t *generation);
const cntaudio_emitter *cntaudio_read_emitters(uint32_t *count, uint64_t *generation);
void     cntaudio_set_output_format(double sample_rate, uint32_t max_frames);
void     cntaudio_set_output_latency_ns(int64_t latency_ns);
void     cntaudio_flush_clock_telemetry(void);
void     cntaudio_prepare_start_telemetry(void);
void     cntaudio_reset_telemetry(void);
uint64_t cntaudio_next_owner_id(void);
void     cntaudio_interruption(int began);
void     cntaudio_interruption_owned(uint64_t owner_id, int began);
void     cntaudio_clear_interruption_if_active(void);
void     cntaudio_clear_interruption_if_owned(uint64_t owner_id);
int      cntaudio_is_interrupted_for_testing(void);
uint64_t cntaudio_master_underruns(void);
uint64_t cntaudio_stream_underruns(uint32_t stream_id);
uint64_t cntaudio_played_frames(void);

/* System-decoded AVFoundation PCM stream wrappers (called off the audio thread): */
int      cntaudio_pcm_write_f32(uint32_t source_id, const float *interleaved, uint32_t frames, uint32_t channels, uint64_t generation, int64_t pts_ns, uint32_t discontinuity);
void     cntaudio_pcm_flush(uint32_t source_id, uint64_t generation);
void     cntaudio_pcm_set_paused(uint32_t source_id, int paused);
void     cntaudio_pcm_set_gain(uint32_t source_id, float gain);
int      cntaudio_pcm_audible_time_ns(uint32_t source_id, int64_t *pts_ns_out, uint64_t *gen_out);

/* Opt-in microphone capture ring writers & lifecycle notifications: */
typedef int  (*cntaudio_capture_start_fn)(double sample_rate, uint32_t channels, int echo_cancellation, void *user_data);
typedef void (*cntaudio_capture_stop_fn)(void *user_data);
typedef void (*cntaudio_capture_release_fn)(void *user_data);

uint32_t cntaudio_capture_write_f32(const float *interleaved, uint32_t frames, uint32_t channels);
uint32_t cntaudio_capture_write_planar_f32(const float *ch0, const float *ch1, uint32_t frames, uint32_t channels);
void     cntaudio_capture_set_host_callbacks(cntaudio_capture_start_fn on_start, cntaudio_capture_stop_fn on_pause, cntaudio_capture_stop_fn on_close, cntaudio_capture_release_fn on_release, void *user_data);
void     cntaudio_capture_clear_host_callbacks_if(void *expected_user_data);
int      cntaudio_capture_is_current_host(void *user_data);
int      cntaudio_capture_has_current_host(void);
void     cntaudio_capture_set_format(double sample_rate, uint32_t channels);
void     cntaudio_capture_set_format_from(void *host_user_data, double sample_rate, uint32_t channels);
void     cntaudio_capture_set_state(uint32_t state_code);
void     cntaudio_capture_set_state_from(void *host_user_data, uint32_t state_code);
void     cntaudio_capture_notify_host_started_from(void *host_user_data);

/* Test / standalone archive bridge helpers (implemented in internal/carchivecheck): */
int      ntaudio_bridge_start_fixture(int gc_stress);
int      ntaudio_bridge_start_lan_osc(int port);
int      ntaudio_bridge_start_bytes(const uint8_t *midi_ptr, int midi_len, const uint8_t *sf2_ptr, int sf2_len, int trim_silence, int loop_song, int gc_stress);
void     ntaudio_bridge_stop(void);
uint64_t ntaudio_bridge_underruns(void);
double   ntaudio_bridge_audible_ms(void);
int      ntaudio_bridge_is_playing(void);
uint64_t ntaudio_bridge_osc_packets(void);
int      ntaudio_bridge_start_piano_spatial(void);
int      ntaudio_bridge_set_piano_emitter_gain(float gain);
double   ntaudio_bridge_step_piano_max_sync_ms(int *active_keys_out, uint64_t *events_synced_out);
int      ntaudio_bridge_start_live_graph(void);
int      ntaudio_bridge_swap_live_graph_gain(float new_gain);
int      ntaudio_bridge_start_pcm_stream(uint32_t source_id, int sample_rate, int channels);
int      ntaudio_bridge_start_mic_loopback(int sample_rate, int channels);
float    ntaudio_bridge_mic_peak(void);
int      ntaudio_bridge_mic_pause(int paused);
uint32_t ntaudio_bridge_mic_state(void);
int      ntaudio_bridge_mic_sample_rate(void);
double   ntaudio_bridge_bench_voices_us(int voices, int blocks);

#ifdef __cplusplus
}
#endif

#endif /* CNTAUDIO_H */
