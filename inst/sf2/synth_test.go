// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

package sf2

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"os"
	"strings"
	"testing"
	"time"

	"nimbleterminal.dev/ntaudio"
	"nimbleterminal.dev/ntaudio/inst"
	"nimbleterminal.dev/ntaudio/internal/ring"
	"nimbleterminal.dev/ntaudio/internal/testutil"
	"nimbleterminal.dev/ntaudio/midi"
)

func TestSoundFontParseZeroAllocAndPedals(t *testing.T) {
	raw := testutil.MinimalPianoSF2()
	sf, err := ParseSoundFont(raw)
	if err != nil {
		t.Fatalf("ParseSoundFont: %v", err)
	}
	if sf.PresetCount() != 1 || sf.Name() != "MiniTestPiano" {
		t.Fatalf("unexpected metadata: name=%q presets=%d", sf.Name(), sf.PresetCount())
	}

	sy, err := NewSynth(sf, DefaultSynthConfig())
	if err != nil {
		t.Fatalf("NewSynth: %v", err)
	}

	left := make([]float32, 256)
	right := make([]float32, 256)
	evRing := ring.New[ntaudio.Event](256)
	slot := inst.NewAtomicSlot(sy)

	// Verify 0 allocations on full render path (NoteOn, CC64, CC66, CC67, PitchBend, RenderBlockFromRing).
	key := uint8(60)
	allocs := testing.AllocsPerRun(500, func() {
		evRing.TryPush(ntaudio.CCEvent(0, 0, 0, ntaudio.CCSustainPedal, 127))
		evRing.TryPush(ntaudio.CCEvent(0, 0, 0, ntaudio.CCSostenuto, 127))
		evRing.TryPush(ntaudio.CCEvent(0, 0, 0, ntaudio.CCSoftPedal, 127))
		evRing.TryPush(ntaudio.NoteOnEvent(10, 0, 0, key, 100))
		evRing.TryPush(ntaudio.PitchBendEvent(70, 0, 0, 9000))
		evRing.TryPush(ntaudio.NoteOffEvent(140, 0, 0, key, 0))
		evRing.TryPush(ntaudio.CCEvent(200, 0, 0, ntaudio.CCSostenuto, 0))
		evRing.TryPush(ntaudio.CCEvent(210, 0, 0, ntaudio.CCSustainPedal, 0))
		evRing.TryPush(ntaudio.CCEvent(220, 0, 0, ntaudio.CCSoftPedal, 0))
		slot.RenderBlockFromRing(0, evRing, left, right)
		key++
		if key > 76 {
			key = 48
		}
	})
	if allocs != 0 {
		t.Fatalf("RenderBlockFromRing + Synth allocs = %v, want 0", allocs)
	}

	// Verify CC64 sustain holds energy past NoteOff compared to dry NoteOff.
	rmsSustained := renderTailRMS(t, sf, true, false)
	rmsDry := renderTailRMS(t, sf, false, false)
	if rmsSustained <= rmsDry*1.5 {
		t.Fatalf("expected CC64 sustain RMS (%.5f) >> dry RMS (%.5f)", rmsSustained, rmsDry)
	}

	// Verify CC66 sostenuto holds a key depressed BEFORE CC66>=64 even after key release.
	rmsSostenuto := renderTailRMS(t, sf, false, true)
	if rmsSostenuto <= rmsDry*1.5 {
		t.Fatalf("expected CC66 sostenuto RMS (%.5f) >> dry RMS (%.5f)", rmsSostenuto, rmsDry)
	}

	// Verify CC67 soft pedal reduces attack RMS compared to normal velocity.
	rmsNormalVel := renderAttackRMS(t, sf, false)
	rmsSoftPedal := renderAttackRMS(t, sf, true)
	if rmsSoftPedal >= rmsNormalVel*0.95 || rmsSoftPedal <= 0 {
		t.Fatalf("expected CC67 soft pedal RMS (%.5f) < normal RMS (%.5f)", rmsSoftPedal, rmsNormalVel)
	}
}

func TestSubBlockEventTimingWithinOneSynthBlock(t *testing.T) {
	sf, err := ParseSoundFont(testutil.MinimalPianoSF2())
	if err != nil {
		t.Fatal(err)
	}
	cfg := DefaultSynthConfig()
	cfg.EnableReverbAndChorus = false
	sy, err := NewSynth(sf, cfg)
	if err != nil {
		t.Fatal(err)
	}

	// Schedule NoteOn at frame 200 inside a 512-frame outer block [0, 512).
	// Quantized to 64-frame sub-blocks, sub-blocks [0,64), [64,128), [128,192)
	// MUST be completely silent, and [192,256) MUST contain the note onset (|192 - 200| = 8 < 64)!
	evRing := ring.New[ntaudio.Event](16)
	evRing.TryPush(ntaudio.NoteOnEvent(200, 0, 0, 60, 110))

	left := make([]float32, 512)
	right := make([]float32, 512)
	inst.RenderBlockFromRing(sy, 0, evRing, left, right)

	firstNonZero := -1
	for i := range left {
		if left[i] != 0 || right[i] != 0 {
			firstNonZero = i
			break
		}
	}
	if firstNonZero < 192 || firstNonZero >= 256 {
		t.Fatalf("first non-zero sample at frame %d, want within sub-block [192, 256) for event@200", firstNonZero)
	}
}

