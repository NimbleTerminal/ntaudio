/*
 * Copyright (c) 2026 Neomantra Corp.
 * SPDX-License-Identifier: MIT
 *
 * Hand-written C ABI header for output/apple, consumed by the Swift shim in
 * apple/NTAudio (visionOS, iOS, and macOS).
 */

#ifndef NTAUDIO_APPLE_H
#define NTAUDIO_APPLE_H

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
} ntaudio_emitter;

/* Realtime-safe pure-C ring & spatial emitter table accessors (never enter Go):
 * All ring reads go through g_active_readers guards so C ring memory can never
 * be reset or freed while an audio callback is reading.
 * ntaudio_try_copy_emitters returns:
 *   1 if a consistent snapshot was copied (*out_count and *out_generation valid),
 *   0 if no emitter table is active,
 *  -1 if transiently contended with a concurrent writer after bounded retries. */
uint32_t      ntaudio_read_master_planar_stereo(float *left, float *right, uint32_t frames);
uint32_t      ntaudio_read_master_planar_stereo_pos(float *left, float *right, uint32_t frames, uint64_t *out_read_before, int *out_has_ring);
uint32_t      ntaudio_read_master_planar_stereo_pos_epoch(float *left, float *right, uint32_t frames, uint64_t *out_read_before, int *out_has_ring, uint64_t *out_ring_epoch);
uint32_t      ntaudio_read_master_planar_stereo_pos_epoch_timed(float *left, float *right, uint32_t frames, uint64_t *out_read_before, int *out_has_ring, uint64_t *out_ring_epoch, uint64_t cycle_token);
uint32_t      ntaudio_read_stream_mono_timed(uint32_t stream_id, float *mono, uint32_t frames, uint64_t cycle_token);
int           ntaudio_master_ring_read_pos(uint64_t *out_read);
int           ntaudio_master_ring_read_pos_epoch(uint64_t *out_read, uint64_t *out_ring_epoch);
uint64_t      ntaudio_master_ring_underruns(void);
uint64_t      ntaudio_stream_ring_underruns(uint32_t stream_id);
int           ntaudio_try_copy_emitters(ntaudio_emitter *dst, uint32_t max_count, uint32_t *out_count, uint64_t *out_generation);
uint32_t      ntaudio_copy_emitters(ntaudio_emitter *dst, uint32_t max_count, uint64_t *generation);
const ntaudio_emitter *ntaudio_emitters(uint32_t *count, uint64_t *generation);

/* Control-thread stream ring allocator & session callbacks (Swift -> Go,
 * invoked from control/timer queues — never from the realtime audio thread):
 * ntaudio_ensure_stream_ring returns 1 when stream_id is ready, 0 otherwise. */
int  ntaudio_ensure_stream_ring(uint32_t stream_id);
void ntaudio_set_output_format(double sample_rate, uint32_t max_frames);
void ntaudio_set_output_latency_ns(int64_t latency_ns);
void ntaudio_report_played(uint64_t frames, uint64_t host_time);
void ntaudio_report_played_epoch(uint64_t frames, uint64_t host_time, uint64_t ring_epoch);
void ntaudio_interruption(int began);

/* System-decoded AVFoundation PCM stream feeder (Swift -> Go source/pcm,
 * invoked off the realtime audio thread):
 * ntaudio_pcm_write_f32 returns 1 if accepted, 0 if full or no Output is active yet,
 * and < 0 on closed/violation. */
int  ntaudio_pcm_write_f32(uint32_t source_id, float *interleaved, uint32_t frames, uint32_t channels, uint64_t generation, int64_t pts_ns, uint32_t discontinuity);
void ntaudio_pcm_flush(uint32_t source_id, uint64_t generation);
void ntaudio_pcm_set_paused(uint32_t source_id, int paused);
void ntaudio_pcm_set_gain(uint32_t source_id, float gain);
int  ntaudio_pcm_audible_time_ns(uint32_t source_id, int64_t *pts_ns_out, uint64_t *gen_out);

#ifdef __cplusplus
}
#endif

#endif /* NTAUDIO_APPLE_H */
