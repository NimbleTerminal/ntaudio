// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

import AVFAudio
import CNTAudio
import Foundation
import simd
import XCTest
@testable import NTAudio

final class NTAudioTests: XCTestCase {
    override func tearDown() {
        ntaudio_bridge_stop()
        super.tearDown()
    }

    private static func waitUntil(
        timeout: TimeInterval = 2.5,
        poll: TimeInterval = 0.04,
        _ predicate: () -> Bool
    ) {
        let deadline = Date().addingTimeInterval(timeout)
        while !predicate() && Date() < deadline {
            RunLoop.current.run(until: Date().addingTimeInterval(poll))
        }
    }

    func testManualRenderingContinuityClockAndInterruptionRecovery() throws {
        XCTAssertEqual(ntaudio_bridge_start_fixture(1), 0, "Go fixture bridge failed to start")

        let engine = NTAudioEngine(mode: .stereo, preferredSampleRate: 48_000)
        try engine.startManualRendering(maximumFrameCount: 512)
        defer { engine.stop() }

        let fmt = AVAudioFormat(standardFormatWithSampleRate: 48_000, channels: 2)!
        let buf = AVAudioPCMBuffer(pcmFormat: fmt, frameCapacity: 512)!

        var peak: Float = 0
        var totalFrames = 0
        for _ in 0..<40 {
            let status = try engine.renderManual(frameCount: 512, into: buf)
            XCTAssertEqual(status, .success)
            let n = Int(buf.frameLength)
            totalFrames += n
            if let ch0 = buf.floatChannelData?[0] {
                for i in 0..<n {
                    let a = abs(ch0[i])
                    if a > peak { peak = a }
                }
            }
            Thread.sleep(forTimeInterval: 0.005)
        }

        XCTAssertEqual(totalFrames, 40 * 512)
        XCTAssertGreaterThan(peak, 0.01, "Expected non-silent piano output from Go c-archive ring")
        XCTAssertEqual(engine.underruns, 0, "Expected zero ring underruns under GC stress")
        XCTAssertGreaterThan(ntaudio_bridge_audible_ms(), 100.0, "Expected Go Clock.AudibleNow() to advance via host_time telemetry")

        // Exercise interruption begin -> end -> clean resume with 0 new underruns:
        try engine.simulateInterruption(began: true)
        try engine.simulateInterruption(began: false)
        let underrunsBefore = engine.underruns
        for _ in 0..<10 {
            let status = try engine.renderManual(frameCount: 512, into: buf)
            XCTAssertEqual(status, .success)
            Thread.sleep(forTimeInterval: 0.005)
        }
        XCTAssertEqual(engine.underruns, underrunsBefore, "Expected zero underruns on post-interruption resume")
    }

    func testLiveAVAudioEngineOutputTapZeroUnderruns() throws {
        XCTAssertEqual(ntaudio_bridge_start_fixture(1), 0, "Go fixture bridge failed to start")

        let engine = NTAudioEngine(mode: .stereo, preferredSampleRate: 48_000)
        let lock = NSLock()
        var tappedFrames: UInt64 = 0
        var maxPeak: Float = 0

        try engine.start(mutedHardwareOutput: true)
        defer { engine.stop() }

        engine.installMasterTap(bufferSize: 1024) { pcmBuf, _ in
            let n = Int(pcmBuf.frameLength)
            var localPeak: Float = 0
            if let l = pcmBuf.floatChannelData?[0] {
                for i in 0..<n {
                    let a = abs(l[i])
                    if a > localPeak { localPeak = a }
                }
            }
            lock.lock()
            tappedFrames += UInt64(n)
            if localPeak > maxPeak { maxPeak = localPeak }
            lock.unlock()
        }

        Self.waitUntil {
            lock.lock()
            defer { lock.unlock() }
            return tappedFrames >= 4_800 && maxPeak > 0.01
        }

        // Simulate audio session interruption & recovery while live engine is running:
        try engine.simulateInterruption(began: true)
        Thread.sleep(forTimeInterval: 0.05)
        try engine.simulateInterruption(began: false)
        Self.waitUntil {
            lock.lock()
            defer { lock.unlock() }
            return tappedFrames >= 9_600 && maxPeak > 0.01
        }

        engine.removeMasterTap()

        lock.lock()
        let finalTapped = tappedFrames
        let finalPeak = maxPeak
        lock.unlock()

        XCTAssertGreaterThanOrEqual(finalTapped, 9_600, "Expected >= 200ms of tapped live AVAudioEngine audio")
        XCTAssertGreaterThan(finalPeak, 0.01, "Expected non-silent live tapped piano audio")
        XCTAssertEqual(ntaudio_bridge_underruns(), 0, "Expected zero master ring underruns during live playback + interruption")
    }

    func testLANUDPClientControlsHeadsetTransportAndNotes() throws {
        let port = ntaudio_bridge_start_lan_osc(0)
        XCTAssertGreaterThan(port, 0, "Expected LAN UDP OSC listener to bind 0.0.0.0:<port>")

        let engine = NTAudioEngine(mode: .stereo, preferredSampleRate: 48_000)
        try engine.startManualRendering(maximumFrameCount: 512)
        defer { engine.stop() }

        let fmt = AVAudioFormat(standardFormatWithSampleRate: 48_000, channels: 2)!
        let buf = AVAudioPCMBuffer(pcmFormat: fmt, frameCapacity: 512)!

        // Initially stopped (autoPlay = false):
        XCTAssertEqual(ntaudio_bridge_is_playing(), 0)

        // Pick non-loopback LAN IPv4 address if active on host/simulator, else 127.0.0.1:
        let targetIP = Self.firstLANIPv4() ?? "127.0.0.1"
        let sock = socket(AF_INET, SOCK_DGRAM, IPPROTO_UDP)
        XCTAssertGreaterThanOrEqual(sock, 0)
        defer { close(sock) }

        var tv = timeval(tv_sec: 2, tv_usec: 0)
        setsockopt(sock, SOL_SOCKET, SO_RCVTIMEO, &tv, socklen_t(MemoryLayout<timeval>.size))

        var addr = sockaddr_in()
        addr.sin_len = UInt8(MemoryLayout<sockaddr_in>.size)
        addr.sin_family = sa_family_t(AF_INET)
        addr.sin_port = UInt16(port).bigEndian
        _ = targetIP.withCString { inet_pton(AF_INET, $0, &addr.sin_addr) }

        func sendOSC(_ packet: Data) {
            packet.withUnsafeBytes { raw in
                withUnsafePointer(to: &addr) { ptr in
                    ptr.withMemoryRebound(to: sockaddr.self, capacity: 1) { sa in
                        _ = sendto(sock, raw.baseAddress, raw.count, 0, sa, socklen_t(MemoryLayout<sockaddr_in>.size))
                    }
                }
            }
        }

        sendOSC(Self.oscEmpty("/transport/play"))
        sendOSC(Self.oscNote("/inst/piano/note", key: 72, vel: 120))
        sendOSC(Self.oscEmpty("/ntaudio/describe"))

        var rxBuf = [UInt8](repeating: 0, count: 8192)
        let rxN = recv(sock, &rxBuf, rxBuf.count, 0)
        XCTAssertGreaterThan(rxN, 16, "Expected /ntaudio/describe reply over LAN UDP (\(targetIP):\(port))")

        var peak: Float = 0
        for _ in 0..<30 {
            _ = try engine.renderManual(frameCount: 512, into: buf)
            if let ch0 = buf.floatChannelData?[0] {
                for i in 0..<Int(buf.frameLength) {
                    let a = abs(ch0[i])
                    if a > peak { peak = a }
                }
            }
            Thread.sleep(forTimeInterval: 0.005)
        }
        XCTAssertEqual(ntaudio_bridge_is_playing(), 1, "Expected /transport/play over LAN UDP to start sequencer")
        XCTAssertGreaterThanOrEqual(ntaudio_bridge_osc_packets(), 3)
        XCTAssertGreaterThan(peak, 0.01, "Expected audible output after LAN OSC /transport/play + /inst/piano/note")

        sendOSC(Self.oscEmpty("/transport/stop"))
        Thread.sleep(forTimeInterval: 0.03)
        for _ in 0..<6 {
            _ = try engine.renderManual(frameCount: 512, into: buf)
            Thread.sleep(forTimeInterval: 0.004)
        }
        XCTAssertEqual(ntaudio_bridge_is_playing(), 0, "Expected /transport/stop over LAN UDP to stop sequencer")
    }

    func testSystemSpatializedPianoSceneHeadTrackingAnd90HzSync() throws {
        XCTAssertEqual(ntaudio_bridge_start_piano_spatial(), 0, "Failed to start spatial piano scene")

        let engine = NTAudioEngine(mode: .systemSpatialized, preferredSampleRate: 48_000)
        try engine.startManualRendering(maximumFrameCount: 534)
        defer { engine.stop() }

        let fmt = AVAudioFormat(standardFormatWithSampleRate: 48_000, channels: 2)!
        let buf = AVAudioPCMBuffer(pcmFormat: fmt, frameCapacity: 534)!

        // Piano is at Metal (0, 0, -3) (straight ahead).
        // First 45 frames @ 90 Hz (533 samples = 11.104 ms): turn head +45 deg LEFT around +Y,
        // placing the piano toward the wearer's RIGHT ear!
        let leftTurn = Self.yawMatrix(radians: .pi / 4)
        engine.updateListenerHeadPose(leftTurn)

        var sumSqL1: Double = 0
        var sumSqR1: Double = 0
        var activeKeys: Int32 = 0
        var syncedEvents: UInt64 = 0
        var maxSyncMs: Double = 0

        for step in 0..<45 {
            _ = try engine.renderManual(frameCount: 533, into: buf)
            maxSyncMs = ntaudio_bridge_step_piano_max_sync_ms(&activeKeys, &syncedEvents)
            if step >= 8, let l = buf.floatChannelData?[0], let r = buf.floatChannelData?[1] {
                for i in 0..<Int(buf.frameLength) {
                    sumSqL1 += Double(l[i] * l[i])
                    sumSqR1 += Double(r[i] * r[i])
                }
            }
            Thread.sleep(forTimeInterval: 0.004)
        }

        // Next 45 frames @ 90 Hz: turn head -45 deg RIGHT around +Y,
        // placing the piano toward the wearer's LEFT ear!
        let rightTurn = Self.yawMatrix(radians: -.pi / 4)
        engine.updateListenerHeadPose(rightTurn)

        var sumSqL2: Double = 0
        var sumSqR2: Double = 0
        for step in 0..<45 {
            _ = try engine.renderManual(frameCount: 533, into: buf)
            maxSyncMs = ntaudio_bridge_step_piano_max_sync_ms(&activeKeys, &syncedEvents)
            if step >= 8, let l = buf.floatChannelData?[0], let r = buf.floatChannelData?[1] {
                for i in 0..<Int(buf.frameLength) {
                    sumSqL2 += Double(l[i] * l[i])
                    sumSqR2 += Double(r[i] * r[i])
                }
            }
            Thread.sleep(forTimeInterval: 0.004)
        }

        XCTAssertEqual(engine.underruns, 0, "Expected 0 master ring underruns")
        XCTAssertEqual(engine.streamUnderruns(streamID: 1), 0, "Expected 0 mono stream ring underruns")
        XCTAssertGreaterThan(syncedEvents, 0, "Expected 90 Hz visual key taps to fire")
        XCTAssertLessThan(maxSyncMs, 11.2, "Expected visual-to-audible sync < 1 frame at 90 Hz (11.11ms)")
        // Apple .HRTFHQ (iOS 17+, visionOS, and macOS 15+) yields ~1.275x (+2.1 dB) ILD at 45 deg.
        let minEarRatio = 1.20
        XCTAssertGreaterThan(sumSqR1, sumSqL1 * minEarRatio, "Expected head turn left (+45 deg) to localize piano toward Right ear")
        XCTAssertGreaterThan(sumSqL2, sumSqR2 * minEarRatio, "Expected head turn right (-45 deg) to localize piano toward Left ear")

        // Verify live hardware sample-rate route change (48 kHz -> 44.1 kHz) with spatial emitters
        // active never crashes, never reads freed ring memory, and keeps rendering spatialized audio:
        try engine.simulateRouteChange(sampleRate: 44_100, maximumFrameCount: 512)
        let fmt44 = AVAudioFormat(standardFormatWithSampleRate: 44_100, channels: 2)!
        let buf44 = AVAudioPCMBuffer(pcmFormat: fmt44, frameCapacity: 512)!
        var postRoutePeak: Float = 0
        for _ in 0..<25 {
            let status = try engine.renderManual(frameCount: 512, into: buf44)
            XCTAssertEqual(status, .success)
            if let l = buf44.floatChannelData?[0], let r = buf44.floatChannelData?[1] {
                for i in 0..<Int(buf44.frameLength) {
                    let a = max(abs(l[i]), abs(r[i]))
                    if a > postRoutePeak { postRoutePeak = a }
                }
            }
            Thread.sleep(forTimeInterval: 0.004)
        }
        XCTAssertGreaterThan(postRoutePeak, 0.005, "Expected spatialized piano emitter to keep playing across 44.1 kHz route change")
        XCTAssertEqual(engine.streamUnderruns(streamID: 1), 0, "Expected 0 emitter stream underruns after 44.1 kHz route change")
    }

    func testRetryStartManualRenderingAfterFailureDoesNotDoublePullRing() throws {
        XCTAssertEqual(ntaudio_bridge_start_piano_spatial(), 0, "Failed to start spatial piano scene")

        let engine = NTAudioEngine(mode: .systemSpatialized, preferredSampleRate: 48_000)
        defer { engine.stop() }

        struct InjectedStartError: Error {}
        engine.injectStartFailureForTesting = {
            throw InjectedStartError()
        }

        XCTAssertThrowsError(try engine.startManualRendering(maximumFrameCount: 512))
        XCTAssertFalse(engine.hasMasterSourceAttachedForTesting, "Failed startManualRendering must detach masterSource")
        XCTAssertEqual(engine.activeEmitterNodeCountForTesting, 0, "Failed startManualRendering must detach emitter source nodes")

        // Clear failure hook and retry on the exact same NTAudioEngine instance:
        engine.injectStartFailureForTesting = nil
        try engine.startManualRendering(maximumFrameCount: 512)
        XCTAssertTrue(engine.hasMasterSourceAttachedForTesting)
        XCTAssertEqual(engine.activeEmitterNodeCountForTesting, 1)

        let fmt = AVAudioFormat(standardFormatWithSampleRate: 48_000, channels: 2)!
        let buf = AVAudioPCMBuffer(pcmFormat: fmt, frameCapacity: 512)!

        let readBefore = cntaudio_played_frames()
        for _ in 0..<10 {
            let status = try engine.renderManual(frameCount: 512, into: buf)
            XCTAssertEqual(status, .success)
            Thread.sleep(forTimeInterval: 0.004)
        }
        let readAfter = cntaudio_played_frames()
        XCTAssertEqual(readAfter - readBefore, 5120,
                       "Expected retry after failed start to advance master ring by 1x (5120 frames, not double-speed 10240)")
    }

    func testLiveGraphSwapRunsOnHeadsetAndSurvivesHotSwap() throws {
        XCTAssertEqual(ntaudio_bridge_start_live_graph(), 0, "Failed to start live engine graph")

        let engine = NTAudioEngine(mode: .stereo, preferredSampleRate: 48_000)
        try engine.startManualRendering(maximumFrameCount: 512)
        defer { engine.stop() }

        let fmt = AVAudioFormat(standardFormatWithSampleRate: 48_000, channels: 2)!
        let buf = AVAudioPCMBuffer(pcmFormat: fmt, frameCapacity: 512)!

        var peakBefore: Float = 0
        var peakAfter: Float = 0
        for step in 0..<40 {
            if step == 20 {
                XCTAssertEqual(ntaudio_bridge_swap_live_graph_gain(0.8), 0, "Live Engine.SwapGraph failed")
            }
            _ = try engine.renderManual(frameCount: 512, into: buf)
            if let l = buf.floatChannelData?[0] {
                for i in 0..<Int(buf.frameLength) {
                    let a = abs(l[i])
                    if step < 20 {
                        if a > peakBefore { peakBefore = a }
                    } else {
                        if a > peakAfter { peakAfter = a }
                    }
                }
            }
            Thread.sleep(forTimeInterval: 0.004)
        }
        XCTAssertEqual(engine.underruns, 0, "Expected 0 underruns across live graph execution + hot swap")
        XCTAssertGreaterThan(peakBefore, 0.01)
        XCTAssertGreaterThan(peakAfter, 0.01)
    }

