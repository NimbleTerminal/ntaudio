// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

package input

import (
	"errors"
	"math"
	"sync"
	"sync/atomic"
	"time"

	"nimbleterminal.dev/ntaudio"
	"nimbleterminal.dev/ntaudio/source/pcm"
)

const (
	defaultPipePollInterval = 4 * time.Millisecond
	defaultPipeChunkFrames  = 256
	scopeWindowSamples      = 2048
	scopeWindowMask         = scopeWindowSamples - 1
)

// PipeOptions tunes a Pipe bridging a capture Stream into a pcm.Source.
type PipeOptions struct {
	// PollInterval sets how frequently the feeder goroutine drains src.ReadFloat32
	// (defaults to 4 ms).
	PollInterval time.Duration

	// ChunkFrames sets the per-read frame quantum (defaults to 256).
	ChunkFrames int
}

// Pipe forwards captured frames from an input.Stream into a *pcm.Source on a
// lightweight control goroutine, handling mono/stereo adaptation, 4-point
// Hermite sample-rate conversion when src.SampleRate() differs from
// dst.SampleRate(), discontinuity flushes across Pause/Resume or external
// dst.Flush calls, and lock-free waveform snapshots for UI oscilloscopes.
//
// Downstream Engine.Render and Engine.RenderStream remain 100% lock-free and
// zero-allocation via pcm.Source's SPSC ring and bounded drift micro-resampler.
type Pipe struct {
	src         Stream
	dst         *pcm.Source
	poll        time.Duration
	chunkFrames int

	stopOnce sync.Once
	stopCh   chan struct{}
	doneCh   chan struct{}

	forwardedFrames atomic.Uint64
	backpressure    atomic.Uint64

	scopeWrite atomic.Uint64
	scopeBuf   [scopeWindowSamples]atomic.Uint32 // float32 bits (mono mix)
}

// PipeToPCM starts forwarding audio from src into dst using default PipeOptions.
func PipeToPCM(src Stream, dst *pcm.Source) (*Pipe, error) {
	return PipeToPCMWithOptions(src, dst, PipeOptions{})
}

// PipeToPCMWithOptions starts forwarding audio from src into dst with custom PipeOptions.
func PipeToPCMWithOptions(src Stream, dst *pcm.Source, opts PipeOptions) (*Pipe, error) {
	if src == nil || dst == nil {
		return nil, ErrInvalidConfig
	}
	poll := opts.PollInterval
	if poll <= 0 {
		poll = defaultPipePollInterval
	}
	chunk := opts.ChunkFrames
	if chunk <= 0 {
		chunk = defaultPipeChunkFrames
	}
	if chunk > 1024 {
		chunk = 1024
	}

	p := &Pipe{
		src:         src,
		dst:         dst,
		poll:        poll,
		chunkFrames: chunk,
		stopCh:      make(chan struct{}),
		doneCh:      make(chan struct{}),
	}
	go p.loop()
	return p, nil
}

// Close stops the Pipe feeder goroutine without closing src or dst. Idempotent.
func (p *Pipe) Close() error {
	if p == nil {
		return nil
	}
	p.stopOnce.Do(func() {
		close(p.stopCh)
	})
	<-p.doneCh
	return nil
}

// FramesForwarded returns the cumulative number of destination-rate frames written to dst.
func (p *Pipe) FramesForwarded() uint64 {
	if p == nil {
		return 0
	}
	return p.forwardedFrames.Load()
}

// BackpressureDrops returns the cumulative number of frames dropped because
// dst's ring buffer was full (for example while dst was paused).
func (p *Pipe) BackpressureDrops() uint64 {
	if p == nil {
		return 0
	}
	return p.backpressure.Load()
}

// RecentSamples copies up to len(dst) of the most recently captured mono-mixed
// samples in chronological order (oldest to newest) for UI oscilloscopes.
// Lock-free and zero-allocation.
func (p *Pipe) RecentSamples(dst []float32) int {
	if p == nil || len(dst) == 0 {
		return 0
	}
	w := p.scopeWrite.Load()
	if w == 0 {
		return 0
	}
	avail := int(min(w, uint64(scopeWindowSamples)))
	n := min(len(dst), avail)
	start := w - uint64(n)
	for i := 0; i < n; i++ {
		bits := p.scopeBuf[(start+uint64(i))&scopeWindowMask].Load()
		dst[i] = math.Float32frombits(bits)
	}
	return n
}

func (p *Pipe) recordScope(interleaved []float32, frames, ch int) {
	w := p.scopeWrite.Load()
	if ch == 1 {
		for i := 0; i < frames; i++ {
			p.scopeBuf[(w+uint64(i))&scopeWindowMask].Store(math.Float32bits(interleaved[i]))
		}
	} else {
		for i := 0; i < frames; i++ {
			mono := 0.5 * (interleaved[i*ch] + interleaved[i*ch+1])
			p.scopeBuf[(w+uint64(i))&scopeWindowMask].Store(math.Float32bits(mono))
		}
	}
	p.scopeWrite.Store(w + uint64(frames))
}

