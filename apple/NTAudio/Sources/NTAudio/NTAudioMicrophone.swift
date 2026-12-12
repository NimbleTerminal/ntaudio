// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

import AVFAudio
#if os(macOS)
import AVFoundation
#endif
#if canImport(CNTAudio)
import CNTAudio
#endif
import Foundation

public enum NTAudioMicrophoneError: Error, Sendable, Equatable {
    case invalidConfiguration
    case permissionDenied
    case inputUnavailable
    case formatConversionFailed
}

/// Refcounted C-callback bridge box holding a lock-protected weak reference to
/// `NTAudioMicrophone`. C retains `NTAudioMicHostBox` across in-flight callbacks
/// (eliminating any use-after-free window against `deinit`) without preventing
/// `NTAudioMicrophone.deinit` from running when Swift drops its owner reference.
private final class NTAudioMicHostBox: @unchecked Sendable {
    private let lock = NSLock()
    private weak var _mic: NTAudioMicrophone?

    init(_ mic: NTAudioMicrophone) {
        self._mic = mic
    }

    func loadMic() -> NTAudioMicrophone? {
        lock.lock()
        defer { lock.unlock() }
        return _mic
    }

    func clearMic() {
        lock.lock()
        _mic = nil
        lock.unlock()
    }

    var opaquePtr: UnsafeMutableRawPointer {
        Unmanaged.passUnretained(self).toOpaque()
    }
}

private func cMicStartBridge(
    sampleRate: Double,
    channels: UInt32,
    echoCancellation: Int32,
    userData: UnsafeMutableRawPointer?
) -> Int32 {
    guard let userData else { return -1 }
    let box = Unmanaged<NTAudioMicHostBox>.fromOpaque(userData).takeUnretainedValue()
    guard let mic = box.loadMic() else { return -1 }
    return mic.handleGoStartRequest(
        sampleRate: sampleRate,
        channels: channels,
        echoCancellation: echoCancellation != 0
    )
}

private func cMicPauseBridge(userData: UnsafeMutableRawPointer?) {
    guard let userData else { return }
    let box = Unmanaged<NTAudioMicHostBox>.fromOpaque(userData).takeUnretainedValue()
    box.loadMic()?.handleGoPauseRequest()
}

private func cMicCloseBridge(userData: UnsafeMutableRawPointer?) {
    guard let userData else { return }
    let box = Unmanaged<NTAudioMicHostBox>.fromOpaque(userData).takeUnretainedValue()
    box.loadMic()?.handleGoCloseRequest()
}

private func cMicReleaseBridge(userData: UnsafeMutableRawPointer?) {
    guard let userData else { return }
    Unmanaged<NTAudioMicHostBox>.fromOpaque(userData).release()
}

/// Coordinates which `NTAudioMicrophone` instance owns Go's single C capture
/// host callback slot so constructing or stopping an idle second instance never
/// hijacks or silences an actively capturing instance.
private final class NTAudioMicHostRegistry: @unchecked Sendable {
    static let shared = NTAudioMicHostRegistry()

    private let lock = NSLock()
    private weak var activeBox: NTAudioMicHostBox?
    private weak var standbyBox: NTAudioMicHostBox?

    private func bindBoxToCLocked(_ box: NTAudioMicHostBox) {
        let retained = Unmanaged.passRetained(box).toOpaque()
        cntaudio_capture_set_host_callbacks(
            cMicStartBridge,
            cMicPauseBridge,
            cMicCloseBridge,
            cMicReleaseBridge,
            retained
        )
    }

    func registerStandby(_ box: NTAudioMicHostBox) {
        lock.lock()
        defer { lock.unlock() }
        standbyBox = box
        if let cur = activeBox, cur.loadMic() != nil {
            // An active instance currently owns capture; do not overwrite its C callbacks!
            return
        }
        activeBox = nil
        bindBoxToCLocked(box)
    }