    func testSystemDecodedAACStreamFeedsPCMRingSource() throws {
        let tmpDir = FileManager.default.temporaryDirectory
        let m4aURL = tmpDir.appendingPathComponent("ntaudio-phase6-\(UUID().uuidString).m4a")
        defer { try? FileManager.default.removeItem(at: m4aURL) }

        // 1. Encode a real compressed 44.1 kHz stereo MPEG-4 AAC (.m4a) file via system AudioToolbox:
        let encodeRate = 44_100.0
        let totalEncodeFrames: AVAudioFrameCount = 44_100 // 1.0 second
        let srcFmt = AVAudioFormat(standardFormatWithSampleRate: encodeRate, channels: 2)!
        let srcBuf = AVAudioPCMBuffer(pcmFormat: srcFmt, frameCapacity: totalEncodeFrames)!
        srcBuf.frameLength = totalEncodeFrames
        if let chL = srcBuf.floatChannelData?[0], let chR = srcBuf.floatChannelData?[1] {
            for i in 0..<Int(totalEncodeFrames) {
                let t = Double(i) / encodeRate
                chL[i] = Float(sin(2.0 * .pi * 440.0 * t) * 0.45)
                chR[i] = Float(sin(2.0 * .pi * 660.0 * t) * 0.45)
            }
        }
        do {
            let aacSettings: [String: Any] = [
                AVFormatIDKey: kAudioFormatMPEG4AAC,
                AVSampleRateKey: encodeRate,
                AVNumberOfChannelsKey: 2,
                AVEncoderBitRateKey: 128_000,
            ]
            let writer = try AVAudioFile(
                forWriting: m4aURL,
                settings: aacSettings,
                commonFormat: .pcmFormatFloat32,
                interleaved: false
            )
            try writer.write(from: srcBuf)
        }

        // 2. Open with system AVAudioFile decoder and feed Go source/pcm through NTAudioPCMStream:
        let reader = try AVAudioFile(forReading: m4aURL)
        let decFmt = reader.processingFormat
        let decRate = Int32(decFmt.sampleRate.rounded())
        let decCh = Int32(decFmt.channelCount)
        XCTAssertEqual(
            ntaudio_bridge_start_pcm_stream(1, decRate, decCh),
            0,
            "Failed to start Apple PCM ring source bridge"
        )

        let stream = NTAudioPCMStream(sourceID: 1, channels: Int(decCh))
        let decodeChunk = AVAudioPCMBuffer(pcmFormat: decFmt, frameCapacity: 1024)!
        var decodedFrames: UInt64 = 0

        // Prime initial ~250 ms of system-decoded AAC into source/pcm:
        for _ in 0..<12 where reader.framePosition < reader.length {
            try reader.read(into: decodeChunk, frameCount: 1024)
            if decodeChunk.frameLength == 0 { break }
            let ptsNs = Int64((Double(decodedFrames) / decFmt.sampleRate) * 1_000_000_000.0)
            let accepted = try stream.write(buffer: decodeChunk, ptsNanoseconds: ptsNs, generation: 1)
            XCTAssertTrue(accepted, "Initial PCM prebuffer write rejected")
            decodedFrames += UInt64(decodeChunk.frameLength)
        }

        // Allow Go pump goroutine to prefill the C master ring from the primed PCM source:
        Thread.sleep(forTimeInterval: 0.030)

        let engine = NTAudioEngine(mode: .stereo, preferredSampleRate: 48_000)
        try engine.startManualRendering(maximumFrameCount: 512)
        defer { engine.stop() }

        let outFmt = AVAudioFormat(standardFormatWithSampleRate: 48_000, channels: 2)!
        let outBuf = AVAudioPCMBuffer(pcmFormat: outFmt, frameCapacity: 512)!

        var peakL: Float = 0
        var peakR: Float = 0
        var latestAudiblePTS: TimeInterval = 0

        for _ in 0..<55 {
            if reader.framePosition < reader.length {
                try reader.read(into: decodeChunk, frameCount: 512)
                if decodeChunk.frameLength > 0 {
                    let ptsNs = Int64((Double(decodedFrames) / decFmt.sampleRate) * 1_000_000_000.0)
                    if try stream.write(buffer: decodeChunk, ptsNanoseconds: ptsNs, generation: 1) {
                        decodedFrames += UInt64(decodeChunk.frameLength)
                    }
                }
            }
            _ = try engine.renderManual(frameCount: 512, into: outBuf)
            if let l = outBuf.floatChannelData?[0], let r = outBuf.floatChannelData?[1] {
                for i in 0..<Int(outBuf.frameLength) {
                    let al = abs(l[i])
                    let ar = abs(r[i])
                    if al > peakL { peakL = al }
                    if ar > peakR { peakR = ar }
                }
            }
            if let mt = stream.audibleMediaTime(), mt.generation == 1 {
                latestAudiblePTS = mt.pts
            }
            Thread.sleep(forTimeInterval: 0.004)
        }

        XCTAssertEqual(engine.underruns, 0, "Expected 0 master ring underruns during system-decoded AAC stream")
        XCTAssertGreaterThan(peakL, 0.08, "Expected non-silent system-decoded AAC left channel")
        XCTAssertGreaterThan(peakR, 0.08, "Expected non-silent system-decoded AAC right channel")
        XCTAssertGreaterThan(latestAudiblePTS, 0.15, "Expected AudibleMediaTime to advance past 150ms")
    }

    func testHeadsetVoiceBenchmarkTelemetry() {
        let budgetUs = (256.0 / 48_000.0) * 1_000_000.0
        let strictBudget = ProcessInfo.processInfo.environment["NTAUDIO_ASSERT_BENCH_BUDGET"] == "1"

        // Requests exceeding maxBenchVoices (2048) must fail explicitly rather than under-counting voices,
        // while 1024 voices (4 x 256-voice synths) must succeed:
        XCTAssertLessThan(ntaudio_bridge_bench_voices_us(4096, 8), 0)
        XCTAssertGreaterThan(ntaudio_bridge_bench_voices_us(1024, 16), 0)

        for voices: Int32 in [64, 128, 256] {
            let us = ntaudio_bridge_bench_voices_us(voices, 1500)
            XCTAssertGreaterThan(us, 0, "Voice benchmark returned invalid duration for \(voices) voices")
            XCTAssertTrue(us.isFinite, "Voice benchmark returned non-finite duration for \(voices) voices")
            let pct = (us / budgetUs) * 100.0
            print(String(format: "NTAUDIO_BENCH voices=%d us_per_block=%.2f pct_budget=%.2f%%", voices, us, pct))
            if strictBudget {
                XCTAssertLessThan(pct, 80.0, "Expected \(voices) voices to stay within 48 kHz realtime budget")
            }
        }
    }

    func testLiveConfigurationChangeNotificationRebuildsGraphAndPreservesTap() throws {
        XCTAssertEqual(ntaudio_bridge_start_fixture(0), 0, "Go fixture bridge failed to start")

        let engine = NTAudioEngine(mode: .stereo, preferredSampleRate: 48_000)
        let lock = NSLock()
        var tappedFrames: UInt64 = 0
        var postConfigPeak: Float = 0
        var measurePostPeak = false

        try engine.start(mutedHardwareOutput: true)
        defer { engine.stop() }

        engine.installMasterTap(bufferSize: 1024) { pcmBuf, _ in
            let n = Int(pcmBuf.frameLength)
            var localPeak: Float = 0
            if let l = pcmBuf.floatChannelData?[0] {
                for i in 0..<n {
                    let a = abs(l[i])
                    if a > localPeak { localPeak = a }
                }
            }
            lock.lock()
            tappedFrames += UInt64(n)
            if measurePostPeak && localPeak > postConfigPeak {
                postConfigPeak = localPeak
            }
            lock.unlock()
        }

        RunLoop.current.run(until: Date().addingTimeInterval(0.15))

        // Simulate CoreAudio halting AVAudioEngine and posting .AVAudioEngineConfigurationChange
        // from an internal non-main dispatch queue (Finding 6):
        engine.underlyingEngineForTesting.stop()
        XCTAssertFalse(engine.underlyingEngineForTesting.isRunning)

        lock.lock()
        let framesAtStop = tappedFrames
        measurePostPeak = true
        lock.unlock()

        DispatchQueue.global(qos: .userInitiated).async {
            NotificationCenter.default.post(
                name: .AVAudioEngineConfigurationChange,
                object: engine.underlyingEngineForTesting
            )
        }

        Self.waitUntil {
            guard engine.underlyingEngineForTesting.isRunning else { return false }
            lock.lock()
            defer { lock.unlock() }
            return tappedFrames > framesAtStop + 4_800 && postConfigPeak > 0.005
        }

        XCTAssertTrue(engine.underlyingEngineForTesting.isRunning, "AVAudioEngine should automatically restart on .AVAudioEngineConfigurationChange")
        lock.lock()
        let framesAfterRecovery = tappedFrames
        let recoveredPeak = postConfigPeak
        lock.unlock()

        XCTAssertGreaterThan(framesAfterRecovery, framesAtStop + 4_800, "Master tap should survive configuration change and receive live frames")
        XCTAssertGreaterThan(recoveredPeak, 0.005, "Expected non-silent live audio after configuration change recovery")
    }

    func testLargeDecodedAVAudioPCMBufferExceedingMaxChunkFramesAndBackpressureRetry() throws {
        XCTAssertEqual(ntaudio_bridge_start_pcm_stream(1, 48_000, 2), 0, "Failed to start Apple PCM ring source bridge")

        let stream = NTAudioPCMStream(sourceID: 1, channels: 2)
        let fmt = AVAudioFormat(standardFormatWithSampleRate: 48_000, channels: 2)!

        // Finding 7: 32,768 frames is 2x source/pcm's MaxChunkFrames (16,384) and previously
        // permanently killed the source with ErrViolation (-6)!
        let largeFrames: AVAudioFrameCount = 32_768
        let largeBuf = AVAudioPCMBuffer(pcmFormat: fmt, frameCapacity: largeFrames)!
        largeBuf.frameLength = largeFrames
        if let chL = largeBuf.floatChannelData?[0], let chR = largeBuf.floatChannelData?[1] {
            for i in 0..<Int(largeFrames) {
                let t = Double(i) / 48_000.0
                let s = Float(sin(2.0 * .pi * 440.0 * t) * 0.4)
                chL[i] = s
                chR[i] = s
            }
        }

        var writtenFrames: UInt64 = 0
        let firstAccepted = try stream.write(buffer: largeBuf, ptsNanoseconds: 0, generation: 1)
        XCTAssertTrue(firstAccepted, "32,768-frame AVAudioPCMBuffer write should succeed via automatic sub-chunking")
        writtenFrames += UInt64(largeFrames)

        let engine = NTAudioEngine(mode: .stereo, preferredSampleRate: 48_000)
        try engine.startManualRendering(maximumFrameCount: 512)
        defer { engine.stop() }
        let outBuf = AVAudioPCMBuffer(pcmFormat: fmt, frameCapacity: 512)!

        // Push additional 32,768-frame buffers until ring hits backpressure partway through,
        // then drain via renderManual and retry the exact same write call!
        var hitBackpressure = false
        for _ in 0..<8 {
            let ptsNs = Int64((Double(writtenFrames) / 48_000.0) * 1_000_000_000.0)
            if try stream.write(buffer: largeBuf, ptsNanoseconds: ptsNs, generation: 1) {
                writtenFrames += UInt64(largeFrames)
            } else {
                hitBackpressure = true
                // Drain frames until the retry of the exact same buffer & PTS completes cleanly:
                var completedRetry = false
                for _ in 0..<120 {
                    _ = try engine.renderManual(frameCount: 512, into: outBuf)
                    Thread.sleep(forTimeInterval: 0.002)
                    if try stream.write(buffer: largeBuf, ptsNanoseconds: ptsNs, generation: 1) {
                        writtenFrames += UInt64(largeFrames)
                        completedRetry = true
                        break
                    }
                }
                XCTAssertTrue(completedRetry, "Expected resumable sub-chunk write to complete after ring drained")
                break
            }
        }
        XCTAssertTrue(hitBackpressure, "Expected 8 x 32,768-frame writes to exercise ring backpressure")

        var peak: Float = 0
        for _ in 0..<20 {
            _ = try engine.renderManual(frameCount: 512, into: outBuf)
            if let l = outBuf.floatChannelData?[0] {
                for i in 0..<Int(outBuf.frameLength) {
                    let a = abs(l[i])
                    if a > peak { peak = a }
                }
            }
            Thread.sleep(forTimeInterval: 0.002)
        }
        XCTAssertGreaterThan(peak, 0.1, "Expected continuous non-silent output from 32,768-frame decoded PCM buffers")
    }

    func testSpatialEmitterGainAboveUnityScalesOutput() throws {
        func measureSpatialPeak(gain: Float) throws -> Float {
            XCTAssertEqual(ntaudio_bridge_start_piano_spatial(), 0)
            XCTAssertEqual(ntaudio_bridge_set_piano_emitter_gain(gain), 0)
            Thread.sleep(forTimeInterval: 0.025)

            let engine = NTAudioEngine(mode: .systemSpatialized, preferredSampleRate: 48_000)
            try engine.startManualRendering(maximumFrameCount: 512)
            defer {
                engine.stop()
                ntaudio_bridge_stop()
            }
            engine.syncSpatialEmitters()

            let fmt = AVAudioFormat(standardFormatWithSampleRate: 48_000, channels: 2)!
            let buf = AVAudioPCMBuffer(pcmFormat: fmt, frameCapacity: 512)!
            var peak: Float = 0
            for _ in 0..<14 {
                let st = try engine.renderManual(frameCount: 512, into: buf)
                XCTAssertEqual(st, .success)
                if let l = buf.floatChannelData?[0], let r = buf.floatChannelData?[1] {
                    for i in 0..<Int(buf.frameLength) {
                        let a = max(abs(l[i]), abs(r[i]))
                        if a > peak { peak = a }
                    }
                }
                Thread.sleep(forTimeInterval: 0.003)
            }
            return peak
        }

        let peakUnity = try measureSpatialPeak(gain: 1.0)
        let peakBoosted = try measureSpatialPeak(gain: 2.5)
        XCTAssertGreaterThan(peakUnity, 0.005, "Expected non-silent unity spatial emitter")
        XCTAssertGreaterThan(peakBoosted, peakUnity * 2.1, "Nit 6: spatial emitter gain=2.5 was clamped to 1.0 (unity=\(peakUnity), boosted=\(peakBoosted))")
    }