func TestHostileSF2BoundsRejected(t *testing.T) {
	valid := testutil.MinimalPianoSF2()

	if _, err := ParseSoundFont(valid, WithLimits(Limits{MaxFileBytes: 64})); !errors.Is(err, ErrFileTooLarge) {
		t.Fatalf("expected ErrFileTooLarge, got %v", err)
	}
	if _, err := ParseSoundFont(valid, WithLimits(Limits{MaxSampleBytes: 128})); !errors.Is(err, ErrSamplesTooLarge) {
		t.Fatalf("expected ErrSamplesTooLarge, got %v", err)
	}

	// Corrupt shdr sampleEnd to equal totalSamples (out of bounds for linear interpolation data[index+1]).
	badEnd := make([]byte, len(valid))
	copy(badEnd, valid)
	// Locate "MiniPianoWave" in shdr and set end = 999999
	for i := 0; i+46 <= len(badEnd); i++ {
		if string(badEnd[i:i+13]) == "MiniPianoWave" {
			binary.LittleEndian.PutUint32(badEnd[i+24:i+28], 999999)
			break
		}
	}
	if _, err := ParseSoundFont(badEnd); !errors.Is(err, ErrSampleOutOfRange) {
		t.Fatalf("expected ErrSampleOutOfRange on out-of-bounds shdr.End, got %v", err)
	}

	// Nit 2 regression: exceeding MaxInstruments must report ErrTooManyInstruments (not ErrTooManyPresets).
	if _, err := ParseSoundFont(buildMultiBankSF2(), WithLimits(Limits{MaxInstruments: 1})); !errors.Is(err, ErrTooManyInstruments) {
		t.Fatalf("expected ErrTooManyInstruments, got %v", err)
	}
}

func TestCraftedPitchGeneratorsAndShortSingleCycleLoops(t *testing.T) {
	// Finding 3 regression (part A): GM single-cycle loops as short as 5 or 32 samples
	// mapped across keys 0..127 MUST load with 0 disabled regions and render non-silently!
	for _, loopSamples := range []uint32{5, 32} {
		gmSingleCycle := buildCustomLoopSF2(loopSamples, 0, 0, 0, 0)
		sfGM, err := ParseSoundFont(gmSingleCycle)
		if err != nil {
			t.Fatalf("expected %d-sample single-cycle GM loop to parse, got %v", loopSamples, err)
		}
		syGM, err := NewSynth(sfGM, DefaultSynthConfig())
		if err != nil {
			t.Fatalf("NewSynth(%d-sample loop): %v", loopSamples, err)
		}
		if syGM.DisabledRegions() != 0 {
			t.Fatalf("%d-sample loop: DisabledRegions = %d, want 0", loopSamples, syGM.DisabledRegions())
		}
		syGM.Handle(ntaudio.PitchBendEvent(0, 0, 0, 16383))
		syGM.Handle(ntaudio.NoteOnEvent(0, 0, 0, 60, 100))
		syGM.Handle(ntaudio.NoteOnEvent(0, 0, 0, 127, 127))
		l := make([]float32, 512)
		r := make([]float32, 512)
		syGM.Render(l, r)
		nonZero := false
		for i := range l {
			if l[i] != 0 || r[i] != 0 {
				nonZero = true
				break
			}
		}
		if !nonZero {
			t.Fatalf("expected non-silent output from %d-sample single-cycle loop", loopSamples)
		}
	}

	// Finding 2 + Finding 3 regression (part B): crafted extreme pitch generators
	// (modEnvToPitch=+12000, vibLfoToPitch=+12000, presetCoarseTune=+60) do NOT
	// reject the SoundFont file; instead NewSynth disables only the offending region
	// at the actual sample rate and renders safely without panicking!
	for _, tc := range []struct {
		name     string
		mode     uint16
		instOper uint16
		instVal  int16
		presOper uint16
		presVal  int16
	}{
		{"loop_modEnvToPitch+12000", 1, 7, 12000, 0, 0},
		{"loop_vibLfoToPitch+12000", 1, 6, 12000, 0, 0},
		{"loop_modLfoToPitch+12000", 1, 5, 12000, 0, 0},
		{"loop_presetCoarseTune+60", 1, 0, 0, 51, 60},
		{"loop_presetScaleTuning+800", 1, 0, 0, 56, 800},
		// Pass 5 Finding 1 regression: non-looping (mode=0) & mode=3 regions with
		// extreme pitch generators must also be isolated so fillBlock_NoLoop never
		// overflows int32(o.position_fp >> fracBits) into negative index [-2147483648].
		{"noloop_scaleTuning+1200", 0, 56, 1200, 0, 0},
		{"noloop_modEnvToPitch+12000", 0, 7, 12000, 0, 0},
		{"noloop_coarseTune+120", 0, 51, 120, 51, 120},
		{"mode3_scaleTuning+1200", 3, 56, 1200, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			crafted := buildCustomModeSF2(tc.mode, 100, tc.instOper, tc.instVal, tc.presOper, tc.presVal)
			sfCrafted, err := ParseSoundFont(crafted)
			if err != nil {
				t.Fatalf("%s: expected ParseSoundFont to succeed and isolate bad region at synth init, got %v", tc.name, err)
			}
			syCrafted, err := NewSynth(sfCrafted, DefaultSynthConfig())
			if err != nil {
				t.Fatalf("%s: NewSynth failed: %v", tc.name, err)
			}
			if syCrafted.DisabledRegions() != 1 {
				t.Fatalf("%s: DisabledRegions = %d, want 1", tc.name, syCrafted.DisabledRegions())
			}
			syCrafted.Handle(ntaudio.PitchBendEvent(0, 0, 0, 16383))
			syCrafted.Handle(ntaudio.NoteOnEvent(0, 0, 0, 127, 127))
			l := make([]float32, 256)
			r := make([]float32, 256)
			syCrafted.Render(l, r) // must render silence without panicking
		})
	}

	// Verify extreme RPN 0 (CC6=127) + RPN 2 (CC6=127) + max PitchBend on a valid SF2
	// is clamped cleanly in Synth.Handle and never panics in Render.
	sf, err := ParseSoundFont(testutil.MinimalPianoSF2())
	if err != nil {
		t.Fatal(err)
	}
	sy, err := NewSynth(sf, DefaultSynthConfig())
	if err != nil {
		t.Fatal(err)
	}
	sy.Handle(ntaudio.CCEvent(0, 0, 0, ntaudio.CCRPNMSB, 0))
	sy.Handle(ntaudio.CCEvent(0, 0, 0, ntaudio.CCRPNLSB, 0))
	sy.Handle(ntaudio.CCEvent(0, 0, 0, ntaudio.CCDataEntryMSB, 127)) // clamped to 24 st
	sy.Handle(ntaudio.CCEvent(0, 0, 0, ntaudio.CCRPNLSB, 2))
	sy.Handle(ntaudio.CCEvent(0, 0, 0, ntaudio.CCDataEntryMSB, 127)) // clamped to +12 st
	sy.Handle(ntaudio.PitchBendEvent(0, 0, 0, 16383))
	sy.Handle(ntaudio.NoteOnEvent(0, 0, 0, 127, 127))
	left := make([]float32, 512)
	right := make([]float32, 512)
	sy.Render(left, right)
}

