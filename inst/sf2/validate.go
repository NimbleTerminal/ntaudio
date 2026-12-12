// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

package sf2

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"math"

	"github.com/sinshu/go-meltysynth/meltysynth"
)

// PresetInfo describes an available bank/patch preset inside a loaded SoundFont.
type PresetInfo struct {
	Name  string
	Bank  int
	Patch int
}

// SoundFont is an immutable, bounds-checked SoundFont 2 bank ready to instantiate
// one or more Synth instances without re-parsing sample data.
type SoundFont struct {
	raw             *meltysynth.SoundFont
	presets         []PresetInfo
	disabledRegions int
}

// Option customizes SoundFont parsing.
type Option func(*parseConfig)

type parseConfig struct {
	limits Limits
}

// WithLimits overrides the default SF2 resource limits.
func WithLimits(l Limits) Option {
	return func(c *parseConfig) { c.limits = l.withDefaults() }
}

// ReadSoundFont reads and validates an SF2 from r under configured limits.
func ReadSoundFont(r io.Reader, opts ...Option) (*SoundFont, error) {
	cfg := parseConfig{limits: DefaultLimits()}
	for _, opt := range opts {
		opt(&cfg)
	}
	lim := cfg.limits.withDefaults()
	lr := io.LimitReader(r, int64(lim.MaxFileBytes)+1)
	data, err := io.ReadAll(lr)
	if err != nil {
		return nil, err
	}
	if len(data) > lim.MaxFileBytes {
		return nil, ErrFileTooLarge
	}
	return ParseSoundFont(data, opts...)
}

// ReadSoundFontAt reads and validates size bytes from an io.ReaderAt under configured limits.
func ReadSoundFontAt(r io.ReaderAt, size int64, opts ...Option) (*SoundFont, error) {
	cfg := parseConfig{limits: DefaultLimits()}
	for _, opt := range opts {
		opt(&cfg)
	}
	lim := cfg.limits.withDefaults()
	if size < 0 {
		return nil, ErrMalformedSF2
	}
	if size > int64(lim.MaxFileBytes) {
		return nil, ErrFileTooLarge
	}
	buf := make([]byte, int(size))
	n, err := r.ReadAt(buf, 0)
	if n < len(buf) {
		if err == nil || err == io.EOF {
			return nil, io.ErrUnexpectedEOF
		}
		return nil, err
	}
	return ParseSoundFont(buf, opts...)
}

// ParseSoundFont pre-validates RIFF chunk sizes, parses the SF2 bank, and
// verifies every region's sample and loop bounds so synthesis can never read
// out of bounds on untrusted SoundFont files.
func ParseSoundFont(data []byte, opts ...Option) (parsedSF *SoundFont, retErr error) {
	cfg := parseConfig{limits: DefaultLimits()}
	for _, opt := range opts {
		opt(&cfg)
	}
	lim := cfg.limits.withDefaults()

	if len(data) > lim.MaxFileBytes {
		return nil, ErrFileTooLarge
	}
	if err := prevalidateRIFF(data, lim); err != nil {
		return nil, err
	}

	defer func() {
		if r := recover(); r != nil {
			parsedSF = nil
			retErr = fmt.Errorf("%w: parser panic recovered", ErrMalformedSF2)
		}
	}()

	msf, err := meltysynth.NewSoundFont(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrMalformedSF2, err)
	}
	disabled, err := sanitizeAndValidateRegions(msf, lim)
	if err != nil {
		return nil, err
	}

	presets := make([]PresetInfo, 0, len(msf.Presets))
	for _, p := range msf.Presets {
		presets = append(presets, PresetInfo{
			Name:  p.Name,
			Bank:  int(p.BankNumber),
			Patch: int(p.PatchNumber),
		})
	}
	return &SoundFont{
		raw:             msf,
		presets:         presets,
		disabledRegions: disabled,
	}, nil
}

// DisabledRegions returns the number of malformed instrument regions stripped
// during ParseSoundFont so the rest of the bank remains playable.
func (sf *SoundFont) DisabledRegions() int {
	if sf == nil {
		return 0
	}
	return sf.disabledRegions
}

