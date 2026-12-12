// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

package audiokit

import (
	"fmt"
	"math"
	"strings"
	"sync/atomic"
	"time"

	"charm.land/lipgloss/v2"
	"nimbleterminal.dev/ntaudio"
	"nimbleterminal.dev/ntaudio/output"
)

// NimbleTerminal gallery palette (matching gallery.css / demo.css).
var (
	TitleStyle  = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("#edf4f1"))
	AccentStyle = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("#b5e5b0"))
	MutedStyle  = lipgloss.NewStyle().Foreground(lipgloss.Color("#a9bdbb"))
	WarnStyle   = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("#f0c674"))
	CyanStyle   = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("#7dcfff"))
	PanelStyle  = lipgloss.NewStyle().
			Border(lipgloss.RoundedBorder()).
			BorderForeground(lipgloss.Color("#31434a")).
			Padding(0, 1)
)

// MeteredRenderer wraps an output.Renderer with zero-allocation atomic stereo
// peak/RMS metering and master mute/gain scaling.
type MeteredRenderer struct {
	inner     output.Renderer
	gainBits  atomic.Uint32
	peakLBits atomic.Uint32
	peakRBits atomic.Uint32
	rmsLBits  atomic.Uint32
	rmsRBits  atomic.Uint32
	blocks    atomic.Uint64
}

func NewMeteredRenderer(inner output.Renderer) *MeteredRenderer {
	m := &MeteredRenderer{inner: inner}
	m.gainBits.Store(math.Float32bits(1.0))
	return m
}

func (m *MeteredRenderer) SetGain(g float32) {
	if math.IsNaN(float64(g)) || g < 0 {
		g = 0
	} else if g > 2 {
		g = 2
	}
	m.gainBits.Store(math.Float32bits(g))
}

func (m *MeteredRenderer) SampleRate() int {
	if srp, ok := m.inner.(output.SampleRateProvider); ok {
		return srp.SampleRate()
	}
	return ntaudio.SampleRate
}

func (m *MeteredRenderer) ResetSession() {
	if ss, ok := m.inner.(output.SessionStarter); ok {
		ss.ResetSession()
	}
}

func (m *MeteredRenderer) Render(start uint64, left, right []float32) {
	m.inner.Render(start, left, right)
	n := min(len(left), len(right))
	if n == 0 {
		return
	}
	g := math.Float32frombits(m.gainBits.Load())
	var pL, pR float32
	var sumL, sumR float64
	for i := 0; i < n; i++ {
		lv := left[i] * g
		rv := right[i] * g
		left[i] = lv
		right[i] = rv
		al := float32(math.Abs(float64(lv)))
		ar := float32(math.Abs(float64(rv)))
		if al > pL {
			pL = al
		}
		if ar > pR {
			pR = ar
		}
		sumL += float64(lv) * float64(lv)
		sumR += float64(rv) * float64(rv)
	}
	m.peakLBits.Store(math.Float32bits(pL))
	m.peakRBits.Store(math.Float32bits(pR))
	m.rmsLBits.Store(math.Float32bits(float32(math.Sqrt(sumL / float64(n)))))
	m.rmsRBits.Store(math.Float32bits(float32(math.Sqrt(sumR / float64(n)))))
	m.blocks.Add(1)
}

func (m *MeteredRenderer) RenderStream(id ntaudio.StreamID, start uint64, mono []float32) {
	m.inner.RenderStream(id, start, mono)
}

func (m *MeteredRenderer) Levels() (peakL, peakR, rmsL, rmsR float32) {
	return math.Float32frombits(m.peakLBits.Load()),
		math.Float32frombits(m.peakRBits.Load()),
		math.Float32frombits(m.rmsLBits.Load()),
		math.Float32frombits(m.rmsRBits.Load())
}

// FormatDB formats a linear amplitude in [-60.0 .. 0.0] dBFS (always 8 chars wide).
func FormatDB(amp float32) string {
	if amp <= 1e-4 {
		return " -inf dB"
	}
	db := 20.0 * math.Log10(float64(amp))
	return fmt.Sprintf("%+5.1f dB", db)
}

// RenderMeterBar draws a horizontal dBFS meter with RMS fill and peak marker.
func RenderMeterBar(label string, peak, rms float32, width int) string {
	if width < 10 {
		width = 10
	}
	toPos := func(amp float32) int {
		if amp <= 0.001 {
			return 0
		}
		db := 20.0 * math.Log10(float64(amp))
		norm := (db + 60.0) / 60.0
		if norm < 0 {
			norm = 0
		} else if norm > 1 {
			norm = 1
		}
		return int(math.Round(norm * float64(width)))
	}
	rmsCells := toPos(rms)
	peakCell := toPos(peak)

	var b strings.Builder
	for i := 0; i < width; i++ {
		switch {
		case i+1 == peakCell && peakCell > 0:
			if i >= width*5/6 {
				b.WriteString(WarnStyle.Render("▏"))
			} else {
				b.WriteString(AccentStyle.Render("▏"))
			}
		case i < rmsCells:
			if i >= width*5/6 {
				b.WriteString(WarnStyle.Render("█"))
			} else {
				b.WriteString(AccentStyle.Render("█"))
			}
		default:
			b.WriteString(MutedStyle.Render("·"))
		}
	}
	return fmt.Sprintf("%s [%s] %s", MutedStyle.Render(label), b.String(), MutedStyle.Render(FormatDB(peak)))
}

// RenderPianoStrip renders a 3-octave C3..B5 (MIDI 48..83) two-row keyboard strip
// highlighting depressed keys from keyVel[128].
func RenderPianoStrip(keyVel [128]uint8) string {
	const startNote = 48 // C3
	const endNote = 83   // B5
	isBlack := func(n int) bool {
		switch n % 12 {
		case 1, 3, 6, 8, 10:
			return true
		default:
			return false
		}
	}

	var topRow, botRow strings.Builder
	for n := startNote; n <= endNote; n++ {
		if isBlack(n) {
			continue
		}
		// Top row shows black key sharp between adjacent white keys when present
		sharp := n + 1
		hasSharp := sharp <= endNote && isBlack(sharp)
		if keyVel[n] > 0 {
			botRow.WriteString(AccentStyle.Render("██"))
		} else {
			botRow.WriteString("░░")
		}
		if hasSharp {
			if keyVel[sharp] > 0 {
				topRow.WriteString(" " + CyanStyle.Render("▓"))
			} else {
				topRow.WriteString(" " + MutedStyle.Render("▄"))
			}
		} else {
			if keyVel[n] > 0 {
				topRow.WriteString(AccentStyle.Render("██"))
			} else {
				topRow.WriteString("░░")
			}
		}
		topRow.WriteString(" ")
		botRow.WriteString(" ")
	}
	return topRow.String() + "\n" + botRow.String()
}

func FormatDuration(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	sec := d.Seconds()
	mins := int(sec) / 60
	rem := sec - float64(mins*60)
	return fmt.Sprintf("%02d:%05.2f", mins, rem)
}
