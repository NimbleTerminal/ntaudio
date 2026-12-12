// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

import AVFAudio
import Foundation

enum NTAudioSessionCategoryKind: String, Sendable, Equatable {
    case playback
    case playAndRecord
}

struct NTAudioSessionProfile: Sendable, Equatable {
    let category: NTAudioSessionCategoryKind
    let voiceChat: Bool
    let preferredSampleRate: Double
}

/// Coordinates `AVAudioSession` category, mode, options, and activation across
/// `NTAudioEngine` and `NTAudioMicrophone` so playback-only sessions stay in
/// `.playback` while starting or rebuilding `NTAudioEngine` never overwrites an
/// active microphone's `.playAndRecord` session (and never-started microphones
/// never touch the app's audio session on `pause()`, `stop()`, or `deinit`).
final class NTAudioSessionCoordinator: @unchecked Sendable {
    static let shared = NTAudioSessionCoordinator()

    private struct MicSpec {
        let preferredSampleRate: Double
        let voiceChat: Bool
    }

    private let lock = NSRecursiveLock()
    private var activeEngines: [UInt64: Double] = [:]
    private var activeMics: [UInt64: MicSpec] = [:]
    private var currentProfile: NTAudioSessionProfile?
    private var history: [NTAudioSessionProfile] = []
    var customApplierForTesting: ((NTAudioSessionProfile) throws -> Void)?

    func resetForTesting() {
        lock.lock()
        defer { lock.unlock() }
        activeEngines.removeAll()
        activeMics.removeAll()
        currentProfile = nil
        history.removeAll()
        customApplierForTesting = nil
    }

    var currentProfileForTesting: NTAudioSessionProfile? {
        lock.lock()
        defer { lock.unlock() }
        return currentProfile
    }

    var appliedHistoryForTesting: [NTAudioSessionProfile] {
        lock.lock()
        defer { lock.unlock() }
        return history
    }

    var activeMicCountForTesting: Int {
        lock.lock()
        defer { lock.unlock() }
        return activeMics.count
    }

    func acquireEngine(ownerID: UInt64, preferredSampleRate: Double) throws {
        lock.lock()
        defer { lock.unlock() }
        let prev = activeEngines[ownerID]
        activeEngines[ownerID] = preferredSampleRate
        do {
            try reconcileLocked(forceActivate: true)
        } catch {
            if let prev {
                activeEngines[ownerID] = prev
            } else {
                activeEngines.removeValue(forKey: ownerID)
            }
            rollbackAfterFailedAcquireLocked(shouldDowngradeWhenIdle: false)
            throw error
        }
    }

    func releaseEngine(ownerID: UInt64) {
        lock.lock()
        defer { lock.unlock() }
        guard activeEngines.removeValue(forKey: ownerID) != nil else {
            return
        }
        if activeEngines.isEmpty && activeMics.isEmpty {
            currentProfile = nil
            return
        }
        try? reconcileLocked(forceActivate: false)
    }

    func acquireMicrophone(ownerID: UInt64, preferredSampleRate: Double, voiceChat: Bool) throws {
        lock.lock()
        defer { lock.unlock() }
        let hadMicsBefore = !activeMics.isEmpty
        let prev = activeMics[ownerID]
        activeMics[ownerID] = MicSpec(preferredSampleRate: preferredSampleRate, voiceChat: voiceChat)
        do {
            try reconcileLocked(forceActivate: true)
        } catch {
            if let prev {
                activeMics[ownerID] = prev
            } else {
                activeMics.removeValue(forKey: ownerID)
            }
            rollbackAfterFailedAcquireLocked(shouldDowngradeWhenIdle: !hadMicsBefore)
            throw error
        }
    }

    func releaseMicrophone(ownerID: UInt64) {
        lock.lock()
        defer { lock.unlock() }
        // No-op if this microphone was never started (protects deinit / redundant pause()):
        guard activeMics.removeValue(forKey: ownerID) != nil else {
            return
        }
        if activeMics.isEmpty && activeEngines.isEmpty {
            currentProfile = nil
            downgradeToPlaybackWhenIdleLocked()
            return
        }
        try? reconcileLocked(forceActivate: false)
    }

    private func downgradeToPlaybackWhenIdleLocked() {
        let downgrade = NTAudioSessionProfile(category: .playback, voiceChat: false, preferredSampleRate: 48_000)
        if customApplierForTesting != nil {
            try? applyPlatformProfileLocked(downgrade, activate: false)
            return
        }
        #if os(iOS) || os(visionOS)
        // Transition away from .playAndRecord so the system microphone indicator clears:
        try? applyPlatformProfileLocked(downgrade, activate: false)
        #endif
    }

    private func rollbackAfterFailedAcquireLocked(shouldDowngradeWhenIdle: Bool) {
        if let fallback = desiredProfileLocked() {
            do {
                try applyPlatformProfileLocked(fallback, activate: true)
                currentProfile = fallback
                history.append(fallback)
            } catch {
                currentProfile = nil
            }
            return
        }
        currentProfile = nil
        if shouldDowngradeWhenIdle {
            downgradeToPlaybackWhenIdleLocked()
        }
    }

    private func desiredProfileLocked() -> NTAudioSessionProfile? {
        if !activeMics.isEmpty {
            let anyVoiceChat = activeMics.values.contains(where: \.voiceChat)
            let sr = activeMics.values.first?.preferredSampleRate
                ?? activeEngines.values.first
                ?? 48_000
            return NTAudioSessionProfile(category: .playAndRecord, voiceChat: anyVoiceChat, preferredSampleRate: sr)
        }
        if let sr = activeEngines.values.first {
            return NTAudioSessionProfile(category: .playback, voiceChat: false, preferredSampleRate: sr)
        }
        return nil
    }

    private func reconcileLocked(forceActivate: Bool) throws {
        guard let target = desiredProfileLocked() else { return }
        let changed = currentProfile != target
        if changed || forceActivate {
            // Clear currentProfile before applying so a partial failure (e.g. setCategory
            // succeeded before setPreferredSampleRate / setActive threw) forces rollback:
            currentProfile = nil
            try applyPlatformProfileLocked(target, activate: true)
            currentProfile = target
            history.append(target)
        }
    }

    private func applyPlatformProfileLocked(_ profile: NTAudioSessionProfile, activate: Bool) throws {
        if let hook = customApplierForTesting {
            try hook(profile)
            return
        }
        #if os(iOS) || os(visionOS)
        let session = AVAudioSession.sharedInstance()
        switch profile.category {
        case .playback:
            try session.setCategory(.playback, mode: .default, options: [])
        case .playAndRecord:
            let mode: AVAudioSession.Mode = profile.voiceChat ? .voiceChat : .default
            try session.setCategory(
                .playAndRecord,
                mode: mode,
                options: [.defaultToSpeaker, .allowBluetoothHFP]
            )
        }
        if profile.preferredSampleRate.isFinite && profile.preferredSampleRate > 0 {
            try session.setPreferredSampleRate(profile.preferredSampleRate)
        }
        if activate {
            try session.setActive(true)
        }
        #endif
    }
}
