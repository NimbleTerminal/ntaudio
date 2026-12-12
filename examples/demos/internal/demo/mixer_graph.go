// Copyright (c) 2026 Neomantra Corp.
// SPDX-License-Identifier: MIT

package demo

import (
	"fmt"
	"image"
	"image/color"
	"math"
	"runtime"
	"strings"
	"sync/atomic"

	tea "charm.land/bubbletea/v2"
	nodegraph "nimbleterminal.dev/ntnodegraph"
	"nimbleterminal.dev/ntnodegraph/editor"
	"nimbleterminal.dev/ntpicture"
)

type mixerSceneKey struct {
	valid       bool
	topoIdx     int
	rateLabel   string
	masterLabel string
}

type mixerRasterKey struct {
	scene      mixerSceneKey
	gridMode   bool
	cols       int
	rows       int
	pxW        int
	pxH        int
	backendTag string
}

type mixerGraphRenderedMsg struct {
	seq  uint64
	cols int
	rows int
	img  image.Image
}

type mixerGraphView struct {
	reg           *nodegraph.Registry
	theme         editor.Theme
	layoutOpts    editor.LayoutOptions
	pic           *ntpicture.Picture
	spec          *nodegraph.Spec
	scene         *editor.Scene
	cam           editor.Camera
	lastSceneKey  mixerSceneKey
	lastRasterKey mixerRasterKey
	renderSeq     atomic.Uint64
	rasterCount   atomic.Uint64
	gridMode      bool
	cols          int
	rows          int
}

func newMixerGraphRegistry() *nodegraph.Registry {
	reg := nodegraph.NewRegistry()
	midiType := nodegraph.DataType{Base: nodegraph.BaseEvent, Param: "midi"}
	stereoType := nodegraph.DataType{Base: nodegraph.BaseFrame, Param: "f32-stereo"}

	reg.MustRegister(nodegraph.TypeDef{
		ID:          nodegraph.MustParseTypeID("source/sequencer@1"),
		Description: "Lookahead SMF sequencer & transport driver",
		Outlets: []nodegraph.PortDef{
			{Name: "midi", Type: midiType},
		},
		Params: []nodegraph.ParamDef{
			{Name: "rate", Type: nodegraph.ParamString, Default: "1.00x"},
		},
	})
	reg.MustRegister(nodegraph.TypeDef{
		ID:          nodegraph.MustParseTypeID("source/pcm-ring@1"),
		Description: "44.1 kHz -> 48 kHz Hermite + PI drift-locked PCM stream",
		Outlets: []nodegraph.PortDef{
			{Name: "stereo", Type: stereoType},
		},
		Params: []nodegraph.ParamDef{
			{Name: "src", Type: nodegraph.ParamString, Default: "44.1k->48k"},
		},
	})
	reg.MustRegister(nodegraph.TypeDef{
		ID:          nodegraph.MustParseTypeID("synth/sf2@1"),
		Description: "Zero-alloc SoundFont 2 synthesizer",
		Inlets: []nodegraph.PortDef{
			{Name: "midi", Type: midiType, Required: true},
		},
		Outlets: []nodegraph.PortDef{
			{Name: "stereo", Type: stereoType},
		},
		Params: []nodegraph.ParamDef{
			{Name: "prog", Type: nodegraph.ParamInt, Default: 0},
			{Name: "pan", Type: nodegraph.ParamString, Default: "0.00"},
		},
	})
	reg.MustRegister(nodegraph.TypeDef{
		ID:          nodegraph.MustParseTypeID("spatial/emitter-3d@1"),
		Description: "3D ENU binaural distance + panner stage",
		Inlets: []nodegraph.PortDef{
			{Name: "in", Type: stereoType, Required: true},
		},
		Outlets: []nodegraph.PortDef{
			{Name: "stereo", Type: stereoType},
		},
		Params: []nodegraph.ParamDef{
			{Name: "pos", Type: nodegraph.ParamString, Default: "+1.8,+2.4"},
		},
	})
	reg.MustRegister(nodegraph.TypeDef{
		ID:          nodegraph.MustParseTypeID("bus/submix@1"),
		Description: "Stereo summing & metering submix bus",
		Inlets: []nodegraph.PortDef{
			{Name: "ch1", Type: stereoType, Required: true},
			{Name: "ch2", Type: stereoType},
		},
		Outlets: []nodegraph.PortDef{
			{Name: "mix", Type: stereoType},
		},
		Params: []nodegraph.ParamDef{
			{Name: "gain", Type: nodegraph.ParamString, Default: "0.75"},
		},
	})
	reg.MustRegister(nodegraph.TypeDef{
		ID:          nodegraph.MustParseTypeID("surface/master-out@1"),
		Description: "Master GainRamp + output ring sink",
		Inlets: []nodegraph.PortDef{
			{Name: "synths", Type: stereoType, Required: true},
			{Name: "pcm", Type: stereoType, Required: true},
		},
		Params: []nodegraph.ParamDef{
			{Name: "gain", Type: nodegraph.ParamString, Default: "0.80"},
		},
	})
	return reg
}

