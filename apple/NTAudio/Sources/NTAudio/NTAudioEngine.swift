// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

import AVFAudio
#if os(macOS)
import AudioToolbox
import CoreAudio
#endif
#if canImport(CNTAudio)
import CNTAudio
#endif
import Foundation
import simd

public enum NTAudioOutputMode: Sendable {
    case stereo
    case systemSpatialized
}

public enum NTAudioEngineError: Error, Sendable, Equatable {
    case manualRenderingNotActive
    case invalidFrameCount
    case bufferFormatMismatch
    case interruptionEndedWithoutResume
}

/// Owns `AVAudioEngine`, `AVAudioSession` (interruptions, route changes, media-services
/// resets, spatial experience), and `AVAudioSourceNode` ring consumers backed by Go's
/// C ABI in `output/apple`.
///
/// Concurrency contract:
///   - All graph state, node attachments, tap registrations, and lifecycle transitions
///     are serialized under `stateLock`, preventing races between main-queue session
///     notifications and 90 Hz head-pose updates.
///   - Realtime `AVAudioSourceNode` render blocks and the 8 ms clock telemetry timer
///     never acquire `stateLock` and remain strictly lock-free and allocation-free.
public final class NTAudioEngine {
    public static let didFailAsyncRestartNotification = Notification.Name("NTAudioEngineDidFailAsyncRestart")

    public let mode: NTAudioOutputMode
    public let preferredSampleRate: Double

    private let stateLock = NSRecursiveLock()
    private var _sampleRate: Double
    private var graphSampleRate: Double = 0
    private var hasPreStartRouteSampleRate = false
    private var _onError: ((Error) -> Void)?
    private var _lastAsyncError: Error?

    public var sampleRate: Double {
        withLock { _sampleRate }
    }

    public var isRunning: Bool {
        withLock { _isRunning }
    }

    public var isInterrupted: Bool {
        withLock { _isInterrupted }
    }

    public var onError: ((Error) -> Void)? {
        get { withLock { _onError } }
        set { withLock { _onError = newValue } }
    }

    public var lastAsyncError: Error? {
        withLock { _lastAsyncError }
    }

    private var engine = AVAudioEngine()
    private var masterSource: AVAudioSourceNode?
    private var environmentNode: AVAudioEnvironmentNode?
    private var emitterSources: [UInt32: AVAudioSourceNode] = [:]
    private var emitterScratch = [cntaudio_emitter](
        repeating: cntaudio_emitter(pos: (0, 0, 0), gain: 0, ref_dist: 1, max_dist: 100, rolloff: 1, stream_id: 0, flags: 0),
        count: 64
    )
    private var lastEmitterGeneration: UInt64 = 0

    private let clockQueue = DispatchQueue(label: "dev.nimbleterminal.ntaudio.clock", qos: .utility)
    private let emitterSyncQueue = DispatchQueue(label: "dev.nimbleterminal.ntaudio.emitters", qos: .userInitiated)
    private var clockTimer: DispatchSourceTimer?
    private var emitterSyncScheduled = false
    private var engineConfigObserver: NSObjectProtocol?
    private var mediaResetObserver: NSObjectProtocol?
    private var notificationObservers: [NSObjectProtocol] = []
    private var sessionGeneration: UInt64 = 0
    private var _isRunning = false
    private var isManualRendering = false
    private var needsFreshEngine = false
    private var configuredManualMaxFrames: AVAudioFrameCount = 512
    private var _isInterrupted = false
    private var isReconfiguring = false
    private let ownerID: UInt64 = cntaudio_next_owner_id()
    private var holdsGoInterruption = false
    private var pendingConfigChange = false
    private var pendingSimulatedSampleRate: Double?
    private var pendingSimulatedMaxFrames: AVAudioFrameCount?
    private weak var masterTapNode: AVAudioNode?
    private weak var spatialMixTapNode: AVAudioNode?
    private var masterTapConfig: (bufferSize: AVAudioFrameCount, block: AVAudioNodeTapBlock)?
    private var spatialMixTapConfig: (bufferSize: AVAudioFrameCount, block: AVAudioNodeTapBlock)?

    private var _injectStartFailureForTesting: (() throws -> Void)?
    private var _rebuildCountForTesting: Int = 0
    private var _engineRecreationCountForTesting: Int = 0
    private var _sessionConfigureCountForTesting: Int = 0
    private var _lastReportedPeriodFramesForTesting: AVAudioFrameCount = 512
    private var _emitterAsyncScheduleCountForTesting: Int = 0

    var injectStartFailureForTesting: (() throws -> Void)? {
        get { withLock { _injectStartFailureForTesting } }
        set { withLock { _injectStartFailureForTesting = newValue } }
    }

    var rebuildCountForTesting: Int {
        withLock { _rebuildCountForTesting }
    }

    var engineRecreationCountForTesting: Int {
        withLock { _engineRecreationCountForTesting }
    }

    var sessionConfigureCountForTesting: Int {
        withLock { _sessionConfigureCountForTesting }
    }

    var lastReportedPeriodFramesForTesting: AVAudioFrameCount {
        withLock { _lastReportedPeriodFramesForTesting }
    }

    var emitterAsyncScheduleCountForTesting: Int {
        withLock { _emitterAsyncScheduleCountForTesting }
    }

    var isInterruptedForTesting: Bool {
        isInterrupted
    }

    var isRunningForTesting: Bool {
        isRunning
    }

    var underlyingEngineForTesting: AVAudioEngine {
        withLock { engine }
    }

    var activeEmitterNodeCountForTesting: Int {
        withLock { emitterSources.count }
    }

    var hasMasterSourceAttachedForTesting: Bool {
        withLock {
            guard let src = masterSource else { return false }
            return engine.attachedNodes.contains(src)
        }
    }

    var spatialOutputTypeForTesting: AVAudioEnvironmentOutputType? {
        withLock { environmentNode?.outputType }
    }

    public init(mode: NTAudioOutputMode = .stereo, preferredSampleRate: Double = 48_000) {
        let cleanRate = (preferredSampleRate.isFinite && preferredSampleRate > 0) ? preferredSampleRate : 48_000
        self.mode = mode
        self.preferredSampleRate = cleanRate
        self._sampleRate = cleanRate
        #if os(iOS) || os(visionOS)
        self.mediaResetObserver = NotificationCenter.default.addObserver(
            forName: AVAudioSession.mediaServicesWereResetNotification,
            object: AVAudioSession.sharedInstance(),
            queue: nil
        ) { [weak self] _ in
            DispatchQueue.main.async { [weak self] in
                guard let self else { return }
                var caught: Error?
                self.withLock {
                    do {
                        try self.handleMediaServicesResetLocked()
                    } catch {
                        caught = error
                    }
                }
                if let caught {
                    self.reportAsyncError(caught)
                }
            }
        }
        #endif
    }