    func testSeqlockContentionFailurePathPreservesActiveSpatialEmitters() throws {
        XCTAssertEqual(ntaudio_bridge_start_piano_spatial(), 0)
        defer { cntaudio_force_emitter_contention_for_testing(0) }

        let engine = NTAudioEngine(mode: .systemSpatialized, preferredSampleRate: 48_000)
        try engine.startManualRendering(maximumFrameCount: 512)
        defer { engine.stop() }
        XCTAssertEqual(engine.activeEmitterNodeCountForTesting, 1, "Expected 1 active spatial emitter node")

        // Finding 1 failure-path regression: force cntaudio_try_copy_emitters to return -1
        // (simulating writer contention) and verify syncSpatialEmitters + updateListenerHeadPose
        // do NOT detach the active emitter node or drop audio!
        cntaudio_force_emitter_contention_for_testing(1)
        engine.syncSpatialEmitters()
        engine.updateListenerHeadPose(matrix_identity_float4x4)
        XCTAssertEqual(engine.activeEmitterNodeCountForTesting, 1, "Finding 1: contended seqlock read tore down active emitter node!")

        let fmt = AVAudioFormat(standardFormatWithSampleRate: 48_000, channels: 2)!
        let buf = AVAudioPCMBuffer(pcmFormat: fmt, frameCapacity: 512)!
        var contendedPeak: Float = 0
        for _ in 0..<10 {
            let st = try engine.renderManual(frameCount: 512, into: buf)
            XCTAssertEqual(st, .success)
            if let l = buf.floatChannelData?[0], let r = buf.floatChannelData?[1] {
                for i in 0..<Int(buf.frameLength) {
                    let a = max(abs(l[i]), abs(r[i]))
                    if a > contendedPeak { contendedPeak = a }
                }
            }
            Thread.sleep(forTimeInterval: 0.003)
        }
        XCTAssertGreaterThan(contendedPeak, 0.005, "Expected continuous spatialized audio during seqlock contention")

        // Clear contention and verify emitter updates apply normally again:
        cntaudio_force_emitter_contention_for_testing(0)
        XCTAssertEqual(ntaudio_bridge_set_piano_emitter_gain(1.5), 0)
        engine.syncSpatialEmitters()
        XCTAssertEqual(engine.activeEmitterNodeCountForTesting, 1)
    }

    func testFailedRouteChangeAndConfigChangeCleanupAllowsSubsequentStart() throws {
        XCTAssertEqual(ntaudio_bridge_start_fixture(0), 0)

        struct InjectedRebuildFailure: Error {}

        // Part A (manual rendering): failed simulateRouteChange must leave isRunning=false so startManualRendering recovers!
        let manualEngine = NTAudioEngine(mode: .stereo, preferredSampleRate: 48_000)
        try manualEngine.startManualRendering(maximumFrameCount: 512)
        defer { manualEngine.stop() }

        manualEngine.injectStartFailureForTesting = { throw InjectedRebuildFailure() }
        XCTAssertThrowsError(try manualEngine.simulateRouteChange(sampleRate: 44_100, maximumFrameCount: 512))
        XCTAssertFalse(manualEngine.hasMasterSourceAttachedForTesting)

        manualEngine.injectStartFailureForTesting = nil
        try manualEngine.startManualRendering(maximumFrameCount: 512)
        XCTAssertTrue(manualEngine.hasMasterSourceAttachedForTesting, "Finding 2: startManualRendering returned early without rebuilding after failed route change!")

        // Part B (live AVAudioEngine notification path where try? swallows the error!):
        let liveEngine = NTAudioEngine(mode: .stereo, preferredSampleRate: 48_000)
        defer { liveEngine.stop() }

        let lock = NSLock()
        var recoveredFrames: UInt64 = 0
        var countRecovered = false

        try liveEngine.start(mutedHardwareOutput: true)
        liveEngine.installMasterTap(bufferSize: 1024) { pcmBuf, _ in
            lock.lock()
            if countRecovered {
                recoveredFrames += UInt64(pcmBuf.frameLength)
            }
            lock.unlock()
        }
        RunLoop.current.run(until: Date().addingTimeInterval(0.10))

        // Inject failure on the async .AVAudioEngineConfigurationChange observer (which uses try?):
        liveEngine.injectStartFailureForTesting = { throw InjectedRebuildFailure() }
        liveEngine.underlyingEngineForTesting.stop()
        NotificationCenter.default.post(name: .AVAudioEngineConfigurationChange, object: liveEngine.underlyingEngineForTesting)
        RunLoop.current.run(until: Date().addingTimeInterval(0.15))
        XCTAssertFalse(liveEngine.underlyingEngineForTesting.isRunning)

        // Clear failure hook and call start() -> MUST restart cleanly and preserve masterTap!
        liveEngine.injectStartFailureForTesting = nil
        lock.lock()
        countRecovered = true
        lock.unlock()
        try liveEngine.start(mutedHardwareOutput: true)
        XCTAssertTrue(liveEngine.underlyingEngineForTesting.isRunning, "Finding 2: live start() stayed dead after failed configuration-change rebuild!")
        Self.waitUntil {
            lock.lock()
            defer { lock.unlock() }
            return recoveredFrames > 4_800
        }

        lock.lock()
        let gotFrames = recoveredFrames
        lock.unlock()
        XCTAssertGreaterThan(gotFrames, 4_800, "Expected live tapped frames after recovering from failed configuration change")
    }

    func testLiveStartAfterManualRenderingSessionDisablesManualModeAndProducesLiveAudio() throws {
        XCTAssertEqual(ntaudio_bridge_start_fixture(0), 0)

        let engine = NTAudioEngine(mode: .stereo, preferredSampleRate: 48_000)
        defer { engine.stop() }

        try engine.startManualRendering(maximumFrameCount: 512)
        XCTAssertTrue(engine.underlyingEngineForTesting.isInManualRenderingMode)
        let fmt = AVAudioFormat(standardFormatWithSampleRate: 48_000, channels: 2)!
        let buf = AVAudioPCMBuffer(pcmFormat: fmt, frameCapacity: 512)!
        _ = try engine.renderManual(frameCount: 512, into: buf)

        // Nit 6 regression: stop() must disable manual rendering mode so a subsequent live start() produces hardware callbacks!
        engine.stop()
        XCTAssertFalse(engine.underlyingEngineForTesting.isInManualRenderingMode, "stop() left AVAudioEngine in manual rendering mode!")

        let lock = NSLock()
        var liveFrames: UInt64 = 0
        try engine.start(mutedHardwareOutput: true)
        engine.installMasterTap(bufferSize: 1024) { pcmBuf, _ in
            lock.lock()
            liveFrames += UInt64(pcmBuf.frameLength)
            lock.unlock()
        }
        Self.waitUntil {
            lock.lock()
            defer { lock.unlock() }
            return liveFrames > 4_800
        }

        lock.lock()
        let totalLive = liveFrames
        lock.unlock()
        XCTAssertGreaterThan(totalLive, 4_800, "Expected live hardware audio callbacks on start() after stop() from manual rendering")
    }

    func testInterruptionStopStartVolumeResetPreStartSpatialTapAsyncErrorAndRouteReplay() throws {
        defer { cntaudio_set_output_format(48_000, 512) }

        struct InjectedFailure: Error {}

        // 1. Apple Open #1: stop() then start() during an active interruption must clear Go's
        // interrupted/paused pump state instead of playing permanent silence once prefill drains!
        XCTAssertEqual(ntaudio_bridge_start_fixture(0), 0)
        let intEngine = NTAudioEngine(mode: .stereo, preferredSampleRate: 48_000)
        try intEngine.startManualRendering(maximumFrameCount: 512)
        defer { intEngine.stop() }

        try intEngine.simulateInterruption(began: true)
        intEngine.stop() // stopped while interrupted!
        try intEngine.startManualRendering(maximumFrameCount: 512)

        let fmt48 = AVAudioFormat(standardFormatWithSampleRate: 48_000, channels: 2)!
        let buf48 = AVAudioPCMBuffer(pcmFormat: fmt48, frameCapacity: 512)!
        var tailPeakAfterIntStop: Float = 0
        for block in 0..<50 {
            let st = try intEngine.renderManual(frameCount: 512, into: buf48)
            XCTAssertEqual(st, .success)
            if block >= 40, let l = buf48.floatChannelData?[0] {
                for i in 0..<Int(buf48.frameLength) {
                    let a = abs(l[i])
                    if a > tailPeakAfterIntStop { tailPeakAfterIntStop = a }
                }
            }
            Thread.sleep(forTimeInterval: 0.004)
        }
        XCTAssertGreaterThan(tailPeakAfterIntStop, 0.01, "Apple Open #1: stop() then start() during interruption left Go pump paused in permanent silence!")
        intEngine.stop()
        ntaudio_bridge_stop()

        // 2. Apple Open #5: A muted start(mutedHardwareOutput: true) must NOT leave later unmuted
        // sessions muted at outputVolume == 0.0! (Run while Go master ring is stopped so hardware output is silent.)
        let volEngine = NTAudioEngine(mode: .stereo, preferredSampleRate: 48_000)
        defer { volEngine.stop() }
        try volEngine.start(mutedHardwareOutput: true)
        XCTAssertEqual(volEngine.underlyingEngineForTesting.mainMixerNode.outputVolume, 0.0, accuracy: 1e-5)
        volEngine.stop()
        try volEngine.start(mutedHardwareOutput: false)
        XCTAssertEqual(volEngine.underlyingEngineForTesting.mainMixerNode.outputVolume, 1.0, accuracy: 1e-5, "Apple Open #5: muted start permanently muted later unmuted start!")
        volEngine.stop()

        // 3. Apple Open #4: installSpatialMixTap called BEFORE start() / startManualRendering() must defer
        // attachment until environmentNode exists, never leak on mainMixerNode, and survive stop/restart!
        XCTAssertEqual(ntaudio_bridge_start_piano_spatial(), 0)
        let spatialTapEngine = NTAudioEngine(mode: .systemSpatialized, preferredSampleRate: 48_000)
        defer { spatialTapEngine.stop() }

        let spLock = NSLock()
        var spFrames: UInt64 = 0
        var spPeak: Float = 0
        spatialTapEngine.installSpatialMixTap(bufferSize: 512) { pcmBuf, _ in
            var p: Float = 0
            if let l = pcmBuf.floatChannelData?[0], let r = pcmBuf.floatChannelData?[1] {
                for i in 0..<Int(pcmBuf.frameLength) {
                    p = max(p, max(abs(l[i]), abs(r[i])))
                }
            }
            spLock.lock()
            spFrames += UInt64(pcmBuf.frameLength)
            if p > spPeak { spPeak = p }
            spLock.unlock()
        }
        try spatialTapEngine.startManualRendering(maximumFrameCount: 512)
        for _ in 0..<14 {
            _ = try spatialTapEngine.renderManual(frameCount: 512, into: buf48)
            Thread.sleep(forTimeInterval: 0.003)
        }
        spLock.lock()
        let firstSpFrames = spFrames
        let firstSpPeak = spPeak
        spLock.unlock()
        XCTAssertGreaterThan(firstSpFrames, 0, "Apple Open #4: pre-start installSpatialMixTap never received frames")
        XCTAssertGreaterThan(firstSpPeak, 0.002, "Apple Open #4: expected HRTF spatialized audio on environmentNode tap")

        // Stop and re-install before a second start -> must not crash with duplicate tap on mainMixerNode!
        spatialTapEngine.stop()
        spatialTapEngine.installSpatialMixTap(bufferSize: 512) { _, _ in }
        try spatialTapEngine.startManualRendering(maximumFrameCount: 512)
        _ = try spatialTapEngine.renderManual(frameCount: 512, into: buf48)
        spatialTapEngine.stop()
        ntaudio_bridge_stop()

        // 4. Apple Open #7 (Nit): A failed start() / startManualRendering() must preserve configured taps!
        XCTAssertEqual(ntaudio_bridge_start_fixture(0), 0)
        let tapRetryEngine = NTAudioEngine(mode: .stereo, preferredSampleRate: 48_000)
        defer { tapRetryEngine.stop() }

        let retryLock = NSLock()
        var retryTappedFrames: UInt64 = 0
        tapRetryEngine.installMasterTap(bufferSize: 512) { pcmBuf, _ in
            retryLock.lock()
            retryTappedFrames += UInt64(pcmBuf.frameLength)
            retryLock.unlock()
        }
        tapRetryEngine.injectStartFailureForTesting = { throw InjectedFailure() }
        XCTAssertThrowsError(try tapRetryEngine.startManualRendering(maximumFrameCount: 512))
        tapRetryEngine.injectStartFailureForTesting = nil
        try tapRetryEngine.startManualRendering(maximumFrameCount: 512)
        // CoreAudio's AVAudioNode.installTap clamps minimum tap quantum to 100ms (4,800 frames @ 48 kHz):
        for _ in 0..<14 {
            _ = try tapRetryEngine.renderManual(frameCount: 512, into: buf48)
            Thread.sleep(forTimeInterval: 0.003)
        }
        Thread.sleep(forTimeInterval: 0.015)
        retryLock.lock()
        let gotRetryFrames = retryTappedFrames
        retryLock.unlock()
        XCTAssertGreaterThanOrEqual(gotRetryFrames, 4_096, "Apple Nit #7: failed start discarded masterTap registration!")
        tapRetryEngine.stop()

        // 5. Apple Open #2: Failed restart in notification handler must report via onError,
        // lastAsyncError, and didFailAsyncRestartNotification!
        let asyncErrEngine = NTAudioEngine(mode: .stereo, preferredSampleRate: 48_000)
        defer { asyncErrEngine.stop() }
        var callbackErrCount = 0
        var notifErrCount = 0
        asyncErrEngine.onError = { _ in callbackErrCount += 1 }
        let errObs = NotificationCenter.default.addObserver(
            forName: NTAudioEngine.didFailAsyncRestartNotification,
            object: asyncErrEngine,
            queue: .main
        ) { _ in
            notifErrCount += 1
        }
        defer { NotificationCenter.default.removeObserver(errObs) }

        try asyncErrEngine.start(mutedHardwareOutput: true)
        asyncErrEngine.injectStartFailureForTesting = { throw InjectedFailure() }
        asyncErrEngine.underlyingEngineForTesting.stop()
        NotificationCenter.default.post(name: .AVAudioEngineConfigurationChange, object: asyncErrEngine.underlyingEngineForTesting)
        Self.waitUntil { callbackErrCount >= 1 && notifErrCount >= 1 }
        XCTAssertEqual(callbackErrCount, 1, "Apple Open #2: onError callback was not invoked on async restart failure")
        XCTAssertNotNil(asyncErrEngine.lastAsyncError, "Apple Open #2: lastAsyncError was nil after async restart failure")
        XCTAssertEqual(notifErrCount, 1, "Apple Open #2: didFailAsyncRestartNotification did not fire")
        asyncErrEngine.stop()

        // 6. Apple New #8 & #9: Route change during an interruption must NOT restart AVAudioEngine while
        // Go's pump is paused (#8), AND must replay the new 44.1 kHz sample rate on interruption end (#9)!
        let routeIntEngine = NTAudioEngine(mode: .stereo, preferredSampleRate: 48_000)
        defer { routeIntEngine.stop() }
        try routeIntEngine.startManualRendering(maximumFrameCount: 512)
        try routeIntEngine.simulateInterruption(began: true)
        routeIntEngine.underlyingEngineForTesting.stop()

        try routeIntEngine.simulateRouteChange(sampleRate: 44_100, maximumFrameCount: 512)
        XCTAssertFalse(
            routeIntEngine.underlyingEngineForTesting.isRunning,
            "Apple New #8: simulateRouteChange restarted AVAudioEngine during an active interruption!"
        )

        try routeIntEngine.simulateInterruption(began: false)
        XCTAssertEqual(routeIntEngine.sampleRate, 44_100, accuracy: 0.5, "Apple New #9: route change during interruption was discarded instead of replaying 44.1 kHz!")
        XCTAssertTrue(routeIntEngine.underlyingEngineForTesting.isRunning)

        let fmt44 = AVAudioFormat(standardFormatWithSampleRate: 44_100, channels: 2)!
        let buf44 = AVAudioPCMBuffer(pcmFormat: fmt44, frameCapacity: 512)!
        var peak44: Float = 0
        for _ in 0..<20 {
            let st = try routeIntEngine.renderManual(frameCount: 512, into: buf44)
            XCTAssertEqual(st, .success)
            if let l = buf44.floatChannelData?[0] {
                for i in 0..<Int(buf44.frameLength) {
                    peak44 = max(peak44, abs(l[i]))
                }
            }
            Thread.sleep(forTimeInterval: 0.003)
        }
        XCTAssertGreaterThan(peak44, 0.01, "Expected non-silent 44.1 kHz audio after replaying route change on interruption end")
        routeIntEngine.stop()
        ntaudio_bridge_stop()
        cntaudio_set_output_format(48_000, 512)

        // 7. Apple New #10: Replacing Go's Output underneath a running NTAudioEngine must NOT collide on
        // emitter generation and skip emitter updates!
        XCTAssertEqual(ntaudio_bridge_start_piano_spatial(), 0)
        XCTAssertEqual(ntaudio_bridge_set_piano_emitter_gain(2.5), 0) // gen advances on Output #1
        let emEngine = NTAudioEngine(mode: .systemSpatialized, preferredSampleRate: 48_000)
        defer { emEngine.stop() }
        try emEngine.startManualRendering(maximumFrameCount: 512)
        emEngine.syncSpatialEmitters()
        var peakLoud: Float = 0
        for _ in 0..<14 {
            _ = try emEngine.renderManual(frameCount: 512, into: buf48)
            if let l = buf48.floatChannelData?[0], let r = buf48.floatChannelData?[1] {
                for i in 0..<Int(buf48.frameLength) {
                    peakLoud = max(peakLoud, max(abs(l[i]), abs(r[i])))
                }
            }
            Thread.sleep(forTimeInterval: 0.003)
        }
        XCTAssertGreaterThan(peakLoud, 0.01)

        // Replace Go Output with Output #2 and set gain=0.05 (under per-Output generation, Output #2's
        // second publish collided with Output #1's generation=2 and syncSpatialEmitters skipped it!):
        XCTAssertEqual(ntaudio_bridge_start_piano_spatial(), 0)
        XCTAssertEqual(ntaudio_bridge_set_piano_emitter_gain(0.05), 0)
        emEngine.syncSpatialEmitters()
        Thread.sleep(forTimeInterval: 0.02)
        // Drain pre-gain-change ring frames, then measure quiet peak:
        for _ in 0..<8 {
            _ = try emEngine.renderManual(frameCount: 512, into: buf48)
            Thread.sleep(forTimeInterval: 0.003)
        }
        var peakQuiet: Float = 0
        for _ in 0..<10 {
            _ = try emEngine.renderManual(frameCount: 512, into: buf48)
            if let l = buf48.floatChannelData?[0], let r = buf48.floatChannelData?[1] {
                for i in 0..<Int(buf48.frameLength) {
                    peakQuiet = max(peakQuiet, max(abs(l[i]), abs(r[i])))
                }
            }
            Thread.sleep(forTimeInterval: 0.003)
        }
        XCTAssertLessThan(peakQuiet, peakLoud * 0.2, "Apple New #10: emitter sync was skipped after replacing Go Output! loud=\(peakLoud) quiet=\(peakQuiet)")
    }