func newMixerGraphTheme() editor.Theme {
	th := editor.DefaultTheme()
	th.NamespaceColors["synth"] = color.NRGBA{R: 13, G: 148, B: 136, A: 255}
	th.NamespaceColors["spatial"] = color.NRGBA{R: 190, G: 24, B: 93, A: 255}
	th.NamespaceColors["bus"] = color.NRGBA{R: 79, G: 70, B: 229, A: 255}
	return th
}

func buildMixerNodeGraphSpec(topoIdx int, rate float64, masterGain float32, playing bool, reg *nodegraph.Registry, layoutOpts editor.LayoutOptions) *nodegraph.Spec {
	rateLabel := fmt.Sprintf("%.2fx", rate)
	if !playing {
		rateLabel = "paused"
	}
	masterLabel := fmt.Sprintf("%.2f", masterGain)

	nodes := map[string]nodegraph.NodeSpec{
		"seqDriver": {
			Type:   nodegraph.MustParseTypeID("source/sequencer@1"),
			Params: map[string]any{"rate": rateLabel},
		},
		"pcm44k": {
			Type:   nodegraph.MustParseTypeID("source/pcm-ring@1"),
			Params: map[string]any{"src": "44.1k->48k"},
		},
		"synthsBus": {
			Type:   nodegraph.MustParseTypeID("bus/submix@1"),
			Params: map[string]any{"gain": "0.75"},
		},
		"pcmBedBus": {
			Type:   nodegraph.MustParseTypeID("bus/submix@1"),
			Params: map[string]any{"gain": "0.38"},
		},
		"masterOut": {
			Type:   nodegraph.MustParseTypeID("surface/master-out@1"),
			Params: map[string]any{"gain": masterLabel},
		},
	}

	edges := []nodegraph.EdgeSpec{
		{
			From: nodegraph.MustParsePortRef("pcm44k.stereo"),
			To:   nodegraph.MustParsePortRef("pcmBedBus.ch1"),
		},
		{
			From: nodegraph.MustParsePortRef("synthsBus.mix"),
			To:   nodegraph.MustParsePortRef("masterOut.synths"),
		},
		{
			From: nodegraph.MustParsePortRef("pcmBedBus.mix"),
			To:   nodegraph.MustParsePortRef("masterOut.pcm"),
		},
	}

	switch topoIdx {
	case 1:
		nodes["syGrand"] = nodegraph.NodeSpec{
			Type:   nodegraph.MustParseTypeID("synth/sf2@1"),
			Params: map[string]any{"prog": 0, "pan": "-0.55"},
		}
		nodes["syTine"] = nodegraph.NodeSpec{
			Type:   nodegraph.MustParseTypeID("synth/sf2@1"),
			Params: map[string]any{"prog": 4, "pan": "+0.55"},
		}
		edges = append(edges,
			nodegraph.EdgeSpec{
				From: nodegraph.MustParsePortRef("seqDriver.midi"),
				To:   nodegraph.MustParsePortRef("syGrand.midi"),
			},
			nodegraph.EdgeSpec{
				From: nodegraph.MustParsePortRef("seqDriver.midi"),
				To:   nodegraph.MustParsePortRef("syTine.midi"),
			},
			nodegraph.EdgeSpec{
				From: nodegraph.MustParsePortRef("syGrand.stereo"),
				To:   nodegraph.MustParsePortRef("synthsBus.ch1"),
			},
			nodegraph.EdgeSpec{
				From: nodegraph.MustParsePortRef("syTine.stereo"),
				To:   nodegraph.MustParsePortRef("synthsBus.ch2"),
			},
		)
	case 2:
		nodes["syGrand"] = nodegraph.NodeSpec{
			Type:   nodegraph.MustParseTypeID("synth/sf2@1"),
			Params: map[string]any{"prog": 0, "pan": "mono"},
		}
		nodes["emitter3D"] = nodegraph.NodeSpec{
			Type:   nodegraph.MustParseTypeID("spatial/emitter-3d@1"),
			Params: map[string]any{"pos": "+1.8,+2.4"},
		}
		nodes["syPad"] = nodegraph.NodeSpec{
			Type:   nodegraph.MustParseTypeID("synth/sf2@1"),
			Params: map[string]any{"prog": 88, "pan": "-0.35"},
		}
		edges = append(edges,
			nodegraph.EdgeSpec{
				From: nodegraph.MustParsePortRef("seqDriver.midi"),
				To:   nodegraph.MustParsePortRef("syGrand.midi"),
			},
			nodegraph.EdgeSpec{
				From: nodegraph.MustParsePortRef("syGrand.stereo"),
				To:   nodegraph.MustParsePortRef("emitter3D.in"),
			},
			nodegraph.EdgeSpec{
				From: nodegraph.MustParsePortRef("emitter3D.stereo"),
				To:   nodegraph.MustParsePortRef("synthsBus.ch1"),
			},
			nodegraph.EdgeSpec{
				From: nodegraph.MustParsePortRef("seqDriver.midi"),
				To:   nodegraph.MustParsePortRef("syPad.midi"),
			},
			nodegraph.EdgeSpec{
				From: nodegraph.MustParsePortRef("syPad.stereo"),
				To:   nodegraph.MustParsePortRef("synthsBus.ch2"),
			},
		)
	default:
		nodes["syGrand"] = nodegraph.NodeSpec{
			Type:   nodegraph.MustParseTypeID("synth/sf2@1"),
			Params: map[string]any{"prog": 0, "pan": "0.00"},
		}
		edges = append(edges,
			nodegraph.EdgeSpec{
				From: nodegraph.MustParsePortRef("seqDriver.midi"),
				To:   nodegraph.MustParsePortRef("syGrand.midi"),
			},
			nodegraph.EdgeSpec{
				From: nodegraph.MustParsePortRef("syGrand.stereo"),
				To:   nodegraph.MustParsePortRef("synthsBus.ch1"),
			},
		)
	}

	spec := (&nodegraph.Spec{
		Version: nodegraph.SpecVersion,
		Name:    fmt.Sprintf("mixer-topo-%d", topoIdx+1),
		Nodes:   nodes,
		Edges:   edges,
	}).Canonicalize()

	ops := editor.AutoLayoutOpsWithScene(spec, reg, editor.SceneOptions{Layout: layoutOpts})
	if laidOut, err := nodegraph.ApplyEdits(spec, ops...); err == nil {
		spec = laidOut
	}
	return spec
}