func TestBankResetAndSeekBackLoadsCorrectBank(t *testing.T) {
	// Finding 4 regression: Bank 0 Patch 0 has 0 dB attenuation (loud);
	// Bank 1 Patch 0 has +60 dB (600 cB) initial attenuation (quiet).
	// Selecting Bank 1 -> ResetControllers -> ProgramBankEvent(bank=0, patch=0)
	// MUST play Bank 0's loud preset, not stale Bank 1!
	sf, err := ParseSoundFont(buildMultiBankSF2())
	if err != nil {
		t.Fatalf("ParseSoundFont multi-bank: %v", err)
	}
	cfg := DefaultSynthConfig()
	cfg.EnableReverbAndChorus = false
	sy, err := NewSynth(sf, cfg)
	if err != nil {
		t.Fatal(err)
	}

	measureRMS := func() float64 {
		sy.Handle(ntaudio.NoteOnEvent(0, 0, 0, 60, 100))
		// Use an exact multiple of meltysynth's 64-frame internal block (38 * 64 = 2432)
		// so residual sub-block cursor phase is identical on every measurement.
		l := make([]float32, 2432)
		r := make([]float32, 2432)
		sy.Render(l, r)
		sy.Handle(ntaudio.AllSoundOffEvent(0, 0, 0, true))
		var sq float64
		for i := range l {
			sq += float64(l[i])*float64(l[i]) + float64(r[i])*float64(r[i])
		}
		return math.Sqrt(sq / float64(2*len(l)))
	}

	// 1. Measure baseline Bank 0 Patch 0 RMS
	sy.Handle(ntaudio.ProgramBankEvent(0, 0, 0, 0, 0, 0))
	rmsBank0 := measureRMS()

	// Pass 3 Finding 6 regression: a lone CC0=1 Bank Select WITHOUT ProgramChange
	// MUST NOT change the active instrument on the next NoteOn!
	sy.Handle(ntaudio.CCEvent(0, 0, 0, ntaudio.CCBankSelectMSB, 1))
	rmsAfterLoneCC0 := measureRMS()
	if math.Abs(rmsAfterLoneCC0-rmsBank0) > 1e-5 {
		t.Fatalf("lone CC0=1 changed active sound without ProgramChange: got %.5f, want Bank 0 %.5f",
			rmsAfterLoneCC0, rmsBank0)
	}

	// 2. Now send ProgramEvent(0) -> latched CC0=1 takes effect and loads Bank 1 Patch 0 (quiet)!
	sy.Handle(ntaudio.ProgramEvent(0, 0, 0, 0))
	rmsBank1 := measureRMS()
	if rmsBank1 >= rmsBank0*0.25 {
		t.Fatalf("expected Bank 1 quiet preset (%.5f) << Bank 0 preset (%.5f)", rmsBank1, rmsBank0)
	}

	// 3. Simulate seek-back before CC0=1: EventResetControllers + ProgramBankEvent(bank=0, patch=0)
	sy.Handle(ntaudio.ResetControllersEvent(0, 0, 0, true))
	sy.Handle(ntaudio.ProgramBankEvent(0, 0, 0, 0, 0, 0))
	rmsAfterSeekBack := measureRMS()
	if math.Abs(rmsAfterSeekBack-rmsBank0) > 1e-5 {
		t.Fatalf("after seek-back ResetControllers, got RMS %.5f (stale Bank 1=%.5f), want Bank 0 %.5f",
			rmsAfterSeekBack, rmsBank1, rmsBank0)
	}

	// Pass 3 Nit 2 regression: ReadSoundFontAt must reject truncated io.ReaderAt reads!
	valid := testutil.MinimalPianoSF2()
	shortReader := bytes.NewReader(valid[:len(valid)/2])
	if _, err := ReadSoundFontAt(shortReader, int64(len(valid))); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("expected io.ErrUnexpectedEOF on short ReadSoundFontAt, got %v", err)
	}
}

func TestNRPNDataEntryDoesNotMutateSelectedRPN(t *testing.T) {
	// Pass 4 Finding 1 regression: selecting RPN 0 (bend range = 2 st), then
	// selecting NRPN (CC99/CC98) followed by CC6=64 MUST NOT turn bend range into 24 st!
	sf, err := ParseSoundFont(testutil.MinimalPianoSF2())
	if err != nil {
		t.Fatal(err)
	}
	cfg := DefaultSynthConfig()
	cfg.EnableReverbAndChorus = false

	renderWithBend := func(sendNRPN bool) []float32 {
		sy, err := NewSynth(sf, cfg)
		if err != nil {
			t.Fatal(err)
		}
		// Select RPN 0 = 2 semitones
		sy.Handle(ntaudio.CCEvent(0, 0, 0, ntaudio.CCRPNMSB, 0))
		sy.Handle(ntaudio.CCEvent(0, 0, 0, ntaudio.CCRPNLSB, 0))
		sy.Handle(ntaudio.CCEvent(0, 0, 0, ntaudio.CCDataEntryMSB, 2))
		if sendNRPN {
			// GS/XG NRPN message: CC99=1, CC98=32, CC6=64
			sy.Handle(ntaudio.CCEvent(0, 0, 0, ntaudio.CCNRPNMSB, 1))
			sy.Handle(ntaudio.CCEvent(0, 0, 0, ntaudio.CCNRPNLSB, 32))
			sy.Handle(ntaudio.CCEvent(0, 0, 0, ntaudio.CCDataEntryMSB, 64))
		}
		sy.Handle(ntaudio.PitchBendEvent(0, 0, 0, 16383)) // full +bend
		sy.Handle(ntaudio.NoteOnEvent(0, 0, 0, 60, 100))
		l := make([]float32, 1024)
		r := make([]float32, 1024)
		sy.Render(l, r)
		return l
	}

	ref2st := renderWithBend(false)
	gotAfterNRPN := renderWithBend(true)
	for i := range ref2st {
		if math.Float32bits(ref2st[i]) != math.Float32bits(gotAfterNRPN[i]) {
			t.Fatalf("NRPN CC6=64 mutated active RPN 0 pitch-bend sensitivity at sample %d: %f != %f",
				i, gotAfterNRPN[i], ref2st[i])
		}
	}
}