// Name returns the SoundFont's embedded bank name.
func (sf *SoundFont) Name() string {
	if sf == nil || sf.raw == nil || sf.raw.Info == nil {
		return ""
	}
	return sf.raw.Info.BankName
}

// PresetCount returns the number of presets in the SoundFont.
func (sf *SoundFont) PresetCount() int {
	if sf == nil {
		return 0
	}
	return len(sf.presets)
}

// Presets returns metadata for all presets in the SoundFont.
func (sf *SoundFont) Presets() []PresetInfo {
	if sf == nil {
		return nil
	}
	out := make([]PresetInfo, len(sf.presets))
	copy(out, sf.presets)
	return out
}

// WaveSamples returns the total number of 16-bit PCM sample frames in the bank pool.
func (sf *SoundFont) WaveSamples() int {
	if sf == nil || sf.raw == nil {
		return 0
	}
	return len(sf.raw.WaveData)
}

func prevalidateRIFF(data []byte, lim Limits) error {
	if len(data) < 12 {
		return ErrMalformedSF2
	}
	if string(data[0:4]) != "RIFF" || string(data[8:12]) != "sfbk" {
		return ErrMalformedSF2
	}
	riffSize := binary.LittleEndian.Uint32(data[4:8])
	if uint64(8)+uint64(riffSize) > uint64(len(data)) || riffSize < 4 {
		return ErrMalformedSF2
	}

	end := int(8 + riffSize)
	off := 12
	var sawINFO, sawSdta, sawPdta bool

	for off < end {
		if end-off < 8 {
			return ErrMalformedSF2
		}
		chunkID := string(data[off : off+4])
		chunkSize := binary.LittleEndian.Uint32(data[off+4 : off+8])
		padded := uint64(chunkSize) + (uint64(chunkSize) & 1)
		if uint64(off)+8+uint64(chunkSize) > uint64(end) {
			return ErrMalformedSF2
		}
		if chunkID == "LIST" {
			if chunkSize < 4 {
				return ErrMalformedSF2
			}
			listType := string(data[off+8 : off+12])
			subStart := off + 12
			subEnd := off + 8 + int(chunkSize)
			switch listType {
			case "INFO":
				sawINFO = true
				if err := walkSubchunks(data, subStart, subEnd, nil); err != nil {
					return err
				}
			case "sdta":
				sawSdta = true
				if err := walkSubchunks(data, subStart, subEnd, func(id string, sz uint32) error {
					if id == "smpl" || id == "sm24" {
						if int(sz) > lim.MaxSampleBytes {
							return ErrSamplesTooLarge
						}
						if id == "smpl" && (sz%2 != 0 || sz < 4) {
							return ErrMalformedSF2
						}
					}
					return nil
				}); err != nil {
					return err
				}
			case "pdta":
				sawPdta = true
				if err := validatePdta(data, subStart, subEnd, lim); err != nil {
					return err
				}
			default:
				if err := walkSubchunks(data, subStart, subEnd, nil); err != nil {
					return err
				}
			}
		}
		next := uint64(off) + 8 + padded
		if next > uint64(end) {
			off = end
		} else {
			off = int(next)
		}
	}

	if !sawINFO || !sawSdta || !sawPdta {
		return ErrMalformedSF2
	}
	return nil
}

func walkSubchunks(data []byte, start, end int, fn func(id string, sz uint32) error) error {
	off := start
	for off < end {
		if end-off < 8 {
			return ErrMalformedSF2
		}
		id := string(data[off : off+4])
		sz := binary.LittleEndian.Uint32(data[off+4 : off+8])
		if uint64(off)+8+uint64(sz) > uint64(end) {
			return ErrMalformedSF2
		}
		if fn != nil {
			if err := fn(id, sz); err != nil {
				return err
			}
		}
		padded := uint64(sz) + (uint64(sz) & 1)
		next := uint64(off) + 8 + padded
		if next > uint64(end) {
			off = end
		} else {
			off = int(next)
		}
	}
	return nil
}

