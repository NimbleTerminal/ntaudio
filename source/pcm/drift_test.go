// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

package pcm

import (
	"math"
	"testing"
	"time"

	"nimbleterminal.dev/ntaudio"
)

func TestOneHourDriftCorrectionPlusMinus500PPM(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		driftPPM float64
	}{
		{name: "Plus500PPM_FastFeeder", driftPPM: +500.0},
		{name: "Minus500PPM_SlowFeeder", driftPPM: -500.0},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			// Use 16 kHz for -race speed or 48 kHz? Let's test full 48 kHz for 3600s!
			const (
				rate         = 48000
				chunkFrames  = 480 // 10 ms worker chunks (matching ntmediabox 100 Hz ticker)
				blockFrames  = 256 // 5.33 ms engine render blocks
				durationSecs = 3600
				totalBlocks  = (durationSecs * rate) / blockFrames // 675,000 blocks = 172,800,000 frames (1 hour)
				sineFreqHz   = 440.0
				sineAmp      = 0.5
			)

			src, err := New(Config{
				SampleRate:     rate,
				Channels:       2,
				EngineRate:     rate,
				JitterBuffer:   150 * time.Millisecond,
				BufferCapacity: 1500 * time.Millisecond,
			})
			if err != nil {
				t.Fatal(err)
			}

			targetFill := float64(src.TargetFillFrames()) // 7200 frames (150 ms)
			feederRate := float64(rate) * (1.0 + tc.driftPPM*1e-6)

			chunkBuf := make([]float32, chunkFrames*2)
			outL := make([]float32, blockFrames)
			outR := make([]float32, blockFrames)

			var feederSampleIdx uint64
			emitChunk := func() {
				ptsNs := (int64(feederSampleIdx) * 1_000_000_000) / rate
				for i := 0; i < chunkFrames; i++ {
					ph := 2.0 * math.Pi * sineFreqHz * float64(feederSampleIdx+uint64(i)) / rate
					s := float32(math.Sin(ph) * sineAmp)
					chunkBuf[i*2] = s
					chunkBuf[i*2+1] = -s
				}
				ok, werr := src.WriteFloat32(chunkBuf, ChunkMeta{
					Generation: 1,
					PTS:        time.Duration(ptsNs),
				})
				if werr != nil {
					t.Fatalf("unexpected feeder error at sample %d: %v", feederSampleIdx, werr)
				}
				if !ok {
					t.Fatalf("feeder ring overflowed (dropped chunk) at sample %d (buffered=%d)",
						feederSampleIdx, src.BufferedFrames())
				}
				feederSampleIdx += chunkFrames
			}

			// Pre-fill initial 150 ms jitter buffer (15 chunks = 7200 frames):
			for i := 0; i < 15; i++ {
				emitChunk()
			}

			// Feeder accumulator in source frames produced since prefill:
			feederGenerated := 0.0
			feederSent := uint64(0)

			minFill := math.MaxFloat64
			maxFill := 0.0
			var maxD1, maxD2 float64
			var prev1, prev2 float64
			haveHist := 0

			blockDt := float64(blockFrames) / float64(rate)

			for b := 0; b < totalBlocks; b++ {
				// Advance drifting feeder wall-time accumulator:
				feederGenerated += feederRate * blockDt
				for uint64(feederGenerated)-feederSent >= chunkFrames {
					emitChunk()
					feederSent += chunkFrames
				}

				engineStart := uint64(b * blockFrames)
				src.Render(engineStart, outL, outR)

				// Check sample-by-sample waveform continuity across all 172.8M frames:
				// For 0.5 * sin(2*pi*440/48000 * n):
				//   analytical max |d1| = 2*0.5*sin(pi*440.25/48000) ~= 0.02882
				//   analytical max |d2| = (2*pi*440.25/48000)^2 * 0.5 ~= 0.00166
				// Any single-sample drop, repeat, or click spikes |d2| to ~0.029!
				for i := 0; i < blockFrames; i++ {
					y := float64(outL[i])
					if haveHist >= 1 {
						d1 := math.Abs(y - prev1)
						if d1 > maxD1 {
							maxD1 = d1
						}
						if haveHist >= 2 {
							d2 := math.Abs(y - 2.0*prev1 + prev2)
							if d2 > maxD2 {
								maxD2 = d2
							}
						}
					}
					prev2 = prev1
					prev1 = y
					if haveHist < 2 {
						haveHist++
					}
				}

				// Sample buffer fill stability after initial 60s settling window:
				if b > (60*rate)/blockFrames && b%200 == 0 {
					bf := float64(src.BufferedFrames())
					if bf < minFill {
						minFill = bf
					}
					if bf > maxFill {
						maxFill = bf
					}
				}
			}

			if src.Underruns() != 0 {
				t.Fatalf("expected 0 underruns over 1 hour (%s), got %d", tc.name, src.Underruns())
			}

			// Without drift correction, +/-500 ppm over 3600s drifts by +/-86,400 frames (+/-1800 ms).
			// With PI micro-resampling, fill stays tightly around 7,200 frames (150 ms) +/- 2 chunks!
			tolFrames := float64(chunkFrames * 3) // +/- 30 ms around 150 ms target
			if minFill < targetFill-tolFrames || maxFill > targetFill+tolFrames {
				t.Fatalf("%s fill drifted outside [%0.f, %.0f]: minFill=%.0f maxFill=%.0f (target=%.0f)",
					tc.name, targetFill-tolFrames, targetFill+tolFrames, minFill, maxFill, targetFill)
			}

			// Verify steady-state drift estimate converged onto feeder's +/-500 ppm:
			gotPPM := src.DriftPPM()
			if math.Abs(gotPPM-tc.driftPPM) > 25.0 {
				t.Fatalf("%s converged DriftPPM = %.2f, want %.2f +/- 25 ppm", tc.name, gotPPM, tc.driftPPM)
			}

			// Verify zero clicks/pops/dropped samples across all 172,800,000 rendered samples:
			if maxD1 > 0.031 {
				t.Fatalf("%s waveform jump detected: max |d1| = %.6f > 0.031", tc.name, maxD1)
			}
			if maxD2 > 0.0025 {
				t.Fatalf("%s waveform discontinuity/click detected: max |d2| = %.6f > 0.0025", tc.name, maxD2)
			}
		})
	}
}