    func testSynchronizedHeadPoseVsNotificationsUnendedInterruptionSameRateRebuildAndSingleRateRebuild() throws {
        defer { cntaudio_set_output_format(48_000, 512) }

        // 1. Apple Finding 3: An interruption whose .ended NEVER arrives must NOT permanently wedge
        // start() / startManualRendering()!
        XCTAssertEqual(ntaudio_bridge_start_fixture(0), 0)
        let unendedEngine = NTAudioEngine(mode: .stereo, preferredSampleRate: 48_000)
        defer { unendedEngine.stop() }
        try unendedEngine.start(mutedHardwareOutput: true)
        try unendedEngine.simulateInterruption(began: true) // .ended never arrives!
        XCTAssertFalse(unendedEngine.underlyingEngineForTesting.isRunning)

        let recLock = NSLock()
        var recFrames: UInt64 = 0
        unendedEngine.installMasterTap(bufferSize: 1024) { pcmBuf, _ in
            recLock.lock()
            recFrames += UInt64(pcmBuf.frameLength)
            recLock.unlock()
        }
        try unendedEngine.start(mutedHardwareOutput: true)
        XCTAssertTrue(unendedEngine.underlyingEngineForTesting.isRunning, "Apple Finding 3: start() returned early without recovering from unended interruption!")
        Self.waitUntil {
            recLock.lock()
            defer { recLock.unlock() }
            return recFrames > 4_800
        }
        recLock.lock()
        let gotRecFrames = recFrames
        recLock.unlock()
        XCTAssertGreaterThan(gotRecFrames, 4_800, "Apple Finding 3: expected live tapped audio after start() recovered from unended interruption")
        unendedEngine.stop()

        // 2. Apple Finding 4 + Nit 1:
        // - Finding 4: A same-rate route change when CoreAudio stopped AVAudioEngine must rebuild
        //   and reconnect the graph instead of failing on the stale graph!
        // - Nit 1: A rate-changing route change followed by .AVAudioEngineConfigurationChange must
        //   rebuild the graph ONCE, not twice!
        let routeEngine = NTAudioEngine(mode: .stereo, preferredSampleRate: 44_100)
        defer { routeEngine.stop() }
        try routeEngine.start(mutedHardwareOutput: true)
        let activeRate = routeEngine.sampleRate
        let r0 = routeEngine.rebuildCountForTesting

        // Stop underlying AVAudioEngine (simulating CoreAudio stopping engine on same-rate device/layout switch):
        routeEngine.underlyingEngineForTesting.stop()
        XCTAssertFalse(routeEngine.underlyingEngineForTesting.isRunning)
        try routeEngine.simulateRouteChange(sampleRate: activeRate, maximumFrameCount: 512)
        XCTAssertTrue(routeEngine.underlyingEngineForTesting.isRunning, "Apple Finding 4: same-rate route change failed to restart stopped AVAudioEngine")
        XCTAssertEqual(routeEngine.rebuildCountForTesting, r0 + 1, "Apple Finding 4: expected graph rebuild when AVAudioEngine was stopped on same-rate route change")

        // Now trigger a rate-changing route change to hwRate followed by handleConfigurationChange():
        #if os(iOS) || os(visionOS)
        let sessionRate = AVAudioSession.sharedInstance().sampleRate
        let hwRate = sessionRate > 0 ? sessionRate : routeEngine.underlyingEngineForTesting.outputNode.inputFormat(forBus: 0).sampleRate
        #else
        let hwRate = routeEngine.underlyingEngineForTesting.outputNode.inputFormat(forBus: 0).sampleRate
        #endif
        if hwRate > 0 {
            let altRate = abs(hwRate - 44_100) > 1.0 ? 44_100.0 : 48_000.0
            try routeEngine.simulateRouteChange(sampleRate: altRate, maximumFrameCount: 512)
            let beforePair = routeEngine.rebuildCountForTesting
            try routeEngine.simulateRouteChange(sampleRate: hwRate, maximumFrameCount: 512)
            XCTAssertEqual(routeEngine.rebuildCountForTesting, beforePair + 1)
            // Subsequent .AVAudioEngineConfigurationChange while already running at hwRate must NOT rebuild a second time:
            try routeEngine.handleConfigurationChange()
            XCTAssertEqual(routeEngine.rebuildCountForTesting, beforePair + 1, "Apple Nit 1: rate-changing route change rebuilt the audio graph twice!")
        }
        routeEngine.stop()
        ntaudio_bridge_stop()

        // 3. Apple Finding 2: Concurrent 90 Hz updateListenerHeadPose() from a background render thread
        // while main thread processes route/configuration changes must NEVER corrupt emitterSources or throw!
        XCTAssertEqual(ntaudio_bridge_start_piano_spatial(), 0)
        let raceEngine = NTAudioEngine(mode: .systemSpatialized, preferredSampleRate: 48_000)
        defer { raceEngine.stop() }
        try raceEngine.start(mutedHardwareOutput: true)

        final class LockedBool: @unchecked Sendable {
            private let lock = NSLock()
            private var storage = false
            var value: Bool {
                get { lock.lock(); defer { lock.unlock() }; return storage }
                set { lock.lock(); storage = newValue; lock.unlock() }
            }
        }
        let done = LockedBool()
        let headDone = DispatchSemaphore(value: 0)
        DispatchQueue.global(qos: .userInteractive).async {
            var step = 0
            while !done.value {
                let angle = Float(step) * 0.03
                raceEngine.updateListenerHeadPose(Self.yawMatrix(radians: angle))
                if step % 5 == 0 {
                    _ = ntaudio_bridge_set_piano_emitter_gain(Float(0.5 + Double(step % 4) * 0.25))
                }
                step += 1
                Thread.sleep(forTimeInterval: 0.001)
            }
            headDone.signal()
        }

        for i in 0..<8 {
            raceEngine.underlyingEngineForTesting.stop()
            NotificationCenter.default.post(name: .AVAudioEngineConfigurationChange, object: raceEngine.underlyingEngineForTesting)
            if i % 2 == 0 {
                try raceEngine.simulateRouteChange(sampleRate: raceEngine.sampleRate, maximumFrameCount: 512)
            }
            RunLoop.current.run(until: Date().addingTimeInterval(0.025))
        }

        done.value = true
        headDone.wait()
        XCTAssertTrue(raceEngine.underlyingEngineForTesting.isRunning)
    }

    func testSuspensionAndShouldResumeInterruptionsMediaResetManualGuardNaNPoseAndPlanarNegativePTS() throws {
        defer { cntaudio_set_output_format(48_000, 512) }

        // 1. Apple Finding 4:
        // - .began with wasSuspended == true must NOT pause or mark isInterrupted (no matching .ended arrives).
        // - .ended with shouldResume == false tears down cleanly (preserving taps) instead of staying wedged.
        XCTAssertEqual(ntaudio_bridge_start_fixture(0), 0)
        let suspEngine = NTAudioEngine(mode: .stereo, preferredSampleRate: 48_000)
        defer { suspEngine.stop() }
        try suspEngine.startManualRendering(maximumFrameCount: 512)

        try suspEngine.simulateInterruptionPayloadForTesting(began: true, shouldResume: nil, wasSuspended: true)
        XCTAssertFalse(suspEngine.isInterruptedForTesting, "Apple Finding 4: wasSuspended .began wrongly marked engine interrupted!")
        XCTAssertTrue(suspEngine.isRunningForTesting)

        try suspEngine.simulateInterruptionPayloadForTesting(began: true, shouldResume: nil, wasSuspended: false)
        XCTAssertTrue(suspEngine.isInterruptedForTesting)
        try suspEngine.simulateInterruptionPayloadForTesting(began: false, shouldResume: false)
        XCTAssertFalse(suspEngine.isInterruptedForTesting)
        XCTAssertFalse(suspEngine.isRunningForTesting, "Apple Finding 4: .ended with shouldResume=false left engine running/wedged!")

        // 2. Apple Finding 7: renderManual throws NTAudioEngineError instead of crashing when stopped or oversized!
        let fmt48 = AVAudioFormat(standardFormatWithSampleRate: 48_000, channels: 2)!
        let buf48 = AVAudioPCMBuffer(pcmFormat: fmt48, frameCapacity: 512)!
        XCTAssertThrowsError(try suspEngine.renderManual(frameCount: 512, into: buf48)) { err in
            XCTAssertEqual(err as? NTAudioEngineError, .manualRenderingNotActive)
        }
        try suspEngine.startManualRendering(maximumFrameCount: 512)
        XCTAssertThrowsError(try suspEngine.renderManual(frameCount: 2048, into: buf48)) { err in
            XCTAssertEqual(err as? NTAudioEngineError, .invalidFrameCount)
        }
        suspEngine.stop()

        // 3. Apple Findings 1 & 3 + Nit 1:
        // - Media-services reset during an interruption recovers IMMEDIATELY (without waiting for
        //   a dead daemon's .ended), recreates AVAudioEngine, and reconfigures the platform session!
        // - Non-finite sample rates (.nan, .infinity) are ignored by simulateRouteChange!
        let resetEngine = NTAudioEngine(mode: .stereo, preferredSampleRate: 48_000)
        defer { resetEngine.stop() }
        try resetEngine.start(mutedHardwareOutput: true)
        let srBefore = resetEngine.sampleRate
        try resetEngine.simulateRouteChange(sampleRate: .nan, maximumFrameCount: 512)
        try resetEngine.simulateRouteChange(sampleRate: .infinity, maximumFrameCount: 512)
        XCTAssertEqual(resetEngine.sampleRate, srBefore, accuracy: 0.5, "Apple Nit 1: non-finite sampleRate mutated NTAudioEngine.sampleRate!")

        let cfgBefore = resetEngine.sessionConfigureCountForTesting
        let engineBeforeReset = resetEngine.underlyingEngineForTesting
        try resetEngine.simulateInterruption(began: true)
        XCTAssertTrue(resetEngine.isInterrupted)
        try resetEngine.simulateMediaServicesResetForTesting()
        XCTAssertFalse(resetEngine.isInterrupted, "Media-services reset during interruption must clear stale interrupted state immediately!")
        XCTAssertTrue(resetEngine.isRunning)
        XCTAssertEqual(resetEngine.sessionConfigureCountForTesting, cfgBefore + 1, "Media-services reset must reconfigure platform session immediately without waiting for .ended!")
        XCTAssertEqual(resetEngine.engineRecreationCountForTesting, 1, "Media-services reset must recreate orphaned AVAudioEngine instance!")
        XCTAssertFalse(resetEngine.underlyingEngineForTesting === engineBeforeReset, "Expected a newly allocated AVAudioEngine instance after media-services reset!")
        XCTAssertTrue(resetEngine.underlyingEngineForTesting.isRunning)
        // A stray .ended arriving later must be ignored cleanly:
        try resetEngine.simulateInterruption(began: false)
        XCTAssertTrue(resetEngine.isRunning)
        XCTAssertTrue(resetEngine.underlyingEngineForTesting.isRunning)
        resetEngine.stop()
        ntaudio_bridge_stop()

        // 4. Apple Nit 2: NaN / Infinite listener head-pose matrix does not corrupt spatial audio output!
        XCTAssertEqual(ntaudio_bridge_start_piano_spatial(), 0)
        let spEngine = NTAudioEngine(mode: .systemSpatialized, preferredSampleRate: 48_000)
        defer { spEngine.stop() }
        try spEngine.startManualRendering(maximumFrameCount: 512)
        let nanPose = simd_float4x4(
            SIMD4<Float>(.nan, 0, 0, 0),
            SIMD4<Float>(0, .infinity, 0, 0),
            SIMD4<Float>(0, 0, 1, 0),
            SIMD4<Float>(.nan, 0, .infinity, 1)
        )
        spEngine.updateListenerHeadPose(nanPose)
        var spPeak: Float = 0
        for _ in 0..<12 {
            let st = try spEngine.renderManual(frameCount: 512, into: buf48)
            XCTAssertEqual(st, .success)
            if let l = buf48.floatChannelData?[0], let r = buf48.floatChannelData?[1] {
                for i in 0..<Int(buf48.frameLength) {
                    XCTAssertTrue(l[i].isFinite && r[i].isFinite, "Apple Nit 2: NaN listener pose produced non-finite output sample!")
                    spPeak = max(spPeak, max(abs(l[i]), abs(r[i])))
                }
            }
            Thread.sleep(forTimeInterval: 0.003)
        }
        XCTAssertGreaterThan(spPeak, 0.002)
        spEngine.stop()
        ntaudio_bridge_stop()

        // 5. Apple Nit 3: Negative-PTS write on a 1-frame multi-channel planar AVAudioPCMBuffer
        // uses full channel-count backing storage and rejects cleanly!
        XCTAssertEqual(ntaudio_bridge_start_pcm_stream(1, 48_000, 2), 0)
        let pcmStream = NTAudioPCMStream(sourceID: 1, channels: 2)
        let planarFmt = AVAudioFormat(standardFormatWithSampleRate: 48_000, channels: 2)! // standardFormat is non-interleaved planar
        XCTAssertFalse(planarFmt.isInterleaved)
        let planar1 = AVAudioPCMBuffer(pcmFormat: planarFmt, frameCapacity: 1)!
        planar1.frameLength = 1
        planar1.floatChannelData?[0][0] = 0.25
        planar1.floatChannelData?[1][0] = -0.25
        XCTAssertThrowsError(try pcmStream.write(buffer: planar1, ptsNanoseconds: -1, generation: 1))
    }