    func takeDisplacedActive(except box: NTAudioMicHostBox) -> NTAudioMicrophone? {
        lock.lock()
        defer { lock.unlock() }
        if let cur = activeBox, cur !== box {
            let mic = cur.loadMic()
            activeBox = nil
            cntaudio_capture_clear_host_callbacks_if(cur.opaquePtr)
            return mic
        }
        return nil
    }

    @discardableResult
    func activate(_ box: NTAudioMicHostBox) -> NTAudioMicrophone? {
        lock.lock()
        let displaced: NTAudioMicrophone?
        if let cur = activeBox, cur !== box {
            displaced = cur.loadMic()
        } else {
            displaced = nil
        }
        activeBox = box
        bindBoxToCLocked(box)
        lock.unlock()
        return displaced
    }

    func deactivate(_ box: NTAudioMicHostBox, clearStandby: Bool) {
        lock.lock()
        defer { lock.unlock() }
        if clearStandby, standbyBox === box {
            standbyBox = nil
        }
        guard activeBox === box else {
            if clearStandby {
                cntaudio_capture_clear_host_callbacks_if(box.opaquePtr)
            }
            return
        }
        activeBox = nil
        if let sb = standbyBox, sb !== box, sb.loadMic() != nil {
            bindBoxToCLocked(sb)
        } else if !clearStandby, box.loadMic() != nil {
            standbyBox = box
            bindBoxToCLocked(box)
        } else {
            cntaudio_capture_clear_host_callbacks_if(box.opaquePtr)
        }
    }
}

/// Opt-in Apple microphone capture wrapper feeding Go's lock-free `input/apple`
/// capture SPSC ring (`cntaudio_capture_write_planar_f32`) and coordinating
/// bidirectional lifecycle (`Pause` / `Resume` / `Close`) + shared `AVAudioSession`
/// ownership with `NTAudioEngine`.
public final class NTAudioMicrophone {
    private static let stateLive: UInt32 = 2
    private static let statePaused: UInt32 = 3
    private static let stateInterrupted: UInt32 = 4
    private static let stateLost: UInt32 = 5

    struct HardwareHooksForTesting {
        var startHardware: (_ preferredRate: Double, _ channels: AVAudioChannelCount, _ echoCancel: Bool) throws -> (sampleRate: Double, channels: AVAudioChannelCount)
        var stopHardware: () -> Void
    }

    public let preferredSampleRate: Double
    public let channels: AVAudioChannelCount
    public let echoCancellation: Bool

    private let ownerID: UInt64 = cntaudio_next_owner_id()
    private let lock = NSRecursiveLock()
    private var hostBox: NTAudioMicHostBox!
    private var allowsHostBinding: Bool
    private var requestedSampleRate: Double
    private var requestedChannels: AVAudioChannelCount
    private var requestedEchoCancellation: Bool
    private var captureEngine = AVAudioEngine()
    private var tapInstalled = false
    private var _isRunning = false
    private var wantsRunning = false
    private var _isInterrupted = false
    private var sessionGeneration: UInt64 = 0
    private var _actualSampleRate: Double
    private var _actualChannels: AVAudioChannelCount
    private var engineConfigObserver: NSObjectProtocol?
    private var notificationObservers: [NSObjectProtocol] = []
    var hardwareHooksForTesting: HardwareHooksForTesting?

    public var isRunning: Bool {
        lock.lock()
        defer { lock.unlock() }
        return _isRunning
    }

    public var isInterrupted: Bool {
        lock.lock()
        defer { lock.unlock() }
        return _isInterrupted
    }

    public var sampleRate: Double {
        lock.lock()
        defer { lock.unlock() }
        return _actualSampleRate
    }