    deinit {
        if let obs = mediaResetObserver {
            NotificationCenter.default.removeObserver(obs)
            mediaResetObserver = nil
        }
        stop()
    }

    @inline(__always)
    private static func makeAudioCycleToken(_ ts: UnsafePointer<AudioTimeStamp>) -> UInt64 {
        let flags = ts.pointee.mFlags
        if flags.contains(.hostTimeValid), ts.pointee.mHostTime != 0 {
            return ts.pointee.mHostTime
        }
        if flags.contains(.sampleTimeValid), ts.pointee.mSampleTime.isFinite, ts.pointee.mSampleTime >= 0 {
            return (1 << 63) | UInt64(ts.pointee.mSampleTime.rounded())
        }
        return (3 << 62) | 1
    }

    @inline(__always)
    private func clearOwnedInterruptionLocked() {
        holdsGoInterruption = false
        cntaudio_clear_interruption_if_owned(ownerID)
    }

    @inline(__always)
    private func withLock<T>(_ body: () throws -> T) rethrows -> T {
        stateLock.lock()
        defer { stateLock.unlock() }
        return try body()
    }

    /// Starts live hardware playback through `AVAudioEngine`.
    /// Set `mutedHardwareOutput = true` in automated CI tests to keep physical speakers silent
    /// while tapping `masterSource` at full level upstream of `mainMixerNode`.
    public func start(mutedHardwareOutput: Bool = false) throws {
        try withLock {
            if _isRunning && !isManualRendering && !_isInterrupted && engine.isRunning {
                engine.mainMixerNode.outputVolume = mutedHardwareOutput ? 0.0 : 1.0
                return
            }
            if _isRunning || isManualRendering || _isInterrupted || engine.isRunning || engine.isInManualRenderingMode {
                teardownEngineLocked(preserveTapConfigs: true, resumeInterruptedGo: false)
            }
            if needsFreshEngine {
                needsFreshEngine = false
                engine = AVAudioEngine()
                _engineRecreationCountForTesting += 1
            }
            cntaudio_prepare_start_telemetry()
            pendingConfigChange = false
            pendingSimulatedSampleRate = nil
            pendingSimulatedMaxFrames = nil
            _lastAsyncError = nil

            do {
                try configurePlatformSessionLocked()
                try buildAudioGraphLocked(isManual: false, periodFramesOverride: nil)
                clearOwnedInterruptionLocked()
                reinstallConfiguredTapsLocked()
                engine.mainMixerNode.outputVolume = mutedHardwareOutput ? 0.0 : 1.0

                engine.prepare()
                try startEngineCheckingHookLocked()
            } catch {
                teardownEngineLocked(preserveTapConfigs: true, resumeInterruptedGo: true)
                throw error
            }
            _isRunning = true
            isManualRendering = false
            sessionGeneration &+= 1

            startClockTelemetryTimerLocked()
            installSessionNotificationsLocked(generation: sessionGeneration)
        }
    }

    /// Starts deterministic offline manual rendering mode (for unit/HRTF tests without hardware audio).
    public func startManualRendering(maximumFrameCount: AVAudioFrameCount = 512) throws {
        try withLock {
            let cleanMax = max(maximumFrameCount, 1)
            if _isRunning && isManualRendering && !_isInterrupted && engine.isRunning && engine.isInManualRenderingMode && cleanMax <= engine.manualRenderingMaximumFrameCount {
                return
            }
            if _isRunning || isManualRendering || _isInterrupted || engine.isRunning || engine.isInManualRenderingMode {
                teardownEngineLocked(preserveTapConfigs: true, resumeInterruptedGo: false)
            }
            if needsFreshEngine {
                needsFreshEngine = false
                engine = AVAudioEngine()
                _engineRecreationCountForTesting += 1
            }
            configuredManualMaxFrames = cleanMax
            cntaudio_prepare_start_telemetry()
            pendingConfigChange = false
            pendingSimulatedSampleRate = nil
            pendingSimulatedMaxFrames = nil
            _lastAsyncError = nil
            if !hasPreStartRouteSampleRate {
                _sampleRate = preferredSampleRate
            }
            hasPreStartRouteSampleRate = false

            do {
                try buildAudioGraphLocked(isManual: true, periodFramesOverride: cleanMax)
                clearOwnedInterruptionLocked()
                engine.mainMixerNode.outputVolume = 1.0
                let fmt = AVAudioFormat(standardFormatWithSampleRate: _sampleRate, channels: 2)!
                try engine.enableManualRenderingMode(.offline, format: fmt, maximumFrameCount: cleanMax)
                reinstallConfiguredTapsLocked()
                engine.prepare()
                try startEngineCheckingHookLocked()
            } catch {
                teardownEngineLocked(preserveTapConfigs: true, resumeInterruptedGo: true)
                throw error
            }
            _isRunning = true
            isManualRendering = true
            sessionGeneration &+= 1
        }
    }

    /// Renders `frameCount` frames in manual rendering mode and flushes clock telemetry.
    public func renderManual(frameCount: AVAudioFrameCount, into buffer: AVAudioPCMBuffer) throws -> AVAudioEngineManualRenderingStatus {
        try withLock {
            guard _isRunning, isManualRendering, engine.isInManualRenderingMode, engine.isRunning else {
                throw NTAudioEngineError.manualRenderingNotActive
            }
            guard buffer.format == engine.manualRenderingFormat else {
                throw NTAudioEngineError.bufferFormatMismatch
            }
            guard frameCount <= engine.manualRenderingMaximumFrameCount, buffer.frameCapacity >= frameCount else {
                throw NTAudioEngineError.invalidFrameCount
            }
            if frameCount == 0 {
                buffer.frameLength = 0
                cntaudio_flush_clock_telemetry()
                return .success
            }
            let status = try engine.renderOffline(frameCount, to: buffer)
            cntaudio_flush_clock_telemetry()
            return status
        }
    }

    /// Installs an inspection tap on the master source node (for XCTest verification).
    public func installMasterTap(bufferSize: AVAudioFrameCount = 1024, block: @escaping AVAudioNodeTapBlock) {
        withLock {
            masterTapConfig = (bufferSize: bufferSize, block: block)
            guard _isRunning, let src = masterSource else { return }
            detachMasterTapFromNodeLocked()
            src.installTap(onBus: 0, bufferSize: bufferSize, format: nil, block: block)
            masterTapNode = src
        }
    }

    public func removeMasterTap() {
        withLock {
            removeMasterTapLocked()
        }
    }

    private func removeMasterTapLocked() {
        masterTapConfig = nil
        detachMasterTapFromNodeLocked()
    }

    private func detachMasterTapFromNodeLocked() {
        if let node = masterTapNode {
            node.removeTap(onBus: 0)
            masterTapNode = nil
        }
    }