func buildCustomLoopSF2(loopLen uint32, instOper uint16, instVal int16, presOper uint16, presVal int16) []byte {
	return buildCustomModeSF2(1, loopLen, instOper, instVal, presOper, presVal)
}

func buildCustomModeSF2(sampleMode uint16, loopLen uint32, instOper uint16, instVal int16, presOper uint16, presVal int16) []byte {
	totalSamples := int(loopLen) + 64
	smpl := make([]byte, totalSamples*2)
	for i := 0; i < totalSamples-32; i++ {
		binary.LittleEndian.PutUint16(smpl[i*2:i*2+2], uint16(int16(10000)))
	}

	var info bytes.Buffer
	sfWriteChunk(&info, "ifil", []byte{2, 0, 1, 0})
	sfWriteChunk(&info, "isng", []byte("EMU8000\x00"))
	sfWriteChunk(&info, "INAM", []byte("CraftedSF2\x00\x00"))

	var sdta bytes.Buffer
	sfWriteChunk(&sdta, "smpl", smpl)

	var pdta bytes.Buffer
	phdr := make([]byte, 2*38)
	copy(phdr[0:20], "CraftedPreset")
	binary.LittleEndian.PutUint16(phdr[38+24:38+26], 1)
	sfWriteChunk(&pdta, "phdr", phdr)

	pgenCount := 2
	if presOper != 0 {
		pgenCount = 3
	}
	pbag := make([]byte, 2*4)
	binary.LittleEndian.PutUint16(pbag[4:6], uint16(pgenCount-1))
	sfWriteChunk(&pdta, "pbag", pbag)
	sfWriteChunk(&pdta, "pmod", make([]byte, 10))

	pgen := make([]byte, pgenCount*4)
	off := 0
	if presOper != 0 {
		binary.LittleEndian.PutUint16(pgen[off:off+2], presOper)
		binary.LittleEndian.PutUint16(pgen[off+2:off+4], uint16(presVal))
		off += 4
	}
	binary.LittleEndian.PutUint16(pgen[off:off+2], 41) // gen_Instrument = 0
	sfWriteChunk(&pdta, "pgen", pgen)

	instChunk := make([]byte, 2*22)
	copy(instChunk[0:20], "CraftedInst")
	binary.LittleEndian.PutUint16(instChunk[22+20:22+22], 1)
	sfWriteChunk(&pdta, "inst", instChunk)

	igenCount := 3
	if instOper != 0 {
		igenCount = 4
	}
	ibag := make([]byte, 2*4)
	binary.LittleEndian.PutUint16(ibag[4:6], uint16(igenCount-1))
	sfWriteChunk(&pdta, "ibag", ibag)
	sfWriteChunk(&pdta, "imod", make([]byte, 10))

	igen := make([]byte, igenCount*4)
	ioff := 0
	if instOper != 0 {
		binary.LittleEndian.PutUint16(igen[ioff:ioff+2], instOper)
		binary.LittleEndian.PutUint16(igen[ioff+2:ioff+4], uint16(instVal))
		ioff += 4
	}
	binary.LittleEndian.PutUint16(igen[ioff:ioff+2], 54) // SampleModes
	binary.LittleEndian.PutUint16(igen[ioff+2:ioff+4], sampleMode)
	ioff += 4
	binary.LittleEndian.PutUint16(igen[ioff:ioff+2], 53) // SampleID = 0
	sfWriteChunk(&pdta, "igen", igen)

	shdr := make([]byte, 2*46)
	copy(shdr[0:20], "ShortLoop")
	binary.LittleEndian.PutUint32(shdr[20:24], 0)
	binary.LittleEndian.PutUint32(shdr[24:28], loopLen+16)
	binary.LittleEndian.PutUint32(shdr[28:32], 8)
	binary.LittleEndian.PutUint32(shdr[32:36], 8+loopLen)
	binary.LittleEndian.PutUint32(shdr[36:40], 48000)
	shdr[40] = 60
	binary.LittleEndian.PutUint16(shdr[44:46], 1)
	sfWriteChunk(&pdta, "shdr", shdr)

	var sfbk bytes.Buffer
	sfWriteList(&sfbk, "INFO", info.Bytes())
	sfWriteList(&sfbk, "sdta", sdta.Bytes())
	sfWriteList(&sfbk, "pdta", pdta.Bytes())

	var out bytes.Buffer
	out.WriteString("RIFF")
	_ = binary.Write(&out, binary.LittleEndian, uint32(4+sfbk.Len()))
	out.WriteString("sfbk")
	out.Write(sfbk.Bytes())
	return out.Bytes()
}