func validatePdta(data []byte, start, end int, lim Limits) error {
	var seenMask uint32
	err := walkSubchunks(data, start, end, func(id string, sz uint32) error {
		switch id {
		case "phdr":
			if sz < 2*38 || sz%38 != 0 {
				return ErrMalformedSF2
			}
			if int(sz/38)-1 > lim.MaxPresets {
				return ErrTooManyPresets
			}
			seenMask |= 1 << 0
		case "pbag":
			if sz < 4 || sz%4 != 0 {
				return ErrMalformedSF2
			}
			if int(sz/4) > lim.MaxZones+1 {
				return ErrTooManyZones
			}
			seenMask |= 1 << 1
		case "pmod":
			if sz%10 != 0 {
				return ErrMalformedSF2
			}
			seenMask |= 1 << 2
		case "pgen":
			if sz < 4 || sz%4 != 0 {
				return ErrMalformedSF2
			}
			seenMask |= 1 << 3
		case "inst":
			if sz < 2*22 || sz%22 != 0 {
				return ErrMalformedSF2
			}
			if int(sz/22)-1 > lim.MaxInstruments {
				return ErrTooManyInstruments
			}
			seenMask |= 1 << 4
		case "ibag":
			if sz < 4 || sz%4 != 0 {
				return ErrMalformedSF2
			}
			if int(sz/4) > lim.MaxZones+1 {
				return ErrTooManyZones
			}
			seenMask |= 1 << 5
		case "imod":
			if sz%10 != 0 {
				return ErrMalformedSF2
			}
			seenMask |= 1 << 6
		case "igen":
			if sz < 4 || sz%4 != 0 {
				return ErrMalformedSF2
			}
			seenMask |= 1 << 7
		case "shdr":
			if sz < 2*46 || sz%46 != 0 {
				return ErrMalformedSF2
			}
			if int(sz/46)-1 > lim.MaxSampleHeaders {
				return ErrTooManySamples
			}
			seenMask |= 1 << 8
		}
		return nil
	})
	if err != nil {
		return err
	}
	if seenMask != (1<<9)-1 {
		return ErrMalformedSF2
	}
	return nil
}

const (
	// minUnrolledLoopSamples is the target loop length when tiling short mode=1
	// (continuous) single-cycle waveforms in GM banks (such as 5..64 sample loops).
	minUnrolledLoopSamples = 1024
	maxUnrollAttackSamples = 65536
	minTotalUnrollSamples  = 65536   // 128 KiB floor for tiny legitimate test banks
	maxTotalUnrollSamples  = 4 << 20 // 8 MiB ceiling across an entire SoundFont
)

type unrollKey struct {
	start     int32
	startLoop int32
	endLoop   int32
}

type unrolledSpan struct {
	start     int32
	startLoop int32
	endLoop   int32
	end       int32
}

