/*
 * Copyright (c) 2026 Neomantra Corp.
 * SPDX-License-Identifier: MIT
 *
 * Hand-written C ABI header for input/apple, consumed by CNTAudio and
 * NTAudioMicrophone in apple/NTAudio (visionOS, iOS, and macOS).
 */

#ifndef NTAUDIO_CAPTURE_APPLE_H
#define NTAUDIO_CAPTURE_APPLE_H

#include <stdint.h>

#ifdef __cplusplus
extern "C" {
#endif

typedef int  (*ntaudio_capture_start_fn)(double sample_rate, uint32_t channels, int echo_cancellation, void *user_data);
typedef void (*ntaudio_capture_stop_fn)(void *user_data);
typedef void (*ntaudio_capture_release_fn)(void *user_data);

/* Realtime-safe pure-C capture ring writers (never enter Go).
 * Guarded by g_cap_active_writers so C ring memory is never reset or freed
 * while an AVAudioInputNode tap callback is writing.
 * Returns the number of frames written into the capture ring. */
uint32_t ntaudio_capture_write_f32(const float *interleaved, uint32_t frames, uint32_t channels);
uint32_t ntaudio_capture_write_planar_f32(const float *ch0, const float *ch1, uint32_t frames, uint32_t channels);

/* Host hardware lifecycle registration (Swift NTAudioMicrophone <-> Go input/apple).
 * Allows Go Stream.Pause(), Resume(), and Close() to start/stop AVAudioEngine
 * hardware capture directly over C function pointers without deadlocking.
 * When on_release is non-NULL, user_data is reference-counted across in-flight
 * callbacks and released outside internal locks once detached and quiescent. */
void ntaudio_capture_set_host_callbacks(
    ntaudio_capture_start_fn   on_start,
    ntaudio_capture_stop_fn    on_pause,
    ntaudio_capture_stop_fn    on_close,
    ntaudio_capture_release_fn on_release,
    void                      *user_data
);
void ntaudio_capture_clear_host_callbacks_if(void *expected_user_data);
int  ntaudio_capture_is_current_host(void *user_data);
int  ntaudio_capture_has_current_host(void);

/* Control-thread notifications from Swift NTAudioMicrophone -> Go input/apple
 * (invoked off the realtime audio thread): */
void ntaudio_capture_set_format(double sample_rate, uint32_t channels);
void ntaudio_capture_set_format_from(void *host_user_data, double sample_rate, uint32_t channels);
void ntaudio_capture_set_state(uint32_t state_code);
void ntaudio_capture_set_state_from(void *host_user_data, uint32_t state_code);
void ntaudio_capture_notify_host_started(void);
void ntaudio_capture_notify_host_started_from(void *host_user_data);

#ifdef __cplusplus
}
#endif

#endif /* NTAUDIO_CAPTURE_APPLE_H */