    public init(
        preferredSampleRate: Double = 48_000,
        channels: AVAudioChannelCount = 1,
        echoCancellation: Bool = false,
        bindHostCallbacks: Bool = true
    ) {
        self.preferredSampleRate = preferredSampleRate > 0 ? preferredSampleRate : 48_000
        self.channels = channels >= 2 ? 2 : 1
        self.echoCancellation = echoCancellation
        self.allowsHostBinding = bindHostCallbacks
        self.requestedSampleRate = self.preferredSampleRate
        self.requestedChannels = self.channels
        self.requestedEchoCancellation = self.echoCancellation
        self._actualSampleRate = self.preferredSampleRate
        self._actualChannels = self.channels
        let box = NTAudioMicHostBox(self)
        self.hostBox = box
        if bindHostCallbacks {
            NTAudioMicHostRegistry.shared.registerStandby(box)
        }
    }

    deinit {
        if let box = hostBox {
            box.clearMic()
            NTAudioMicHostRegistry.shared.deactivate(box, clearStandby: true)
        }
        // Only tear down hardware / session if capture was actually started or armed;
        // never touch AVAudioSession or Go capture state on a never-started instance!
        lock.lock()
        let active = _isRunning || wantsRunning || tapInstalled
        lock.unlock()
        if active {
            stopInternal(notifyGoState: false, releaseHostOwnership: false, clearStandby: true)
        } else {
            lock.lock()
            removeAllObserversLocked()
            lock.unlock()
        }
    }

    /// Binds this `NTAudioMicrophone` as standby host for Go `input/apple.Open()`
    /// without displacing an already-capturing `NTAudioMicrophone` instance.
    public func registerAsGlobalCaptureHost() {
        lock.lock()
        allowsHostBinding = true
        lock.unlock()
        NTAudioMicHostRegistry.shared.registerStandby(hostBox)
    }

    /// Requests OS microphone recording permission asynchronously without opening
    /// an active audio capture graph.
    public static func requestPermission() async -> Bool {
        await AVAudioApplication.requestRecordPermission()
    }

    /// Starts live hardware microphone capture into the Go `input/apple` C ring.
    public func start() throws {
        lock.lock()
        requestedSampleRate = preferredSampleRate
        requestedChannels = channels
        requestedEchoCancellation = echoCancellation
        lock.unlock()
        try startInternal(fromGo: false)
    }

    private func startInternal(fromGo: Bool) throws {
        // Stop any displaced active microphone BEFORE acquiring AVAudioSession or
        // installing our tap so two taps never race the single-producer C ring and
        // NTAudioSessionCoordinator sees only the new owner's profile.
        lock.lock()
        let bindHost = allowsHostBinding
        lock.unlock()
        if bindHost {
            if let displaced = NTAudioMicHostRegistry.shared.takeDisplacedActive(except: hostBox) {
                displaced.stopWhenDisplaced()
            }
        }

        var lateDisplaced: NTAudioMicrophone?

        lock.lock()
        if _isRunning {
            if allowsHostBinding {
                lateDisplaced = NTAudioMicHostRegistry.shared.activate(hostBox)
                cntaudio_capture_set_format_from(hostBox.opaquePtr, _actualSampleRate, UInt32(_actualChannels))
                if fromGo {
                    cntaudio_capture_set_state_from(hostBox.opaquePtr, Self.stateLive)
                } else {
                    cntaudio_capture_notify_host_started_from(hostBox.opaquePtr)
                }
            }
            lock.unlock()
            lateDisplaced?.stopWhenDisplaced()
            return
        }

        sessionGeneration &+= 1
        let gen = sessionGeneration
        wantsRunning = true
        _isInterrupted = false

        do {
            if allowsHostBinding {
                lateDisplaced = NTAudioMicHostRegistry.shared.activate(hostBox)
            }
            try startHardwareAndAcquireSessionLocked(generation: gen)
            if allowsHostBinding {
                cntaudio_capture_set_format_from(hostBox.opaquePtr, _actualSampleRate, UInt32(_actualChannels))
                if fromGo {
                    cntaudio_capture_set_state_from(hostBox.opaquePtr, Self.stateLive)
                } else {
                    cntaudio_capture_notify_host_started_from(hostBox.opaquePtr)
                }
            }
            lock.unlock()
        } catch {
            wantsRunning = false
            _isRunning = false
            teardownHardwareOnlyLocked()
            NTAudioSessionCoordinator.shared.releaseMicrophone(ownerID: ownerID)
            if allowsHostBinding {
                NTAudioMicHostRegistry.shared.deactivate(hostBox, clearStandby: false)
            }
            lock.unlock()
            lateDisplaced?.stopWhenDisplaced()
            throw error
        }

        lateDisplaced?.stopWhenDisplaced()
    }