func sanitizeAndValidateRegions(msf *meltysynth.SoundFont, lim Limits) (int, error) {
	if msf == nil || len(msf.WaveData) < 2 || len(msf.Presets) == 0 {
		return 0, ErrMalformedSF2
	}
	if len(msf.WaveData)*2 > lim.MaxSampleBytes {
		return 0, ErrSamplesTooLarge
	}
	if len(msf.Presets) > lim.MaxPresets {
		return 0, ErrTooManyPresets
	}
	if len(msf.Instruments) > lim.MaxInstruments {
		return 0, ErrTooManyInstruments
	}
	if len(msf.SampleHeaders) > lim.MaxSampleHeaders {
		return 0, ErrTooManySamples
	}

	// Append one trailing zero guard sample so regions whose SampleEnd equals the
	// original WaveData length have a valid linear-interpolation neighbor data[index+1].
	if (len(msf.WaveData)+1)*2 <= lim.MaxSampleBytes {
		msf.WaveData = append(msf.WaveData, 0)
	}

	totalZones := 0
	for _, p := range msf.Presets {
		totalZones += len(p.Regions)
		if totalZones > lim.MaxZones {
			return 0, ErrTooManyZones
		}
		for _, pr := range p.Regions {
			if pr.Instrument == nil {
				return 0, ErrMalformedSF2
			}
		}
	}

	origWaveLen := len(msf.WaveData)
	maxUnrollTotal := origWaveLen * 4
	if maxUnrollTotal < minTotalUnrollSamples {
		maxUnrollTotal = minTotalUnrollSamples
	}
	if maxUnrollTotal > maxTotalUnrollSamples {
		maxUnrollTotal = maxTotalUnrollSamples
	}
	unrolledAdded := 0

	unrollCache := make(map[unrollKey]unrolledSpan)
	disabled := 0
	validRegions := 0

	for _, inst := range msf.Instruments {
		totalZones += len(inst.Regions)
		if totalZones > lim.MaxZones {
			return 0, ErrTooManyZones
		}
		kept := inst.Regions[:0]
		for _, reg := range inst.Regions {
			waveLen := int32(len(msf.WaveData))
			if !hasValidRegionIndices(reg, waveLen) {
				disabled++
				continue
			}
			// Tile short continuous loops (e.g., 5..64 sample single-cycle GM waves)
			// to >= 1024 samples so high notes + pitch bend never single-step past endLoop.
			if reg.GetSampleModes() == 1 {
				start := reg.GetSampleStart()
				sl := reg.GetSampleStartLoop()
				el := reg.GetSampleEndLoop()
				loopLen := el - sl
				attackLen := sl - start
				if loopLen > 0 && loopLen < minUnrolledLoopSamples && attackLen >= 0 && attackLen <= maxUnrollAttackSamples {
					key := unrollKey{start: start, startLoop: sl, endLoop: el}
					span, ok := unrollCache[key]
					if !ok {
						repeats := (minUnrolledLoopSamples + loopLen - 1) / loopLen
						if repeats < 2 {
							repeats = 2
						}
						unrolledLoopLen := repeats * loopLen
						addSamples := int(attackLen + unrolledLoopLen + 2)
						if unrolledAdded+addSamples <= maxUnrollTotal && (len(msf.WaveData)+addSamples)*2 <= lim.MaxSampleBytes {
							base := int32(len(msf.WaveData))
							msf.WaveData = append(msf.WaveData, msf.WaveData[start:sl]...)
							for r := int32(0); r < repeats; r++ {
								msf.WaveData = append(msf.WaveData, msf.WaveData[sl:el]...)
							}
							// Seamless guard sample at seam + trailing zero:
							msf.WaveData = append(msf.WaveData, msf.WaveData[sl], 0)
							span = unrolledSpan{
								start:     base,
								startLoop: base + attackLen,
								endLoop:   base + attackLen + unrolledLoopLen,
								end:       base + attackLen + unrolledLoopLen + 1,
							}
							unrollCache[key] = span
							unrolledAdded += addSamples
							ok = true
						}
					}
					if ok {
						cp := *reg.Sample
						cp.Start = span.start - reg.GetStartAddressOffset()
						cp.StartLoop = span.startLoop - reg.GetStartLoopAddressOffset()
						cp.EndLoop = span.endLoop - reg.GetEndLoopAddressOffset()
						cp.End = span.end - reg.GetEndAddressOffset()
						reg.Sample = &cp
					}
				}
			}
			kept = append(kept, reg)
			validRegions++
		}
		inst.Regions = kept
	}

	if validRegions == 0 {
		return disabled, ErrSampleOutOfRange
	}
	return disabled, nil
}

func hasValidRegionIndices(reg *meltysynth.InstrumentRegion, waveLen int32) bool {
	if reg == nil || reg.Sample == nil {
		return false
	}
	sr := reg.Sample.SampleRate
	if sr <= 0 || sr > 384000 {
		return false
	}
	start := reg.GetSampleStart()
	end := reg.GetSampleEnd()
	if start < 0 || start >= end || end >= waveLen {
		return false
	}
	if reg.GetSampleModes() != 0 {
		startLoop := reg.GetSampleStartLoop()
		endLoop := reg.GetSampleEndLoop()
		if startLoop < start || startLoop >= endLoop || endLoop >= waveLen {
			return false
		}
	}
	return true
}