    /// Installs an inspection tap on `AVAudioEnvironmentNode` (or `mainMixerNode` in `.stereo` mode)
    /// to capture HRTF-spatialized stereo output in `.systemSpatialized` mode.
    public func installSpatialMixTap(bufferSize: AVAudioFrameCount = 1024, block: @escaping AVAudioNodeTapBlock) {
        withLock {
            spatialMixTapConfig = (bufferSize: bufferSize, block: block)
            guard _isRunning else { return }
            let target: AVAudioNode = environmentNode ?? engine.mainMixerNode
            detachSpatialMixTapFromNodeLocked()
            target.installTap(onBus: 0, bufferSize: bufferSize, format: nil, block: block)
            spatialMixTapNode = target
        }
    }

    public func removeSpatialMixTap() {
        withLock {
            removeSpatialMixTapLocked()
        }
    }

    private func removeSpatialMixTapLocked() {
        spatialMixTapConfig = nil
        detachSpatialMixTapFromNodeLocked()
    }

    private func detachSpatialMixTapFromNodeLocked() {
        if let node = spatialMixTapNode {
            node.removeTap(onBus: 0)
            spatialMixTapNode = nil
        }
    }

    private func reinstallConfiguredTapsLocked() {
        detachMasterTapFromNodeLocked()
        detachSpatialMixTapFromNodeLocked()
        if let cfg = masterTapConfig, let src = masterSource {
            src.installTap(onBus: 0, bufferSize: cfg.bufferSize, format: nil, block: cfg.block)
            masterTapNode = src
        }
        if let cfg = spatialMixTapConfig {
            let target: AVAudioNode = environmentNode ?? engine.mainMixerNode
            target.installTap(onBus: 0, bufferSize: cfg.bufferSize, format: nil, block: cfg.block)
            spatialMixTapNode = target
        }
    }

    /// Updates the system-spatialized listener pose from ARKit's `WorldTrackingProvider`
    /// `deviceAnchor.originFromAnchorTransform` (right-handed Metal/ARKit world space:
    /// +X east/right, +Y up, -Z forward) and synchronizes active emitter positions.
    public func updateListenerHeadPose(_ worldFromHead: simd_float4x4) {
        var scheduleAcquire = false
        var expectedGen: UInt64 = 0
        withLock {
            guard _isRunning, mode == .systemSpatialized, let env = environmentNode else { return }

            let p = worldFromHead.columns.3
            let forward = -SIMD3<Float>(worldFromHead.columns.2.x, worldFromHead.columns.2.y, worldFromHead.columns.2.z)
            let up = SIMD3<Float>(worldFromHead.columns.1.x, worldFromHead.columns.1.y, worldFromHead.columns.1.z)

            let posFinite = p.x.isFinite && p.y.isFinite && p.z.isFinite
            let fwdFinite = forward.x.isFinite && forward.y.isFinite && forward.z.isFinite
            let upFinite = up.x.isFinite && up.y.isFinite && up.z.isFinite
            if posFinite {
                env.listenerPosition = AVAudio3DPoint(x: p.x, y: p.y, z: p.z)
            }
            if fwdFinite && upFinite && simd_length_squared(forward) > 1e-6 && simd_length_squared(up) > 1e-6 {
                // Use listenerVectorOrientation directly from orthonormal basis columns to
                // avoid AVAudio3DAngularOrientation clockwise yaw inversion & gimbal lock.
                env.listenerVectorOrientation = AVAudio3DVectorOrientation(
                    forward: AVAudio3DVector(x: forward.x, y: forward.y, z: forward.z),
                    up: AVAudio3DVector(x: up.x, y: up.y, z: up.z)
                )
            }

            if syncSpatialEmittersLocked(allowGoAcquire: isManualRendering), !emitterSyncScheduled {
                emitterSyncScheduled = true
                _emitterAsyncScheduleCountForTesting += 1
                expectedGen = sessionGeneration
                scheduleAcquire = true
            }
        }
        if scheduleAcquire {
            emitterSyncQueue.async { [weak self] in
                self?.drainDeferredEmitterSync(expectedGeneration: expectedGen)
            }
        }
    }

    private func drainDeferredEmitterSync(expectedGeneration: UInt64) {
        withLock {
            emitterSyncScheduled = false
            guard _isRunning, sessionGeneration == expectedGeneration else { return }
            _ = syncSpatialEmittersLocked(allowGoAcquire: true)
        }
    }

    /// Synchronizes per-emitter `AVAudioSourceNode` instances and 3D parameters from
    /// Go's shared seqlock emitter table (`cntaudio_try_copy_emitters`).
    public func syncSpatialEmitters() {
        withLock {
            _ = syncSpatialEmittersLocked(allowGoAcquire: true)
        }
    }

