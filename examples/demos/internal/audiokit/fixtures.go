// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

package audiokit

import (
	"bytes"
	"encoding/binary"
	"math"

	"gitlab.com/gomidi/midi/v2/smf"
	"nimbleterminal.dev/ntaudio"
)

// BuildStudioSoundFont synthesizes a deterministic 3-preset SoundFont 2.01 ("sfbk")
// in pure Go with zero external asset files:
//   - Bank 0 / Preset 0:  Acoustic Grand (warm harmonic piano spectrum)
//   - Bank 0 / Preset 4:  Electric Tine  (bell-like FM tine + fundamental)
//   - Bank 0 / Preset 88: Warm Choir Pad (smooth fifth + octave pad with gentle attack)
func BuildStudioSoundFont() []byte {
	const cycle = 184 // ~260.87 Hz @ 48 kHz (rootKey 60 = C4)
	const cyclesPerWave = 24
	const guard = 48
	const waveSamples = cycle*cyclesPerWave + guard
	const activeSamples = cycle * cyclesPerWave

	smplBytes := make([]byte, 3*waveSamples*2)
	fillWave := func(waveIdx int, fn func(phase float64) float64) {
		baseSample := waveIdx * waveSamples
		for i := 0; i < activeSamples; i++ {
			ph := 2.0 * math.Pi * float64(i%cycle) / float64(cycle)
			val := fn(ph)
			s16 := int16(math.Round(val * 17500.0))
			off := (baseSample + i) * 2
			binary.LittleEndian.PutUint16(smplBytes[off:off+2], uint16(s16))
		}
	}

	// Wave 0: Acoustic Grand
	fillWave(0, func(ph float64) float64 {
		return 0.62*math.Sin(ph) + 0.24*math.Sin(2*ph) + 0.10*math.Sin(3*ph) + 0.04*math.Sin(4*ph)
	})
	// Wave 1: Electric Tine
	fillWave(1, func(ph float64) float64 {
		return 0.55*math.Sin(ph+0.35*math.Sin(2*ph)) + 0.30*math.Sin(3*ph) + 0.15*math.Sin(6*ph)
	})
	// Wave 2: Warm Choir Pad
	fillWave(2, func(ph float64) float64 {
		return 0.70*math.Sin(ph) + 0.20*math.Sin(2*ph+0.4) + 0.10*math.Sin(3*ph+0.8)
	})

	var infoBody bytes.Buffer
	writeSubchunk(&infoBody, "ifil", []byte{2, 0, 1, 0})
	writeSubchunk(&infoBody, "isng", padEven([]byte("EMU8000\x00")))
	writeSubchunk(&infoBody, "INAM", padEven([]byte("NTAudioStudio\x00")))

	var sdtaBody bytes.Buffer
	writeSubchunk(&sdtaBody, "smpl", smplBytes)

	var pdtaBody bytes.Buffer

	presets := []struct {
		name    string
		program uint16
		instIdx uint16
	}{
		{"Acoustic Grand", 0, 0},
		{"Electric Tine", 4, 1},
		{"Warm Choir Pad", 88, 2},
	}

	// phdr: (3 + 1 terminal) * 38 bytes
	phdr := make([]byte, (len(presets)+1)*38)
	for i, pr := range presets {
		off := i * 38
		copy(phdr[off:off+20], pr.name)
		binary.LittleEndian.PutUint16(phdr[off+20:off+22], pr.program)
		binary.LittleEndian.PutUint16(phdr[off+22:off+24], 0) // bank 0
		binary.LittleEndian.PutUint16(phdr[off+24:off+26], uint16(i))
	}
	termP := len(presets) * 38
	copy(phdr[termP:termP+20], "EOP")
	binary.LittleEndian.PutUint16(phdr[termP+24:termP+26], uint16(len(presets)))
	writeSubchunk(&pdtaBody, "phdr", phdr)

	// pbag: (3 + 1 terminal) * 4 bytes
	pbag := make([]byte, (len(presets)+1)*4)
	for i := 0; i <= len(presets); i++ {
		binary.LittleEndian.PutUint16(pbag[i*4:i*4+2], uint16(i))
	}
	writeSubchunk(&pdtaBody, "pbag", pbag)

	// pmod: 1 * 10 bytes
	writeSubchunk(&pdtaBody, "pmod", make([]byte, 10))

	// pgen: (3 + 1 terminal) * 4 bytes (gen_Instrument = 41)
	pgen := make([]byte, (len(presets)+1)*4)
	for i, pr := range presets {
		binary.LittleEndian.PutUint16(pgen[i*4:i*4+2], 41)
		binary.LittleEndian.PutUint16(pgen[i*4+2:i*4+4], pr.instIdx)
	}
	writeSubchunk(&pdtaBody, "pgen", pgen)

	// inst: (3 + 1 terminal) * 22 bytes
	instNames := []string{"GrandInst", "TineInst", "PadInst"}
	inst := make([]byte, (len(instNames)+1)*22)
	for i, nm := range instNames {
		off := i * 22
		copy(inst[off:off+20], nm)
		binary.LittleEndian.PutUint16(inst[off+20:off+22], uint16(i))
	}
	termI := len(instNames) * 22
	copy(inst[termI:termI+20], "EOI")
	binary.LittleEndian.PutUint16(inst[termI+20:termI+22], uint16(len(instNames)))
	writeSubchunk(&pdtaBody, "inst", inst)

	// ibag: (3 + 1 terminal) * 4 bytes (6 generators per instrument zone)
	const gensPerInst = 6
	ibag := make([]byte, (len(instNames)+1)*4)
	for i := 0; i <= len(instNames); i++ {
		binary.LittleEndian.PutUint16(ibag[i*4:i*4+2], uint16(i*gensPerInst))
	}
	writeSubchunk(&pdtaBody, "ibag", ibag)

	// imod: 1 * 10 bytes
	writeSubchunk(&pdtaBody, "imod", make([]byte, 10))

	// igen: (3*6 + 1 terminal) * 4 bytes
	// AttackVolEnv = 34, DecayVolEnv = 36, SustainVolEnv = 37 (centibels of attenuation),
	// ReleaseVolEnv = 38, SampleModes = 54, SampleID = 53.
	// Natural struck-string / tine decay prevents eighth-note melodies under CC64 sustain
	// from stacking at 0 dB organ volume into tone clusters.
	attacks := []int16{-9600, -9600, -2800}
	decays := []int16{700, 500, 600}
	sustains := []int16{340, 300, 140}
	releases := []int16{-1200, -1100, -800}
	igen := make([]byte, (len(instNames)*gensPerInst+1)*4)
	for i := range instNames {
		base := i * gensPerInst * 4
		binary.LittleEndian.PutUint16(igen[base+0:base+2], 34)
		binary.LittleEndian.PutUint16(igen[base+2:base+4], uint16(attacks[i]))
		binary.LittleEndian.PutUint16(igen[base+4:base+6], 36)
		binary.LittleEndian.PutUint16(igen[base+6:base+8], uint16(decays[i]))
		binary.LittleEndian.PutUint16(igen[base+8:base+10], 37)
		binary.LittleEndian.PutUint16(igen[base+10:base+12], uint16(sustains[i]))
		binary.LittleEndian.PutUint16(igen[base+12:base+14], 38)
		binary.LittleEndian.PutUint16(igen[base+14:base+16], uint16(releases[i]))
		binary.LittleEndian.PutUint16(igen[base+16:base+18], 54)
		binary.LittleEndian.PutUint16(igen[base+18:base+20], 1)
		binary.LittleEndian.PutUint16(igen[base+20:base+22], 53)
		binary.LittleEndian.PutUint16(igen[base+22:base+24], uint16(i))
	}
	writeSubchunk(&pdtaBody, "igen", igen)

	// shdr: (3 + 1 terminal) * 46 bytes
	waveNames := []string{"GrandWave", "TineWave", "PadWave"}
	shdr := make([]byte, (len(waveNames)+1)*46)
	for i, wn := range waveNames {
		off := i * 46
		start := uint32(i * waveSamples)
		copy(shdr[off:off+20], wn)
		binary.LittleEndian.PutUint32(shdr[off+20:off+24], start)
		binary.LittleEndian.PutUint32(shdr[off+24:off+28], start+activeSamples)
		binary.LittleEndian.PutUint32(shdr[off+28:off+32], start+cycle)
		binary.LittleEndian.PutUint32(shdr[off+32:off+36], start+cycle*21)
		binary.LittleEndian.PutUint32(shdr[off+36:off+40], 48000)
		shdr[off+40] = 60
		// +5 cents tunes 48000/184 (260.870 Hz) to 12-TET C4 = 261.626 Hz (A4 = 440 Hz).
		shdr[off+41] = 5
		binary.LittleEndian.PutUint16(shdr[off+42:off+44], 0)
		binary.LittleEndian.PutUint16(shdr[off+44:off+46], 1)
	}
	copy(shdr[len(waveNames)*46:len(waveNames)*46+20], "EOS")
	writeSubchunk(&pdtaBody, "shdr", shdr)

	var sfbkBody bytes.Buffer
	writeList(&sfbkBody, "INFO", infoBody.Bytes())
	writeList(&sfbkBody, "sdta", sdtaBody.Bytes())
	writeList(&sfbkBody, "pdta", pdtaBody.Bytes())

	var out bytes.Buffer
	out.WriteString("RIFF")
	_ = binary.Write(&out, binary.LittleEndian, uint32(4+sfbkBody.Len()))
	out.WriteString("sfbk")
	out.Write(sfbkBody.Bytes())
	return out.Bytes()
}

