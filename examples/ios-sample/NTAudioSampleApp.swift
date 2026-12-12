// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

import AVFAudio
import Foundation
import SwiftUI

@main
struct NTAudioSampleApp: App {
    @StateObject private var player = SamplePlayerController()

    var body: some Scene {
        WindowGroup {
            VStack(spacing: 18) {
                Text("NTAudio iOS Sample")
                    .font(.title2.bold())
                Text(player.sourceLabel)
                    .font(.subheadline)
                    .foregroundStyle(.secondary)

                VStack(alignment: .leading, spacing: 8) {
                    Text(String(format: "Audible Time: %.2f s", player.audibleMs / 1000.0))
                    Text(String(format: "Peak Sample:  %.4f", player.peakSample))
                    Text("Frames Played: \(player.framesPlayed)")
                    Text("Underruns:     \(player.underruns)")
                }
                .font(.system(.body, design: .monospaced))
                .padding()
                .background(Color.secondary.opacity(0.12))
                .clipShape(RoundedRectangle(cornerRadius: 12))

                Button(player.isRunning ? "Stop" : "Start") {
                    player.toggle()
                }
                .buttonStyle(.borderedProminent)
            }
            .padding(24)
            .onAppear {
                player.startOnLaunch()
            }
        }
    }
}

final class SamplePlayerController: ObservableObject {
    @Published var sourceLabel: String = "Initializing..."
    @Published var audibleMs: Double = 0
    @Published var peakSample: Float = 0
    @Published var framesPlayed: UInt64 = 0
    @Published var underruns: UInt64 = 0
    @Published var isRunning: Bool = false

    private var engine: NTAudioEngine?
    private var uiTimer: Timer?
    private let statsLock = NSLock()
    private var rawFrames: UInt64 = 0
    private var rawPeak: Float = 0
    private var hasLaunched: Bool = false
    private var smokeScheduled: Bool = false
    private var lastError: String?

    func startOnLaunch() {
        guard !hasLaunched else { return }
        hasLaunched = true
        startPlayback()
    }

    func startPlayback() {
        guard !isRunning else { return }
        let env = ProcessInfo.processInfo.environment
        let smokeReportName = env["NTAUDIO_IOS_SMOKE_REPORT"]
        let mutedForSmoke = smokeReportName != nil

        // Reset session telemetry counters before starting:
        statsLock.lock()
        rawFrames = 0
        rawPeak = 0
        statsLock.unlock()
        framesPlayed = 0
        peakSample = 0
        audibleMs = 0
        underruns = 0
        lastError = nil

        let bundle = Bundle.main
        var bridgeRC: Int32 = 0
        if let midiURL = bundle.url(forResource: "recording", withExtension: "mid"),
           let sf2URL = bundle.url(forResource: "piano", withExtension: "sf2"),
           let midiData = try? Data(contentsOf: midiURL),
           let sf2Data = try? Data(contentsOf: sf2URL),
           midiData.count <= Int(Int32.max),
           sf2Data.count <= Int(Int32.max) {
            let rc = midiData.withUnsafeBytes { mRaw -> Int32 in
                sf2Data.withUnsafeBytes { sRaw -> Int32 in
                    guard let mPtr = mRaw.bindMemory(to: UInt8.self).baseAddress,
                          let sPtr = sRaw.bindMemory(to: UInt8.self).baseAddress else {
                        return -1
                    }
                    return ntaudio_bridge_start_bytes(
                        mPtr, Int32(midiData.count),
                        sPtr, Int32(sf2Data.count),
                        1, 1, 0
                    )
                }
            }
            if rc == 0 {
                sourceLabel = "Bundled Recording (recording.mid + piano.sf2)"
            } else {
                bridgeRC = ntaudio_bridge_start_fixture(0)
                sourceLabel = "Built-in Piano Fixture (fallback rc=\(rc))"
            }
        } else {
            bridgeRC = ntaudio_bridge_start_fixture(0)
            sourceLabel = "Built-in Piano Fixture"
        }
        if bridgeRC != 0 {
            let msg = "Bridge start failed (rc=\(bridgeRC))"
            lastError = msg
            sourceLabel = msg
            if let reportName = smokeReportName, !smokeScheduled {
                smokeScheduled = true
                writeSmokeReportAndExit(reportName: reportName, exitCode: 1)
            }
            return
        }

        let eng = NTAudioEngine(mode: .stereo, preferredSampleRate: 48_000)
        do {
            try eng.start(mutedHardwareOutput: mutedForSmoke)
            eng.installMasterTap(bufferSize: 1024) { [weak self] buffer, _ in
                guard let self else { return }
                let n = Int(buffer.frameLength)
                var localPeak: Float = 0
                if let ch0 = buffer.floatChannelData?[0] {
                    for i in 0..<n {
                        let a = abs(ch0[i])
                        if a > localPeak { localPeak = a }
                    }
                }
                self.statsLock.lock()
                self.rawFrames += UInt64(n)
                if localPeak > self.rawPeak {
                    self.rawPeak = localPeak
                }
                self.statsLock.unlock()
            }
            engine = eng
            isRunning = true
        } catch {
            // Stop the Go pump/sequencer bridge so nothing leaks on audio start failure:
            ntaudio_bridge_stop()
            let msg = error.localizedDescription
            lastError = msg
            sourceLabel = "Audio Start Failed: \(msg)"
            if let reportName = smokeReportName, !smokeScheduled {
                smokeScheduled = true
                writeSmokeReportAndExit(reportName: reportName, exitCode: 1)
            }
            return
        }

        uiTimer = Timer.scheduledTimer(withTimeInterval: 0.1, repeats: true) { [weak self] _ in
            self?.refreshTelemetry()
        }

        if let reportName = smokeReportName, !smokeScheduled {
            smokeScheduled = true
            let durationSec = Double(env["NTAUDIO_IOS_SMOKE_SECONDS"] ?? "3.5") ?? 3.5
            DispatchQueue.main.asyncAfter(deadline: .now() + durationSec) { [weak self] in
                self?.writeSmokeReportAndExit(reportName: reportName, exitCode: 0)
            }
        }
    }

    func toggle() {
        if isRunning {
            stop()
        } else {
            startPlayback()
        }
    }

    func stop() {
        uiTimer?.invalidate()
        uiTimer = nil
        engine?.stop()
        engine = nil
        ntaudio_bridge_stop()
        isRunning = false
    }

    private func refreshTelemetry() {
        statsLock.lock()
        let f = rawFrames
        let p = rawPeak
        statsLock.unlock()
        framesPlayed = f
        peakSample = p
        underruns = engine?.underruns ?? 0
        audibleMs = ntaudio_bridge_audible_ms()
    }

    private func writeSmokeReportAndExit(reportName: String, exitCode: Int32) {
        if isRunning {
            refreshTelemetry()
        }
        let docs = FileManager.default.urls(for: .documentDirectory, in: .userDomainMask).first
            ?? FileManager.default.temporaryDirectory
        let outURL = docs.appendingPathComponent(reportName)
        var payload: [String: Any] = [
            "source": sourceLabel,
            "framesPlayed": framesPlayed,
            "peakSample": peakSample,
            "audibleMs": audibleMs,
            "underruns": underruns,
        ]
        if let errMsg = lastError {
            payload["error"] = errMsg
        }
        if let json = try? JSONSerialization.data(withJSONObject: payload, options: [.prettyPrinted, .sortedKeys]) {
            try? json.write(to: outURL)
        }
        stop()
        exit(exitCode)
    }
}