    @discardableResult
    private func syncSpatialEmittersLocked(allowGoAcquire: Bool = true) -> Bool {
        guard mode == .systemSpatialized, let env = environmentNode else { return false }

        var rawCount: UInt32 = 0
        var gen: UInt64 = 0
        let status = emitterScratch.withUnsafeMutableBufferPointer { buf in
            cntaudio_try_copy_emitters(buf.baseAddress, UInt32(buf.count), &rawCount, &gen)
        }
        if status < 0 {
            // Transient seqlock contention with Go's PublishEmitters: keep active
            // AVAudioSourceNode instances intact and retry on the next tick.
            return false
        }
        if status == 0 {
            // Emitter table is no longer active (Output stopped): detach any remaining emitter nodes.
            if !emitterSources.isEmpty {
                for (sid, oldNode) in emitterSources {
                    engine.detach(oldNode)
                    cntaudio_clear_stream_boost(sid)
                }
                emitterSources.removeAll()
            }
            lastEmitterGeneration = 0
            return false
        }
        let count = Int(rawCount)
        if gen == 0 && count == 0 && emitterSources.isEmpty {
            return false
        }
        if gen == lastEmitterGeneration {
            return false
        }

        var activeIDs = Set<UInt32>(minimumCapacity: count)
        for i in 0..<count {
            let sid = emitterScratch[i].stream_id
            if sid != 0 {
                activeIDs.insert(sid)
            }
        }
        // Detach any source nodes whose stream IDs are no longer in the active emitter set:
        let currentIDs = Array(emitterSources.keys)
        for sid in currentIDs where !activeIDs.contains(sid) {
            if let oldNode = emitterSources.removeValue(forKey: sid) {
                engine.detach(oldNode)
                cntaudio_clear_stream_boost(sid)
            }
        }

        let monoFormat = AVAudioFormat(standardFormatWithSampleRate: _sampleRate, channels: 1)!
        var appliedDistanceParams = false
        var deferredNewEmitter = false
        for i in 0..<count {
            let em = emitterScratch[i]
            let sid = em.stream_id
            if sid == 0 {
                continue
            }
            let node: AVAudioSourceNode
            if let existing = emitterSources[sid] {
                node = existing
            } else if !allowGoAcquire {
                deferredNewEmitter = true
                continue
            } else {
                guard cntaudio_acquire_stream_ring(sid) != 0 else {
                    deferredNewEmitter = true
                    continue
                }
                let streamID = sid
                let newNode = AVAudioSourceNode(format: monoFormat) { _, timestamp, frameCount, audioBufferList -> OSStatus in
                    let abl = UnsafeMutableAudioBufferListPointer(audioBufferList)
                    let neededBytes = frameCount * UInt32(MemoryLayout<Float>.size)
                    if abl.count >= 1,
                       abl[0].mDataByteSize >= neededBytes,
                       let dst = abl[0].mData?.assumingMemoryBound(to: Float.self) {
                        let tok = NTAudioEngine.makeAudioCycleToken(timestamp)
                        _ = cntaudio_pull_stream_mono_timed(streamID, dst, frameCount, tok)
                        for idx in 1..<abl.count {
                            if let extra = abl[idx].mData, abl[idx].mDataByteSize > 0 {
                                memset(extra, 0, Int(abl[idx].mDataByteSize))
                            }
                        }
                    } else {
                        for buf in abl {
                            if let data = buf.mData, buf.mDataByteSize > 0 {
                                memset(data, 0, Int(buf.mDataByteSize))
                            }
                        }
                    }
                    return noErr
                }
                newNode.renderingAlgorithm = .HRTFHQ
                newNode.sourceMode = .spatializeIfMono
                engine.attach(newNode)
                connectNodeLocked(newNode, to: env, format: monoFormat)
                emitterSources[sid] = newNode
                node = newNode
            }

            let px = em.pos.0.isFinite ? em.pos.0 : 0.0
            let py = em.pos.1.isFinite ? em.pos.1 : 0.0
            let pz = em.pos.2.isFinite ? em.pos.2 : 0.0
            node.position = AVAudio3DPoint(x: px, y: py, z: pz)
            // AVAudioMixing.volume on AVAudioEnvironmentNode is clamped to [0.0, 1.0] by
            // CoreAudio; apply gains in (1.0, 4.0] via lock-free C pre-gain in CNTAudio.
            let clampedGain = em.gain.isFinite ? max(0.0, min(4.0, em.gain)) : 0.0
            if clampedGain <= 1.0 {
                node.volume = clampedGain
                cntaudio_set_stream_boost(sid, 1.0)
            } else {
                node.volume = 1.0
                cntaudio_set_stream_boost(sid, clampedGain)
            }
            if !appliedDistanceParams {
                appliedDistanceParams = true
                if em.ref_dist.isFinite && em.ref_dist > 0 {
                    env.distanceAttenuationParameters.referenceDistance = em.ref_dist
                    if em.max_dist.isFinite && em.max_dist >= em.ref_dist && em.max_dist > 0 {
                        env.distanceAttenuationParameters.maximumDistance = em.max_dist
                    }
                } else if em.max_dist.isFinite && em.max_dist >= env.distanceAttenuationParameters.referenceDistance && em.max_dist > 0 {
                    env.distanceAttenuationParameters.maximumDistance = em.max_dist
                }
                if em.rolloff.isFinite && em.rolloff >= 0 {
                    env.distanceAttenuationParameters.rolloffFactor = em.rolloff
                }
            }
        }
        if !deferredNewEmitter {
            lastEmitterGeneration = gen
        }
        return deferredNewEmitter
    }

    /// Simulates an audio session interruption lifecycle (used by XCTest on macOS & visionOS simulator).
    public func simulateInterruption(began: Bool) throws {
        let asyncErr: Error? = try withLock {
            try handleInterruptionEventLocked(began: began, shouldResume: nil, wasSuspended: false)
        }
        if let asyncErr {
            reportAsyncError(asyncErr)
        }
    }

    func simulateInterruptionPayloadForTesting(began: Bool, shouldResume: Bool?, wasSuspended: Bool = false) throws {
        let asyncErr: Error? = try withLock {
            try handleInterruptionEventLocked(began: began, shouldResume: shouldResume, wasSuspended: wasSuspended)
        }
        if let asyncErr {
            reportAsyncError(asyncErr)
        }
    }

    func simulateMediaServicesResetForTesting() throws {
        try withLock {
            try handleMediaServicesResetLocked()
        }
    }

    private func handleInterruptionEventLocked(began: Bool, shouldResume: Bool?, wasSuspended: Bool) throws -> Error? {
        if began {
            // Apple delivers a historical .began notification with reason == .appWasSuspended
            // when a suspended app returns to the foreground; no matching .ended will arrive,
            // so never treat it as an active interruption.
            if wasSuspended {
                if _isRunning && !isManualRendering {
                    try recoverFromSuspensionLocked()
                }
                return nil
            }
            _isInterrupted = true
            holdsGoInterruption = true
            if _isRunning && !isManualRendering {
                engine.pause()
            }
            cntaudio_interruption_owned(ownerID, 1)
            return nil
        } else {
            guard _isInterrupted else {
                // Ignore stray .ended notifications when no interruption is active.
                return nil
            }
            if let shouldResume, !shouldResume {
                // Another non-mixable session retained audio focus; tear down AVAudioEngine
                // (preserving tap configs) while keeping Go's pump paused until explicit
                // start()/stop(), and notify the host via reportAsyncError.
                teardownEngineLocked(preserveTapConfigs: true, resumeInterruptedGo: false)
                return NTAudioEngineError.interruptionEndedWithoutResume
            }
            #if os(iOS) || os(visionOS)
            if !isManualRendering {
                try AVAudioSession.sharedInstance().setActive(true)
            }
            #endif
            try finishInterruptionLocked()
            return nil
        }
    }