func newMixerGraphView(cols, rows int) *mixerGraphView {
	reg := newMixerGraphRegistry()
	theme := newMixerGraphTheme()
	kittyFmt := ntpicture.KittyFormatZlib
	if runtime.GOOS == "js" {
		// On single-threaded js/wasm, raw RGBA avoids Go-side zlib compression on the
		// audio worker thread while streaming in-memory to BoobaTerminal/ntwebterm.
		kittyFmt = ntpicture.KittyFormatRGBA
	}
	pic := ntpicture.New(ntpicture.Options{
		AutoMode:    true,
		TeaImages:   true,
		StableID:    true,
		RetireDelay: -1,
		Render: ntpicture.Config{
			Transient:   true,
			Fit:         ntpicture.FitFill,
			Background:  theme.CanvasBG,
			KittyFormat: kittyFmt,
		},
	})
	gv := &mixerGraphView{
		reg:   reg,
		theme: theme,
		layoutOpts: editor.LayoutOptions{
			Direction: editor.LayoutLeftToRight,
			ColumnGap: 68.0,
			RowGap:    26.0,
			OriginX:   28.0,
			OriginY:   24.0,
		},
		pic:  pic,
		cols: max(48, cols),
		rows: max(10, rows),
	}
	gv.rebuildScene(0, 1.0, 0.80, true)
	return gv
}

func (g *mixerGraphView) dimensionsForWindow(termW, termH int) (cols, rows int) {
	cols = min(max(termW-4, 60), 112)
	rows = min(max(termH-14, 11), 20)
	return cols, rows
}