    func testStrayEndShouldResumeNotificationPreferredRatePeriodAndClockPairing() throws {
        defer { cntaudio_set_output_format(48_000, 512) }

        // 1. Apple Finding 2 + Finding 6:
        // - Live start() reports real IO buffer period (< 4096, never maximumFramesToRender=4096)
        // - Stray .ended while !isInterrupted is a no-op and never kills a healthy running engine
        // - .ended with shouldResume=false sets public isRunning=false, fires onError +
        //   didFailAsyncRestartNotification with .interruptionEndedWithoutResume, and keeps Go paused!
        XCTAssertEqual(ntaudio_bridge_start_fixture(0), 0)
        let engine = NTAudioEngine(mode: .stereo, preferredSampleRate: 48_000)
        defer { engine.stop() }

        let errLock = NSLock()
        var reportedErrors: [Error] = []
        var postedErrors: [Error] = []
        engine.onError = { err in
            errLock.lock()
            reportedErrors.append(err)
            errLock.unlock()
        }
        let obs = NotificationCenter.default.addObserver(
            forName: NTAudioEngine.didFailAsyncRestartNotification,
            object: engine,
            queue: nil
        ) { note in
            if let err = note.userInfo?["error"] as? Error {
                errLock.lock()
                postedErrors.append(err)
                errLock.unlock()
            }
        }
        defer { NotificationCenter.default.removeObserver(obs) }

        try engine.start(mutedHardwareOutput: true)
        XCTAssertTrue(engine.isRunning)
        XCTAssertFalse(engine.isInterrupted)
        XCTAssertLessThan(engine.lastReportedPeriodFramesForTesting, 4096, "Apple Finding 6: live start() passed maximumFramesToRender (4096) instead of real IO buffer period!")

        // Stray .ended while NOT interrupted must NOT kill the running engine or fire an error:
        try engine.simulateInterruptionPayloadForTesting(began: false, shouldResume: false)
        XCTAssertTrue(engine.isRunning, "Apple Finding 2: stray .ended killed a healthy non-interrupted engine!")
        XCTAssertTrue(engine.underlyingEngineForTesting.isRunning)
        errLock.lock()
        XCTAssertEqual(reportedErrors.count, 0)
        errLock.unlock()

        // Active interruption followed by .ended with shouldResume == false:
        try engine.simulateInterruption(began: true)
        XCTAssertTrue(engine.isInterrupted)
        try engine.simulateInterruptionPayloadForTesting(began: false, shouldResume: false)
        XCTAssertFalse(engine.isInterrupted)
        XCTAssertFalse(engine.isRunning, "Apple Finding 2: public isRunning must be false after .ended without shouldResume!")
        XCTAssertEqual(engine.lastAsyncError as? NTAudioEngineError, .interruptionEndedWithoutResume)
        errLock.lock()
        let gotOnError = reportedErrors.first as? NTAudioEngineError
        let gotPosted = postedErrors.first as? NTAudioEngineError
        errLock.unlock()
        XCTAssertEqual(gotOnError, .interruptionEndedWithoutResume, "Expected onError(.interruptionEndedWithoutResume)")
        XCTAssertEqual(gotPosted, .interruptionEndedWithoutResume, "Expected didFailAsyncRestartNotification(.interruptionEndedWithoutResume)")

        // Calling start() afterwards must clear Go's paused state and resume live audio:
        let tapLock = NSLock()
        var recoveredFrames: UInt64 = 0
        engine.installMasterTap(bufferSize: 1024) { pcmBuf, _ in
            tapLock.lock()
            recoveredFrames += UInt64(pcmBuf.frameLength)
            tapLock.unlock()
        }
        try engine.start(mutedHardwareOutput: true)
        XCTAssertTrue(engine.isRunning)
        Self.waitUntil {
            tapLock.lock()
            defer { tapLock.unlock() }
            return recoveredFrames > 4_800
        }
        tapLock.lock()
        let totalRecovered = recoveredFrames
        tapLock.unlock()
        XCTAssertGreaterThan(totalRecovered, 4_800, "Expected live tapped frames after start() recovery from shouldResume=false")

        // 2. Apple Finding 5: preferredSampleRate is preserved after degraded route change!
        try engine.simulateRouteChange(sampleRate: 24_000, maximumFrameCount: 256)
        XCTAssertEqual(engine.sampleRate, 24_000, accuracy: 0.5)
        XCTAssertEqual(engine.preferredSampleRate, 48_000, accuracy: 0.5, "Apple Finding 5: preferredSampleRate was overwritten by route change!")
        engine.stop()
        try engine.startManualRendering(maximumFrameCount: 512)
        XCTAssertEqual(engine.sampleRate, 48_000, accuracy: 0.5, "Apple Finding 5: subsequent session stayed stuck at degraded 24 kHz route rate!")
        engine.stop()
        ntaudio_bridge_stop()

        // 3. Apple Finding 9: cntaudio_pull_master_stereo pairs read_before (frame 0) with mHostTime
        // rather than advancing the cursor by one full buffer ahead of mHostTime!
        cntaudio_set_output_format(48_000, 512)
        cntaudio_reset_telemetry()
        XCTAssertEqual(ntaudio_bridge_start_fixture(0), 0)
        Thread.sleep(forTimeInterval: 0.020) // ensure initial prefill is ready at read_before == 0

        var left = [Float](repeating: 0, count: 512)
        var right = [Float](repeating: 0, count: 512)
        let hostNow = mach_absolute_time()
        let pulled = left.withUnsafeMutableBufferPointer { lBuf in
            right.withUnsafeMutableBufferPointer { rBuf in
                cntaudio_pull_master_stereo(lBuf.baseAddress, rBuf.baseAddress, 512, hostNow)
            }
        }
        XCTAssertEqual(pulled, 512)
        cntaudio_flush_clock_telemetry()
        // Frame 0 of the 512-frame buffer had presentation timestamp `hostNow`, so immediately
        // after flushing at `hostNow`, AudibleNow must be near 0 ms (< 5 ms), NOT >= 10.67 ms (512 frames)!
        let audMs = ntaudio_bridge_audible_ms()
        XCTAssertLessThan(audMs, 5.0, "Apple Finding 9: clock paired post-read cursor (512 frames = 10.67 ms) with start-of-buffer host_time (got \(audMs) ms)!")
    }

    func testLiveSpatialRebuildOutputTypeSuspensionRateMuteToggleAndConcurrentFlush() throws {
        defer { cntaudio_set_output_format(48_000, 512) }

        // 1. Apple Finding 1 + Nit 1:
        // - Live .systemSpatialized start() and live rebuilds keep environmentNode.outputType == .auto
        //   (never forcing .headphones on speaker route changes!), while manual rendering uses .headphones.
        // - Calling start(mutedHardwareOutput:) while already running updates mainMixerNode.outputVolume!
        XCTAssertEqual(ntaudio_bridge_start_piano_spatial(), 0)
        let spEngine = NTAudioEngine(mode: .systemSpatialized, preferredSampleRate: 48_000)
        defer { spEngine.stop() }

        try spEngine.start(mutedHardwareOutput: true)
        XCTAssertEqual(spEngine.spatialOutputTypeForTesting, .auto, "Live spatial engine should start with .auto outputType")
        XCTAssertEqual(spEngine.underlyingEngineForTesting.mainMixerNode.outputVolume, 0.0, accuracy: 1e-5)

        // Nit 1: Toggle mutedHardwareOutput on an already-running engine:
        try spEngine.start(mutedHardwareOutput: false)
        XCTAssertEqual(spEngine.underlyingEngineForTesting.mainMixerNode.outputVolume, 1.0, accuracy: 1e-5, "Apple Nit 1: start(mutedHardwareOutput: false) ignored on running engine!")
        try spEngine.start(mutedHardwareOutput: true)
        XCTAssertEqual(spEngine.underlyingEngineForTesting.mainMixerNode.outputVolume, 0.0, accuracy: 1e-5)

        // Finding 1: Live route-change rebuild must NOT set outputType = .headphones!
        try spEngine.simulateRouteChange(sampleRate: 44_100, maximumFrameCount: 256)
        XCTAssertEqual(spEngine.spatialOutputTypeForTesting, .auto, "Apple Finding 1: live route-change rebuild forced environmentNode.outputType to .headphones!")

        // Manual rendering mode still uses .headphones for offline HRTF tests:
        spEngine.stop()
        try spEngine.startManualRendering(maximumFrameCount: 512)
        XCTAssertEqual(spEngine.spatialOutputTypeForTesting, .headphones)
        spEngine.stop()
        ntaudio_bridge_stop()

        // 2. Apple Finding 2 + Finding 4:
        // - Returning from suspension (`wasSuspended: true`) after the graph was at a different rate
        //   rebuilds the graph so graphSampleRate and Go's output format stay in lockstep!
        // - Concurrent head-pose flushes and timer flushes never regress AudibleNow!
        XCTAssertEqual(ntaudio_bridge_start_fixture(0), 0)
        let suspEngine = NTAudioEngine(mode: .stereo, preferredSampleRate: 48_000)
        defer { suspEngine.stop() }

        try suspEngine.start(mutedHardwareOutput: true)
        let hwRate = suspEngine.sampleRate
        let altRate = abs(hwRate - 24_000) > 1.0 ? 24_000.0 : 44_100.0
        try suspEngine.simulateRouteChange(sampleRate: altRate, maximumFrameCount: 256)
        let rebuildsBeforeResume = suspEngine.rebuildCountForTesting

        // Simulate returning from app suspension when hardware is back at hwRate:
        suspEngine.underlyingEngineForTesting.pause()
        try suspEngine.simulateInterruptionPayloadForTesting(began: true, shouldResume: nil, wasSuspended: true)
        XCTAssertFalse(suspEngine.isInterrupted)
        XCTAssertTrue(suspEngine.underlyingEngineForTesting.isRunning)
        XCTAssertGreaterThan(suspEngine.rebuildCountForTesting, rebuildsBeforeResume, "Apple Finding 2: suspension recovery skipped graph rebuild despite rate mismatch!")
        XCTAssertEqual(suspEngine.sampleRate, hwRate, accuracy: 1.0)

        // Finding 4: Stress concurrent cntaudio_flush_clock_telemetry() from a background queue +
        // main thread while live audio callbacks run, asserting monotonic audible_ms:
        final class StopFlag: @unchecked Sendable {
            private let lock = NSLock()
            private var stopped = false
            func isStopped() -> Bool { lock.lock(); defer { lock.unlock() }; return stopped }
            func stop() { lock.lock(); stopped = true; lock.unlock() }
        }
        let bgFlag = StopFlag()
        let bgGroup = DispatchGroup()
        bgGroup.enter()
        DispatchQueue.global(qos: .userInteractive).async {
            defer { bgGroup.leave() }
            while !bgFlag.isStopped() {
                cntaudio_flush_clock_telemetry()
            }
        }
        var maxAudMs = ntaudio_bridge_audible_ms()
        var regressed = false
        let deadline = Date().addingTimeInterval(0.15)
        while Date() < deadline {
            suspEngine.updateListenerHeadPose(matrix_identity_float4x4)
            let cur = ntaudio_bridge_audible_ms()
            if cur + 0.05 < maxAudMs {
                regressed = true
                break
            }
            if cur > maxAudMs {
                maxAudMs = cur
            }
            RunLoop.current.run(until: Date().addingTimeInterval(0.004))
        }
        bgFlag.stop()
        bgGroup.wait()
        XCTAssertFalse(regressed, "Apple Finding 4: concurrent clock telemetry flushes regressed AudibleNow!")
    }

    func testManualMaxFramesPreservedStaleInterruptionRouteIgnoredAndRestartAfterStop() throws {
        // 1. Apple Finding 3: startManualRendering(maximumFrameCount: 4096) followed by
        // simulateRouteChange must NOT shrink manualRenderingMaximumFrameCount to 512!
        XCTAssertEqual(ntaudio_bridge_start_fixture(1), 0)
        let manualEng = NTAudioEngine(mode: .stereo, preferredSampleRate: 48_000)
        try manualEng.startManualRendering(maximumFrameCount: 4096)
        defer {
            manualEng.stop()
            ntaudio_bridge_stop()
        }

        // Test both default maximumFrameCount (0) and an explicit smaller value (512):
        try manualEng.simulateRouteChange(sampleRate: 44_100)
        let fmt44 = AVAudioFormat(standardFormatWithSampleRate: 44_100, channels: 2)!
        let buf44 = AVAudioPCMBuffer(pcmFormat: fmt44, frameCapacity: 4096)!
        let st44 = try manualEng.renderManual(frameCount: 4096, into: buf44)
        XCTAssertEqual(st44, .success, "Apple Finding 3: renderManual(4096) failed after simulateRouteChange(44_100)!")
        XCTAssertEqual(buf44.frameLength, 4096)

        try manualEng.simulateRouteChange(sampleRate: 48_000, maximumFrameCount: 512)
        let fmt48 = AVAudioFormat(standardFormatWithSampleRate: 48_000, channels: 2)!
        let buf48 = AVAudioPCMBuffer(pcmFormat: fmt48, frameCapacity: 4096)!
        let st48 = try manualEng.renderManual(frameCount: 4096, into: buf48)
        XCTAssertEqual(st48, .success, "Apple Finding 3: renderManual(4096) failed after simulateRouteChange(48_000, maximumFrameCount: 512)!")
        manualEng.stop()

        // 2. Apple Finding 4: start() -> stop() -> start() must reconnect mainMixerNode -> outputNode
        // AND Apple Finding 1: mid-interruption platform route change must NOT cache a stale rate!
        let liveEng = NTAudioEngine(mode: .systemSpatialized, preferredSampleRate: 48_000)
        defer { liveEng.stop() }
        do {
            try liveEng.start(mutedHardwareOutput: true)
        } catch {
            throw XCTSkip("Audio output hardware unavailable in headless environment: \(error)")
        }

        liveEng.stop()
        try liveEng.start(mutedHardwareOutput: true)

        let avEng = liveEng.underlyingEngineForTesting
        let outConns = avEng.outputConnectionPoints(for: avEng.mainMixerNode, outputBus: 0)
        XCTAssertFalse(
            outConns.isEmpty,
            "Apple Finding 4: start() after stop() left mainMixerNode disconnected from outputNode!"
        )

        let liveRateBefore = liveEng.sampleRate
        // Seed a bogus simulated rate, then fire a real platform route-change handler during an active
        // interruption: handlePlatformRouteChangeLocked must clear stale cached rates and rebuild at live hardware rate!
        try liveEng.simulateInterruption(began: true)
        try liveEng.simulateRouteChange(sampleRate: 16_000, maximumFrameCount: 256)
        try liveEng.simulatePlatformRouteChangeForTesting()
        try liveEng.simulateInterruption(began: false)

        XCTAssertEqual(
            liveEng.sampleRate,
            liveRateBefore,
            accuracy: 1.0,
            "Apple Finding 1: post-interruption rebuild used stale cached 16 kHz rate instead of live hardware rate!"
        )
        XCTAssertTrue(liveEng.isRunning)

        // 3. Apple Nit 1: Rapid 90 Hz updateListenerHeadPose calls in live mode never stall on Go telemetry locks:
        let startWall = CFAbsoluteTimeGetCurrent()
        for step in 0..<180 {
            liveEng.updateListenerHeadPose(Self.yawMatrix(radians: Float(step) * 0.02))
        }
        let elapsedSec = CFAbsoluteTimeGetCurrent() - startWall
        XCTAssertLessThan(elapsedSec, 1.0, "180 updateListenerHeadPose calls took \(elapsedSec)s")
    }