func TestTimedVideoFramesSyncWithinOneFrameAcrossDriftPauseAndSeek(t *testing.T) {
	const (
		rate        = 48000
		chunkFrames = 480
		blockFrames = 256
		fps         = 60
		frameDur    = time.Second / fps // 16.666666 ms
	)

	src, err := New(Config{
		SampleRate:     rate,
		Channels:       2,
		EngineRate:     rate,
		JitterBuffer:   150 * time.Millisecond,
		BufferCapacity: 1500 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}

	clk := ntaudio.NewVirtualClock(rate)
	// Simulate 40 ms render-ahead ring + 10.67 ms OS output latency = 2432 frames (~50.67 ms):
	const totalLatencyFrames = 1920 + 512
	clk.SetLatencyFrames(totalLatencyFrames)

	type timedVideoFrame struct {
		gen uint64
		pts time.Duration
	}
	var videoQueue []timedVideoFrame

	chunk := make([]int16, chunkFrames*2)
	outL := make([]float32, blockFrames)
	outR := make([]float32, blockFrames)

	// We stamp each audio sample's true media PTS directly into a tiny parallel map/formula
	// to verify AudibleMediaTime(clk) matches the EXACT sample leaving the speakers!
	// Even simpler: Feeder runs +500 ppm fast; video frames from the same worker carry matching PTS.
	feederRate := float64(rate) * 1.0005
	var activeGen uint64 = 1
	var mediaBaseNs int64 = 0
	var genSampleIdx uint64 = 0
	var nextVideoPTSNs int64 = 0

	emitAudioAndVideo := func(mediaHorizonNs int64) {
		for {
			ptsNs := mediaBaseNs + (int64(genSampleIdx)*1_000_000_000)/rate
			if ptsNs > mediaHorizonNs {
				break
			}
			ok, werr := src.WriteInt16(chunk, ChunkMeta{
				Generation: activeGen,
				PTS:        time.Duration(ptsNs),
			})
			if werr != nil || !ok {
				t.Fatalf("WriteInt16 failed: ok=%v err=%v", ok, werr)
			}
			genSampleIdx += chunkFrames
		}
		for nextVideoPTSNs <= mediaHorizonNs {
			videoQueue = append(videoQueue, timedVideoFrame{
				gen: activeGen,
				pts: time.Duration(nextVideoPTSNs),
			})
			if len(videoQueue) > 64 {
				videoQueue = videoQueue[len(videoQueue)-64:]
			}
			nextVideoPTSNs += int64(frameDur)
		}
	}

	// Initial 150 ms pre-roll:
	workerMediaNs := float64(150 * time.Millisecond)
	emitAudioAndVideo(int64(workerMediaNs))

	blockDt := float64(blockFrames) / float64(rate)
	var maxAVDiff time.Duration
	presentedCount := 0

	// Phase 1: Play 10 seconds with +500 ppm drift + 50.67 ms output latency:
	totalBlocksPhase1 := (10 * rate) / blockFrames
	for b := 0; b < totalBlocksPhase1; b++ {
		workerMediaNs += (feederRate / float64(rate)) * blockDt * 1e9
		emitAudioAndVideo(int64(workerMediaNs))

		f := clk.PlayedFrames()
		src.Render(f, outL, outR)
		clk.Advance(blockFrames)

		// Every ~3 blocks (~16 ms = 60 Hz display tick), present timed video frame:
		if b%3 == 0 && clk.PlayedFrames() > totalLatencyFrames+blockFrames*2 {
			audiblePTS, gen, ok := src.AudibleMediaTimeGen(clk)
			if !ok || gen != activeGen {
				t.Fatalf("expected valid AudibleMediaTimeGen at block %d, got pts=%v gen=%d ok=%v", b, audiblePTS, gen, ok)
			}
			// Select newest queued video frame with f.pts <= audiblePTS:
			bestIdx := -1
			for i, vf := range videoQueue {
				if vf.gen == gen && vf.pts <= audiblePTS {
					bestIdx = i
				}
			}
			if bestIdx < 0 {
				t.Fatalf("no matching video frame for audiblePTS=%v at block %d", audiblePTS, b)
			}
			presented := videoQueue[bestIdx]
			videoQueue = videoQueue[bestIdx:] // discard older frames
			diff := audiblePTS - presented.pts
			if diff < 0 {
				diff = -diff
			}
			if diff > maxAVDiff {
				maxAVDiff = diff
			}
			if diff >= frameDur {
				t.Fatalf("A/V sync error %v >= 1 video frame (%v) at block %d", diff, frameDur, b)
			}
			presentedCount++
		}
	}

	// Phase 2: Pause source while hardware output clock keeps advancing for 500 ms!
	src.SetPaused(true)
	for b := 0; b < (rate/2)/blockFrames; b++ {
		f := clk.PlayedFrames()
		src.Render(f, outL, outR)
		clk.Advance(blockFrames)
	}
	pausedPTS1, genP1, okP1 := src.AudibleMediaTimeGen(clk)
	for b := 0; b < (rate/2)/blockFrames; b++ {
		f := clk.PlayedFrames()
		src.Render(f, outL, outR)
		clk.Advance(blockFrames)
	}
	pausedPTS2, genP2, okP2 := src.AudibleMediaTimeGen(clk)
	if !okP1 || !okP2 || genP1 != 1 || genP2 != 1 || pausedPTS1 != pausedPTS2 {
		t.Fatalf("paused AudibleMediaTime drifted while output clock ran: %v -> %v", pausedPTS1, pausedPTS2)
	}
	src.SetPaused(false)

	// Phase 3: Seek to 45.000 s (Flush(2)):
	activeGen = 2
	src.Flush(activeGen)
	videoQueue = nil
	mediaBaseNs = int64(45 * time.Second)
	genSampleIdx = 0
	nextVideoPTSNs = mediaBaseNs
	workerMediaNs = float64(mediaBaseNs) + float64(150*time.Millisecond)

	// Immediately after Flush(2) (while pre-seek audio is still in hardware latency),
	// AudibleMediaTimeGen must return ok == false rather than stale gen=1 or premature 45s!
	if _, _, okImmediate := src.AudibleMediaTimeGen(clk); okImmediate {
		t.Fatal("expected AudibleMediaTimeGen ok=false immediately after Flush(2) before gen=2 reaches speakers")
	}

	// Feed post-seek gen=2 audio & video and advance for 3 seconds:
	emitAudioAndVideo(int64(workerMediaNs))
	postSeekSynced := 0
	for b := 0; b < (3*rate)/blockFrames; b++ {
		workerMediaNs += (feederRate / float64(rate)) * blockDt * 1e9
		emitAudioAndVideo(int64(workerMediaNs))

		f := clk.PlayedFrames()
		src.Render(f, outL, outR)
		clk.Advance(blockFrames)

		if b%3 == 0 {
			audiblePTS, gen, ok := src.AudibleMediaTimeGen(clk)
			if !ok {
				continue
			}
			if gen != 2 || audiblePTS < 45*time.Second {
				t.Fatalf("unexpected post-seek AudibleMediaTimeGen: pts=%v gen=%d", audiblePTS, gen)
			}
			bestIdx := -1
			for i, vf := range videoQueue {
				if vf.gen == 2 && vf.pts <= audiblePTS {
					bestIdx = i
				}
			}
			if bestIdx >= 0 {
				presented := videoQueue[bestIdx]
				videoQueue = videoQueue[bestIdx:]
				diff := audiblePTS - presented.pts
				if diff >= frameDur {
					t.Fatalf("post-seek A/V sync error %v >= 1 video frame (%v)", diff, frameDur)
				}
				postSeekSynced++
			}
		}
	}

	if presentedCount < 500 || postSeekSynced < 150 {
		t.Fatalf("expected dense 60fps presentation checks, got phase1=%d postSeek=%d", presentedCount, postSeekSynced)
	}
	if src.Underruns() != 0 {
		t.Fatalf("expected 0 underruns across drift+pause+seek test, got %d", src.Underruns())
	}
}