func (g *mixerGraphView) vectorPixelSize(cols, rows int) (pxW, pxH int) {
	cw, ch := 12, 24
	if g.pic != nil {
		if pw, ph := g.pic.CellPixelSize(); pw > 0 && ph > 0 {
			cw, ch = pw, ph
		}
		// Supersample modest logical cell sizes on multi-core native desktops for crisp
		// Retina typography; keep 1x on single-threaded js/wasm so vector rasterization
		// stays well within the WebAudio pump cushion.
		if runtime.GOOS != "js" && (g.pic.Mode() == ntpicture.PictureKitty || g.pic.Mode() == ntpicture.PictureTeaImage) && cw < 14 {
			cw *= 2
			ch *= 2
		}
	}
	pxW = min(editor.MaxVectorEdgePx, max(128, cols*cw))
	pxH = min(editor.MaxVectorEdgePx, max(96, rows*ch))
	return pxW, pxH
}

func fitMixerCamera(bounds editor.Rect, viewW, viewH int) editor.Camera {
	if bounds.W <= 0 || bounds.H <= 0 || viewW <= 0 || viewH <= 0 {
		return editor.DefaultCamera()
	}
	padded := bounds.Expand(26, 18)
	zx := float64(viewW) / padded.W
	zy := float64(viewH) / padded.H
	zoom := min(max(min(zx, zy), editor.MinZoom), 1.35)
	panX := padded.X - (float64(viewW)/zoom-padded.W)*0.5
	panY := padded.Y - (float64(viewH)/zoom-padded.H)*0.5
	return editor.Camera{PanX: panX, PanY: panY, Zoom: zoom}
}

func mixerGraphLabels(rate float64, masterGain float32, playing bool) (rateLabel, masterLabel string) {
	rateLabel = fmt.Sprintf("%.2fx", rate)
	if !playing {
		rateLabel = "paused"
	}
	masterLabel = fmt.Sprintf("%.2f", masterGain)
	return rateLabel, masterLabel
}

func (g *mixerGraphView) rebuildScene(topoIdx int, rate float64, masterGain float32, playing bool) mixerSceneKey {
	rateLabel, masterLabel := mixerGraphLabels(rate, masterGain, playing)
	key := mixerSceneKey{
		valid:       true,
		topoIdx:     topoIdx,
		rateLabel:   rateLabel,
		masterLabel: masterLabel,
	}
	if key == g.lastSceneKey && g.spec != nil && g.scene != nil {
		return key
	}
	g.spec = buildMixerNodeGraphSpec(topoIdx, rate, masterGain, playing, g.reg, g.layoutOpts)
	g.scene = editor.BuildSceneWithOptions(
		g.spec,
		g.reg,
		editor.Selection{},
		nil,
		editor.SceneOptions{Layout: g.layoutOpts},
	)
	g.lastSceneKey = key
	return key
}

func (g *mixerGraphView) refresh(topoIdx int, rate float64, masterGain float32, playing bool, cols, rows int) tea.Cmd {
	g.cols = max(48, cols)
	g.rows = max(10, rows)
	sceneKey := g.rebuildScene(topoIdx, rate, masterGain, playing)

	if g.pic == nil {
		return nil
	}
	if g.gridMode {
		g.renderSeq.Add(1)
		gridKey := mixerRasterKey{scene: sceneKey, gridMode: true, cols: g.cols, rows: g.rows}
		if gridKey == g.lastRasterKey {
			return nil
		}
		g.lastRasterKey = gridKey
		return g.pic.SetVisible(false)
	}

	pxW, pxH := g.vectorPixelSize(g.cols, g.rows)
	backendTag := g.backendTag()
	rasterKey := mixerRasterKey{
		scene:      sceneKey,
		gridMode:   false,
		cols:       g.cols,
		rows:       g.rows,
		pxW:        pxW,
		pxH:        pxH,
		backendTag: backendTag,
	}
	if rasterKey == g.lastRasterKey {
		return nil
	}
	g.lastRasterKey = rasterKey

	cam := fitMixerCamera(g.scene.WorldBounds, pxW, pxH)
	g.cam = cam
	scene := g.scene
	theme := g.theme
	hud := fmt.Sprintf("RASTER·%s  %dn %de", backendTag, len(g.spec.Nodes), len(g.spec.Edges))
	cCols, cRows := g.cols, g.rows
	seq := g.renderSeq.Add(1)

	return func() tea.Msg {
		if g.renderSeq.Load() != seq {
			return nil
		}
		img := editor.RenderSceneVector(scene, cam, pxW, pxH, theme, hud)
		g.rasterCount.Add(1)
		if g.renderSeq.Load() != seq {
			return nil
		}
		return mixerGraphRenderedMsg{
			seq:  seq,
			cols: cCols,
			rows: cRows,
			img:  img,
		}
	}
}

