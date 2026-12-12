// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

// Package testutil generates tiny, deterministic in-memory SoundFont 2 and
// Standard MIDI File fixtures so tests and cross-surface WASM parity checks run
// without committing binary SoundFont assets.
package testutil

import (
	"bytes"
	"encoding/binary"
	"math"

	"gitlab.com/gomidi/midi/v2/smf"
	"nimbleterminal.dev/ntaudio"
)

// MinimalPianoSF2 synthesizes a valid, deterministic SoundFont 2.01 ("sfbk")
// byte slice containing Bank 0 / Patch 0 ("MiniTestPiano") with a seamless
// looped harmonic waveform and a 0.5s volume release envelope.
func MinimalPianoSF2() []byte {
	// 184 samples/cycle at 48,000 Hz (~260.87 Hz, rootKey 60).
	// Total wave = 24 cycles (4,416 samples) + 48 zero guard samples = 4,464 samples.
	// Loop = [184, 3864) (20 exact cycles = 3,680 samples).
	const cycle = 184
	const activeSamples = cycle * 24
	const guardSamples = 48
	const totalSamples = activeSamples + guardSamples

	smplBytes := make([]byte, totalSamples*2)
	for i := 0; i < activeSamples; i++ {
		phase := 2.0 * math.Pi * float64(i%cycle) / float64(cycle)
		// Fundamental + 2nd & 3rd harmonics for rich piano-like test spectrum
		val := 0.65*math.Sin(phase) + 0.25*math.Sin(2*phase) + 0.10*math.Sin(3*phase)
		s16 := int16(math.Round(val * 18000.0))
		binary.LittleEndian.PutUint16(smplBytes[i*2:i*2+2], uint16(s16))
	}

	// Build INFO LIST
	var infoBody bytes.Buffer
	writeSubchunk(&infoBody, "ifil", []byte{2, 0, 1, 0}) // SF 2.01
	writeSubchunk(&infoBody, "isng", padEven([]byte("EMU8000\x00")))
	writeSubchunk(&infoBody, "INAM", padEven([]byte("MiniTestPiano\x00")))

	// Build sdta LIST
	var sdtaBody bytes.Buffer
	writeSubchunk(&sdtaBody, "smpl", smplBytes)

	// Build pdta LIST (phdr, pbag, pmod, pgen, inst, ibag, imod, igen, shdr)
	var pdtaBody bytes.Buffer

	// phdr: 2 * 38 bytes
	phdr := make([]byte, 2*38)
	copy(phdr[0:20], "Acoustic Grand")
	binary.LittleEndian.PutUint16(phdr[20:22], 0) // patch 0
	binary.LittleEndian.PutUint16(phdr[22:24], 0) // bank 0
	binary.LittleEndian.PutUint16(phdr[24:26], 0) // pbag idx 0
	copy(phdr[38:58], "EOP")
	binary.LittleEndian.PutUint16(phdr[38+24:38+26], 1) // terminal pbag idx 1
	writeSubchunk(&pdtaBody, "phdr", phdr)

	// pbag: 2 * 4 bytes
	pbag := make([]byte, 2*4)
	binary.LittleEndian.PutUint16(pbag[0:2], 0) // genIdx 0
	binary.LittleEndian.PutUint16(pbag[4:6], 1) // terminal genIdx 1
	writeSubchunk(&pdtaBody, "pbag", pbag)

	// pmod: 1 * 10 bytes
	writeSubchunk(&pdtaBody, "pmod", make([]byte, 10))

	// pgen: 2 * 4 bytes (gen_Instrument = 41 -> inst 0, plus terminal)
	pgen := make([]byte, 2*4)
	binary.LittleEndian.PutUint16(pgen[0:2], 41)
	binary.LittleEndian.PutUint16(pgen[2:4], 0)
	writeSubchunk(&pdtaBody, "pgen", pgen)

	// inst: 2 * 22 bytes
	inst := make([]byte, 2*22)
	copy(inst[0:20], "MiniGrandInst")
	binary.LittleEndian.PutUint16(inst[20:22], 0) // ibag idx 0
	copy(inst[22:42], "EOI")
	binary.LittleEndian.PutUint16(inst[22+20:22+22], 1) // terminal ibag idx 1
	writeSubchunk(&pdtaBody, "inst", inst)

	// ibag: 2 * 4 bytes
	ibag := make([]byte, 2*4)
	binary.LittleEndian.PutUint16(ibag[0:2], 0) // genIdx 0
	binary.LittleEndian.PutUint16(ibag[4:6], 3) // terminal genIdx 3
	writeSubchunk(&pdtaBody, "ibag", ibag)

	// imod: 1 * 10 bytes
	writeSubchunk(&pdtaBody, "imod", make([]byte, 10))

	// igen: 4 * 4 bytes (ReleaseVolEnv=38, SampleModes=54, SampleID=53, terminal)
	igen := make([]byte, 4*4)
	// ReleaseVolEnv = -1200 timecents -> 0.5 s release decay
	relTC := int16(-1200)
	binary.LittleEndian.PutUint16(igen[0:2], 38)
	binary.LittleEndian.PutUint16(igen[2:4], uint16(relTC))
	// SampleModes = 1 (Continuous loop)
	binary.LittleEndian.PutUint16(igen[4:6], 54)
	binary.LittleEndian.PutUint16(igen[6:8], 1)
	// SampleID = 0 (must be last generator in zone)
	binary.LittleEndian.PutUint16(igen[8:10], 53)
	binary.LittleEndian.PutUint16(igen[10:12], 0)
	writeSubchunk(&pdtaBody, "igen", igen)

	// shdr: 2 * 46 bytes
	shdr := make([]byte, 2*46)
	copy(shdr[0:20], "MiniPianoWave")
	binary.LittleEndian.PutUint32(shdr[20:24], 0)             // start
	binary.LittleEndian.PutUint32(shdr[24:28], activeSamples) // end (< totalSamples)
	binary.LittleEndian.PutUint32(shdr[28:32], cycle)         // startLoop
	binary.LittleEndian.PutUint32(shdr[32:36], cycle*21)      // endLoop
	binary.LittleEndian.PutUint32(shdr[36:40], 48000)         // sampleRate
	shdr[40] = 60                                             // originalPitch C4
	shdr[41] = 0                                              // pitchCorrection
	binary.LittleEndian.PutUint16(shdr[42:44], 0)             // sampleLink
	binary.LittleEndian.PutUint16(shdr[44:46], 1)             // monoSample
	copy(shdr[46:66], "EOS")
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

// MinimalFixtureSMF returns a short (~1.5 s) deterministic musical phrase SMF
// exercising chords, velocity dynamics, CC64 sustain pedal, and pitch bend.
func MinimalFixtureSMF() []byte {
	s := smf.New()
	s.TimeFormat = smf.MetricTicks(480)

	var tr smf.Track
	tr.Add(0, smf.MetaTempo(120.0)) // 960 ticks = 1.0 s
	tr.Add(0, smf.Message{0xB0, ntaudio.CCSustainPedal, 127})
	tr.Add(0, smf.Message{0x90, 60, 100})   // C4 @ 0.00 s
	tr.Add(120, smf.Message{0x90, 64, 92})  // E4 @ 0.125 s
	tr.Add(120, smf.Message{0x90, 67, 96})  // G4 @ 0.25 s
	tr.Add(120, smf.Message{0x90, 60, 0})   // C4 key-up (sustained by CC64!)
	tr.Add(120, smf.Message{0x90, 72, 110}) // C5 @ 0.50 s
	tr.Add(240, smf.Message{0x90, 64, 0})
	tr.Add(0, smf.Message{0x90, 67, 0})
	tr.Add(0, smf.Message{0x90, 72, 0})
	tr.Add(240, smf.Message{0xB0, ntaudio.CCSustainPedal, 0}) // Pedal up @ 1.00 s
	tr.Add(240, smf.Message{0x90, 60, 75})                    // Final staccato C4 @ 1.25 s
	tr.Add(120, smf.Message{0x90, 60, 0})                     // Off @ 1.375 s
	tr.Close(120)                                             // EndOfTrack @ 1.50 s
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