    func testInterruptionRateOrderManualSameRateGrowAndWaitFreeBoostLookup() throws {
        // 1. Apple Nit: Same-rate simulateRouteChange with a larger maximumFrameCount in manual mode
        // must grow manualRenderingMaximumFrameCount so renderManual(2048) succeeds!
        XCTAssertEqual(ntaudio_bridge_start_fixture(1), 0)
        let manualEng = NTAudioEngine(mode: .stereo, preferredSampleRate: 48_000)
        try manualEng.startManualRendering(maximumFrameCount: 512)
        defer {
            manualEng.stop()
            ntaudio_bridge_stop()
        }

        try manualEng.simulateRouteChange(sampleRate: 48_000, maximumFrameCount: 2048)
        let fmt48 = AVAudioFormat(standardFormatWithSampleRate: 48_000, channels: 2)!
        let buf2048 = AVAudioPCMBuffer(pcmFormat: fmt48, frameCapacity: 2048)!
        let stGrow = try manualEng.renderManual(frameCount: 2048, into: buf2048)
        XCTAssertEqual(stGrow, .success, "Apple Nit: same-rate simulateRouteChange(maximumFrameCount: 2048) did not grow manual max frames!")
        XCTAssertEqual(buf2048.frameLength, 2048)

        // 2. Apple Finding 2: Interruption ending at a new sample rate updates Go's format BEFORE
        // resuming Go, resuming cleanly at 44.1 kHz / 2048 frames with zero underruns!
        try manualEng.simulateInterruption(began: true)
        try manualEng.simulateRouteChange(sampleRate: 44_100, maximumFrameCount: 2048)
        try manualEng.simulateInterruption(began: false)
        XCTAssertEqual(manualEng.sampleRate, 44_100, accuracy: 0.5)
        let fmt44 = AVAudioFormat(standardFormatWithSampleRate: 44_100, channels: 2)!
        let buf44 = AVAudioPCMBuffer(pcmFormat: fmt44, frameCapacity: 2048)!
        let underBefore = manualEng.underruns
        let stPostInt = try manualEng.renderManual(frameCount: 2048, into: buf44)
        XCTAssertEqual(stPostInt, .success)
        XCTAssertEqual(manualEng.underruns, underBefore, "Expected 0 underruns after cross-rate interruption recovery")
        manualEng.stop()
        ntaudio_bridge_stop()

        // 3. Apple Pre-existing #2: Wait-free 64-bit packed boost slots never drop >1.0 gain to unity
        // under concurrent high-frequency cntaudio_set_stream_boost updates!
        XCTAssertEqual(ntaudio_bridge_start_piano_spatial(), 0)
        XCTAssertEqual(ntaudio_bridge_set_piano_emitter_gain(3.0), 0)
        Thread.sleep(forTimeInterval: 0.025)

        let spEng = NTAudioEngine(mode: .systemSpatialized, preferredSampleRate: 48_000)
        try spEng.startManualRendering(maximumFrameCount: 512)
        defer { spEng.stop() }
        spEng.syncSpatialEmitters()
        cntaudio_set_stream_boost(1, 3.0)

        final class BoostStopFlag: @unchecked Sendable {
            private let lock = NSLock()
            private var stopped = false
            func isStopped() -> Bool { lock.lock(); defer { lock.unlock() }; return stopped }
            func stop() { lock.lock(); stopped = true; lock.unlock() }
        }
        let flag = BoostStopFlag()
        let grp = DispatchGroup()
        grp.enter()
        DispatchQueue.global(qos: .userInteractive).async {
            defer { grp.leave() }
            var toggle = false
            while !flag.isStopped() {
                toggle.toggle()
                cntaudio_set_stream_boost(1, toggle ? 3.0 : 3.0001)
            }
        }

        let spBuf = AVAudioPCMBuffer(pcmFormat: fmt48, frameCapacity: 512)!
        var maxBoostedPeak: Float = 0
        for _ in 0..<20 {
            let s = try spEng.renderManual(frameCount: 512, into: spBuf)
            XCTAssertEqual(s, .success)
            if let l = spBuf.floatChannelData?[0], let r = spBuf.floatChannelData?[1] {
                for i in 0..<Int(spBuf.frameLength) {
                    let a = max(abs(l[i]), abs(r[i]))
                    if a > maxBoostedPeak { maxBoostedPeak = a }
                }
            }
            Thread.sleep(forTimeInterval: 0.005)
        }
        flag.stop()
        grp.wait()
        XCTAssertGreaterThan(maxBoostedPeak, 0.01, "Expected boosted spatial output under concurrent boost updates")
        XCTAssertEqual(spEng.streamUnderruns(streamID: 1), 0)
    }

    func testStartAfterInterruptionManualGrowBufferFormatCheckAndEmitterSyncCoalescing() throws {
        XCTAssertEqual(ntaudio_bridge_start_fixture(0), 0)
        defer { ntaudio_bridge_stop() }

        let eng = NTAudioEngine(mode: .stereo, preferredSampleRate: 48_000)
        defer { eng.stop() }
        try eng.startManualRendering(maximumFrameCount: 512)

        // 1. Apple Important #6: renderManual validates buffer.format against engine.manualRenderingFormat
        // instead of crashing with an Objective-C NSInvalidArgumentException!
        let fmt48 = AVAudioFormat(standardFormatWithSampleRate: 48_000, channels: 2)!
        let fmt44 = AVAudioFormat(standardFormatWithSampleRate: 44_100, channels: 2)!
        let fmtMono = AVAudioFormat(standardFormatWithSampleRate: 48_000, channels: 1)!
        let buf48 = AVAudioPCMBuffer(pcmFormat: fmt48, frameCapacity: 4096)!
        let buf44 = AVAudioPCMBuffer(pcmFormat: fmt44, frameCapacity: 4096)!
        let bufMono = AVAudioPCMBuffer(pcmFormat: fmtMono, frameCapacity: 512)!

        XCTAssertThrowsError(try eng.renderManual(frameCount: 512, into: buf44)) { err in
            XCTAssertEqual(err as? NTAudioEngineError, .bufferFormatMismatch)
        }
        XCTAssertThrowsError(try eng.renderManual(frameCount: 512, into: bufMono)) { err in
            XCTAssertEqual(err as? NTAudioEngineError, .bufferFormatMismatch)
        }

        // 2. Apple Important #5: A second startManualRendering with a larger maximumFrameCount (4096)
        // upgrades engine.manualRenderingMaximumFrameCount instead of silently keeping 512!
        try eng.startManualRendering(maximumFrameCount: 4096)
        XCTAssertEqual(eng.lastReportedPeriodFramesForTesting, 4096)
        let status4096 = try eng.renderManual(frameCount: 4096, into: buf48)
        XCTAssertEqual(status4096, .success)
        XCTAssertEqual(buf48.frameLength, 4096)

        // 3. Apple Important #4 + #6: End interruption without shouldResume (leaving Go paused),
        // simulate pre-start route change to 44.1 kHz, then restart via startManualRendering:
        // Go receives 44.1 kHz BEFORE unpausing, stale 48 kHz buffer throws .bufferFormatMismatch,
        // and 44.1 kHz buffer renders clean audio!
        try eng.simulateInterruption(began: true)
        try eng.simulateInterruptionPayloadForTesting(began: false, shouldResume: false)
        XCTAssertFalse(eng.isRunning)

        try eng.simulateRouteChange(sampleRate: 44_100, maximumFrameCount: 1024)
        try eng.startManualRendering(maximumFrameCount: 1024)
        XCTAssertEqual(eng.sampleRate, 44_100, accuracy: 0.5)
        XCTAssertEqual(eng.lastReportedPeriodFramesForTesting, 1024)

        XCTAssertThrowsError(try eng.renderManual(frameCount: 512, into: buf48)) { err in
            XCTAssertEqual(err as? NTAudioEngineError, .bufferFormatMismatch)
        }
        for _ in 0..<8 {
            let st = try eng.renderManual(frameCount: 512, into: buf44)
            XCTAssertEqual(st, .success)
            Thread.sleep(forTimeInterval: 0.005)
        }
        XCTAssertEqual(eng.underruns, 0)
        eng.stop()

        // 4. Apple Nit #1: While a new emitter is deferred in live mode, 90 Hz head-pose updates
        // coalesce onto emitterSyncQueue instead of flooding clockQueue!
        ntaudio_bridge_stop()
        XCTAssertEqual(ntaudio_bridge_start_piano_spatial(), 0)
        let spEng = NTAudioEngine(mode: .systemSpatialized, preferredSampleRate: 48_000)
        defer { spEng.stop() }
        try spEng.start(mutedHardwareOutput: true)

        // Publish a fresh emitter generation after start() by nudging emitter gain, then fire
        // 32 rapid head-pose updates back-to-back:
        XCTAssertEqual(ntaudio_bridge_set_piano_emitter_gain(1.5), 0)
        let scheduleBefore = spEng.emitterAsyncScheduleCountForTesting
        for step in 0..<32 {
            spEng.updateListenerHeadPose(Self.yawMatrix(radians: Float(step) * 0.02))
        }
        let scheduledDelta = spEng.emitterAsyncScheduleCountForTesting - scheduleBefore
        XCTAssertLessThan(scheduledDelta, 8, "Expected coalesced async emitter syncs (got \(scheduledDelta) for 32 rapid poses)")
        Thread.sleep(forTimeInterval: 0.05)
        XCTAssertGreaterThanOrEqual(spEng.activeEmitterNodeCountForTesting, 1)
    }

    func testInterruptionClearOrderPCMUnregisteredWriteAndEmitterRetry() throws {
        defer {
            cntaudio_force_stream_acquire_failure_for_testing(0)
            cntaudio_set_output_format(48_000, 512)
            ntaudio_bridge_stop()
        }

        // 1. Apple Nit #1: PCM write when no Output is registered returns false (transient
        // not-ready/backpressure) instead of throwing sourceRejected(-1) as a closed source:
        ntaudio_bridge_stop()
        let pcmUnreg = NTAudioPCMStream(sourceID: 1, channels: 2)
        let fmt48 = AVAudioFormat(standardFormatWithSampleRate: 48_000, channels: 2)!
        let buf48 = AVAudioPCMBuffer(pcmFormat: fmt48, frameCapacity: 256)!
        buf48.frameLength = 256
        buf48.floatChannelData?[0][0] = 0.25
        buf48.floatChannelData?[1][0] = -0.25
        let acceptedUnreg = try pcmUnreg.write(buffer: buf48, ptsNanoseconds: 0, generation: 1, discontinuity: true)
        XCTAssertFalse(acceptedUnreg, "Apple Nit 1: write with no registered Output must return false rather than throwing")
        XCTAssertThrowsError(try pcmUnreg.write(buffer: buf48, ptsNanoseconds: -1, generation: 1))

        // 2. Apple Important #3: Interruption is cleared (and Go's rings reset/prefilled)
        // BEFORE engine.start() runs across finishInterruption, suspension recovery, and
        // media-services reset so the first post-interruption callbacks never play stale tail:
        XCTAssertEqual(ntaudio_bridge_start_fixture(0), 0)
        let eng = NTAudioEngine(mode: .stereo, preferredSampleRate: 48_000)
        defer { eng.stop() }
        try eng.start(mutedHardwareOutput: true)

        var preStartInterruptFlags: [Int32] = []
        eng.injectStartFailureForTesting = {
            preStartInterruptFlags.append(cntaudio_is_interrupted_for_testing())
        }

        // 2a. Same-rate interruption end (with engine paused during interruption),
        // AND Round 12 Swift Nit: releasing or stopping an idle NTAudioEngine instance
        // MUST NOT clear the process-global Go interruption while eng is interrupted!
        try eng.simulateInterruption(began: true)
        XCTAssertEqual(cntaudio_is_interrupted_for_testing(), 1)
        do {
            let idleEng = NTAudioEngine(mode: .stereo, preferredSampleRate: 48_000)
            idleEng.stop()
        }
        XCTAssertEqual(cntaudio_is_interrupted_for_testing(), 1, "Round 12 Swift Nit: idle NTAudioEngine stop/deinit cleared active global interruption!")
        try eng.simulateInterruption(began: false)
        XCTAssertEqual(cntaudio_is_interrupted_for_testing(), 0)

        // 2b. Rate-mismatch interruption end (rebuilds graph before engine.start()):
        try eng.simulateInterruption(began: true)
        XCTAssertEqual(cntaudio_is_interrupted_for_testing(), 1)
        try eng.simulateRouteChange(sampleRate: 44_100, maximumFrameCount: 512)
        try eng.simulateInterruption(began: false)
        XCTAssertEqual(cntaudio_is_interrupted_for_testing(), 0)

        // 2c. Media-services reset after an interruption began:
        cntaudio_interruption(1)
        XCTAssertEqual(cntaudio_is_interrupted_for_testing(), 1)
        try eng.simulateMediaServicesResetForTesting()
        XCTAssertEqual(cntaudio_is_interrupted_for_testing(), 0)

        XCTAssertGreaterThanOrEqual(preStartInterruptFlags.count, 3)
        for (idx, flag) in preStartInterruptFlags.enumerated() {
            XCTAssertEqual(flag, 0, "Apple Finding 3 (step \(idx)): g_interrupted was still 1 when engine.start() ran!")
        }
        eng.injectStartFailureForTesting = nil
        eng.stop()

        // 3. Apple Nit #2: A failed stream-ring acquire defers node attachment without advancing
        // lastEmitterGeneration, retrying cleanly on the next sync:
        ntaudio_bridge_stop()
        XCTAssertEqual(ntaudio_bridge_start_piano_spatial(), 0)
        cntaudio_force_stream_acquire_failure_for_testing(1)

        let spEng = NTAudioEngine(mode: .systemSpatialized, preferredSampleRate: 48_000)
        defer { spEng.stop() }
        try spEng.startManualRendering(maximumFrameCount: 256)
        XCTAssertEqual(spEng.activeEmitterNodeCountForTesting, 0, "Apple Nit 2: failed acquire must not attach a silent emitter node!")

        // Clear forced failure and trigger a head-pose update in manual mode (synchronous retry):
        cntaudio_force_stream_acquire_failure_for_testing(0)
        spEng.updateListenerHeadPose(Self.yawMatrix(radians: 0.1))
        XCTAssertGreaterThanOrEqual(spEng.activeEmitterNodeCountForTesting, 1, "Apple Nit 2: emitter failed to retry after stream-ring acquire recovered!")
        let full64BitStreamUnderruns: UInt64 = spEng.streamUnderruns(streamID: 1)
        XCTAssertEqual(full64BitStreamUnderruns, 0)

        // 4. Apple Round 6 Nit #2: Underrun counters stay cumulative across ring rebuilds (route change):
        var drainL = [Float](repeating: 0, count: 4096)
        var drainR = [Float](repeating: 0, count: 4096)
        var drainM = [Float](repeating: 0, count: 4096)
        for cycle in 0..<24 {
            let tok = UInt64(10_000 + cycle)
            _ = drainL.withUnsafeMutableBufferPointer { lPtr in
                drainR.withUnsafeMutableBufferPointer { rPtr in
                    cntaudio_pull_master_stereo_timed(lPtr.baseAddress, rPtr.baseAddress, 4096, 0, tok)
                }
            }
            _ = drainM.withUnsafeMutableBufferPointer { mPtr in
                cntaudio_pull_stream_mono_timed(1, mPtr.baseAddress, 4096, tok)
            }
        }
        let masterUnderBefore = spEng.underruns
        let streamUnderBefore = spEng.streamUnderruns(streamID: 1)
        XCTAssertGreaterThan(masterUnderBefore, 0, "Expected non-zero master underruns after draining ring")
        XCTAssertGreaterThan(streamUnderBefore, 0, "Expected non-zero stream underruns after draining ring")

        try spEng.simulateRouteChange(sampleRate: 44_100, maximumFrameCount: 256)
        XCTAssertGreaterThanOrEqual(spEng.underruns, masterUnderBefore, "Apple Nit 2: NTAudioEngine.underruns reset to 0 on route-change ring rebuild!")
        XCTAssertGreaterThanOrEqual(spEng.streamUnderruns(streamID: 1), streamUnderBefore, "Apple Nit 2: NTAudioEngine.streamUnderruns reset to 0 on route-change ring rebuild!")
    }

