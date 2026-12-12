// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

import AVFAudio
#if canImport(CNTAudio)
import CNTAudio
#endif
import Foundation

public enum NTAudioPCMStreamError: Error, Sendable {
    case invalidChannelCount
    case unsupportedBufferFormat
    case sourceRejected(Int32)
}

/// Feeds system-decoded `AVFoundation` (`AVAudioFile`, `AVAssetReader`) PCM buffers
/// into a Go `source/pcm` ring registered on `output/apple` (`visionOS`, `iOS`, `macOS`).
///
/// On Apple devices where OS worker confinement (`ntconfine`) does not exist,
/// compressed media is decoded by Apple's system `AVFoundation` / `AudioToolbox`
/// codecs off the realtime audio thread and pushed here into `ntaudio`.
public final class NTAudioPCMStream {
    private static let maxChunkFrames = 8_192

    public let sourceID: UInt32
    public let channels: Int
    private var interleaveScratch: [Float] = []

    // Resumable sub-chunk cursor when a >maxChunkFrames AVAudioPCMBuffer hits
    // temporary ring backpressure partway through and the caller retries with
    // the same buffer/PTS/generation.
    private var pendingBufferID: ObjectIdentifier?
    private var pendingTotalFrames: Int = 0
    private var pendingGeneration: UInt64 = 0
    private var pendingBasePTS: Int64 = 0
    private var pendingDiscontinuity: Bool = false
    private var pendingOffset: Int = 0

    public init(sourceID: UInt32, channels: Int) {
        self.sourceID = sourceID
        self.channels = max(1, channels)
    }

    private func clearPending() {
        pendingBufferID = nil
        pendingTotalFrames = 0
        pendingGeneration = 0
        pendingBasePTS = 0
        pendingDiscontinuity = false
        pendingOffset = 0
    }

    /// Enqueues a non-interleaved or interleaved float32 `AVAudioPCMBuffer` without blocking.
    /// Buffers larger than `maxChunkFrames` (`8,192`, well within `source/pcm`'s `16,384`-frame cap)
    /// are transparently split into sub-chunks with interpolated PTS, and partial progress is
    /// preserved across backpressure retries of the same buffer.
    /// Returns `true` if accepted in full, `false` if the ring is temporarily full (backpressure),
    /// or throws if the source was closed or violated limits.
    public func write(
        buffer: AVAudioPCMBuffer,
        ptsNanoseconds: Int64,
        generation: UInt64 = 1,
        discontinuity: Bool = false
    ) throws -> Bool {
        let frames = Int(buffer.frameLength)
        if frames == 0 {
            clearPending()
            return true
        }
        let bufCh = Int(buffer.format.channelCount)
        guard bufCh == channels else {
            clearPending()
            throw NTAudioPCMStreamError.invalidChannelCount
        }
        guard let chData = buffer.floatChannelData else {
            clearPending()
            throw NTAudioPCMStreamError.unsupportedBufferFormat
        }
        if ptsNanoseconds < 0 {
            clearPending()
            let rc: Int32
            if buffer.format.isInterleaved || channels == 1 {
                rc = cntaudio_pcm_write_f32(sourceID, chData[0], 1, UInt32(channels), generation, ptsNanoseconds, discontinuity ? 1 : 0)
            } else {
                if interleaveScratch.count < channels {
                    interleaveScratch = [Float](repeating: 0, count: channels)
                }
                for c in 0..<channels {
                    interleaveScratch[c] = chData[c][0]
                }
                rc = interleaveScratch.withUnsafeBufferPointer { ptr in
                    cntaudio_pcm_write_f32(sourceID, ptr.baseAddress, 1, UInt32(channels), generation, ptsNanoseconds, discontinuity ? 1 : 0)
                }
            }
            if rc < 0 {
                throw NTAudioPCMStreamError.sourceRejected(rc)
            }
            return rc == 1
        }

        let bufID = ObjectIdentifier(buffer)
        var offset = 0
        if pendingOffset > 0,
           pendingOffset < frames,
           pendingBufferID == bufID,
           pendingTotalFrames == frames,
           pendingGeneration == generation,
           pendingBasePTS == ptsNanoseconds,
           pendingDiscontinuity == discontinuity {
            offset = pendingOffset
        } else {
            clearPending()
        }

        let sr = buffer.format.sampleRate > 0 ? buffer.format.sampleRate : 48_000.0
        let isInterleaved = buffer.format.isInterleaved

        while offset < frames {
            let chunkFrames = min(Self.maxChunkFrames, frames - offset)
            let offsetNs = offset == 0 ? 0 : Int64((Double(offset) * 1_000_000_000.0 / sr).rounded())
            let subPTS = ptsNanoseconds &+ offsetNs
            let discFlag: UInt32 = (offset == 0 && discontinuity) ? 1 : 0

            let rc: Int32
            if isInterleaved {
                let startPtr = chData[0].advanced(by: offset * channels)
                rc = cntaudio_pcm_write_f32(
                    sourceID,
                    startPtr,
                    UInt32(chunkFrames),
                    UInt32(channels),
                    generation,
                    subPTS,
                    discFlag
                )
            } else {
                let needed = chunkFrames * channels
                if interleaveScratch.count < needed {
                    interleaveScratch = [Float](repeating: 0, count: needed)
                }
                if channels == 1 {
                    let src = chData[0].advanced(by: offset)
                    for i in 0..<chunkFrames {
                        interleaveScratch[i] = src[i]
                    }
                } else if channels == 2 {
                    let srcL = chData[0].advanced(by: offset)
                    let srcR = chData[1].advanced(by: offset)
                    for i in 0..<chunkFrames {
                        interleaveScratch[i * 2] = srcL[i]
                        interleaveScratch[i * 2 + 1] = srcR[i]
                    }
                } else {
                    for i in 0..<chunkFrames {
                        let base = i * channels
                        let srcIdx = offset + i
                        for c in 0..<channels {
                            interleaveScratch[base + c] = chData[c][srcIdx]
                        }
                    }
                }
                rc = interleaveScratch.withUnsafeBufferPointer { ptr in
                    cntaudio_pcm_write_f32(
                        sourceID,
                        ptr.baseAddress,
                        UInt32(chunkFrames),
                        UInt32(channels),
                        generation,
                        subPTS,
                        discFlag
                    )
                }
            }

            if rc < 0 {
                clearPending()
                throw NTAudioPCMStreamError.sourceRejected(rc)
            }
            if rc == 0 {
                if offset > 0 {
                    pendingBufferID = bufID
                    pendingTotalFrames = frames
                    pendingGeneration = generation
                    pendingBasePTS = ptsNanoseconds
                    pendingDiscontinuity = discontinuity
                    pendingOffset = offset
                }
                return false
            }
            offset += chunkFrames
        }

        clearPending()
        return true
    }

    public func flush(generation: UInt64) {
        clearPending()
        cntaudio_pcm_flush(sourceID, generation)
    }

    public func setPaused(_ paused: Bool) {
        cntaudio_pcm_set_paused(sourceID, paused ? 1 : 0)
    }

    public func setGain(_ gain: Float) {
        cntaudio_pcm_set_gain(sourceID, gain)
    }

    /// Queries the media timestamp and active command generation currently reaching the speakers.
    public func audibleMediaTime() -> (pts: TimeInterval, generation: UInt64)? {
        var ptsNs: Int64 = 0
        var gen: UInt64 = 0
        guard cntaudio_pcm_audible_time_ns(sourceID, &ptsNs, &gen) != 0 else {
            return nil
        }
        return (Double(ptsNs) * 1e-9, gen)
    }
}