// pipeResampler performs continuous 4-point Hermite interpolation when the
// capture hardware rate differs from dst.SampleRate() (e.g. 44.1 kHz, 96 kHz,
// or Bluetooth HFP 24 kHz feeding a 48 kHz pcm.Source).
type pipeResampler struct {
	srcRate int
	dstRate int
	step    float64 // srcRate / dstRate
	pos     float64 // fractional index in input stream relative to hist[1]
	primed  int
	lpAlpha float32
	lpL     float32
	lpR     float32
	histL   [4]float32
	histR   [4]float32
}

func (r *pipeResampler) reset(srcRate, dstRate int) {
	r.srcRate = srcRate
	r.dstRate = dstRate
	if dstRate > 0 {
		r.step = float64(srcRate) / float64(dstRate)
	} else {
		r.step = 1.0
	}
	if r.step > 2.0 {
		// Gentle 1-pole anti-aliasing pre-filter for >2x decimation (e.g. 96/192 kHz -> 8/16 kHz):
		fc := 0.45 / r.step
		w := 2.0 * math.Pi * fc
		r.lpAlpha = float32(w / (1.0 + w))
	} else {
		r.lpAlpha = 1.0
	}
	r.pos = 0
	r.primed = 0
	r.lpL = 0
	r.lpR = 0
	r.histL = [4]float32{}
	r.histR = [4]float32{}
}

func hermite4(t float32, y0, y1, y2, y3 float32) float32 {
	c0 := y1
	c1 := 0.5 * (y2 - y0)
	c2 := y0 - 2.5*y1 + 2.0*y2 - 0.5*y3
	c3 := 0.5*(y3-y0) + 1.5*(y1-y2)
	return clampSample(((c3*t+c2)*t+c1)*t + c0)
}

func (r *pipeResampler) process(in []float32, inFrames, ch int, dst []float32) int {
	outCap := len(dst) / ch
	outFrames := 0
	for i := 0; i < inFrames; i++ {
		var sL, sR float32
		if ch == 1 {
			sL = in[i]
			sR = sL
		} else {
			sL = in[i*ch]
			sR = in[i*ch+1]
		}
		if r.primed == 0 {
			r.lpL = sL
			r.lpR = sR
			r.histL = [4]float32{sL, sL, sL, sL}
			r.histR = [4]float32{sR, sR, sR, sR}
			r.primed = 1
			r.pos = 0
		} else {
			if r.lpAlpha < 1.0 {
				r.lpL += r.lpAlpha * (sL - r.lpL)
				r.lpR += r.lpAlpha * (sR - r.lpR)
				sL = r.lpL
				sR = r.lpR
			}
			r.histL[0], r.histL[1], r.histL[2], r.histL[3] = r.histL[1], r.histL[2], r.histL[3], sL
			r.histR[0], r.histR[1], r.histR[2], r.histR[3] = r.histR[1], r.histR[2], r.histR[3], sR
			if r.primed < 4 {
				r.primed++
			}
		}
		if r.primed < 3 {
			continue
		}
		for r.pos < 1.0 && outFrames < outCap {
			t := float32(r.pos)
			oL := hermite4(t, r.histL[0], r.histL[1], r.histL[2], r.histL[3])
			if ch == 1 {
				dst[outFrames] = oL
			} else {
				oR := hermite4(t, r.histR[0], r.histR[1], r.histR[2], r.histR[3])
				base := outFrames * ch
				dst[base] = oL
				dst[base+1] = oR
				for c := 2; c < ch; c++ {
					dst[base+c] = 0
				}
			}
			outFrames++
			r.pos += r.step
		}
		r.pos -= 1.0
	}
	return outFrames
}