    private func recoverFromSuspensionLocked() throws {
        _isInterrupted = false

        do {
            try configurePlatformSessionLocked()
        } catch {
            teardownEngineLocked(preserveTapConfigs: true, resumeInterruptedGo: true)
            throw error
        }

        let hwRate = currentHardwareSampleRateLocked(fallback: _sampleRate)
        let periodF = currentHardwarePeriodFramesLocked(sampleRate: hwRate)
        let rateMismatch = masterSource == nil || graphSampleRate <= 0 || abs(hwRate - graphSampleRate) > 0.5
        if rateMismatch || pendingConfigChange {
            let targetRate = pendingSimulatedSampleRate ?? hwRate
            let targetPeriod = pendingSimulatedMaxFrames ?? periodF
            pendingConfigChange = false
            pendingSimulatedSampleRate = nil
            pendingSimulatedMaxFrames = nil
            guard !isReconfiguring else {
                clearOwnedInterruptionLocked()
                return
            }
            isReconfiguring = true
            defer { isReconfiguring = false }
            try rebuildAudioGraphAndRestartLocked(
                newSampleRate: targetRate,
                maximumFrameCount: targetPeriod,
                clearInterruptionBeforeStart: true
            )
            return
        }

        reportOutputFormatLocked(sampleRate: hwRate, periodFrames: periodF)
        clearOwnedInterruptionLocked()
        if !engine.isRunning {
            if _injectStartFailureForTesting != nil {
                do {
                    try startEngineCheckingHookLocked()
                } catch {
                    teardownEngineLocked(preserveTapConfigs: true, resumeInterruptedGo: true)
                    throw error
                }
            } else {
                do {
                    try engine.start()
                } catch {
                    guard !isReconfiguring else { return }
                    isReconfiguring = true
                    defer { isReconfiguring = false }
                    try rebuildAudioGraphAndRestartLocked(newSampleRate: hwRate, maximumFrameCount: periodF)
                }
            }
        }
    }

    private func handleMediaServicesResetLocked() throws {
        guard _isRunning, !isManualRendering else {
            needsFreshEngine = true
            return
        }
        guard !isReconfiguring else { return }
        isReconfiguring = true
        defer { isReconfiguring = false }

        // When mediaserverd resets, any prior interruption is dead (no .ended will ever
        // arrive) and Apple requires recreating orphaned AVAudioEngine / AVAudioNode objects.
        // Keep Go's pump paused until configurePlatformSessionLocked + buildAudioGraphLocked
        // have reported the post-reset latency, sample rate, and IO period so Go prefills once
        // at the final hardware format before engine.start() begins pulling audio.
        _isInterrupted = false
        needsFreshEngine = false
        pendingConfigChange = false
        pendingSimulatedSampleRate = nil
        pendingSimulatedMaxFrames = nil

        let prevVolume = engine.mainMixerNode.outputVolume
        detachMasterTapFromNodeLocked()
        detachSpatialMixTapFromNodeLocked()
        removeEngineConfigObserverLocked()
        engine.stop()
        detachAudioGraphNodesLocked()

        engine = AVAudioEngine()
        _engineRecreationCountForTesting += 1
        _rebuildCountForTesting += 1

        do {
            try configurePlatformSessionLocked()
            let sr = currentHardwareSampleRateLocked(fallback: preferredSampleRate)
            _sampleRate = sr
            try buildAudioGraphLocked(isManual: false, periodFramesOverride: nil)
            clearOwnedInterruptionLocked()
            reinstallConfiguredTapsLocked()
            engine.mainMixerNode.outputVolume = prevVolume
            engine.prepare()
            try startEngineCheckingHookLocked()
            installEngineConfigObserverLocked(generation: sessionGeneration)
        } catch {
            teardownEngineLocked(preserveTapConfigs: true, resumeInterruptedGo: true)
            throw error
        }
    }

    private func finishInterruptionLocked() throws {
        _isInterrupted = false
        guard _isRunning else {
            clearOwnedInterruptionLocked()
            return
        }

        if !isManualRendering {
            reportHardwareLatencyLocked()
        }

        let liveRate = isManualRendering ? _sampleRate : currentHardwareSampleRateLocked(fallback: _sampleRate)
        let rateMismatch = masterSource == nil || graphSampleRate <= 0 || abs(liveRate - graphSampleRate) > 0.5
        if pendingConfigChange || rateMismatch {
            let targetRate = pendingSimulatedSampleRate ?? liveRate
            let fallbackPeriod = isManualRendering
                ? configuredManualMaxFrames
                : currentHardwarePeriodFramesLocked(sampleRate: targetRate)
            let targetMaxF = pendingSimulatedMaxFrames ?? fallbackPeriod
            pendingConfigChange = false
            pendingSimulatedSampleRate = nil
            pendingSimulatedMaxFrames = nil
            isReconfiguring = true
            defer { isReconfiguring = false }
            // Rebuild, report the new sample rate / IO period, and flush/prefill Go's
            // interrupted rings BEFORE engine.start() begins pulling audio callbacks:
            try rebuildAudioGraphAndRestartLocked(
                newSampleRate: targetRate,
                maximumFrameCount: targetMaxF,
                clearInterruptionBeforeStart: true
            )
        } else if !isManualRendering {
            let periodF = currentHardwarePeriodFramesLocked(sampleRate: liveRate)
            reportOutputFormatLocked(sampleRate: liveRate, periodFrames: periodF)
            clearOwnedInterruptionLocked()
            if !engine.isRunning {
                if _injectStartFailureForTesting != nil {
                    do {
                        try startEngineCheckingHookLocked()
                    } catch {
                        teardownEngineLocked(preserveTapConfigs: true, resumeInterruptedGo: true)
                        throw error
                    }
                } else {
                    do {
                        try engine.start()
                    } catch {
                        let hwRate = currentHardwareSampleRateLocked(fallback: _sampleRate)
                        let fallbackPeriod = currentHardwarePeriodFramesLocked(sampleRate: hwRate)
                        isReconfiguring = true
                        defer { isReconfiguring = false }
                        try rebuildAudioGraphAndRestartLocked(newSampleRate: hwRate, maximumFrameCount: fallbackPeriod)
                    }
                }
            }
        } else {
            clearOwnedInterruptionLocked()
        }
    }

    /// Applies a hardware route / sample-rate change across both `AVAudioEngine` source nodes
    /// and Go's `output/apple` resampler without freeing or orphaning spatial emitter streams.
    public func simulateRouteChange(sampleRate newSampleRate: Double, maximumFrameCount: AVAudioFrameCount = 0) throws {
        try withLock {
            try simulateRouteChangeLocked(sampleRate: newSampleRate, maximumFrameCount: maximumFrameCount)
        }
    }

    func simulatePlatformRouteChangeForTesting() throws {
        try withLock {
            try handlePlatformRouteChangeLocked()
        }
    }