    /// Stops hardware acquisition immediately and clears the system microphone
    /// privacy indicator while keeping the Go `input/apple.Stream` resumable.
    public func pause() {
        stopInternal(notifyGoState: true, releaseHostOwnership: false, clearStandby: false)
    }

    /// Stops capture permanently and releases observers.
    public func stop() {
        stopInternal(notifyGoState: true, releaseHostOwnership: true, clearStandby: true)
    }

    fileprivate func stopWhenDisplaced() {
        stopInternal(notifyGoState: false, releaseHostOwnership: false, clearStandby: false)
    }

    private func stopInternal(notifyGoState: Bool, releaseHostOwnership: Bool, clearStandby: Bool) {
        let box = hostBox
        lock.lock()
        let bindHost = allowsHostBinding
        sessionGeneration &+= 1
        let wasActive = _isRunning || wantsRunning || tapInstalled
        wantsRunning = false
        _isInterrupted = false
        removeAllObserversLocked()
        if wasActive {
            teardownHardwareOnlyLocked()
            NTAudioSessionCoordinator.shared.releaseMicrophone(ownerID: ownerID)
        }
        lock.unlock()

        // Never emit Go state changes from an idle / never-started instance!
        if notifyGoState && wasActive && bindHost, let box {
            cntaudio_capture_set_state_from(box.opaquePtr, Self.statePaused)
        }
        if releaseHostOwnership && bindHost, let box {
            NTAudioMicHostRegistry.shared.deactivate(box, clearStandby: clearStandby)
        }
    }

    fileprivate func handleGoStartRequest(sampleRate: Double, channels: UInt32, echoCancellation: Bool) -> Int32 {
        lock.lock()
        let prevReqRate = requestedSampleRate
        let prevReqCh = requestedChannels
        let prevReqEcho = requestedEchoCancellation
        if sampleRate > 0 {
            requestedSampleRate = sampleRate
        }
        if channels == 1 || channels == 2 {
            requestedChannels = AVAudioChannelCount(channels)
        }
        requestedEchoCancellation = echoCancellation
        let wasAlreadyRunning = _isRunning
        let paramsChanged =
            requestedSampleRate != prevReqRate ||
            requestedChannels != prevReqCh ||
            requestedEchoCancellation != prevReqEcho
        if wasAlreadyRunning && paramsChanged {
            teardownHardwareOnlyLocked()
        }
        lock.unlock()
        do {
            try startInternal(fromGo: true)
            return 0
        } catch let err as NTAudioMicrophoneError {
            switch err {
            case .permissionDenied:
                return -5
            case .inputUnavailable:
                return -4
            default:
                return -1
            }
        } catch {
            return -1
        }
    }

    fileprivate func handleGoPauseRequest() {
        stopInternal(notifyGoState: false, releaseHostOwnership: false, clearStandby: false)
    }

    fileprivate func handleGoCloseRequest() {
        stopInternal(notifyGoState: false, releaseHostOwnership: true, clearStandby: false)
    }