// buildMultiBankSF2 creates a 2-preset, 2-instrument SF2:
//   - Bank 0, Patch 0 -> Instrument 0 (0 cB attenuation, full volume)
//   - Bank 1, Patch 0 -> Instrument 1 (+600 cB initial attenuation, quiet)
func buildMultiBankSF2() []byte {
	const cycle = 184
	const active = cycle * 24
	const total = active + 48
	smpl := make([]byte, total*2)
	for i := 0; i < active; i++ {
		v := int16(math.Round(16000.0 * math.Sin(2*math.Pi*float64(i%cycle)/float64(cycle))))
		binary.LittleEndian.PutUint16(smpl[i*2:i*2+2], uint16(v))
	}

	var info bytes.Buffer
	sfWriteChunk(&info, "ifil", []byte{2, 0, 1, 0})
	sfWriteChunk(&info, "isng", []byte("EMU8000\x00"))
	sfWriteChunk(&info, "INAM", []byte("MultiBankSF2\x00\x00"))

	var sdta bytes.Buffer
	sfWriteChunk(&sdta, "smpl", smpl)

	var pdta bytes.Buffer
	// 2 presets + EOP = 3 * 38
	phdr := make([]byte, 3*38)
	copy(phdr[0:20], "Bank0Grand")
	binary.LittleEndian.PutUint16(phdr[20:22], 0) // patch 0
	binary.LittleEndian.PutUint16(phdr[22:24], 0) // bank 0
	binary.LittleEndian.PutUint16(phdr[24:26], 0) // bag 0

	copy(phdr[38:58], "Bank1Quiet")
	binary.LittleEndian.PutUint16(phdr[38+20:38+22], 0) // patch 0
	binary.LittleEndian.PutUint16(phdr[38+22:38+24], 1) // bank 1
	binary.LittleEndian.PutUint16(phdr[38+24:38+26], 1) // bag 1

	copy(phdr[76:96], "EOP")
	binary.LittleEndian.PutUint16(phdr[76+24:76+26], 2) // bag 2
	sfWriteChunk(&pdta, "phdr", phdr)

	pbag := make([]byte, 3*4)
	binary.LittleEndian.PutUint16(pbag[0:2], 0)
	binary.LittleEndian.PutUint16(pbag[4:6], 1)
	binary.LittleEndian.PutUint16(pbag[8:10], 2)
	sfWriteChunk(&pdta, "pbag", pbag)
	sfWriteChunk(&pdta, "pmod", make([]byte, 10))

	pgen := make([]byte, 3*4)
	binary.LittleEndian.PutUint16(pgen[0:2], 41) // inst 0
	binary.LittleEndian.PutUint16(pgen[2:4], 0)
	binary.LittleEndian.PutUint16(pgen[4:6], 41) // inst 1
	binary.LittleEndian.PutUint16(pgen[6:8], 1)
	sfWriteChunk(&pdta, "pgen", pgen)

	// 2 instruments + EOI = 3 * 22
	instChunk := make([]byte, 3*22)
	copy(instChunk[0:20], "InstLoud")
	binary.LittleEndian.PutUint16(instChunk[20:22], 0)
	copy(instChunk[22:42], "InstQuiet")
	binary.LittleEndian.PutUint16(instChunk[22+20:22+22], 1)
	copy(instChunk[44:64], "EOI")
	binary.LittleEndian.PutUint16(instChunk[44+20:44+22], 2)
	sfWriteChunk(&pdta, "inst", instChunk)

	ibag := make([]byte, 3*4)
	binary.LittleEndian.PutUint16(ibag[0:2], 0) // InstLoud: gens [0..2)
	binary.LittleEndian.PutUint16(ibag[4:6], 2) // InstQuiet: gens [2..5)
	binary.LittleEndian.PutUint16(ibag[8:10], 5)
	sfWriteChunk(&pdta, "ibag", ibag)
	sfWriteChunk(&pdta, "imod", make([]byte, 10))

	igen := make([]byte, 6*4)
	// InstLoud: SampleModes=1, SampleID=0
	binary.LittleEndian.PutUint16(igen[0:2], 54)
	binary.LittleEndian.PutUint16(igen[2:4], 1)
	binary.LittleEndian.PutUint16(igen[4:6], 53)
	binary.LittleEndian.PutUint16(igen[6:8], 0)
	// InstQuiet: InitialAttenuation(48)=600 cB, SampleModes=1, SampleID=0
	binary.LittleEndian.PutUint16(igen[8:10], 48)
	binary.LittleEndian.PutUint16(igen[10:12], 600)
	binary.LittleEndian.PutUint16(igen[12:14], 54)
	binary.LittleEndian.PutUint16(igen[14:16], 1)
	binary.LittleEndian.PutUint16(igen[16:18], 53)
	binary.LittleEndian.PutUint16(igen[18:20], 0)
	sfWriteChunk(&pdta, "igen", igen)

	shdr := make([]byte, 2*46)
	copy(shdr[0:20], "MultiWave")
	binary.LittleEndian.PutUint32(shdr[20:24], 0)
	binary.LittleEndian.PutUint32(shdr[24:28], active)
	binary.LittleEndian.PutUint32(shdr[28:32], cycle)
	binary.LittleEndian.PutUint32(shdr[32:36], cycle*21)
	binary.LittleEndian.PutUint32(shdr[36:40], 48000)
	shdr[40] = 60
	binary.LittleEndian.PutUint16(shdr[44:46], 1)
	sfWriteChunk(&pdta, "shdr", shdr)

	var sfbk bytes.Buffer
	sfWriteList(&sfbk, "INFO", info.Bytes())
	sfWriteList(&sfbk, "sdta", sdta.Bytes())
	sfWriteList(&sfbk, "pdta", pdta.Bytes())

	var out bytes.Buffer
	out.WriteString("RIFF")
	_ = binary.Write(&out, binary.LittleEndian, uint32(4+sfbk.Len()))
	out.WriteString("sfbk")
	out.Write(sfbk.Bytes())
	return out.Bytes()
}

func TestRealSoundFontsIfPresent(t *testing.T) {
	paths := os.Getenv("NTAUDIO_TEST_SF2")
	if paths == "" {
		t.Skip("NTAUDIO_TEST_SF2 not set")
	}
	for _, p := range strings.Split(paths, ",") {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		f, err := os.Open(p)
		if err != nil {
			t.Fatalf("open %s: %v", p, err)
		}
		st, err := f.Stat()
		if err != nil {
			_ = f.Close()
			t.Fatal(err)
		}
		sf, err := ReadSoundFontAt(f, st.Size())
		_ = f.Close()
		if err != nil {
			t.Fatalf("ReadSoundFontAt(%s): %v", p, err)
		}
		sy, err := NewSynth(sf, DefaultSynthConfig())
		if err != nil {
			t.Fatalf("NewSynth(%s): %v", p, err)
		}
		if sy.DisabledRegions() != 0 {
			t.Fatalf("%s: unexpected DisabledRegions = %d, want 0", p, sy.DisabledRegions())
		}
		l := make([]float32, 256)
		r := make([]float32, 256)
		// Exercise every preset across low, mid, and extreme high keys with max pitch bend!
		for _, pr := range sf.Presets() {
			ch := uint8(0)
			if pr.Bank >= 128 {
				ch = 9
			}
			sy.Handle(ntaudio.ProgramBankEvent(0, 0, ch, uint8(pr.Bank&0x7F), 0, uint8(pr.Patch&0x7F)))
			sy.Handle(ntaudio.PitchBendEvent(0, 0, ch, 16383))
			for _, k := range []uint8{36, 60, 84, 108, 127} {
				sy.Handle(ntaudio.NoteOnEvent(0, 0, ch, k, 110))
			}
			sy.Render(l, r)
			sy.Handle(ntaudio.AllSoundOffEvent(0, 0, ch, false))
		}
		t.Logf("%s: verified %d presets (%d wave samples) with 0 disabled regions", p, sf.PresetCount(), sf.WaveSamples())
	}
}