func (p *Pipe) loop() {
	defer close(p.doneCh)

	dstCh := p.dst.Channels()
	if dstCh < 1 {
		dstCh = 1
	}
	dstRate := p.dst.SampleRate()
	if dstRate <= 0 {
		dstRate = DefaultSampleRate
	}
	maxCh := max(dstCh, MaxChannels)
	readBuf := make([]float32, p.chunkFrames*MaxChannels)
	convBuf := make([]float32, p.chunkFrames*maxCh)
	resampBuf := make([]float32, 4096*maxCh)

	var resamp pipeResampler
	resamp.reset(dstRate, dstRate)

	ticker := time.NewTicker(p.poll)
	defer ticker.Stop()

	gen := p.dst.ActiveGeneration() + 1
	var segFrames uint64
	needDiscontinuity := true
	wasInactive := false

	for {
		select {
		case <-p.stopCh:
			return
		case <-ticker.C:
			st := p.src.State()
			if st == StateClosed || p.dst.Closed() {
				return
			}
			// Re-synchronize if external caller invoked dst.Flush(higherGen):
			if activeGen := p.dst.ActiveGeneration(); activeGen > gen {
				gen = activeGen
				segFrames = 0
				needDiscontinuity = true
				resamp.reset(resamp.srcRate, dstRate)
			}

			if st != StateLive {
				if !wasInactive {
					wasInactive = true
					gen = max(gen+1, p.dst.ActiveGeneration()+1)
					p.dst.Flush(gen)
					segFrames = 0
					needDiscontinuity = true
					resamp.reset(resamp.srcRate, dstRate)
				}
				continue
			}
			if wasInactive {
				wasInactive = false
			}

			srcCh := p.src.Channels()
			if srcCh < 1 {
				srcCh = 1
			} else if srcCh > MaxChannels {
				srcCh = MaxChannels
			}
			srcRate := p.src.SampleRate()
			if srcRate <= 0 {
				srcRate = dstRate
			}
			if srcRate != resamp.srcRate {
				resamp.reset(srcRate, dstRate)
				segFrames = 0
				needDiscontinuity = true
			}

			// Drain up to 8 chunks per tick to catch up smoothly after scheduler jitter:
			for iter := 0; iter < 8; iter++ {
				reqSlice := readBuf[:p.chunkFrames*srcCh]
				n, err := p.src.ReadFloat32(reqSlice)
				if errors.Is(err, ErrStreamClosed) {
					return
				}
				if n <= 0 {
					break
				}
				raw := readBuf[:n*srcCh]
				p.recordScope(raw, n, srcCh)

				var chAdapted []float32
				switch {
				case srcCh == dstCh:
					chAdapted = raw
				case srcCh == 1 && dstCh == 2:
					chAdapted = convBuf[:n*2]
					for i := 0; i < n; i++ {
						v := raw[i]
						chAdapted[i*2] = v
						chAdapted[i*2+1] = v
					}
				case srcCh == 2 && dstCh == 1:
					chAdapted = convBuf[:n]
					for i := 0; i < n; i++ {
						chAdapted[i] = 0.5 * (raw[i*2] + raw[i*2+1])
					}
				default:
					chAdapted = convBuf[:n*dstCh]
					for i := 0; i < n; i++ {
						base := i * dstCh
						if srcCh == 1 {
							v := raw[i]
							chAdapted[base] = v
							if dstCh > 1 {
								chAdapted[base+1] = v
							}
							for c := 2; c < dstCh; c++ {
								chAdapted[base+c] = 0
							}
						} else {
							for c := 0; c < dstCh; c++ {
								if c < srcCh {
									chAdapted[base+c] = raw[i*srcCh+c]
								} else {
									chAdapted[base+c] = 0
								}
							}
						}
					}
				}

				writeChunkToDst := func(samples []float32, frames int) (acceptedAll bool, fatalErr error) {
					const maxWriteFrames = 2048
					for off := 0; off < frames; off += maxWriteFrames {
						cnt := min(maxWriteFrames, frames-off)
						sub := samples[off*dstCh : (off+cnt)*dstCh]
						pts := ntaudio.FramesToDuration(segFrames, dstRate)
						accepted, werr := p.dst.WriteFloat32(sub, pcm.ChunkMeta{
							Generation:    gen,
							PTS:           pts,
							Discontinuity: needDiscontinuity,
						})
						if werr != nil {
							return false, werr
						}
						if accepted {
							segFrames += uint64(cnt)
							needDiscontinuity = false
							p.forwardedFrames.Add(uint64(cnt))
						} else {
							segFrames = 0
							needDiscontinuity = true
							p.backpressure.Add(uint64(frames - off))
							return false, nil
						}
					}
					return true, nil
				}

				if srcRate == dstRate {
					ok, werr := writeChunkToDst(chAdapted, n)
					if werr != nil {
						return
					}
					if !ok {
						break
					}
					continue
				}

				// Sub-slice input frames so resamp.process never approaches resampBuf's
				// 4096-frame capacity even at extreme upsampling ratios (e.g. 8 kHz -> 384 kHz = 48x):
				ratio := float64(dstRate) / float64(srcRate)
				maxInStep := n
				if ratio > 1.0 {
					maxInStep = max(1, int(2048.0/ratio))
				}
				wroteAll := true
				for inOff := 0; inOff < n; inOff += maxInStep {
					inCnt := min(maxInStep, n-inOff)
					inSub := chAdapted[inOff*dstCh : (inOff+inCnt)*dstCh]
					outFrames := resamp.process(inSub, inCnt, dstCh, resampBuf)
					if outFrames == 0 {
						continue
					}
					ok, werr := writeChunkToDst(resampBuf[:outFrames*dstCh], outFrames)
					if werr != nil {
						return
					}
					if !ok {
						if remIn := n - (inOff + inCnt); remIn > 0 {
							p.backpressure.Add(uint64(math.Round(float64(remIn) * ratio)))
						}
						wroteAll = false
						break
					}
				}
				if !wroteAll {
					break
				}
			}
		}
	}
}