    private func startHardwareAndAcquireSessionLocked(generation: UInt64) throws {
        if hardwareHooksForTesting == nil {
            switch AVAudioApplication.shared.recordPermission {
            case .denied:
                throw NTAudioMicrophoneError.permissionDenied
            default:
                break
            }
            #if os(macOS)
            let auth = AVCaptureDevice.authorizationStatus(for: .audio)
            if auth == .denied || auth == .restricted {
                throw NTAudioMicrophoneError.permissionDenied
            }
            #endif
        }

        let effRate = requestedSampleRate > 0 ? requestedSampleRate : preferredSampleRate
        let effCh: AVAudioChannelCount = requestedChannels >= 2 ? 2 : 1
        let effEcho = requestedEchoCancellation

        try NTAudioSessionCoordinator.shared.acquireMicrophone(
            ownerID: ownerID,
            preferredSampleRate: effRate,
            voiceChat: effEcho
        )

        if let hooks = hardwareHooksForTesting {
            let negotiated = try hooks.startHardware(effRate, effCh, effEcho)
            _actualSampleRate = negotiated.sampleRate
            _actualChannels = negotiated.channels
            _isRunning = true
            if allowsHostBinding {
                cntaudio_capture_set_format_from(hostBox.opaquePtr, negotiated.sampleRate, UInt32(negotiated.channels))
            }
            installObserversLocked(generation: generation)
            return
        }

        teardownRealEngineTapLocked()
        let eng = AVAudioEngine()
        let inputNode = eng.inputNode
        #if os(iOS) || os(visionOS)
        if effEcho {
            try? inputNode.setVoiceProcessingEnabled(true)
        }
        #endif

        // Verify BOTH inputFormat(forBus: 0) (true hardware bus) and outputFormat(forBus: 0).
        // When no microphone hardware is attached or CoreAudio input is unavailable,
        // outputFormat(forBus: 0) still reports a synthetic 2ch/44.1kHz placeholder while
        // inputFormat(forBus: 0) reports 0ch/0Hz — and calling installTap on a 0ch/0Hz
        // hardware bus throws an uncaught Objective-C NSException in AVFAudio.
        let hwInputFormat = inputNode.inputFormat(forBus: 0)
        let hwFormat = inputNode.outputFormat(forBus: 0)
        guard hwInputFormat.sampleRate > 0,
              hwInputFormat.channelCount > 0,
              hwFormat.sampleRate > 0,
              hwFormat.channelCount > 0 else {
            captureEngine = eng
            throw NTAudioMicrophoneError.inputUnavailable
        }

        let targetChannels = min(effCh, max(1, min(2, hwFormat.channelCount)))
        guard let tapFormat = AVAudioFormat(
            commonFormat: .pcmFormatFloat32,
            sampleRate: hwFormat.sampleRate,
            channels: targetChannels,
            interleaved: false
        ) else {
            captureEngine = eng
            throw NTAudioMicrophoneError.formatConversionFailed
        }

        if allowsHostBinding {
            cntaudio_capture_set_format_from(hostBox.opaquePtr, tapFormat.sampleRate, UInt32(targetChannels))
        }

        let boxPtr = hostBox.opaquePtr
        let bindHost = allowsHostBinding
        inputNode.installTap(onBus: 0, bufferSize: 256, format: tapFormat) { pcmBuf, _ in
            if bindHost {
                guard cntaudio_capture_is_current_host(boxPtr) != 0 else { return }
            }
            let frames = pcmBuf.frameLength
            guard frames > 0, let chData = pcmBuf.floatChannelData else { return }
            let chCount = min(2, max(1, Int(pcmBuf.format.channelCount)))
            let c0 = chData[0]
            let c1: UnsafePointer<Float>? = chCount > 1 ? UnsafePointer(chData[1]) : nil
            _ = cntaudio_capture_write_planar_f32(UnsafePointer(c0), c1, frames, UInt32(chCount))
        }

        eng.prepare()
        do {
            try eng.start()
        } catch {
            inputNode.removeTap(onBus: 0)
            captureEngine = eng
            throw error
        }

        captureEngine = eng
        tapInstalled = true
        _actualSampleRate = tapFormat.sampleRate
        _actualChannels = targetChannels
        _isRunning = true
        installObserversLocked(generation: generation)
    }

    private func teardownRealEngineTapLocked() {
        if tapInstalled {
            captureEngine.inputNode.removeTap(onBus: 0)
            tapInstalled = false
        }
        if captureEngine.isRunning {
            captureEngine.stop()
        }
    }