    private static func yawMatrix(radians: Float) -> simd_float4x4 {
        let c = cos(radians)
        let s = sin(radians)
        // Right-handed +Y rotation matrix:
        return simd_float4x4(
            SIMD4<Float>(c, 0, -s, 0),
            SIMD4<Float>(0, 1, 0, 0),
            SIMD4<Float>(s, 0, c, 0),
            SIMD4<Float>(0, 0, 0, 1)
        )
    }

    private static func padOSCString(_ s: String) -> Data {
        var d = Data(s.utf8)
        let pad = 4 - (d.count % 4)
        d.append(contentsOf: [UInt8](repeating: 0, count: pad))
        return d
    }

    private static func oscEmpty(_ address: String) -> Data {
        var d = padOSCString(address)
        d.append(padOSCString(","))
        return d
    }

    private static func oscNote(_ address: String, key: Int32, vel: Int32) -> Data {
        var d = padOSCString(address)
        d.append(padOSCString(",ii"))
        var kBE = key.bigEndian
        var vBE = vel.bigEndian
        withUnsafeBytes(of: &kBE) { d.append(contentsOf: $0) }
        withUnsafeBytes(of: &vBE) { d.append(contentsOf: $0) }
        return d
    }

    private static func firstLANIPv4() -> String? {
        var ifaddr: UnsafeMutablePointer<ifaddrs>?
        guard getifaddrs(&ifaddr) == 0, let first = ifaddr else { return nil }
        defer { freeifaddrs(first) }
        var cur: UnsafeMutablePointer<ifaddrs>? = first
        while let p = cur {
            let flags = Int32(p.pointee.ifa_flags)
            if (flags & IFF_UP) != 0 && (flags & IFF_LOOPBACK) == 0,
               let sa = p.pointee.ifa_addr, sa.pointee.sa_family == UInt8(AF_INET) {
                let name = String(cString: p.pointee.ifa_name)
                if name.hasPrefix("en") {
                    var host = [CChar](repeating: 0, count: Int(NI_MAXHOST))
                    if getnameinfo(sa, socklen_t(sa.pointee.sa_len), &host, socklen_t(host.count), nil, 0, NI_NUMERICHOST) == 0 {
                        return String(cString: host)
                    }
                }
            }
            cur = p.pointee.ifa_next
        }
        return nil
    }

    func testMediaServicesResetWhileStoppedRecreatesEngineOnNextStart() throws {
        XCTAssertEqual(ntaudio_bridge_start_fixture(0), 0)
        defer { ntaudio_bridge_stop() }

        let eng = NTAudioEngine(mode: .stereo, preferredSampleRate: 48_000)
        defer { eng.stop() }

        // 1. Media-services reset before initial start():
        let initialAV = eng.underlyingEngineForTesting
        try eng.simulateMediaServicesResetForTesting()
        try eng.startManualRendering(maximumFrameCount: 512)
        let afterFirstStartAV = eng.underlyingEngineForTesting
        XCTAssertFalse(afterFirstStartAV === initialAV, "Apple Finding #4: start after media-services reset while stopped reused orphaned AVAudioEngine!")
        XCTAssertGreaterThanOrEqual(eng.engineRecreationCountForTesting, 1)

        // 2. stop() -> media-services reset while stopped -> startManualRendering() renders cleanly on a fresh AVAudioEngine:
        eng.stop()
        try eng.simulateMediaServicesResetForTesting()
        try eng.startManualRendering(maximumFrameCount: 512)
        let afterSecondStartAV = eng.underlyingEngineForTesting
        XCTAssertFalse(afterSecondStartAV === afterFirstStartAV, "Apple Finding #4: start after stop() + media-services reset reused old AVAudioEngine!")
        let fmt = AVAudioFormat(standardFormatWithSampleRate: 48_000, channels: 2)!
        let buf = AVAudioPCMBuffer(pcmFormat: fmt, frameCapacity: 512)!
        XCTAssertEqual(try eng.renderManual(frameCount: 512, into: buf), .success)
        XCTAssertEqual(buf.frameLength, 512)
    }

    func testRound13InterruptionOwnershipShouldResumeFalseAndTelemetryGuards() throws {
        XCTAssertEqual(ntaudio_bridge_start_fixture(0), 0)
        defer { ntaudio_bridge_stop() }

        // 1a. Apple #5 (stop path): interruption ended with shouldResume == false leaves Go paused
        // until start()/stop(); calling stop() MUST clear Go's interruption so subsequent playback isn't stranded!
        let engStop = NTAudioEngine(mode: .stereo, preferredSampleRate: 48_000)
        try engStop.startManualRendering(maximumFrameCount: 256)
        try engStop.simulateInterruptionPayloadForTesting(began: true, shouldResume: nil)
        XCTAssertEqual(cntaudio_is_interrupted_for_testing(), 1)
        try engStop.simulateInterruptionPayloadForTesting(began: false, shouldResume: false)
        XCTAssertFalse(engStop.isRunning)
        XCTAssertFalse(engStop.isInterrupted)
        XCTAssertEqual(cntaudio_is_interrupted_for_testing(), 1, "Go must stay paused right after shouldResume == false before start/stop")
        engStop.stop()
        XCTAssertEqual(cntaudio_is_interrupted_for_testing(), 0, "Apple #5: stop() after shouldResume == false left Go paused indefinitely!")

        // 1b. Apple #5 (deinit path): deinit after shouldResume == false MUST ALSO clear Go's interruption!
        do {
            let engDeinit = NTAudioEngine(mode: .stereo, preferredSampleRate: 48_000)
            try engDeinit.startManualRendering(maximumFrameCount: 256)
            try engDeinit.simulateInterruptionPayloadForTesting(began: true, shouldResume: nil)
            try engDeinit.simulateInterruptionPayloadForTesting(began: false, shouldResume: false)
            XCTAssertEqual(cntaudio_is_interrupted_for_testing(), 1)
        }
        XCTAssertEqual(cntaudio_is_interrupted_for_testing(), 0, "Apple #5: deinit after shouldResume == false left Go paused indefinitely!")

        // 2. Apple #4: A second NTAudioEngine instance starting/stopping/deiniting MUST NOT clear
        // the first instance's active interruption!
        let engA = NTAudioEngine(mode: .stereo, preferredSampleRate: 48_000)
        defer { engA.stop() }
        try engA.startManualRendering(maximumFrameCount: 256)
        try engA.simulateInterruption(began: true)
        XCTAssertEqual(cntaudio_is_interrupted_for_testing(), 1)

        do {
            let engB = NTAudioEngine(mode: .stereo, preferredSampleRate: 48_000)
            try engB.startManualRendering(maximumFrameCount: 256)
            XCTAssertEqual(cntaudio_is_interrupted_for_testing(), 1, "Apple #4: second NTAudioEngine.startManualRendering cleared engA's interruption!")
            // (2b) BOTH engA and engB interrupted simultaneously (CNTAudio.c:415 any_left guard):
            try engB.simulateInterruption(began: true)
            XCTAssertEqual(cntaudio_is_interrupted_for_testing(), 1)
            try engB.simulateInterruption(began: false)
            XCTAssertEqual(cntaudio_is_interrupted_for_testing(), 1, "CNTAudio any_left guard failed: engB ending interruption cleared g_interrupted while engA was still interrupted!")
            try engB.simulateInterruption(began: true)
            engB.stop()
            XCTAssertEqual(cntaudio_is_interrupted_for_testing(), 1, "Apple #4: second interrupted NTAudioEngine.stop cleared engA's interruption!")
        }
        XCTAssertEqual(cntaudio_is_interrupted_for_testing(), 1, "Apple #4: second NTAudioEngine.deinit cleared engA's interruption!")

        try engA.simulateInterruption(began: false)
        XCTAssertEqual(cntaudio_is_interrupted_for_testing(), 0, "engA ending its own interruption must clear g_interrupted")
        engA.stop()

        // 3. CNTAudio.c:254 Nit: Telemetry-flush guards (interruption, min_seq/rgen, last_flushed, and ring_epoch):
        ntaudio_bridge_stop()
        XCTAssertEqual(ntaudio_bridge_start_fixture(0), 0)
        cntaudio_reset_telemetry()
        cntaudio_set_output_latency_ns(0)
        var bufL = [Float](repeating: 0, count: 512)
        var bufR = [Float](repeating: 0, count: 512)

        // (3a) Snapshot recorded before cntaudio_prepare_start_telemetry() MUST be rejected by min_seq / reset_gen:
        _ = bufL.withUnsafeMutableBufferPointer { lPtr in
            bufR.withUnsafeMutableBufferPointer { rPtr in
                cntaudio_pull_master_stereo_timed(lPtr.baseAddress, rPtr.baseAddress, 512, 0, 77_001)
            }
        }
        cntaudio_prepare_start_telemetry()
        cntaudio_flush_clock_telemetry()
        XCTAssertEqual(ntaudio_bridge_audible_ms(), 0.0, accuracy: 0.001, "CNTAudio flush guard failed: flushed invalidated pre-start snapshot!")

        // (3b) Snapshot recorded while g_interrupted == 1 (e.g. in-flight IO callback racing interruption)
        // MUST NOT be flushed while g_interrupted == 1:
        cntaudio_interruption(1)
        _ = bufL.withUnsafeMutableBufferPointer { lPtr in
            bufR.withUnsafeMutableBufferPointer { rPtr in
                cntaudio_pull_master_stereo_timed(lPtr.baseAddress, rPtr.baseAddress, 512, 0, 77_002)
            }
        }
        cntaudio_flush_clock_telemetry()
        XCTAssertEqual(ntaudio_bridge_audible_ms(), 0.0, accuracy: 0.001, "CNTAudio flush guard failed: flushed clock telemetry while interrupted!")
        cntaudio_interruption(0)

        // (3c) Post-resume pull + flush + (3d) duplicate flush guard (snap_seq <= last_flushed at CNTAudio.c:296):
        // After flushing 4,096 frames (~85.33 ms) with 0 output latency, set pending output latency to 50 ms and
        // call cntaudio_flush_clock_telemetry() again with NO new pull: last_flushed MUST suppress re-reporting the
        // already-flushed snapshot (otherwise audible_ms would drop by 50 ms to ~35 ms)!
        for step in 0..<8 {
            _ = bufL.withUnsafeMutableBufferPointer { lPtr in
                bufR.withUnsafeMutableBufferPointer { rPtr in
                    cntaudio_pull_master_stereo_timed(lPtr.baseAddress, rPtr.baseAddress, 512, 0, UInt64(78_000 + step))
                }
            }
            Thread.sleep(forTimeInterval: 0.004)
        }
        cntaudio_flush_clock_telemetry()
        XCTAssertGreaterThan(ntaudio_bridge_audible_ms(), 80.0, "Expected post-resume telemetry flush >= 80ms")
        cntaudio_set_output_latency_ns(50_000_000)
        cntaudio_flush_clock_telemetry()
        let afterDupFlush = ntaudio_bridge_audible_ms()
        XCTAssertGreaterThan(
            afterDupFlush,
            80.0,
            "CNTAudio last_flushed guard failed: duplicate flush re-reported stale snapshot (audible_ms=\(afterDupFlush))!"
        )
        cntaudio_set_output_latency_ns(1)

        // (3e) Ring-cursor / ring-epoch guard (cur_ring_epoch != snap_ring_epoch || sample_pos > cur_read at CNTAudio.c:302):
        // Pull block 0 on session 1 with a future mach host_time (so read_before == sample_pos == 0 <= session2 cur_read),
        // restart ONLY the Go bridge (bumping cur_ring_epoch without calling cntaudio_prepare_start_telemetry),
        // flush, and sleep past that host_time: CNTAudio MUST reject the previous-epoch snapshot so anchorElapsedNs stays 0!
        cntaudio_reset_telemetry()
        ntaudio_bridge_stop()
        XCTAssertEqual(ntaudio_bridge_start_fixture(0), 0)
        cntaudio_set_output_latency_ns(1)
        var tb = mach_timebase_info_data_t()
        mach_timebase_info(&tb)
        let future80msTicks = UInt64(80_000_000) * UInt64(max(tb.denom, 1)) / UInt64(max(tb.numer, 1))
        let futureHT = mach_absolute_time() &+ future80msTicks
        _ = bufL.withUnsafeMutableBufferPointer { lPtr in
            bufR.withUnsafeMutableBufferPointer { rPtr in
                cntaudio_pull_master_stereo_timed(lPtr.baseAddress, rPtr.baseAddress, 512, futureHT, 79_001)
            }
        }
        ntaudio_bridge_stop()
        XCTAssertEqual(ntaudio_bridge_start_fixture(0), 0)
        cntaudio_set_output_latency_ns(1)
        cntaudio_flush_clock_telemetry()
        Thread.sleep(forTimeInterval: 0.110)
        XCTAssertEqual(
            ntaudio_bridge_audible_ms(),
            0.0,
            accuracy: 0.001,
            "CNTAudio ring cursor/epoch guard failed: flushed snapshot from previous Go ring session!"
        )
    }