    private func simulateRouteChangeLocked(sampleRate newSampleRate: Double, maximumFrameCount: AVAudioFrameCount) throws {
        guard newSampleRate.isFinite, newSampleRate > 0 else { return }
        let periodF: AVAudioFrameCount
        if isManualRendering {
            periodF = max(configuredManualMaxFrames, maximumFrameCount)
        } else if maximumFrameCount > 0 {
            periodF = maximumFrameCount
        } else {
            periodF = currentHardwarePeriodFramesLocked(sampleRate: newSampleRate)
        }
        if !_isRunning {
            _sampleRate = newSampleRate
            hasPreStartRouteSampleRate = true
            reportOutputFormatLocked(sampleRate: newSampleRate, periodFrames: periodF)
            return
        }
        if _isInterrupted {
            pendingConfigChange = true
            pendingSimulatedSampleRate = newSampleRate
            pendingSimulatedMaxFrames = periodF
            return
        }
        guard !isReconfiguring else { return }

        // Only skip graph rebuild when the active graph's sample rate matches, manual mode's
        // maximumFrameCount accommodates periodF, and AVAudioEngine is still running.
        let activeGraphMatches = masterSource != nil && graphSampleRate > 0 && abs(newSampleRate - graphSampleRate) <= 0.5
        let manualCapMatches = !isManualRendering || (engine.isInManualRenderingMode && periodF <= engine.manualRenderingMaximumFrameCount)
        if activeGraphMatches && manualCapMatches && (isManualRendering || engine.isRunning) {
            _sampleRate = newSampleRate
            reportOutputFormatLocked(sampleRate: newSampleRate, periodFrames: periodF)
            return
        }

        isReconfiguring = true
        defer { isReconfiguring = false }
        try rebuildAudioGraphAndRestartLocked(newSampleRate: newSampleRate, maximumFrameCount: periodF)
    }

    private func handlePlatformRouteChangeLocked() throws {
        guard _isRunning, !isManualRendering else { return }
        if _isInterrupted {
            // Do not cache or forward a mid-interruption (e.g. phone call HFP 16/24 kHz)
            // session rate; finishInterruptionLocked / recoverFromSuspensionLocked will
            // query the live post-interruption hardware sample rate after reactivation.
            pendingConfigChange = true
            pendingSimulatedSampleRate = nil
            pendingSimulatedMaxFrames = nil
            return
        }
        guard !isReconfiguring else { return }

        reportHardwareLatencyLocked()
        let hwRate = currentHardwareSampleRateLocked(fallback: _sampleRate)
        let periodF = currentHardwarePeriodFramesLocked(sampleRate: hwRate)
        let activeGraphMatches = masterSource != nil && graphSampleRate > 0 && abs(hwRate - graphSampleRate) <= 0.5
        if engine.isRunning && activeGraphMatches {
            _sampleRate = hwRate
            reportOutputFormatLocked(sampleRate: hwRate, periodFrames: periodF)
            return
        }

        isReconfiguring = true
        defer { isReconfiguring = false }
        try rebuildAudioGraphAndRestartLocked(newSampleRate: hwRate, maximumFrameCount: periodF)
    }

    /// Rebuilds and restarts the live `AVAudioEngine` graph after a hardware device,
    /// channel-layout, or sample-rate change (`.AVAudioEngineConfigurationChange`).
    public func handleConfigurationChange() throws {
        try withLock {
            try handleConfigurationChangeLocked()
        }
    }

    private func handleConfigurationChangeLocked() throws {
        guard _isRunning, !isManualRendering else { return }
        if _isInterrupted {
            pendingConfigChange = true
            return
        }
        guard !isReconfiguring else { return }

        reportHardwareLatencyLocked()
        let hwRate = currentHardwareSampleRateLocked(fallback: _sampleRate)
        let periodF = currentHardwarePeriodFramesLocked(sampleRate: hwRate)
        // Avoid a redundant second dropout when routeChangeNotification already rebuilt
        // and restarted AVAudioEngine at the new hardware sample rate:
        let activeGraphMatches = masterSource != nil && graphSampleRate > 0 && abs(hwRate - graphSampleRate) <= 0.5
        if engine.isRunning && activeGraphMatches {
            _sampleRate = hwRate
            reportOutputFormatLocked(sampleRate: hwRate, periodFrames: periodF)
            return
        }

        isReconfiguring = true
        defer { isReconfiguring = false }
        try rebuildAudioGraphAndRestartLocked(newSampleRate: hwRate, maximumFrameCount: periodF)
    }

    private func currentHardwareSampleRateLocked(fallback: Double) -> Double {
        #if os(iOS) || os(visionOS)
        let sessionRate = AVAudioSession.sharedInstance().sampleRate
        if sessionRate.isFinite && sessionRate > 0 {
            return sessionRate
        }
        #elseif os(macOS)
        if let au = engine.outputNode.audioUnit {
            var deviceID = AudioObjectID(kAudioObjectUnknown)
            var devSize = UInt32(MemoryLayout<AudioObjectID>.size)
            let devStatus = AudioUnitGetProperty(
                au,
                kAudioOutputUnitProperty_CurrentDevice,
                kAudioUnitScope_Global,
                0,
                &deviceID,
                &devSize
            )
            if devStatus == noErr && deviceID != kAudioObjectUnknown {
                var nominalRate: Float64 = 0
                var rateSize = UInt32(MemoryLayout<Float64>.size)
                var addr = AudioObjectPropertyAddress(
                    mSelector: kAudioDevicePropertyNominalSampleRate,
                    mScope: kAudioObjectPropertyScopeGlobal,
                    mElement: kAudioObjectPropertyElementMain
                )
                let rateStatus = AudioObjectGetPropertyData(
                    deviceID,
                    &addr,
                    0,
                    nil,
                    &rateSize,
                    &nominalRate
                )
                if rateStatus == noErr && nominalRate.isFinite && nominalRate > 0 {
                    return nominalRate
                }
            }
        }
        #endif
        let outRate = engine.outputNode.outputFormat(forBus: 0).sampleRate
        if outRate.isFinite && outRate > 0 {
            return outRate
        }
        let inRate = engine.outputNode.inputFormat(forBus: 0).sampleRate
        if inRate.isFinite && inRate > 0 {
            return inRate
        }
        return fallback
    }

    private func currentHardwarePeriodFramesLocked(sampleRate: Double) -> AVAudioFrameCount {
        let sr = (sampleRate.isFinite && sampleRate > 0) ? sampleRate : preferredSampleRate
        #if os(iOS) || os(visionOS)
        let ioDur = AVAudioSession.sharedInstance().ioBufferDuration
        if ioDur.isFinite && ioDur > 0 {
            let frames = Int((ioDur * sr).rounded())
            if frames > 0 {
                return AVAudioFrameCount(max(64, min(16_384, frames)))
            }
        }
        #elseif os(macOS)
        if let au = engine.outputNode.audioUnit {
            var bufFrames: UInt32 = 0
            var propSize = UInt32(MemoryLayout<UInt32>.size)
            let status = AudioUnitGetProperty(
                au,
                kAudioDevicePropertyBufferFrameSize,
                kAudioUnitScope_Global,
                0,
                &bufFrames,
                &propSize
            )
            if status == noErr && bufFrames >= 32 && bufFrames <= 16_384 {
                return AVAudioFrameCount(bufFrames)
            }
        }
        #endif
        return 512
    }