func (g *mixerGraphView) init(topoIdx int, rate float64, masterGain float32, playing bool) tea.Cmd {
	if g.pic == nil {
		return nil
	}
	return tea.Batch(
		g.pic.Init(),
		g.refresh(topoIdx, rate, masterGain, playing, g.cols, g.rows),
	)
}

func (g *mixerGraphView) update(msg tea.Msg, topoIdx int, rate float64, masterGain float32, playing bool) tea.Cmd {
	if g.pic == nil {
		return nil
	}
	if rendered, ok := msg.(mixerGraphRenderedMsg); ok {
		if g.gridMode || rendered.seq != g.renderSeq.Load() || rendered.img == nil {
			return nil
		}
		return tea.Batch(
			g.pic.SetVisible(true),
			g.pic.SetSize(rendered.cols, rendered.rows),
			g.pic.SetImageImmutable(rendered.img),
		)
	}
	cwBefore, chBefore := g.pic.CellPixelSize()
	kittyBefore := g.pic.KittySupported()
	modeBefore := g.pic.Mode()
	protoBefore := g.pic.ImageProtocol()

	cmd := g.pic.Update(msg)

	cwAfter, chAfter := g.pic.CellPixelSize()
	if !g.gridMode && (cwAfter != cwBefore || chAfter != chBefore ||
		g.pic.KittySupported() != kittyBefore || g.pic.Mode() != modeBefore ||
		g.pic.ImageProtocol() != protoBefore) {
		return tea.Batch(cmd, g.refresh(topoIdx, rate, masterGain, playing, g.cols, g.rows))
	}
	return cmd
}

func (g *mixerGraphView) closeCmd() tea.Cmd {
	if g.pic == nil {
		return nil
	}
	return g.pic.Close()
}

func (g *mixerGraphView) backendTag() string {
	if g.pic == nil {
		return "GLYPH"
	}
	switch g.pic.Mode() {
	case ntpicture.PictureKitty:
		return "KITTY"
	case ntpicture.PictureTeaImage:
		if p := strings.ToUpper(g.pic.ImageProtocol().String()); p != "" {
			return p
		}
		return "IMAGE"
	default:
		return "GLYPH"
	}
}

func (g *mixerGraphView) modeBadge() string {
	if g.gridMode {
		return "GRID (ntcanvas)"
	}
	if g.pic != nil {
		switch g.pic.Mode() {
		case ntpicture.PictureKitty:
			return "RASTER (Kitty)"
		case ntpicture.PictureTeaImage:
			return fmt.Sprintf("RASTER (%s)", g.pic.ImageProtocol())
		}
	}
	return "RASTER (Half-Block)"
}

func (g *mixerGraphView) teaImages(col, row int) []tea.Image {
	if g == nil || g.gridMode || g.pic == nil {
		return nil
	}
	w, h := g.pic.Size()
	if w < g.cols || h < g.rows {
		return nil
	}
	return g.pic.TeaImages(col, row)
}

func indentLines(block, prefix string) string {
	lines := strings.Split(strings.TrimRight(block, "\n"), "\n")
	for i := range lines {
		lines[i] = prefix + lines[i]
	}
	return strings.Join(lines, "\n")
}

func (g *mixerGraphView) render() string {
	cols := max(48, g.cols)
	rows := max(10, g.rows)
	if !g.gridMode && g.pic != nil {
		pCols, pRows := g.pic.Size()
		if pCols == cols && pRows == rows {
			g.pic.ResetViewport()
			if view := g.pic.View(); view != "" {
				return indentLines(view, "  ")
			}
		} else if pCols >= cols && pRows >= rows {
			g.pic.SetViewport(ntpicture.Viewport{Width: cols, Height: rows})
			if view := g.pic.View(); view != "" {
				return indentLines(view, "  ")
			}
		}
	}
	gridCam := fitMixerCamera(
		g.scene.WorldBounds,
		int(math.Round(float64(cols)*editor.GridCellWorldW)),
		int(math.Round(float64(rows)*editor.GridCellWorldH)),
	)
	hud := fmt.Sprintf("GRID  %dn %de", len(g.spec.Nodes), len(g.spec.Edges))
	grid := editor.RenderSceneGrid(g.scene, gridCam, cols, rows, g.theme, hud)
	return indentLines(grid.Render(image.Rect(0, 0, cols, rows)), "  ")
}