    func testMicrophoneCaptureLoopbackAndPause() throws {
        NTAudioSessionCoordinator.shared.resetForTesting()
        defer { NTAudioSessionCoordinator.shared.resetForTesting() }

        // 1. Finding 10b: A never-started NTAudioMicrophone's pause/stop/deinit must NEVER touch AVAudioSession:
        let engine = NTAudioEngine(mode: .stereo, preferredSampleRate: 48_000)
        try engine.startManualRendering(maximumFrameCount: 512)
        defer { engine.stop() }

        // Manually seed coordinator as if live engine acquired .playback:
        try NTAudioSessionCoordinator.shared.acquireEngine(ownerID: 9001, preferredSampleRate: 48_000)
        let historyBefore = NTAudioSessionCoordinator.shared.appliedHistoryForTesting.count
        do {
            let unusedMic = NTAudioMicrophone(preferredSampleRate: 48_000, channels: 1, bindHostCallbacks: false)
            _ = unusedMic
        }
        XCTAssertEqual(
            NTAudioSessionCoordinator.shared.appliedHistoryForTesting.count,
            historyBefore,
            "Never-started NTAudioMicrophone deinit must not reconfigure AVAudioSession!"
        )
        XCTAssertEqual(NTAudioSessionCoordinator.shared.currentProfileForTesting?.category, .playback)

        // 2. Register mocked hardware hooks BEFORE starting Go mic loopback so Go Open() starts Swift NTAudioMicrophone:
        var hwRunning = false
        var hwStarts = 0
        var hwStops = 0
        var nextHardwareRate: Double = 48_000
        var shouldFailHardwareStart = false

        let mic = NTAudioMicrophone(preferredSampleRate: 48_000, channels: 1, echoCancellation: true)
        mic.hardwareHooksForTesting = .init(
            startHardware: { _, ch, _ in
                if shouldFailHardwareStart {
                    throw NTAudioMicrophoneError.inputUnavailable
                }
                hwRunning = true
                hwStarts += 1
                return (nextHardwareRate, ch)
            },
            stopHardware: {
                hwRunning = false
                hwStops += 1
            }
        )

        XCTAssertEqual(ntaudio_bridge_start_mic_loopback(48_000, 1), 0, "Failed to start Go mic loopback bridge")
        XCTAssertTrue(mic.isRunning, "Go Open() must start registered Swift NTAudioMicrophone")
        XCTAssertTrue(hwRunning)
        XCTAssertEqual(hwStarts, 1)
        XCTAssertEqual(NTAudioSessionCoordinator.shared.currentProfileForTesting?.category, .playAndRecord)

        // Finding 10a: Starting/reconfiguring NTAudioEngine while mic is active must KEEP .playAndRecord!
        try NTAudioSessionCoordinator.shared.acquireEngine(ownerID: 9001, preferredSampleRate: 48_000)
        XCTAssertEqual(
            NTAudioSessionCoordinator.shared.currentProfileForTesting?.category,
            .playAndRecord,
            "NTAudioEngine session configuration must not clobber active microphone back to .playback!"
        )

        let inFmt = AVAudioFormat(standardFormatWithSampleRate: 48_000, channels: 1)!
        let inBuf = AVAudioPCMBuffer(pcmFormat: inFmt, frameCapacity: 512)!
        inBuf.frameLength = 512

        let outFmt = AVAudioFormat(standardFormatWithSampleRate: 48_000, channels: 2)!
        let outBuf = AVAudioPCMBuffer(pcmFormat: outFmt, frameCapacity: 512)!

        var maxOutPeak: Float = 0
        for block in 0..<24 {
            if let dst = inBuf.floatChannelData?[0] {
                for i in 0..<512 {
                    let phase = 2.0 * Double.pi * 440.0 * Double(block * 512 + i) / 48_000.0
                    dst[i] = Float(0.5 * sin(phase))
                }
            }
            let wrote = mic.writeManualBufferForTesting(inBuf)
            XCTAssertEqual(wrote, 512)
            Thread.sleep(forTimeInterval: 0.006)

            let st = try engine.renderManual(frameCount: 512, into: outBuf)
            XCTAssertEqual(st, .success)
            if let ch0 = outBuf.floatChannelData?[0] {
                for i in 0..<Int(outBuf.frameLength) {
                    let a = abs(ch0[i])
                    if a > maxOutPeak { maxOutPeak = a }
                }
            }
        }

        XCTAssertGreaterThan(ntaudio_bridge_mic_peak(), 0.45, "Expected Go input/apple peak meter > 0.45")
        XCTAssertGreaterThan(maxOutPeak, 0.15, "Expected captured 440 Hz tone to route through PipeToPCM -> Engine -> NTAudioEngine")

        // 3. Finding 1: Pausing Go input/apple MUST stop Swift NTAudioMicrophone hardware & downgrade session to .playback!
        XCTAssertEqual(ntaudio_bridge_mic_pause(1), 0)
        XCTAssertFalse(mic.isRunning, "Go Stream.Pause() must stop Swift NTAudioMicrophone!")
        XCTAssertFalse(hwRunning, "Go Stream.Pause() must stop underlying hardware capture!")
        XCTAssertEqual(hwStops, 1)
        XCTAssertEqual(NTAudioSessionCoordinator.shared.currentProfileForTesting?.category, .playback)
        XCTAssertEqual(mic.writeManualBufferForTesting(inBuf), 0, "Paused capture ring must drop incoming writes")

        // Resuming from Go restarts Swift NTAudioMicrophone and restores .playAndRecord:
        XCTAssertEqual(ntaudio_bridge_mic_pause(0), 0)
        XCTAssertTrue(mic.isRunning)
        XCTAssertTrue(hwRunning)
        XCTAssertEqual(NTAudioSessionCoordinator.shared.currentProfileForTesting?.category, .playAndRecord)

        // 4. Finding 9: Route change (e.g. AirPods HFP 24 kHz) rebuilds hardware & updates Go SampleRate;
        // route loss (input unavailable) marks mic stopped & pushes StateLost (5) to Go!
        nextHardwareRate = 24_000
        mic.simulateRouteChangeForTesting()
        XCTAssertTrue(mic.isRunning)
        XCTAssertEqual(ntaudio_bridge_mic_sample_rate(), 24_000)
        XCTAssertEqual(ntaudio_bridge_mic_state(), 2) // StateLive

        shouldFailHardwareStart = true
        mic.simulateRouteChangeForTesting()
        XCTAssertFalse(mic.isRunning, "Failed route rebuild must mark isRunning == false")
        XCTAssertEqual(ntaudio_bridge_mic_state(), 5, "Failed route rebuild must push StateLost (5) to Go")

        // Plugging mic back in recovers on next route change:
        shouldFailHardwareStart = false
        nextHardwareRate = 48_000
        mic.simulateRouteChangeForTesting()
        XCTAssertTrue(mic.isRunning)
        XCTAssertEqual(ntaudio_bridge_mic_state(), 2) // StateLive

        // 5. Finding 11: Suspension wakeup (began + wasSuspended=true) recovers immediately without staying Interrupted;
        // failed post-interruption restart pushes StateLost (5), never false StateLive!
        mic.simulateInterruptionForTesting(began: true, wasSuspended: true)
        XCTAssertTrue(mic.isRunning, "began(wasSuspended: true) must recover immediately")
        XCTAssertEqual(ntaudio_bridge_mic_state(), 2)

        mic.simulateInterruptionForTesting(began: true, wasSuspended: false)
        XCTAssertFalse(mic.isRunning)
        XCTAssertEqual(ntaudio_bridge_mic_state(), 4) // StateInterrupted

        shouldFailHardwareStart = true
        mic.simulateInterruptionForTesting(began: false, shouldResume: true)
        XCTAssertFalse(mic.isRunning)
        XCTAssertEqual(ntaudio_bridge_mic_state(), 5, "Failed post-interruption restart must push StateLost (5), not Live!")

        // Restart cleanly, then verify Go Close() (ntaudio_bridge_stop) stops Swift NTAudioMicrophone!
        shouldFailHardwareStart = false
        try mic.start()
        XCTAssertTrue(mic.isRunning)
        ntaudio_bridge_stop()
        XCTAssertFalse(mic.isRunning, "Go Stream.Close() must stop Swift NTAudioMicrophone!")
        XCTAssertFalse(hwRunning, "Go Stream.Close() must stop underlying hardware capture!")
        NTAudioSessionCoordinator.shared.releaseEngine(ownerID: 9001)
    }

    func testMicrophoneMultiInstanceIsolationPreOpenRateAndSessionRollback() throws {
        NTAudioSessionCoordinator.shared.resetForTesting()
        defer {
            ntaudio_bridge_stop()
            NTAudioSessionCoordinator.shared.resetForTesting()
        }

        // 1. Item 11: Partly failed session apply (setCategory(.playAndRecord) mutates OS category
        // right before throwing) must roll back activeMics bookkeeping AND restore .playback!
        struct SimulatedSessionApplyError: Error {}
        var simulatedOSCategory: NTAudioSessionCategoryKind = .playback
        let failPlayAndRecordApply = true
        NTAudioSessionCoordinator.shared.customApplierForTesting = { profile in
            // Mutate simulated OS category FIRST (reproducing setCategory succeeding before setActive throws):
            simulatedOSCategory = profile.category
            if failPlayAndRecordApply && profile.category == .playAndRecord {
                throw SimulatedSessionApplyError()
            }
        }

        // Case 11a: No active engine -> failed acquireMicrophone downgrades OS back to .playback and leaves 0 activeMics:
        XCTAssertThrowsError(
            try NTAudioSessionCoordinator.shared.acquireMicrophone(ownerID: 7001, preferredSampleRate: 48_000, voiceChat: false)
        )
        XCTAssertEqual(NTAudioSessionCoordinator.shared.activeMicCountForTesting, 0, "Item 11: failed acquireMicrophone leaked activeMics entry!")
        XCTAssertNil(NTAudioSessionCoordinator.shared.currentProfileForTesting)
        XCTAssertEqual(simulatedOSCategory, .playback, "Item 11: partly failed acquireMicrophone left OS in .playAndRecord with no mic!")

        // Case 11b: Active playback engine -> failed acquireMicrophone restores engine's .playback profile on OS:
        try NTAudioSessionCoordinator.shared.acquireEngine(ownerID: 8001, preferredSampleRate: 48_000)
        XCTAssertEqual(simulatedOSCategory, .playback)
        XCTAssertThrowsError(
            try NTAudioSessionCoordinator.shared.acquireMicrophone(ownerID: 7002, preferredSampleRate: 48_000, voiceChat: true)
        )
        XCTAssertEqual(NTAudioSessionCoordinator.shared.activeMicCountForTesting, 0)
        XCTAssertEqual(NTAudioSessionCoordinator.shared.currentProfileForTesting?.category, .playback)
        XCTAssertEqual(simulatedOSCategory, .playback, "Item 11: partly failed acquireMicrophone with active engine left OS in .playAndRecord!")
        NTAudioSessionCoordinator.shared.releaseEngine(ownerID: 8001)
        NTAudioSessionCoordinator.shared.resetForTesting()

        // 2. Item 8: Swift mic.start() at 44,100 Hz BEFORE Go Open() (ntaudio_bridge_start_mic_loopback(48_000, 1))
        // must preserve 44,100 Hz in Go so capture does not play +8.8% fast!
        var mic1HWRunning = false
        let mic1 = NTAudioMicrophone(preferredSampleRate: 48_000, channels: 1)
        mic1.hardwareHooksForTesting = .init(
            startHardware: { _, ch, _ in
                mic1HWRunning = true
                return (44_100, ch)
            },
            stopHardware: {
                mic1HWRunning = false
            }
        )
        try mic1.start()
        XCTAssertTrue(mic1.isRunning)
        XCTAssertEqual(mic1.sampleRate, 44_100)

        XCTAssertEqual(ntaudio_bridge_start_mic_loopback(48_000, 1), 0)
        XCTAssertEqual(
            ntaudio_bridge_mic_sample_rate(),
            44_100,
            "Item 8: Swift start() at 44.1 kHz before Go Open(48 kHz) left wrong sample rate!"
        )
        XCTAssertEqual(ntaudio_bridge_mic_state(), 2) // StateLive

        // 3. Items 6 & 7: Constructing an idle second NTAudioMicrophone while mic1 is capturing
        // must NOT hijack Go's Pause() callback slot, and pause()/stop()/deinit on idle mic2
        // must NOT silence mic1!
        do {
            let idleMic2 = NTAudioMicrophone(preferredSampleRate: 48_000, channels: 1)
            XCTAssertFalse(idleMic2.isRunning)

            // Item 7: pause() and stop() on never-started idleMic2 must keep mic1 Live and capturing:
            idleMic2.pause()
            XCTAssertTrue(mic1.isRunning, "Item 7: idleMic2.pause() stopped capturing mic1!")
            XCTAssertEqual(ntaudio_bridge_mic_state(), 2, "Item 7: idleMic2.pause() flipped Go state away from StateLive!")

            idleMic2.stop()
            XCTAssertTrue(mic1.isRunning, "Item 7: idleMic2.stop() stopped capturing mic1!")
            XCTAssertEqual(ntaudio_bridge_mic_state(), 2, "Item 7: idleMic2.stop() flipped Go state away from StateLive!")

            let fmt44 = AVAudioFormat(standardFormatWithSampleRate: 44_100, channels: 1)!
            let buf44 = AVAudioPCMBuffer(pcmFormat: fmt44, frameCapacity: 256)!
            buf44.frameLength = 256
            if let p = buf44.floatChannelData?[0] {
                for i in 0..<256 { p[i] = 0.4 }
            }
            XCTAssertEqual(mic1.writeManualBufferForTesting(buf44), 256, "Item 7: idleMic2.stop() unpublished mic1's capture ring!")

            // Item 6: Go Pause() while idleMic2 is alive must stop mic1 hardware!
            XCTAssertEqual(ntaudio_bridge_mic_pause(1), 0)
            XCTAssertFalse(mic1.isRunning, "Item 6: Go Pause() failed to stop capturing mic1 when idleMic2 existed!")
            XCTAssertFalse(mic1HWRunning, "Item 6: Go Pause() left mic1 hardware running!")

            // Go Resume() restarts mic1:
            XCTAssertEqual(ntaudio_bridge_mic_pause(0), 0)
            XCTAssertTrue(mic1.isRunning)
            XCTAssertTrue(mic1HWRunning)
        }
        // deinit of idleMic2 must also leave mic1 running and reachable by Go Pause():
        XCTAssertTrue(mic1.isRunning)
        XCTAssertEqual(ntaudio_bridge_mic_pause(1), 0)
        XCTAssertFalse(mic1.isRunning, "Go Pause() after idleMic2 deinit must still stop mic1!")
        XCTAssertFalse(mic1HWRunning)
    }

    func testMicrophoneRound3ActiveDisplacementGoParamsAndRouteLossSessionRelease() throws {
        NTAudioSessionCoordinator.shared.resetForTesting()
        defer {
            ntaudio_bridge_stop()
            NTAudioSessionCoordinator.shared.resetForTesting()
        }

        // 1. Active displacement: mic2.start() must stop active mic1 BEFORE acquiring session so
        // only mic2's profile is active and zero concurrent writers remain!
        var events: [String] = []
        let mic1 = NTAudioMicrophone(preferredSampleRate: 48_000, channels: 1, echoCancellation: true)
        mic1.hardwareHooksForTesting = .init(
            startHardware: { _, ch, _ in
                events.append("mic1-start")
                return (48_000, ch)
            },
            stopHardware: {
                events.append("mic1-stop")
            }
        )
        try mic1.start()
        XCTAssertTrue(mic1.isRunning)
        XCTAssertEqual(NTAudioSessionCoordinator.shared.activeMicCountForTesting, 1)

        let mic2 = NTAudioMicrophone(preferredSampleRate: 44_100, channels: 2, echoCancellation: false)
        mic2.hardwareHooksForTesting = .init(
            startHardware: { rate, ch, echo in
                events.append("mic2-start")
                XCTAssertEqual(NTAudioSessionCoordinator.shared.activeMicCountForTesting, 1, "mic1 must be released from coordinator before mic2 starts!")
                XCTAssertEqual(NTAudioSessionCoordinator.shared.currentProfileForTesting?.voiceChat, false, "mic1's voiceChat leaked into mic2's profile!")
                XCTAssertEqual(rate, 44_100)
                XCTAssertEqual(ch, 2)
                XCTAssertFalse(echo)
                return (44_100, 2)
            },
            stopHardware: {
                events.append("mic2-stop")
            }
        )
        try mic2.start()
        XCTAssertFalse(mic1.isRunning)
        XCTAssertTrue(mic2.isRunning)
        XCTAssertEqual(events, ["mic1-start", "mic1-stop", "mic2-start"])

        // 2. Route-loss failure (StateLost) and interruption began / ended(shouldResume: false)
        // MUST release .playAndRecord from NTAudioSessionCoordinator!
        var failMic2 = true
        mic2.hardwareHooksForTesting = .init(
            startHardware: { rate, ch, _ in
                if failMic2 {
                    throw NTAudioMicrophoneError.inputUnavailable
                }
                return (rate, ch)
            },
            stopHardware: {}
        )
        mic2.simulateRouteChangeForTesting()
        XCTAssertFalse(mic2.isRunning)
        XCTAssertEqual(NTAudioSessionCoordinator.shared.activeMicCountForTesting, 0, "Route-loss StateLost leaked .playAndRecord in coordinator!")

        failMic2 = false
        try mic2.start()
        XCTAssertEqual(NTAudioSessionCoordinator.shared.activeMicCountForTesting, 1)
        mic2.simulateInterruptionForTesting(began: true, wasSuspended: false)
        XCTAssertEqual(NTAudioSessionCoordinator.shared.activeMicCountForTesting, 0, "Interruption .began leaked .playAndRecord!")
        mic2.simulateInterruptionForTesting(began: false, shouldResume: false)
        XCTAssertFalse(mic2.isRunning)
        XCTAssertEqual(NTAudioSessionCoordinator.shared.activeMicCountForTesting, 0)

        // mic2.stop() permanently clears standby so subsequent Go Open does not resurrect stopped mic2:
        try mic2.start()
        mic2.stop()
        XCTAssertFalse(mic2.isRunning)

        // 3. Default standby NTAudioMicrophone() honors Go apple.Open(44_100, channels: 2):
        var seenRate: Double = 0
        var seenCh: AVAudioChannelCount = 0
        let standbyMic = NTAudioMicrophone() // defaults: 48_000 Hz, 1 ch
        standbyMic.hardwareHooksForTesting = .init(
            startHardware: { rate, ch, _ in
                seenRate = rate
                seenCh = ch
                return (rate, ch)
            },
            stopHardware: {}
        )
        XCTAssertEqual(ntaudio_bridge_start_mic_loopback(44_100, 2), 0)
        XCTAssertTrue(standbyMic.isRunning)
        XCTAssertEqual(seenRate, 44_100, "handleGoStartRequest ignored Go's SampleRate!")
        XCTAssertEqual(seenCh, 2, "handleGoStartRequest ignored Go's Channels!")
        ntaudio_bridge_stop()
    }
}