    private func reportHardwareLatencyLocked() {
        #if os(iOS) || os(visionOS)
        let outLatSec = AVAudioSession.sharedInstance().outputLatency
        if outLatSec.isFinite && outLatSec > 0 && outLatSec < 10.0 {
            let ns = Int64((outLatSec * 1_000_000_000.0).rounded())
            if ns > 0 {
                cntaudio_set_output_latency_ns(ns)
            }
        }
        #endif
    }

    private func reportOutputFormatLocked(sampleRate: Double, periodFrames: AVAudioFrameCount) {
        let clamped = max(periodFrames, 64)
        _lastReportedPeriodFramesForTesting = clamped
        cntaudio_set_output_format(sampleRate, UInt32(clamped))
    }

    private func startEngineCheckingHookLocked() throws {
        if let hook = _injectStartFailureForTesting {
            try hook()
        }
        try engine.start()
    }

    private func reportAsyncError(_ error: Error) {
        let cb: ((Error) -> Void)? = withLock {
            _lastAsyncError = error
            return _onError
        }
        cb?(error)
        NotificationCenter.default.post(
            name: Self.didFailAsyncRestartNotification,
            object: self,
            userInfo: ["error": error]
        )
    }

    private func removeEngineConfigObserverLocked() {
        if let obs = engineConfigObserver {
            NotificationCenter.default.removeObserver(obs)
            engineConfigObserver = nil
        }
    }

    private func teardownEngineLocked(preserveTapConfigs: Bool, resumeInterruptedGo: Bool) {
        sessionGeneration &+= 1
        removeEngineConfigObserverLocked()
        for obs in notificationObservers {
            NotificationCenter.default.removeObserver(obs)
        }
        notificationObservers.removeAll()
        clockTimer?.cancel()
        clockTimer = nil
        emitterSyncScheduled = false

        let wasActiveOrInterrupted = holdsGoInterruption || _isRunning || isManualRendering || _isInterrupted || engine.isRunning || engine.isInManualRenderingMode
        _isInterrupted = false
        if resumeInterruptedGo && wasActiveOrInterrupted {
            clearOwnedInterruptionLocked()
        }
        pendingConfigChange = false
        pendingSimulatedSampleRate = nil
        pendingSimulatedMaxFrames = nil

        if preserveTapConfigs {
            detachMasterTapFromNodeLocked()
            detachSpatialMixTapFromNodeLocked()
        } else {
            removeMasterTapLocked()
            removeSpatialMixTapLocked()
        }

        if _isRunning || isManualRendering || engine.isRunning || engine.isInManualRenderingMode {
            engine.stop()
        }
        detachAudioGraphNodesLocked()
        if isManualRendering || engine.isInManualRenderingMode {
            engine.disableManualRenderingMode()
        }
        needsFreshEngine = true
        _isRunning = false
        isManualRendering = false
    }

    private func rebuildAudioGraphAndRestartLocked(
        newSampleRate: Double,
        maximumFrameCount: AVAudioFrameCount,
        clearInterruptionBeforeStart: Bool = false
    ) throws {
        _rebuildCountForTesting += 1
        let prevVolume = engine.mainMixerNode.outputVolume
        let wasManual = isManualRendering
        detachMasterTapFromNodeLocked()
        detachSpatialMixTapFromNodeLocked()
        engine.stop()
        detachAudioGraphNodesLocked()
        if wasManual || engine.isInManualRenderingMode {
            engine.disableManualRenderingMode()
        }

        do {
            _sampleRate = newSampleRate
            if wasManual {
                let manualMax = max(configuredManualMaxFrames, max(maximumFrameCount, 1))
                configuredManualMaxFrames = manualMax
                try buildAudioGraphLocked(isManual: true, periodFramesOverride: manualMax)
                if clearInterruptionBeforeStart {
                    clearOwnedInterruptionLocked()
                }
                let fmt = AVAudioFormat(standardFormatWithSampleRate: _sampleRate, channels: 2)!
                try engine.enableManualRenderingMode(.offline, format: fmt, maximumFrameCount: manualMax)
                reinstallConfiguredTapsLocked()
            } else {
                try buildAudioGraphLocked(isManual: false, periodFramesOverride: maximumFrameCount)
                if clearInterruptionBeforeStart {
                    clearOwnedInterruptionLocked()
                }
                reinstallConfiguredTapsLocked()
            }
            engine.mainMixerNode.outputVolume = prevVolume
            engine.prepare()
            try startEngineCheckingHookLocked()
        } catch {
            teardownEngineLocked(preserveTapConfigs: true, resumeInterruptedGo: true)
            throw error
        }
    }

    private func detachAudioGraphNodesLocked() {
        for (sid, node) in emitterSources {
            engine.detach(node)
            cntaudio_clear_stream_boost(sid)
        }
        emitterSources.removeAll()
        lastEmitterGeneration = 0
        graphSampleRate = 0
        if let src = masterSource {
            engine.detach(src)
            masterSource = nil
        }
        if let env = environmentNode {
            engine.detach(env)
            environmentNode = nil
        }
    }

    public var underruns: UInt64 {
        cntaudio_master_underruns()
    }

    public func streamUnderruns(streamID: UInt32) -> UInt64 {
        cntaudio_stream_underruns(streamID)
    }

    public var playedFrames: UInt64 {
        cntaudio_played_frames()
    }

    public func stop() {
        withLock {
            teardownEngineLocked(preserveTapConfigs: false, resumeInterruptedGo: true)
            NTAudioSessionCoordinator.shared.releaseEngine(ownerID: ownerID)
        }
    }

    // MARK: - Internal setup

    private func configurePlatformSessionLocked() throws {
        _sessionConfigureCountForTesting += 1
        try NTAudioSessionCoordinator.shared.acquireEngine(
            ownerID: ownerID,
            preferredSampleRate: preferredSampleRate
        )
        #if os(iOS) || os(visionOS)
        let session = AVAudioSession.sharedInstance()
        if session.sampleRate.isFinite && session.sampleRate > 0 {
            _sampleRate = session.sampleRate
        } else if !hasPreStartRouteSampleRate {
            _sampleRate = preferredSampleRate
        }
        reportHardwareLatencyLocked()
        #else
        if !hasPreStartRouteSampleRate {
            _sampleRate = currentHardwareSampleRateLocked(fallback: preferredSampleRate)
        }
        #endif
        hasPreStartRouteSampleRate = false
    }