    private func teardownHardwareOnlyLocked() {
        if let hooks = hardwareHooksForTesting {
            if _isRunning {
                hooks.stopHardware()
            }
        } else {
            teardownRealEngineTapLocked()
        }
        _isRunning = false
    }

    private func rebuildForRouteOrConfigChangeLocked(generation: UInt64) {
        guard wantsRunning, !_isInterrupted, sessionGeneration == generation else { return }
        teardownHardwareOnlyLocked()
        do {
            try startHardwareAndAcquireSessionLocked(generation: generation)
            if allowsHostBinding {
                cntaudio_capture_set_state_from(hostBox.opaquePtr, Self.stateLive)
            }
        } catch {
            _isRunning = false
            // Release .playAndRecord while hardware is lost so output-only engines
            // are not stranded in bidirectional voice/Bluetooth HFP mode, while
            // keeping route/config observers installed for automatic recovery.
            NTAudioSessionCoordinator.shared.releaseMicrophone(ownerID: ownerID)
            installObserversLocked(generation: generation)
            if allowsHostBinding {
                cntaudio_capture_set_state_from(hostBox.opaquePtr, Self.stateLost)
            }
        }
    }

    private func handleInterruptionLocked(began: Bool, shouldResume: Bool?, wasSuspended: Bool, generation: UInt64) {
        guard wantsRunning, sessionGeneration == generation else { return }
        if began {
            if wasSuspended {
                // Apple delivers began(wasSuspended: true) on foreground return without
                // a matching .ended notification; recover immediately instead of stranding
                // Go in StateInterrupted!
                _isInterrupted = false
                rebuildForRouteOrConfigChangeLocked(generation: generation)
                return
            }
            _isInterrupted = true
            teardownHardwareOnlyLocked()
            NTAudioSessionCoordinator.shared.releaseMicrophone(ownerID: ownerID)
            if allowsHostBinding {
                cntaudio_capture_set_state_from(hostBox.opaquePtr, Self.stateInterrupted)
            }
            return
        }

        guard _isInterrupted else { return }
        _isInterrupted = false
        if let shouldResume, !shouldResume {
            wantsRunning = false
            teardownHardwareOnlyLocked()
            NTAudioSessionCoordinator.shared.releaseMicrophone(ownerID: ownerID)
            if allowsHostBinding {
                cntaudio_capture_set_state_from(hostBox.opaquePtr, Self.statePaused)
            }
            return
        }
        rebuildForRouteOrConfigChangeLocked(generation: generation)
    }