// pairSafeForSynthRate checks whether (pr, ir) is guaranteed neither to
// overflow meltysynth's int32 oscillator index in fillBlock_NoLoop nor to
// overshoot ir's loop in a single oscillator step at synthSampleRate Hz.
func pairSafeForSynthRate(pr *meltysynth.PresetRegion, ir *meltysynth.InstrumentRegion, synthSampleRate int) bool {
	if ir == nil || ir.Sample == nil {
		return false
	}

	keyLo := maxInt32(0, ir.GetKeyRangeStart())
	keyHi := minInt32(127, ir.GetKeyRangeEnd())
	velLo := maxInt32(0, ir.GetVelocityRangeStart())
	velHi := minInt32(127, ir.GetVelocityRangeEnd())

	var prCoarse, prFine, prScale, prVibPitch, prModLfoPitch, prModEnvPitch int32
	if pr != nil {
		keyLo = maxInt32(keyLo, pr.GetKeyRangeStart())
		keyHi = minInt32(keyHi, pr.GetKeyRangeEnd())
		velLo = maxInt32(velLo, pr.GetVelocityRangeStart())
		velHi = minInt32(velHi, pr.GetVelocityRangeEnd())
		if keyLo > keyHi || velLo > velHi {
			return true
		}
		prCoarse = pr.GetCoarseTune()
		prFine = pr.GetFineTune()
		prScale = pr.GetScaleTuning()
		prVibPitch = pr.GetVibratoLfoToPitch()
		prModLfoPitch = pr.GetModulationLfoToPitch()
		prModEnvPitch = pr.GetModulationEnvelopeToPitch()
	} else if keyLo > keyHi || velLo > velHi {
		return true
	}

	coarseTune := float64(prCoarse + ir.GetCoarseTune())
	fineTune := float64(prFine + ir.GetFineTune())
	tune := coarseTune + 0.01*fineTune
	scale := 0.01 * float64(prScale+ir.GetScaleTuning())

	vibShift := 0.5 + 0.01*math.Abs(float64(prVibPitch+ir.GetVibratoLfoToPitch()))
	modLfoShift := 0.01 * math.Abs(float64(prModLfoPitch+ir.GetModulationLfoToPitch()))
	modEnvSemis := 0.01 * float64(prModEnvPitch+ir.GetModulationEnvelopeToPitch())
	modEnvHi := math.Max(0, modEnvSemis)
	modEnvLo := math.Min(0, modEnvSemis)

	const maxChanShift = 38.5
	pMax := float64(keyHi) + vibShift + modLfoShift + modEnvHi + maxChanShift
	pMin := float64(keyLo) - vibShift - modLfoShift + modEnvLo - maxChanShift

	rootKey := float64(ir.GetRootKey())
	maxPitchSemis := math.Max(scale*(pMax-rootKey)+tune, scale*(pMin-rootKey)+tune)
	if maxPitchSemis > 144.0 {
		return false
	}

	maxRatio := (float64(ir.Sample.SampleRate) / float64(synthSampleRate)) * math.Pow(2.0, maxPitchSemis/12.0)
	if math.IsNaN(maxRatio) || math.IsInf(maxRatio, 0) || maxRatio < 0 {
		return false
	}
	// Guard int32(o.position_fp >> fracBits) in fillBlock_NoLoop (used by both
	// non-looping regions and mode-3 loopUntilNoteOff after release):
	if float64(ir.GetSampleEnd())+maxRatio+2.0 >= float64(math.MaxInt32) {
		return false
	}
	if ir.GetSampleModes() != 0 {
		loopLen := ir.GetSampleEndLoop() - ir.GetSampleStartLoop()
		if loopLen < 2 || maxRatio >= float64(loopLen-1) {
			return false
		}
	}
	return true
}

func maxInt32(a, b int32) int32 {
	if a > b {
		return a
	}
	return b
}

func minInt32(a, b int32) int32 {
	if a < b {
		return a
	}
	return b
}