    private func buildAudioGraphLocked(isManual: Bool, periodFramesOverride: AVAudioFrameCount?) throws {
        detachAudioGraphNodesLocked()
        let stereoFormat = AVAudioFormat(standardFormatWithSampleRate: _sampleRate, channels: 2)!

        // Realtime render block: strictly calls C inline reader without Swift
        // allocation, locks, or Objective-C messaging.
        let src = AVAudioSourceNode(format: stereoFormat) { _, timestamp, frameCount, audioBufferList -> OSStatus in
            let abl = UnsafeMutableAudioBufferListPointer(audioBufferList)
            let neededBytes = frameCount * UInt32(MemoryLayout<Float>.size)
            if abl.count >= 2,
               abl[0].mDataByteSize >= neededBytes,
               abl[1].mDataByteSize >= neededBytes,
               let left = abl[0].mData?.assumingMemoryBound(to: Float.self),
               let right = abl[1].mData?.assumingMemoryBound(to: Float.self) {
                let ht = timestamp.pointee.mFlags.contains(.hostTimeValid) ? timestamp.pointee.mHostTime : 0
                let tok = NTAudioEngine.makeAudioCycleToken(timestamp)
                _ = cntaudio_pull_master_stereo_timed(left, right, frameCount, ht, tok)
                for idx in 2..<abl.count {
                    if let extra = abl[idx].mData, abl[idx].mDataByteSize > 0 {
                        memset(extra, 0, Int(abl[idx].mDataByteSize))
                    }
                }
            } else {
                for buf in abl {
                    if let data = buf.mData, buf.mDataByteSize > 0 {
                        memset(data, 0, Int(buf.mDataByteSize))
                    }
                }
            }
            return noErr
        }

        engine.attach(src)
        connectNodeLocked(src, to: engine.mainMixerNode, format: stereoFormat)
        masterSource = src
        graphSampleRate = _sampleRate

        if mode == .systemSpatialized {
            let env = AVAudioEnvironmentNode()
            if isManual {
                env.outputType = .headphones
            }
            env.distanceAttenuationParameters.distanceAttenuationModel = .inverse
            env.distanceAttenuationParameters.referenceDistance = 1.0
            env.distanceAttenuationParameters.maximumDistance = 100.0
            env.distanceAttenuationParameters.rolloffFactor = 1.0
            engine.attach(env)
            connectNodeLocked(env, to: engine.mainMixerNode, format: stereoFormat)
            environmentNode = env
            syncSpatialEmittersLocked()
        }

        if !isManual {
            let hwOutFmt = engine.outputNode.outputFormat(forBus: 0)
            let hwInFmt = engine.outputNode.inputFormat(forBus: 0)
            if (hwOutFmt.channelCount > 0 && hwOutFmt.sampleRate > 0) || (hwInFmt.channelCount > 0 && hwInFmt.sampleRate > 0) {
                engine.connect(engine.mainMixerNode, to: engine.outputNode, format: nil)
            }
        }

        let periodFrames = periodFramesOverride ?? currentHardwarePeriodFramesLocked(sampleRate: _sampleRate)
        reportOutputFormatLocked(sampleRate: _sampleRate, periodFrames: periodFrames)
    }

    private func connectNodeLocked(_ source: AVAudioNode, to dest: AVAudioNode, format: AVAudioFormat?) {
        engine.connect(source, to: dest, format: format)
    }

    private func startClockTelemetryTimerLocked() {
        let timer = DispatchSource.makeTimerSource(queue: clockQueue)
        timer.schedule(deadline: .now() + .milliseconds(8), repeating: .milliseconds(8))
        timer.setEventHandler {
            cntaudio_flush_clock_telemetry()
        }
        timer.resume()
        clockTimer = timer
    }

    private func installEngineConfigObserverLocked(generation: UInt64) {
        removeEngineConfigObserverLocked()
        // Dispatch asynchronously off CoreAudio's notification thread before acquiring
        // stateLock or reconfiguring AVAudioEngine (required across macOS, iOS, visionOS).
        engineConfigObserver = NotificationCenter.default.addObserver(
            forName: .AVAudioEngineConfigurationChange,
            object: engine,
            queue: nil
        ) { [weak self] _ in
            DispatchQueue.main.async { [weak self] in
                guard let self else { return }
                var caught: Error?
                self.withLock {
                    guard self.sessionGeneration == generation else { return }
                    do {
                        try self.handleConfigurationChangeLocked()
                    } catch {
                        caught = error
                    }
                }
                if let caught {
                    self.reportAsyncError(caught)
                }
            }
        }
    }

    private func installSessionNotificationsLocked(generation: UInt64) {
        installEngineConfigObserverLocked(generation: generation)

        #if os(iOS) || os(visionOS)
        let nc = NotificationCenter.default
        let intObs = nc.addObserver(
            forName: AVAudioSession.interruptionNotification,
            object: AVAudioSession.sharedInstance(),
            queue: nil
        ) { [weak self] note in
            let userInfo = note.userInfo
            let rawType = userInfo?[AVAudioSessionInterruptionTypeKey] as? UInt
            let rawOptions = userInfo?[AVAudioSessionInterruptionOptionKey] as? UInt
            let rawReason = userInfo?[AVAudioSessionInterruptionReasonKey] as? UInt
            let legacySusp = (userInfo?["AVAudioSessionInterruptionWasSuspendedKey"] as? NSNumber)?.boolValue ?? false
            // AVAudioSession.InterruptionReason.appWasSuspended rawValue == 1 (checked by raw value
            // alongside AVAudioSessionInterruptionWasSuspendedKey without triggering iOS 16 deprecation warnings):
            let wasSuspended = legacySusp || (rawReason == 1)
            let shouldResume: Bool? = rawOptions.map {
                AVAudioSession.InterruptionOptions(rawValue: $0).contains(.shouldResume)
            }
            DispatchQueue.main.async { [weak self] in
                guard let self,
                      let rawType,
                      let type = AVAudioSession.InterruptionType(rawValue: rawType) else { return }
                var caught: Error?
                self.withLock {
                    guard self.sessionGeneration == generation else { return }
                    do {
                        switch type {
                        case .began:
                            caught = try self.handleInterruptionEventLocked(began: true, shouldResume: nil, wasSuspended: wasSuspended)
                        case .ended:
                            caught = try self.handleInterruptionEventLocked(began: false, shouldResume: shouldResume, wasSuspended: false)
                        @unknown default:
                            break
                        }
                    } catch {
                        self.teardownEngineLocked(preserveTapConfigs: true, resumeInterruptedGo: true)
                        caught = error
                    }
                }
                if let caught {
                    self.reportAsyncError(caught)
                }
            }
        }
        let routeObs = nc.addObserver(
            forName: AVAudioSession.routeChangeNotification,
            object: AVAudioSession.sharedInstance(),
            queue: nil
        ) { [weak self] _ in
            DispatchQueue.main.async { [weak self] in
                guard let self else { return }
                var caught: Error?
                self.withLock {
                    guard self.sessionGeneration == generation else { return }
                    do {
                        try self.handlePlatformRouteChangeLocked()
                    } catch {
                        caught = error
                    }
                }
                if let caught {
                    self.reportAsyncError(caught)
                }
            }
        }
        notificationObservers.append(contentsOf: [intObs, routeObs])
        #endif
    }
}