    private func installObserversLocked(generation: UInt64) {
        removeAllObserversLocked()
        let nc = NotificationCenter.default

        // Observe AVAudioEngineConfigurationChange across macOS, iOS, and visionOS:
        if hardwareHooksForTesting == nil {
            engineConfigObserver = nc.addObserver(
                forName: .AVAudioEngineConfigurationChange,
                object: captureEngine,
                queue: nil
            ) { [weak self] _ in
                DispatchQueue.main.async { [weak self] in
                    guard let self else { return }
                    self.lock.lock()
                    defer { self.lock.unlock() }
                    self.rebuildForRouteOrConfigChangeLocked(generation: generation)
                }
            }
        }

        #if os(iOS) || os(visionOS)
        let session = AVAudioSession.sharedInstance()
        let intObs = nc.addObserver(
            forName: AVAudioSession.interruptionNotification,
            object: session,
            queue: nil
        ) { [weak self] note in
            let userInfo = note.userInfo
            let rawType = userInfo?[AVAudioSessionInterruptionTypeKey] as? UInt
            let rawOptions = userInfo?[AVAudioSessionInterruptionOptionKey] as? UInt
            let rawReason = userInfo?[AVAudioSessionInterruptionReasonKey] as? UInt
            let legacySusp = (userInfo?["AVAudioSessionInterruptionWasSuspendedKey"] as? NSNumber)?.boolValue ?? false
            let wasSuspended = legacySusp || (rawReason == 1)
            let shouldResume: Bool? = rawOptions.map {
                AVAudioSession.InterruptionOptions(rawValue: $0).contains(.shouldResume)
            }
            DispatchQueue.main.async { [weak self] in
                guard let self,
                      let rawType,
                      let type = AVAudioSession.InterruptionType(rawValue: rawType) else { return }
                self.lock.lock()
                defer { self.lock.unlock() }
                switch type {
                case .began:
                    self.handleInterruptionLocked(began: true, shouldResume: nil, wasSuspended: wasSuspended, generation: generation)
                case .ended:
                    self.handleInterruptionLocked(began: false, shouldResume: shouldResume, wasSuspended: false, generation: generation)
                @unknown default:
                    break
                }
            }
        }
        let routeObs = nc.addObserver(
            forName: AVAudioSession.routeChangeNotification,
            object: session,
            queue: nil
        ) { [weak self] _ in
            DispatchQueue.main.async { [weak self] in
                guard let self else { return }
                self.lock.lock()
                defer { self.lock.unlock() }
                self.rebuildForRouteOrConfigChangeLocked(generation: generation)
            }
        }
        let resetObs = nc.addObserver(
            forName: AVAudioSession.mediaServicesWereResetNotification,
            object: session,
            queue: nil
        ) { [weak self] _ in
            DispatchQueue.main.async { [weak self] in
                guard let self else { return }
                self.lock.lock()
                defer { self.lock.unlock() }
                self.captureEngine = AVAudioEngine()
                self.tapInstalled = false
                self._isInterrupted = false
                self.rebuildForRouteOrConfigChangeLocked(generation: generation)
            }
        }
        notificationObservers.append(contentsOf: [intObs, routeObs, resetObs])
        #endif
    }

    private func removeAllObserversLocked() {
        let nc = NotificationCenter.default
        if let obs = engineConfigObserver {
            nc.removeObserver(obs)
            engineConfigObserver = nil
        }
        for obs in notificationObservers {
            nc.removeObserver(obs)
        }
        notificationObservers.removeAll()
    }

    func simulateRouteChangeForTesting() {
        lock.lock()
        defer { lock.unlock() }
        rebuildForRouteOrConfigChangeLocked(generation: sessionGeneration)
    }

    func simulateInterruptionForTesting(began: Bool, shouldResume: Bool? = true, wasSuspended: Bool = false) {
        lock.lock()
        defer { lock.unlock() }
        handleInterruptionLocked(began: began, shouldResume: shouldResume, wasSuspended: wasSuspended, generation: generationForTesting)
    }

    private var generationForTesting: UInt64 {
        sessionGeneration
    }

    /// Writes a non-interleaved Float32 `AVAudioPCMBuffer` directly into the
    /// lock-free C capture ring without opening hardware or triggering TCC
    /// microphone prompts (used by deterministic XCTests).
    @discardableResult
    public func writeManualBufferForTesting(_ buffer: AVAudioPCMBuffer) -> UInt32 {
        let frames = buffer.frameLength
        guard frames > 0,
              buffer.format.commonFormat == .pcmFormatFloat32,
              !buffer.format.isInterleaved,
              let chData = buffer.floatChannelData
        else {
            return 0
        }
        let chCount = min(2, max(1, Int(buffer.format.channelCount)))
        if cntaudio_capture_has_current_host() != 0, let box = hostBox {
            cntaudio_capture_set_format_from(box.opaquePtr, buffer.format.sampleRate, UInt32(chCount))
        } else {
            cntaudio_capture_set_format(buffer.format.sampleRate, UInt32(chCount))
        }
        let c0 = UnsafePointer(chData[0])
        let c1: UnsafePointer<Float>? = chCount > 1 ? UnsafePointer(chData[1]) : nil
        return cntaudio_capture_write_planar_f32(c0, c1, frames, UInt32(chCount))
    }
}