// BuildStudioSongSMF synthesizes an 8-bar (16 s @ 120 BPM) polyphonic piano piece
// with left-hand bass, chord voicings, flowing arpeggio melody, CC64 sustain pedal
// changes, and CC1 expression modulation.
func BuildStudioSongSMF() []byte {
	s := smf.New()
	s.TimeFormat = smf.MetricTicks(480) // 960 ticks = 1.0 s @ 120 BPM

	type barSpec struct {
		bass   uint8
		chord  [3]uint8
		melody [8]uint8
		cc1    uint8
	}
	bars := []barSpec{
		{48, [3]uint8{55, 59, 64}, [8]uint8{72, 74, 76, 79, 76, 74, 72, 71}, 64},  // Cmaj9
		{45, [3]uint8{52, 55, 60}, [8]uint8{69, 71, 72, 76, 74, 72, 71, 67}, 82},  // Am9
		{41, [3]uint8{53, 57, 60}, [8]uint8{69, 72, 76, 79, 81, 79, 76, 72}, 98},  // Fmaj7
		{43, [3]uint8{53, 57, 62}, [8]uint8{74, 76, 79, 83, 79, 76, 74, 71}, 115}, // G13sus
		{40, [3]uint8{52, 55, 59}, [8]uint8{71, 74, 76, 79, 76, 74, 71, 67}, 76},  // Em7
		{45, [3]uint8{52, 57, 60}, [8]uint8{69, 72, 76, 81, 79, 76, 72, 69}, 92},  // Am7
		{38, [3]uint8{50, 53, 57}, [8]uint8{65, 69, 72, 76, 74, 72, 69, 65}, 108}, // Dm9
		{43, [3]uint8{53, 55, 59}, [8]uint8{67, 71, 74, 79, 77, 74, 71, 67}, 88},  // G7
	}

	var tr smf.Track
	tr.Add(0, smf.MetaTempo(120.0))

	for _, bar := range bars {
		tr.Add(0, smf.Message{0xB0, 1, bar.cc1})
		tr.Add(0, smf.Message{0xB0, ntaudio.CCSustainPedal, 127})

		// Downbeat bass + warm chord pad
		tr.Add(0, smf.Message{0x90, bar.bass, 96})
		for _, k := range bar.chord {
			tr.Add(0, smf.Message{0x90, k, 72})
		}

		// Eight eighth-note melody steps (240 ticks each = 1920 ticks = 4 beats)
		for step, note := range bar.melody {
			if step == 4 {
				// Re-engage damper on beat 3 after step 3's 20-tick (~20.8 ms, ~15 synth blocks)
				// lift cleared beats 1-2 passing tones while physically held bass + chord ring on.
				tr.Add(0, smf.Message{0xB0, ntaudio.CCSustainPedal, 127})
			}
			vel := uint8(76 + (step%4)*6)
			tr.Add(0, smf.Message{0x90, note, vel})
			tr.Add(210, smf.Message{0x90, note, 0})
			switch step {
			case 3:
				// Lift damper 20 ticks (~1,000 frames @ 48 kHz) before beat 3 so meltysynth
				// processes multiple 64-frame blocks with CC64=0 before step 4 re-presses it.
				tr.Add(10, smf.Message{0xB0, ntaudio.CCSustainPedal, 0})
				tr.Add(20, smf.Message{0xB0, 1, bar.cc1})
			case 7:
				// Release chord, bass, and damper 24 ticks (~1,200 frames @ 48 kHz) before
				// the next barline (and loop wrap) so voices release cleanly across bars.
				tr.Add(4, smf.Message{0x90, bar.bass, 0})
				for _, k := range bar.chord {
					tr.Add(0, smf.Message{0x90, k, 0})
				}
				tr.Add(2, smf.Message{0xB0, ntaudio.CCSustainPedal, 0})
				tr.Add(24, smf.Message{0xB0, 1, bar.cc1})
			default:
				tr.Add(30, smf.Message{0xB0, 1, bar.cc1})
			}
		}
	}
	tr.Close(0)
	_ = s.Add(tr)

	var buf bytes.Buffer
	_, _ = s.WriteTo(&buf)
	return buf.Bytes()
}

func writeSubchunk(dst *bytes.Buffer, id string, payload []byte) {
	dst.WriteString(id[:4])
	_ = binary.Write(dst, binary.LittleEndian, uint32(len(payload)))
	dst.Write(payload)
	if len(payload)%2 != 0 {
		dst.WriteByte(0)
	}
}

func writeList(dst *bytes.Buffer, listType string, body []byte) {
	dst.WriteString("LIST")
	_ = binary.Write(dst, binary.LittleEndian, uint32(4+len(body)))
	dst.WriteString(listType[:4])
	dst.Write(body)
}

func padEven(b []byte) []byte {
	if len(b)%2 != 0 {
		return append(b, 0)
	}
	return b
}