func sfWriteChunk(dst *bytes.Buffer, id string, payload []byte) {
	dst.WriteString(id[:4])
	_ = binary.Write(dst, binary.LittleEndian, uint32(len(payload)))
	dst.Write(payload)
	if len(payload)%2 != 0 {
		dst.WriteByte(0)
	}
}

func sfWriteList(dst *bytes.Buffer, listType string, body []byte) {
	dst.WriteString("LIST")
	_ = binary.Write(dst, binary.LittleEndian, uint32(4+len(body)))
	dst.WriteString(listType[:4])
	dst.Write(body)
}

func renderTailRMS(t *testing.T, sf *SoundFont, cc64, cc66 bool) float64 {
	t.Helper()
	cfg := DefaultSynthConfig()
	cfg.EnableReverbAndChorus = false
	sy, err := NewSynth(sf, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if cc64 {
		sy.Handle(ntaudio.CCEvent(0, 0, 0, ntaudio.CCSustainPedal, 127))
	}
	sy.Handle(ntaudio.NoteOnEvent(0, 0, 0, 60, 100))
	if cc66 {
		sy.Handle(ntaudio.CCEvent(0, 0, 0, ntaudio.CCSostenuto, 127))
	}
	left := make([]float32, 4800) // 100 ms attack
	right := make([]float32, 4800)
	sy.Render(left, right)

	// Release key and render 600 ms (past the 500 ms release envelope)
	sy.Handle(ntaudio.NoteOffEvent(0, 0, 0, 60, 0))
	tailL := make([]float32, 28800)
	tailR := make([]float32, 28800)
	sy.Render(tailL, tailR)

	// Measure RMS in the final 100 ms [500ms..600ms]
	var sumSq float64
	start := 24000
	for i := start; i < len(tailL); i++ {
		sumSq += float64(tailL[i])*float64(tailL[i]) + float64(tailR[i])*float64(tailR[i])
	}
	return math.Sqrt(sumSq / float64(2*(len(tailL)-start)))
}

func renderAttackRMS(t *testing.T, sf *SoundFont, softPedal bool) float64 {
	t.Helper()
	cfg := DefaultSynthConfig()
	cfg.EnableReverbAndChorus = false
	sy, err := NewSynth(sf, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if softPedal {
		sy.Handle(ntaudio.CCEvent(0, 0, 0, ntaudio.CCSoftPedal, 127))
	}
	sy.Handle(ntaudio.NoteOnEvent(0, 0, 0, 60, 100))
	left := make([]float32, 2400)
	right := make([]float32, 2400)
	sy.Render(left, right)
	var sumSq float64
	for i := range left {
		sumSq += float64(left[i])*float64(left[i]) + float64(right[i])*float64(right[i])
	}
	return math.Sqrt(sumSq / float64(2*len(left)))
}

func TestSynthResetFlushesReverbAndChorusDeterministically(t *testing.T) {
	sf, err := ParseSoundFont(testutil.MinimalPianoSF2())
	if err != nil {
		t.Fatal(err)
	}

	// Pass 5 Finding 2 regression: verify deterministic bit-exact power-on Reset
	// at BOTH standard 48000 Hz AND non-divisible 44101 Hz, and verify fast execution.
	for _, sr := range []int{48000, 44101} {
		cfg := DefaultSynthConfig()
		cfg.SampleRate = sr

		syFresh, err := NewSynth(sf, cfg)
		if err != nil {
			t.Fatal(err)
		}
		syReused, err := NewSynth(sf, cfg)
		if err != nil {
			t.Fatal(err)
		}
		if syReused.SampleRate() != sr {
			t.Fatalf("SampleRate() = %d, want %d", syReused.SampleRate(), sr)
		}

		// Dirty both Reverb (CC91=127) and Chorus (CC93=127) at an odd non-64 sample count.
		syReused.Handle(ntaudio.CCEvent(0, 0, 0, ntaudio.CCReverbSend, 127))
		syReused.Handle(ntaudio.CCEvent(0, 0, 0, ntaudio.CCChorusSend, 127))
		syReused.Handle(ntaudio.NoteOnEvent(0, 0, 0, 64, 120))
		dirtyL := make([]float32, 3333)
		dirtyR := make([]float32, 3333)
		syReused.Render(dirtyL, dirtyR)

		t0 := time.Now()
		syReused.Reset()
		// Control-thread Reset reinitializes meltysynth voice/FX state without
		// rendering multi-second reverb tails; allow headroom for -race + shared CI VMs.
		if elapsed := time.Since(t0); elapsed > 250*time.Millisecond {
			t.Fatalf("sr=%d: Synth.Reset took %v, expected fast control-thread reinit", sr, elapsed)
		}

		// Drive both synths identically with Chorus + Reverb enabled and compare bit-for-bit.
		for _, sy := range []*Synth{syFresh, syReused} {
			sy.Handle(ntaudio.CCEvent(0, 0, 0, ntaudio.CCReverbSend, 100))
			sy.Handle(ntaudio.CCEvent(0, 0, 0, ntaudio.CCChorusSend, 100))
			sy.Handle(ntaudio.NoteOnEvent(0, 0, 0, 60, 100))
		}
		wantL, wantR := make([]float32, 4096), make([]float32, 4096)
		gotL, gotR := make([]float32, 4096), make([]float32, 4096)
		syFresh.Render(wantL, wantR)
		syReused.Render(gotL, gotR)

		for i := range wantL {
			if math.Float32bits(gotL[i]) != math.Float32bits(wantL[i]) ||
				math.Float32bits(gotR[i]) != math.Float32bits(wantR[i]) {
				t.Fatalf("sr=%d: mismatch after Reset at sample %d: got (%g,%g), want (%g,%g)",
					sr, i, gotL[i], gotR[i], wantL[i], wantR[i])
			}
		}
	}
}

func TestUnrollExpansionBoundedOnCraftedZones(t *testing.T) {
	// Pass 5 Nit 2 regression: 256 zones with distinct startAddressOffsets over a
	// 32,768-sample wave and 5-sample loop (attackLen ~ 32,700 each) would expand
	// ~16 MiB without total unroll capping, whereas 4x wave cap bounds expansion
	// to <= 4 * 32,768 = 131,072 samples.
	const origSamples = 32768
	const numZones = 256
	smpl := make([]byte, origSamples*2)
	for i := 0; i < origSamples-16; i++ {
		binary.LittleEndian.PutUint16(smpl[i*2:i*2+2], uint16(int16(4000)))
	}

	var info bytes.Buffer
	sfWriteChunk(&info, "ifil", []byte{2, 0, 1, 0})
	sfWriteChunk(&info, "isng", []byte("EMU8000\x00"))
	sfWriteChunk(&info, "INAM", []byte("UnrollBombCheck\x00"))

	var sdta bytes.Buffer
	sfWriteChunk(&sdta, "smpl", smpl)

	var pdta bytes.Buffer
	phdr := make([]byte, 2*38)
	copy(phdr[0:20], "BombPreset")
	binary.LittleEndian.PutUint16(phdr[38+24:38+26], 1)
	sfWriteChunk(&pdta, "phdr", phdr)

	pbag := make([]byte, 2*4)
	binary.LittleEndian.PutUint16(pbag[4:6], 1)
	sfWriteChunk(&pdta, "pbag", pbag)
	sfWriteChunk(&pdta, "pmod", make([]byte, 10))

	pgen := make([]byte, 2*4)
	binary.LittleEndian.PutUint16(pgen[0:2], 41) // Instrument 0
	sfWriteChunk(&pdta, "pgen", pgen)

	instChunk := make([]byte, 2*22)
	copy(instChunk[0:20], "BombInst")
	binary.LittleEndian.PutUint16(instChunk[22+20:22+22], numZones)
	sfWriteChunk(&pdta, "inst", instChunk)

	ibag := make([]byte, (numZones+1)*4)
	igen := make([]byte, (numZones*3+1)*4)
	for z := 0; z < numZones; z++ {
		binary.LittleEndian.PutUint16(ibag[z*4:z*4+2], uint16(z*3))
		base := z * 3 * 4
		binary.LittleEndian.PutUint16(igen[base:base+2], 0) // gen_StartAddrsOffset = z
		binary.LittleEndian.PutUint16(igen[base+2:base+4], uint16(z))
		binary.LittleEndian.PutUint16(igen[base+4:base+6], 54) // SampleModes = 1
		binary.LittleEndian.PutUint16(igen[base+6:base+8], 1)
		binary.LittleEndian.PutUint16(igen[base+8:base+10], 53) // SampleID = 0
	}
	binary.LittleEndian.PutUint16(ibag[numZones*4:numZones*4+2], uint16(numZones*3))
	sfWriteChunk(&pdta, "ibag", ibag)
	sfWriteChunk(&pdta, "imod", make([]byte, 10))
	sfWriteChunk(&pdta, "igen", igen)

	shdr := make([]byte, 2*46)
	copy(shdr[0:20], "LongAttackShortLoop")
	binary.LittleEndian.PutUint32(shdr[20:24], 0)
	binary.LittleEndian.PutUint32(shdr[24:28], origSamples-8)
	binary.LittleEndian.PutUint32(shdr[28:32], origSamples-20)
	binary.LittleEndian.PutUint32(shdr[32:36], origSamples-15) // 5-sample loop
	binary.LittleEndian.PutUint32(shdr[36:40], 48000)
	shdr[40] = 60
	binary.LittleEndian.PutUint16(shdr[44:46], 1)
	sfWriteChunk(&pdta, "shdr", shdr)

	var sfbk bytes.Buffer
	sfWriteList(&sfbk, "INFO", info.Bytes())
	sfWriteList(&sfbk, "sdta", sdta.Bytes())
	sfWriteList(&sfbk, "pdta", pdta.Bytes())

	var raw bytes.Buffer
	raw.WriteString("RIFF")
	_ = binary.Write(&raw, binary.LittleEndian, uint32(4+sfbk.Len()))
	raw.WriteString("sfbk")
	raw.Write(sfbk.Bytes())

	sf, err := ParseSoundFont(raw.Bytes())
	if err != nil {
		t.Fatalf("ParseSoundFont: %v", err)
	}
	maxExpectedWaveLen := origSamples*5 + 16
	if len(sf.raw.WaveData) > maxExpectedWaveLen {
		t.Fatalf("WaveData expanded to %d samples, want <= %d", len(sf.raw.WaveData), maxExpectedWaveLen)
	}
	sy, err := NewSynth(sf, DefaultSynthConfig())
	if err != nil {
		t.Fatalf("NewSynth: %v", err)
	}
	sy.Handle(ntaudio.NoteOnEvent(0, 0, 0, 127, 127))
	l, r := make([]float32, 256), make([]float32, 256)
	sy.Render(l, r)
}

func TestLiveCC121PreservesProgramBankVolumeAndPan(t *testing.T) {
	sf, err := ParseSoundFont(buildMultiBankSF2())
	if err != nil {
		t.Fatal(err)
	}
	cfg := DefaultSynthConfig()
	cfg.EnableReverbAndChorus = false
	sy, err := NewSynth(sf, cfg)
	if err != nil {
		t.Fatal(err)
	}

	measureLR := func() (rmsL, rmsR float64) {
		sy.Handle(ntaudio.NoteOnEvent(0, 0, 0, 60, 100))
		l := make([]float32, 2432)
		r := make([]float32, 2432)
		sy.Render(l, r)
		sy.Handle(ntaudio.AllSoundOffEvent(0, 0, 0, true))
		var sqL, sqR float64
		for i := range l {
			sqL += float64(l[i]) * float64(l[i])
			sqR += float64(r[i]) * float64(r[i])
		}
		return math.Sqrt(sqL / float64(len(l))), math.Sqrt(sqR / float64(len(r)))
	}

	// Select Bank 1 Patch 0 (quiet preset), Volume = 40, Pan = 0 (hard Left), Expression = 10, PitchBend = max:
	sy.Handle(ntaudio.ProgramBankEvent(0, 0, 0, 1, 0, 0))
	sy.Handle(ntaudio.CCEvent(0, 0, 0, ntaudio.CCVolume, 40))
	sy.Handle(ntaudio.CCEvent(0, 0, 0, ntaudio.CCPan, 0))
	rmsBeforeL, rmsBeforeR := measureLR()
	if rmsBeforeR > rmsBeforeL*0.05 {
		t.Fatalf("expected hard-left pan before CC121: L=%f R=%f", rmsBeforeL, rmsBeforeR)
	}

	// Dirty RP-015 controllers (Expression=10) then send live MIDI CC121 bytes [0xB0, 121, 0]:
	sy.Handle(ntaudio.CCEvent(0, 0, 0, ntaudio.CCExpression, 10))
	cc121Ev, _, ok := midi.ParseLiveBytes([]byte{0xB0, 121, 0}, 0, 0)
	if !ok || cc121Ev.Kind != ntaudio.EventResetControllers {
		t.Fatalf("unexpected ParseLiveBytes CC121 result: ok=%v ev=%+v", ok, cc121Ev)
	}
	sy.Handle(cc121Ev)

	// Expression is restored to 127, while Bank 1 Patch 0, Volume=40, and hard-left Pan=0 MUST be preserved!
	rmsAfterL, rmsAfterR := measureLR()
	if math.Abs(rmsAfterL-rmsBeforeL) > 1e-5 || math.Abs(rmsAfterR-rmsBeforeR) > 1e-5 {
		t.Fatalf("live CC121 clobbered Bank/Program/Volume/Pan: before=(%f,%f) after=(%f,%f)",
			rmsBeforeL, rmsBeforeR, rmsAfterL, rmsAfterR)
	}

	// By contrast, a live GM System On SysEx (EventSystemReset) MUST restore Bank 0, Volume 100, and center Pan 64:
	sysRstEv, _, ok := midi.ParseLiveBytes([]byte{0xF0, 0x7E, 0x7F, 0x09, 0x01, 0xF7}, 0, 0)
	if !ok || sysRstEv.Kind != ntaudio.EventSystemReset {
		t.Fatalf("expected EventSystemReset from GM System On, got ok=%v ev=%+v", ok, sysRstEv)
	}
	sy.Handle(sysRstEv)
	rmsResetL, rmsResetR := measureLR()
	if rmsResetL <= rmsAfterL*4.0 || math.Abs(rmsResetL-rmsResetR) > 1e-4 {
		t.Fatalf("expected GM System Reset to restore loud Bank 0 + centered pan, got L=%f R=%f (was L=%f)",
			rmsResetL, rmsResetR, rmsAfterL)
	}
}

func TestTransferChannelStatePreservesSostenutoCC66(t *testing.T) {
	sf, err := ParseSoundFont(testutil.MinimalPianoSF2())
	if err != nil {
		t.Fatal(err)
	}
	sy1, err := NewSynth(sf, DefaultSynthConfig())
	if err != nil {
		t.Fatal(err)
	}
	sy2, err := NewSynth(sf, DefaultSynthConfig())
	if err != nil {
		t.Fatal(err)
	}

	sy1.Handle(ntaudio.CCEvent(0, 0, 2, ntaudio.CCSostenuto, 127))
	allocs := testing.AllocsPerRun(50, func() {
		sy1.TransferChannelStateTo(sy2)
	})
	if allocs != 0 {
		t.Fatalf("TransferChannelStateTo allocated %.2f objects/op, want 0", allocs)
	}
	if !sy2.sostenutoDown[2] || sy2.ccValues[2][ntaudio.CCSostenuto] != 127 {
		t.Fatalf("expected CC66=127 transferred to sy2, got down=%v val=%d",
			sy2.sostenutoDown[2], sy2.ccValues[2][ntaudio.CCSostenuto])
	}

	// Verify NoteOn/NoteOff behavior and re-pedaling on sy2 with transferred sostenuto state:
	sy2.Handle(ntaudio.NoteOnEvent(0, 0, 2, 60, 100))
	// Keys pressed AFTER sostenuto was already down release normally on NoteOff (MIDI 1.0 sostenuto),
	// whereas releasing and re-pressing CC66 while holding a key latches it in sostenutoHeld:
	sy2.Handle(ntaudio.NoteOffEvent(0, 0, 2, 60, 0))
	if sy2.physHeld[2][0] != 0 || sy2.sostenutoHeld[2][0] != 0 {
		t.Fatalf("post-CC66 key should not be sostenuto-latched: phys=%x sost=%x", sy2.physHeld[2][0], sy2.sostenutoHeld[2][0])
	}
	sy2.Handle(ntaudio.CCEvent(0, 0, 2, ntaudio.CCSostenuto, 0))
	sy2.Handle(ntaudio.NoteOnEvent(0, 0, 2, 64, 100))
	sy2.Handle(ntaudio.CCEvent(0, 0, 2, ntaudio.CCSostenuto, 100))
	sy2.Handle(ntaudio.NoteOffEvent(0, 0, 2, 64, 0))
	if (sy2.sostenutoHeld[2][1] & 1) == 0 {
		t.Fatalf("expected key 64 latched in sostenutoHeld after re-pedal, got %x", sy2.sostenutoHeld[2][1])
	}
}
